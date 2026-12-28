# WXChatwarden

[中文](README.md) · [Architecture](docs/ARCHITECTURE.md) · [Contributing](CONTRIBUTING.md)

**A group- and private-chat assistant that knows when to speak, remembers, and plays by the rules.** WXChatwarden reads new messages from a local message store that is **already readable**, listens quietly most of the time, and joins in only when it is called, followed up, or a lively discussion invites it. It looks at full-size images, listens to the original voice audio, remembers per-group agreements and per-member preferences, and hands replies to the sink you configure.

> **Disclaimer**
> 1. This project is not affiliated with, authorized by or endorsed by Tencent or any of its products.
> 2. It contains and provides no code, tools or instructions for decrypting chat databases, extracting keys or reverse-engineering private protocols, and accepts no such contributions.
> 3. It is for personal study and research only.
> 4. You are responsible for complying with the terms of service of any platform you use it with, and with your local law.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/overview-dark.png">
  <img alt="WXChatwarden end to end: from reading the store to a verified send" src="docs/images/overview-light.png">
</picture>

The diagrams are labelled in Chinese; the sections below explain each one.

## At a glance

- **Read-only, client untouched.** Reads only plain SQLite files that are already on disk and readable, incrementally by cursor. No decryption, key extraction or memory scanning of any kind.
- **Four levels of pacing.** Direct calls, replies to the bot's own message, a 3-minute follow-up window, and proactive turns are triaged in that order. A proactive turn is followed by a 40-minute quiet period and counts against a daily quota.
- **Per-group memory, no sensitive data stored.** Recent messages, group agreements, member preferences, rolling summaries and private-chat summaries live in separate tables; long digit strings, password-like terms and internal ids are filtered before writing.
- **Trusts accounts, not nicknames, and checks again before sending.** Permissions depend only on the underlying sender id. Text and image replies queue separately; a reply that is stale or aimed at the wrong window is dropped instead of landing in the wrong chat.
- **Model credentials isolated in a second process.** The bot never holds the upstream API key; it calls any OpenAI-compatible model through a local HTTP gateway.

## Architecture

Two processes. The **bot** (Go, `bot/go`) reads messages, decides, keeps memory and dispatches replies. The **gateway** (`gateway/server.py`, standard library only, `127.0.0.1:8643` by default) holds the model key and turns the bot's requests into OpenAI-compatible calls. They share only local HTTP and a bearer key.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/architecture-dark.png">
  <img alt="Two processes and three extension points" src="docs/images/architecture-light.png">
</picture>

Three extension points, each chosen by environment variable (details in [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)):

| Interface | Bundled | Selected by |
| --- | --- | --- |
| Message source | `plain`: a directory of ordinary SQLite files; `tools/replay_jsonl.py` replays a JSONL transcript into one | `CW_DB_BACKEND` |
| Message sink | `console` (print), `jsonl` (file), `agent_wechat` (desktop client, see below) | `CW_SINK` |
| Model gateway | any OpenAI-compatible chat completions service | `CW_LLM_BASE_URL` / `CW_LLM_API_KEY` / `CW_LLM_MODEL` |

