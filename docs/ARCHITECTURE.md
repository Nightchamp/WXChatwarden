# Architecture

```
            ┌────────────── bot process ──────────────┐
 store ───▶ │ store backend → reader → runtime        │
 (SQLite)   │                 │                       │
            │     group worker / private worker       │ ──▶ sink
            │                 │                       │
            └──────── gateway client (HTTP) ──────────┘
                              │
                     gateway/server.py ──▶ OpenAI-compatible API
```

Two processes: the **bot** (Go, `bot/go`) and the **gateway**
(`gateway/server.py`, or the Go gateway in `gateway/go`). They talk over
local HTTP with a shared bearer key in `/etc/chatwarden/secrets/gateway.key`.

The bot was ported function by function from an earlier Python bot, which
was removed after v3.214 (see [bot/go/PORTING.md](../bot/go/PORTING.md)).
It still starts one Python helper, `bot/pybridge.py`, for desktop sends,
SILK voice, custom message sources and sinks, and media decoding hooks.

## Bot packages

| Package | Role |
| --- | --- |
| `cmd/chatwarden-bot` | Entry point. |
| `internal/store` | The message store: the plain backend, custom backends through the helper, the reader that turns rows into events, the WAL watcher. |
| `internal/cw` | The bot: main loop, group and private-chat workers, reply dispatch, prompts, the gateway client, owner settings and jobs, memory, the bot's state database, media pipelines and sinks. |
| `internal/pybridge` | Client of the Python helper process. |
| `internal/pyrt`, `internal/pystr`, `internal/pyre`, `internal/pyjson`, `internal/etree` | Runtime helpers that keep the port's string, regex and JSON behaviour identical to the Python bot it replaced. |

The Python helper loads these modules from `bot/chatwarden/`: `sinks.py` and
`core.py` (desktop sends), `db_backend.py` and `db_reader.py` (custom
sources), `image_codec.py`, `image_pipeline.py` and `emoticon_pipeline.py`
(media hooks), plus the modules they import. `bot/atspi_send*.py` and
`bot/chatwarden/a11y_dump.py` are the desktop automation scripts it runs.

## Interface 1: message source

The bot has one bundled store backend, the plain backend in `internal/store`, which reads a
directory of ordinary SQLite files (`CW_PLAIN_DB_DIR`). A custom backend is a
Python class run through the helper (`bot/chatwarden/db_backend.py` defines the
interface). It is
selected with `CW_DB_BACKEND=package.module:ClassName` and must provide the
same methods: `reload`, `maybe_refresh`, `rel_keys`, `message_shards`,
`media_shards`, `find_rel_key`, `path`, `path_with_status`, `has_wal_tail`,
`direct_query`, `discard`, plus the `account_id` property.

WXChatwarden only ever opens files that are already readable. Producing such
files from any chat client is out of scope: this repository does not do it,
does not document it and does not link to anything that does.

### Store layout

Paths are relative to `CW_PLAIN_DB_DIR`.

| File | Tables used |
| --- | --- |
| `message/message_N.db` | `Name2Id(user_name)`; one `Msg_<md5(chat id)>` table per chat |
| `contact/contact.db` | `contact`, `chat_room`, `chatroom_member` |
| `session/session.db` | `SessionTable` |
| `message/message_resource.db` (optional) | `ChatName2Id`, `MessageResourceInfo` (image lookup) |
| `message/media_N.db` (optional) | `VoiceInfo` (voice blobs) |

Message table columns: `local_id` (monotonic primary key, used as the
checkpoint), `server_id`, `local_type`, `sort_seq`, `real_sender_id` (rowid in
`Name2Id`), `create_time`, `status`, `source`, `message_content`,
`compress_content`, `packed_info_data`. In a group, an incoming text message
stores `"<sender id>:\n<text>"` in `message_content`.

`tools/replay_jsonl.py` contains the exact `CREATE TABLE` statements and is
the reference implementation of a source: it turns a JSONL transcript into a
store, and appending lines simulates incoming messages.

## Interface 2: message sink

`console` and `jsonl` are built into the Go bot. Every other sink is a Python
object, run through the helper (`bot/chatwarden/sinks.py`), with:

```python
send_text(chat, text, private=False)
send_image(chat, path, private=False)
send_file(chat, path, private=False)
```

