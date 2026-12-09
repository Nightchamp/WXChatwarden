# AGENTS.md

Notes for coding agents (Codex, Claude Code, Gemini CLI, Cursor, and others)
and for humans working on WXChatwarden. `CLAUDE.md` only points here.

Human-facing docs: `README.md` / `README.en.md` (overview, demo),
`docs/ARCHITECTURE.md` (interfaces and module map), `CONTRIBUTING.md` (DCO,
hard boundary), `SECURITY.md` (reporting vulnerabilities). This file adds what
an agent needs on top of those.

## 1. Hard rules

A PR that breaks one of these is closed. If a task seems to need breaking one,
stop and ask in the issue or PR instead.

1. **No decryption code, ever.** WXChatwarden only reads message stores that are
   already plain, readable SQLite. Do not add code, docs, comments, tests,
   issues or links that decrypt any chat client's database or media, extract
   keys, scan process memory, or speak a reverse-engineered private protocol,
   and do not name tools that do. New data paths go through the existing
   interfaces (message source, message sink, image codec, model gateway; see
   `docs/ARCHITECTURE.md`). The optional `*_local.py` hooks
   (`db_backend_local`, `image_codec_local`, `emoticon_local`, `deploy_local`)
   are loaded only if a deployment provides them; never commit them or write
   examples of them, and keep the import hooks.
2. **No real chat data.** Test fixtures, examples and docs use invented text
   only. Never paste names, nicknames, group titles, ids (`wxid_*`,
   `*@chatroom`) or logs from a real chat, including ones you see in issues or
   screenshots. Use obviously fake ids such as `wxid_demo_alice` and
   `20000000001@chatroom`.
3. **No secrets.** `.env`, `data/`, `store/` and logs are git-ignored. The tree
   is gitleaks-clean with no allowlist; keep it that way.
4. **Keep the container contract.** Deployments reach the bot with
   `docker exec wechat-atspi`. Don't rename that container, change its network
   mode, or change the `wechat-atspi` paths in `bot/go/internal/cw/config.go`
   without discussing it in an issue first.
5. **Branch, sign, PR.** Work on a branch and open a PR against `main`; never
   push to `main`. Every commit carries a DCO sign-off (`git commit -s`).
   Maintainers merge, and only maintainers create tags or releases.
6. **No new Python bot code.** The bot is Go only. The earlier Python bot was
   removed after v3.214; don't bring it, an engine switch or a Python
   fallback back. Python that remains is the gateway (`gateway/server.py`)
   and the helper the Go bot starts (`bot/pybridge.py` and the
   `bot/chatwarden/` modules it imports). Change those only when a fix
   needs it, and keep the change minimal.

Not wanted, so don't propose them: merging the same-named methods of the group
and private workers (`GroupWorker` / `PrivateWorker`) into a shared base.

## 2. Getting started

```sh
git clone https://github.com/Nightchamp/WXChatwarden.git
cd WXChatwarden
git checkout -b <your-branch>

pip install silk-python zstandard          # used by the Python helper
sudo apt-get install -y ffmpeg             # voice and sticker conversion

python3 -m unittest tests.test_gateway     # gateway unit tests
(cd bot/go && go vet ./... && go test -race ./...)   # needs Go 1.26
(cd bot/go && CGO_ENABLED=0 go build -trimpath -o /tmp/chatwarden-bot ./cmd/chatwarden-bot)
CW_TEST_BOT_BIN=/tmp/chatwarden-bot sh tests/e2e_demo.sh
                                           # needs writable /etc/chatwarden and
                                           # /var/lib/chatwarden (container/CI)
```

Python 3.12 is what the Docker image uses; 3.13 and 3.14 also work.
Everything runs offline: no chat client, no model, no network. CI
(`.github/workflows/ci.yml`) runs all of these, plus `gofmt`, the Go gateway
and the optional Rust extension, on every push and PR; keep it green.

Environment notes:

- Some Go tests start Python (the helper, and a `..` check in
  `bot/chatwarden/config.py`); they skip when no Python with `sqlite3` is
  found. `CW_PYTHON` picks a specific interpreter.
- Tests that name POSIX paths skip on Windows.
- On Windows, a CRLF checkout makes `gofmt -l` list every file; check the
  committed (LF) blobs instead.

## 3. Architecture in brief

Two processes talk over local HTTP with a bearer key in
`/etc/chatwarden/secrets/gateway.key`:

