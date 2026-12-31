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

Two processes. The **bot** (Go, `bot/go`) reads messages, decides, keeps memory and dispatches replies. The **gateway** holds the model key and turns the bot's requests into OpenAI-compatible calls (`127.0.0.1:8643` by default). Two implementations are bundled: the default Python gateway (`gateway/server.py`, standard library only) and the optional [Go gateway](gateway/go/README.md) (`gateway/go`, with configurable JSON web search and relay mode). They share only local HTTP and a bearer key.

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
| Group settings | admin-set group rules and settings | kept indefinitely; chat-derived group agreements and plans are handled by rolling summaries or cited memory items (`CW_V3214_MEMORY_ITEMS=1`; legacy automatic group snapshots are retired) |
| Rolling summaries | low-frequency background pass that condenses scattered chat | scoped per group; internal ids and paths stripped before writing |
| Private summaries | rolling summary of one-to-one chats | folded into at most 1,500 characters; cues like 之前 / 上次 / 还记得 ("earlier", "last time", "remember") pull matching older lines back into context (`CW_PRIVATE_RECALL=1`) |

## Media and administration

- **Images:** if the thumbnail is too small, wait for the full image (up to about 35 s) and say so honestly instead of guessing. With `CW_V3213_IMAGE_MEMORY=1` the bot remembers what it saw in group images; add `CW_V3222_IMAGE_RELOOK=1` so follow-ups about details can reopen an earlier image.
- **Animated stickers:** fetched only from official domains; 4 evenly spaced frames are tiled and recognized together. Set `CW_EMOTICON_CACHE_MAX_AGE_DAYS` to expire unused converted stickers automatically (`0` by default = keep forever).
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

1. Set `CW_LLM_BASE_URL`, `CW_LLM_API_KEY` and `CW_LLM_MODEL` in `.env` (optional per-lane overrides: `CW_LLM_MODEL_FAST`, `CW_LLM_MODEL_VISION`, `CW_LLM_MODEL_AUDIO`).
2. Point `CW_STORE_DIR` at your plain store directory and set `CW_BOT_WXID` and `CW_ACCOUNT_ID`.
3. Register the groups to serve in `data/groups.json` (see `examples/groups.example.json`, or edit with `bot/groupsctl.py`).
4. Choose a sink with `CW_SINK`.
5. Adjust `.env.example` options as needed: reply behaviour (prefilter, async voice, slow-vision notice, history retention, private recall, sticker cache expiry and the optional flags below), deployment layout (`CW_DATA_DIR`, `CW_SECRETS_DIR`, etc.), and Go gateway web search (`CW_SEARCH_CONFIG`).
6. `docker compose up --build -d`. Read the logs with `docker compose logs -f bot`; the gateway and the bot each keep up to five files of about 20 MB. This also replaces a logging driver set for the whole Docker daemon, such as journald; the top of `docker-compose.yml` says how to keep yours.

### Runtime components (Go and Python)

The bot has only the Go implementation (`bot/go`). The earlier Python bot was removed after v3.214, so there is no switch back; if you started it with `-f docker-compose.go-bot.yml`, drop that file. Two Python parts and one optional native extension remain in the repository:

- **Model gateway:** `gateway/server.py` (standard library only) is the default. To switch to the [Go gateway](gateway/go/README.md) (adds configurable JSON web search and relay mode), run:
  ```sh
  docker compose -f docker-compose.yml -f docker-compose.go.yml up --build -d --force-recreate gateway bot
  ```
  Because `bot` shares `gateway`'s network namespace, recreate both services when switching implementations.
- **Python helper:** `bot/pybridge.py` and the `bot/chatwarden/` modules it imports, used by the Go bot for SILK voice decoding, the desktop (AT-SPI) sinks, custom sources/sinks, and some image decoding hooks.
- **Optional Rust acceleration:** see [rust-accel/README.md](rust-accel/README.md). The Go bot uses only its `emoticon` feature through the Python helper (`CW_RUST_ACCEL=emoticon`).

### Optional feature flags (off by default)

These Go-only settings are off by default (set to `1` to enable; see `.env.example` and [bot/go/PORTING.md](bot/go/PORTING.md) for details):

**Memory and context**

- **Image memory** (`CW_V3213_IMAGE_MEMORY=1`): remembers what the bot saw in group images and shows the note in place of `[图片]` in recent context, so later text-only follow-ups know what was in the picture.
- **Reopen earlier images** (`CW_V3222_IMAGE_RELOOK=1`, requires `CW_V3213_IMAGE_MEMORY=1`): numbers the newest 8 images in a group's recent context (`[图片#N]`) so the text model can request opening one again (`[重看图片:N]`, never sent to the chat) and answer from the image itself via the vision lane (at most once per message; a member's last viewed image also stays available for 10 minutes after scrolling out of context).
- **Cited memory items** (`CW_V3214_MEMORY_ITEMS=1`): stores long-term memory as individual items citing their source lines, expires dated plans, and recalls matching older lines in groups when prompted. Members can say 忘掉我… (forget), 别记我 (stop remembering me) and 可以记我了 (resume): forgotten lines and everything said by an opted-out member are excluded from extraction and recall.
- **Speaker check** (`CW_V3216_SPEAKER_CHECK=1`): marks context lines written by the person being answered in group replies and instructs the model to verify who wrote a line before attributing it.

**Media and links**