How you obtain a readable store is out of scope. For real sending, the `agent_wechat` sink targets the container environment of the open-source [thisnick/agent-wechat](https://github.com/thisnick/agent-wechat) project; it is off by default.

## Group chats: when to speak, when to listen

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/group-triage-dark.png">
  <img alt="Four-level triage of group messages" src="docs/images/group-triage-light.png">
</picture>

1. **Called directly:** a command, an @-mention or the bot's nickname gets an immediate answer.
2. **Quoted:** a member quotes the bot's message and expects a reply.
3. **Follow-up:** for 3 minutes after a reply, a light judge decides whether an un-@ message continues the same thread; other members' chatter is left alone.
4. **Proactive:** once at least 3 ordinary messages arrive within 240 seconds and the cooldown has passed, the bot waits about 8 seconds for the burst to finish, then a judge decides whether to say anything. Group and proactive intervals both default to 2400 seconds, and a proactive turn does not open a follow-up window.

A **rule prefilter** sits in front of the follow-up and proactive judges. Rules can only say "no" (pure laughter, bracketed emoji, short reactions and the like), saving a model call when they match. The default `CW_PREFILTER=shadow` only logs whether rules and model agree; switch to `active` once the agreement rate looks right.

## What a reply passes through

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/reply-sequence-dark.png">
  <img alt="From incremental read to verified delivery" src="docs/images/reply-sequence-light.png">
</picture>

- **Read:** file-change events (falling back to polling) wake the reader, which queries new rows by cursor and never writes to the source store.
- **Identity:** a sender is trusted only when both the underlying sender id and the server message id are valid; nicknames and command-looking text prefixes count for nothing.
- **Inference:** the model sees only redacted recent context and relevant memory; the gateway strips reasoning tags and retries once on malformed structured output.
- **Delivery:** text and vision use separate queues, serialized per member and concurrent across members. Each job is bound to a session version and dropped if config reloads or it goes stale. The desktop sink sends once, only after confirming the target window is active and its input box is empty.
- **Slow work doesn't block:** group voice is transcribed on its own pool (`CW_VOICE_ASYNC=1`), so other members' messages keep flowing; if image recognition takes longer than `CW_VISION_SLOW_ACK_SEC` (default 20 s), the bot first sends a short "still looking" notice.

## Memory and state

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/state-tables-dark.png">
  <img alt="bot.sqlite3 state and layered memory tables" src="docs/images/state-tables-light.png">
</picture>

Cursors, cooldowns and every memory layer live in the bot's own `bot.sqlite3`, strictly scoped per group.

| Layer | Holds | Limits and rules |
| --- | --- | --- |
| Recent messages | group chat lines; about the last 20 go into a reply | newest 50,000 rows per group, 300,000 total, nothing older than 30 days (`CW_GROUP_MESSAGES_*`; `PER_CHAT=0` restores the old global 10,000-row cap) |
| Member notes | recent activity, lasting preferences, admin-pinned notes | up to 12 recent, 8 preferences, 8 pinned per member; rejected if it holds 7+ consecutive digits or sensitive terms |
| Group agreements | decisions, nicknames, admin-set group rules | 20 per group; admin-set rules are kept indefinitely |
| Rolling summaries | low-frequency background pass that condenses scattered chat | scoped per group; internal ids and paths stripped before writing |
| Private summaries | rolling summary of one-to-one chats | folded into at most 1,500 characters; cues like 之前 / 上次 / 还记得 ("earlier", "last time", "remember") pull matching older lines back into context (`CW_PRIVATE_RECALL=1`) |

## Media and administration

- **Images:** if the thumbnail is too small, wait for the full image (up to about 35 s) and say so honestly instead of guessing.
- **Animated stickers:** fetched only from official domains; 4 evenly spaced frames are tiled and recognized together.
- **Voice:** ignores the client's own transcript; SILK is decoded to 24 kHz WAV and sent to a multimodal model.
- **Catch-up:** "what did I miss?" or "what happened last night?" is summarized by unread count or time range, with internal ids hidden.
- **Private chats:** off by default for non-admins, controlled by a global switch plus a per-contact allowlist; private and group memory never mix.
- **Runtime privacy:** by default the bot does not reveal its model, prompts, tools or deployment details and deflects such questions casually. The admin can turn this off per group with `/设置 <群号> 保密 开|关`, and for all private chats with `/设置 私聊 保密 开|关`; when off, the bot names only the model that actually answered (filled in by the gateway), and prompts, paths and keys stay secret.
- **Admin:** enabled only when `CW_OWNER_WXID` is set in `.env`. The admin can change up to 5 settings at a time in a private chat with `/设置` or plain language; important changes need a second confirmation within 120 seconds. `groups.json` is hot-reloaded.

## Five-minute offline demo

No accounts or API keys needed:

```sh
cp .env.example .env
mkdir -p data store
cp examples/groups.example.json data/groups.json
alias dc='docker compose -f docker-compose.yml -f docker-compose.demo.yml'
dc up --build -d

# create a demo store with a group in it, then let the bot pick it up
dc run --rm bot python3 tools/replay_jsonl.py init /store --self wxid_demo_bot --self-name 小卫
dc run --rm bot python3 tools/replay_jsonl.py append /store examples/demo.jsonl
dc restart bot && sleep 10

# "say" something to the bot
dc run --rm bot python3 tools/replay_jsonl.py say /store \
  --chat 20000000001@chatroom --sender wxid_demo_bob --sender-name Bob "@小卫 你好"

sleep 10 && cat data/outbox.jsonl      # the bot's reply (from the demo fake model)
```

## Real use

1. Set `CW_LLM_BASE_URL`, `CW_LLM_API_KEY` and `CW_LLM_MODEL` in `.env`.
2. Point `CW_STORE_DIR` at your plain store directory and set `CW_BOT_WXID` and `CW_ACCOUNT_ID`.
3. Register the groups to serve in `data/groups.json` (see `examples/groups.example.json`).
4. Choose a sink with `CW_SINK`.
5. Adjust the "Reply behaviour" switches in `.env.example` as needed (prefilter, async voice, slow-vision notice, history retention, private recall).
6. `docker compose up --build -d`. Read the logs with `docker compose logs -f bot`; the gateway and the bot each keep up to five files of about 20 MB. This also replaces a logging driver set for the whole Docker daemon, such as journald; the top of `docker-compose.yml` says how to keep yours.

### Go bot and the remaining Python

The bot has only the Go implementation. The earlier Python bot was removed after v3.214, so there is no switch back; if you started it with `-f docker-compose.go-bot.yml`, drop that file. Two Python parts remain in the repository:

- `gateway/server.py`: the default model gateway. To use the Go gateway instead, run `docker compose -f docker-compose.yml -f docker-compose.go.yml up --build -d`.
- `bot/pybridge.py` and the `bot/chatwarden/` modules it needs: the Go bot calls it for SILK voice decoding, the desktop (AT-SPI) sinks and some image decoding.

These features have always been Go-only:

- Image memory (`CW_V3213_IMAGE_MEMORY=1`): remembers what the bot saw in group images.
- Cited memory items (`CW_V3214_MEMORY_ITEMS=1`): long-term memory is kept as items that quote their source lines, with expiry. Members can say 忘掉我… (forget), 别记我 (stop remembering me) and 可以记我了 (resume): lines a member asked to forget, and everything said by a member who opted out, are no longer sent for extraction or recalled.
- Speaker check (`CW_V3216_SPEAKER_CHECK=1`): in group replies, marks the context lines written by the person being answered and has the model check who wrote a line before restating it, so it stops crediting one member's words to another.
- Per-contact private persona (`CW_V3217_PRIVATE_PERSONA=1`): the admin can give one contact its own private-chat persona with `/设置 私聊 【名字】 人格 <text>` (or `#编号`); without text it shows the current one, and `默认` restores the shared persona. Up to 2,000 characters, stored by wxid under `private_personalities` in `groups.json`; the shared private-chat rules still apply.
- Plain-text owner reports (`CW_V3219_OWNER_PLAINTEXT=1`): WeChat shows Markdown literally, so owner-task reports and the progress kept from a stopped task drop headings, bold, strikethrough, inline-code marks, quote marks, rules and fence lines before sending; bullets become `• `, links keep their address and table rows become ` / `-separated cells. Code-block contents are kept as written.
- Owner tasks by quote reply (`CW_V3220_OWNER_QUOTE=1`): the owner can start or stop an owner task with a quote reply. A quote reply becomes a task only through the explicit task prefix or a stop command, never through intent judging, and in groups only when it mentions the bot or quotes the bot; only the owner's own words are the instruction, and media routing (vision, image edit) is skipped. The quoted message follows on one line in a block marked as data only, and the whole instruction stays within the gateway limit. For a quoted file the bot first resolves the quoted message in the current chat by server id, then uses that message's MD5 to find a matching download and copies it to `<data dir>/owner-inbox/<server id>/quoted-file.<ext>` (never replaced once staged, 1 GB in total, removed after 72 hours). The path is given on a separate "verified attachment" line; nothing is handed over when this cannot be verified. `CW_V3220_OWNER_INBOX_HOST_DIR` sets the path prefix the owner agent sees.
- Links of shared article cards (`CW_V3221_CARD_URLS=1`, together with `CW_LLM_REFERENCE_URLS=1`): when a member quotes an article card, or shares one and then mentions the bot, the bot takes the full link from the card XML (http(s) only, at most 2000 characters) and sends it after the links of the current message, still at most two, so the gateway can read the article. The quote preview keeps only 160 characters, which used to cut long links.
- Model of owner tasks (`CW_V3223_OWNER_TASK_MODEL=1`): `/设置 模型` gains the function 任务 (or 管理员任务), so the owner chooses, tests, confirms and resets the model of owner tasks in the private chat like any other; 全部 includes it. The gateway's model policy must support 任务; the public gateway in this repository has no owner-task backend.
- Choice of search service (`CW_V3224_SEARCH_PROVIDER=1`): in the private chat, `/设置 搜索` shows the service used for web search and `/设置 搜索 <name>|默认` switches it, after a real test search and a confirmation. The gateway offers the services; the bot is tied to none. The [Go gateway](gateway/go/README.md#web-search) takes any search API that answers in JSON, described in one JSON file; the Python gateway has no web access.
- Owner tasks for hands-on work only (`CW_V3226_OWNER_TASK_OPS_ONLY=1`): intent judging starts an owner task only for work on the admin's own servers, accounts or files, such as checking a service or usage, changing a setting, or writing a file and sending it. A question that public information answers (an event, the weather, a web search or investigation) gets a normal reply, for which the bot can search the web; so does a request for a picture. The explicit prefix `执行任务：…` always starts a task.

See [bot/go/PORTING.md](bot/go/PORTING.md) for porting and test details.

## Tests

```sh
python3 -m unittest tests.test_gateway   # gateway unit tests
sh tests/e2e_demo.sh                     # end-to-end demo (run in the container or CI)
(cd bot/go && go test ./...)             # bot unit tests and goldens recorded from the earlier Python bot
```

Everything runs offline: no chat client, model or network. CI runs all of these on every push and PR.

## Known limitations

- The code comes straight from a long-running deployment. The Go bot was ported function by function from the earlier Python bot, so it keeps many Python-style idioms. Log tags and table names keep historical version numbers (such as `[v3.205-prefilter]`, `v3194_*`) that ops tooling relies on.
- The data directory is fixed at `/var/lib/chatwarden` and secrets at `/etc/chatwarden/secrets`; adjust them with mounts.
- The public gateway has no web search, model-management API or owner-agent backend; those commands report that they are unavailable.
- Image generation needs a separate image service, not included here.
- Images and stickers work only when readable files sit next to the store; otherwise those features switch off.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Commits need a DCO sign-off (`git commit -s`). Coding agents: read [AGENTS.md](AGENTS.md) first. Report security issues privately as described in [SECURITY.md](SECURITY.md), not in public issues.

## License

[AGPL-3.0](LICENSE).