- **bot** (`bot/go`, binary `cmd/chatwarden-bot`) watches a plain SQLite
  message store, decides whether and what to reply, and sends through a sink.
- **gateway** (`gateway/server.py`, stdlib only; or the Go gateway in
  `gateway/go`) turns the bot's `/v1/execute` requests into calls to any
  OpenAI-compatible API.

Flow: `internal/store` (backend, reader, WAL watcher) → the main loop in
`internal/cw/runtime*.go` (per-chat checkpoints) → `GroupWorker` or
`PrivateWorker` → the gateway client (`llmclient.go`) → gateway → model;
replies go out through the reply dispatcher (`dispatch.go`) → the sink. The
source, sink and gateway HTTP contract in `docs/ARCHITECTURE.md` are the only
supported extension points. `tools/replay_jsonl.py` builds a store from a
JSONL transcript (used by the demo), `tools/fake_llm.py` is a stand-in model,
`bot/groupsctl.py` edits `groups.json`. Configuration is environment
variables (`.env.example`) plus a hot-reloaded `groups.json`.

The project is called WXChatwarden; the code keeps its original name
`chatwarden` (the Python package, the `CW_` env prefix, `/etc/chatwarden`,
`/var/lib/chatwarden`, `/opt/chatwarden`). Don't rename those.

## 4. How the Go bot is written

The Go bot is a function-by-function port of the Python bot, and its tests
still check it against recordings of that bot, so it keeps Python's
behaviour on purpose. Read `bot/go/PORTING.md` before changing it. In short:

- Strings are measured and sliced in code points (`internal/pystr`), regexes
  go through `internal/pyre` unchanged, JSON that reaches the gateway or the
  logs goes through `internal/pyjson`.
- Long functions are split into named stages over a small state struct
  (`textTurn`, `answerTurn`, `privateTurn`, `replyJob`); keep the stage order.
- The golden and scenario recordings in `internal/cw/testdata` are frozen.
  Don't edit a recording to make a test pass unless the PR changes that
  behaviour on purpose and says so.

## 5. Conventions

- Standard library first. Go modules are listed in `bot/go/go.mod`; the
  Python helper needs only `silk-python`, `zstandard` and the `ffmpeg`
  binary. Justify any new dependency in the PR.
- Small, local changes; one topic per PR, no incidental moves or reformatting.
  Many historical names (`v3NNN` functions, `v3194_*` tables, `[v3.30-...]`
  log tags) are referenced by tests and ops tooling; leave them.
- New behaviour gets a Go test next to the code it changes. Fixtures use
  invented text only (hard rule 2).
- Behaviour changes go behind a setting with the current behaviour as the
  default, unless the PR argues otherwise. Say in the PR whether runtime
  behaviour changes and how to check it on a live deployment.
- User-facing strings and prompts are Chinese; code, comments, commit
  messages and docs are English.
- New integration points go behind the existing interfaces, selected by env
  var (`CW_DB_BACKEND`, `CW_SINK`, `CW_LLM_*`), never hard-wired.
- Commit messages: `area: what changed` in the imperative, a short body saying
  why, then the `Signed-off-by:` line.

## 6. Open work

Pick one per PR.

1. **Logs are unbounded and untimestamped.** `pyrt.Log` prints to stdout
   without a timestamp, and `docker-compose.yml` sets no log rotation. Add
   timestamps (keep the `[bot]` prefix and existing tags, which ops tooling
   greps) and a `logging:` block with `max-size`/`max-file` for both services.
2. **No check after a model backend update.** A backend update can silently
   break vision, voice or structured tasks. Add a small `tools/` canary that
   sends one request of each task kind (`formal`, `vision`,
   `voice_transcript`, a structured kind) through the gateway and fails
   loudly, runnable by cron. It must work against `tools/fake_llm.py` in CI.
3. **Less Python in the helper.** The helper still imports large modules
   (`core.py` and what it pulls in) for a few desktop and media calls. Porting
   those calls to Go, or trimming the modules to what the helper uses, is
   welcome as small PRs.

## 7. Agent-specific notes

- **Codex** reads `AGENTS.md` automatically.
- **Claude Code** reads `CLAUDE.md`, which imports this file.
- **Gemini CLI** reads `GEMINI.md` by default; point it here with
  `"contextFileName": "AGENTS.md"` in a local `.gemini/settings.json` (don't
  commit it).
- **Anything else:** open this file first.