- **Sticker cache expiry** (`CW_EMOTICON_CACHE_MAX_AGE_DAYS`, default `0` = keep forever): expires converted stickers in `<CW_DATA_DIR>/v312-emoticon-cache` unused for that many days (checked at most every 6 hours); a sticker seen again is fetched and converted again.
- **Shared article card links** (`CW_V3221_CARD_URLS=1`, requires `CW_LLM_REFERENCE_URLS=1`): when a member quotes an article card, or shares one right before mentioning the bot, extracts the full `http(s)` URL (up to 2,000 chars) from the raw card XML and appends it after the current message's links (still at most two total) so the gateway can read it without quote-preview truncation.

**Private chats and web search**

- **Per-contact private persona** (`CW_V3217_PRIVATE_PERSONA=1`): the admin can set a contact's private-chat persona with `/设置 私聊 【名字】 人格 <text>` (or `#编号`); omit text to view, or pass `默认` to reset. Up to 2,000 characters, stored by wxid under `private_personalities` in `groups.json`; shared private-chat rules still apply.
- **Choice of search service** (`CW_V3224_SEARCH_PROVIDER=1`): in private chat, `/设置 搜索` lists web search services and `/设置 搜索 <name>|默认` switches after a live probe and confirmation. Services come from the gateway (`/v1/admin/search-policy`); the [Go gateway](gateway/go/README.md#web-search) adapts any JSON search API via one JSON config file, while the Python gateway has no web access.

**Owner tasks**

- **Plain-text owner reports** (`CW_V3219_OWNER_PLAINTEXT=1`): WeChat renders Markdown literally, so finished/stopped owner-task reports strip headings, bold, strikethrough, inline-code marks, quote marks, rules and fence lines; bullets become `• `, links keep their URLs, table rows become ` / `-separated cells, and code-block contents stay as written.
- **Owner tasks by quote reply** (`CW_V3220_OWNER_QUOTE=1`): the owner can start or stop an owner task via quote reply using the explicit task prefix or stop command (never intent judging; in groups it must also @-mention or quote the bot; only the owner's words form the instruction and media routing is skipped). The quoted message is appended as a single-line data block; a quoted file resolved by server id and verified by MD5 is copied to `<data dir>/owner-inbox/<server id>/quoted-file.<ext>` (never overwritten, 1 GB quota, pruned after 72 hours), with the agent-visible path prefix configurable via `CW_V3220_OWNER_INBOX_HOST_DIR`.
- **Model of owner tasks** (`CW_V3223_OWNER_TASK_MODEL=1`): adds 任务 (or 管理员任务) to `/设置 模型` (and 全部) so the owner can choose, test, confirm and reset the owner-task model in private chat. Requires a gateway whose model policy supports 任务; the bundled public gateways have no owner-task backend.
- **Owner tasks for hands-on work only** (`CW_V3226_OWNER_TASK_OPS_ONLY=1`): intent judging starts an owner task only for work on the admin's own servers, accounts or files; public-information questions (events, weather, web search/research) and image requests get normal chat replies. The explicit prefix `执行任务：…` always starts a task.

See [bot/go/PORTING.md](bot/go/PORTING.md) for porting and test details.

## Tests

```sh
python3 -m unittest tests.test_gateway                         # Python gateway unit tests
(cd bot/go && go vet ./... && go test -race ./...)             # Go bot vet, unit tests and Python-recorded goldens (needs Go 1.26)
(cd gateway/go && go test -race ./...)                         # Go gateway unit and race tests
(cd gateway/go && go build -trimpath -o /tmp/chatwarden-gateway .) && \
  CW_TEST_GATEWAY_BIN=/tmp/chatwarden-gateway python3 -m unittest tests.test_go_gateway_contract
                                                               # Go gateway contract tests
CW_TEST_BOT_BIN=/path/to/chatwarden-bot sh tests/e2e_demo.sh   # end-to-end demo (container/CI; needs writable /etc/chatwarden and /var/lib/chatwarden)
```

Everything runs offline: no chat client, model or network. For the optional Rust extension build and tests, see [rust-accel/README.md](rust-accel/README.md). CI (`.github/workflows/ci.yml`) runs all of these on every push and PR.

## Known limitations

- The code comes straight from a long-running deployment. The Go bot was ported function by function from the earlier Python bot, so it keeps many Python-style idioms. Log tags and table names keep historical version numbers (such as `[v3.205-prefilter]`, `v3194_*`) that ops tooling relies on.
- The data directory defaults to `/var/lib/chatwarden` and secrets default to `/etc/chatwarden/secrets`; adjust them with `CW_DATA_DIR`, `CW_SECRETS_DIR` (or per-key env vars in `.env.example`) or with Docker mounts (`..` path segments are rejected at startup).
- The Python gateway (`gateway/server.py`) has no web search; the Go gateway (`gateway/go`) has no web access unless `CW_SEARCH_CONFIG` is set. Neither bundled public gateway includes a model-management API (`/v1/admin/model-policy`) or an owner-agent backend; those commands report that they are unavailable.
- Image generation needs a separate image service, not included here.
- Images and stickers work only when readable files sit next to the store; otherwise those features switch off.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Commits need a DCO sign-off (`git commit -s`). Coding agents: read [AGENTS.md](AGENTS.md) first. Report security issues privately as described in [SECURITY.md](SECURITY.md), not in public issues.

## License

[AGPL-3.0](LICENSE).