`CW_SINK` selects it: `console` (default), `jsonl`, `agent_wechat`, or
`package.module:ClassName`. `agent_wechat` is the optional UI-automation path
(`bot/atspi_send*.py`) written for the container of the open-source
[thisnick/agent-wechat](https://github.com/thisnick/agent-wechat) project; it
needs that environment and is never used unless selected.

## Interface 3: model gateway

The bot's gateway client (`internal/cw/llmclient.go`) posts to `CW_LLM_ENDPOINT`
(`/v1/execute`):

```json
{"task_kind": "formal", "request_id": "...", "session_key": "...",
 "prompt": "...", "explicit": true,
 "media": {"mime_type": "image/jpeg", "data_base64": "..."}}
```

and expects `{"ok": true, "text": "...", "structured": {...}, "session_turn": 1, ...}`.

Optional `model_token`: when the admin turns runtime privacy off for a chat
(`/设置 <群号> 保密 关` or `/设置 私聊 保密 关`), the bot writes one random
per-process token of the form `⟦cw-model-<16 hex>⟧` into that prompt and names
it in `model_token`. The gateway must reject a token of any other shape or one
that does not occur in `prompt`, and otherwise replace it with the public name
of the model that answers this attempt (no provider path or variant suffix).
A gateway with fallback models fills each attempt with its own model's name.
Requests without the field are unchanged.
Text kinds: `formal`, `private`, `search`, `research`, `vision`. Structured
kinds (JSON output): `classifier`, `owner_intent`, `proactive`,
`history_metadata`, `personality`, `personality_random`, `welcome`,
`history_summary`, `memory_extract`, `settings_intent`, `voice_transcript`.

`gateway/server.py` implements this against any OpenAI-compatible
chat-completions API, keeps short rotating sessions, and retries a malformed
JSON answer once. Replace it with your own service if you need tools, search
or routing; the bot only depends on the HTTP contract.

### Web search

Whether and how a gateway searches the web is its own business; the reply only
reports `web_used`, `tool_count` and `tools`. A gateway that lets the owner
choose the service (`CW_V3224_SEARCH_PROVIDER`) also serves
`/v1/admin/search-policy` with the same bearer key:

- `GET` returns `{"ok": true, "provider": "default", "providers": [{"id":
  "default", "label": "..."}, ...]}` and optionally a short `note` shown to
  the owner. Ids are ASCII (`[A-Za-z0-9][A-Za-z0-9._-]{0,31}`); `default` is
  what the gateway does without a choice.
- `POST {"provider": "<id>", "dry_run": true|false}` tests the service with a
  real search that has to give results and, unless `dry_run` is set or the test failed, saves the
  choice. It returns the fields above plus `committed` and, except for
  `default`, `probe`: `{"ok": true, "seconds": 9.5}` or `{"ok": false,
  "reason": "search_failed"}`.

The Go gateway implements this for any search API that answers in JSON; see
[its README](../gateway/go/README.md#web-search).

The optional [Go gateway](../gateway/go/README.md) implements the same public
HTTP contract and can be selected with a Compose override.

## Optional native acceleration

The [Rust trial](../rust-accel/README.md) is a Python extension. The Go bot
uses only its `emoticon` feature (animation contact sheets), through the
Python helper, with `CW_RUST_ACCEL=emoticon`.

## Media

`image_codec.py` exposes `decode(raw) -> bytes`. The bundled codec accepts
files that are already standard images and raises `ImageNotReadable`
otherwise, in which case vision features for that message are skipped. Voice
is read as SILK from `VoiceInfo` and converted to WAV with ffmpeg.

## Configuration

Environment variables (see `.env.example`) plus `groups.json` in the data
directory, which is hot-reloaded and can be edited with `bot/groupsctl.py`.

A deployment that does not use the default layout can move the data
directory (`CW_DATA_DIR`), the key files (`CW_SECRETS_DIR` or one file at a
time), and name its own private decision hosts, owner name, server name and
model menu labels; `.env.example` lists these options. They are read once at
start, except the owner name, which is read on each use. A data or key
directory with a `..` segment stops the bot at start, because joined names
and the file system would disagree past a symlink.
`TestDeployOptions` sets every option, with edge cases for paths,
hosts, terms and menu files, and checks the values the bot derives (first
checked against the earlier Python bot).
