# Go port of the bot: design and status

This directory holds the bot process. It was ported function by function
from the earlier Python bot and reads the same environment variables, the
same `groups.json`, the same state database
(`/var/lib/chatwarden/bot.sqlite3`, same schema) and the same message store.
The Python bot was removed after v3.214; its last version is in the git
history (tag `v3.214`). This document keeps the porting rules and the
differences, because the code still follows them.

```sh
cd bot/go
go build -trimpath -o chatwarden-bot ./cmd/chatwarden-bot   # needs Go 1.26
```

In Docker, the repository's `Dockerfile` builds this binary and makes it the
image's entry point.

## Layout

| Path | Role |
| --- | --- |
| `cmd/chatwarden-bot` | Binary entry point (formerly Python `bot/bot.py`). |
| `internal/pystr` | Python `str` semantics: code-point lengths and slices, Python whitespace, `isdigit`, `int()`, `repr`. |
| `internal/pyre` | Python `re` on top of regexp2 (lookarounds, Python group numbering). Patterns are copied verbatim from the Python source. |
| `internal/pyjson` | `json.dumps` byte-for-byte, with insertion-ordered objects. |
| `internal/etree` | ElementTree subset for message XML. |
| `internal/pyrt` | Small runtime helpers shared by the packages below: logging in the Python bot's format, `repr`, environment and config lookups, SQLite opening, Python truthiness, panic recovery. |
| `internal/pybridge` | Client of the Python helper process (`bot/pybridge.py`): start, calls, restart and replay. |
| `internal/store` | The message store: plain and bridged backends, the reader that turns rows into events, message formatting, the WAL watcher. It reports learned names through the `NameSink` passed to `NewMessageDb` and does not import the bot. |
| `internal/cw` | The bot itself: runtime, workers, prompts, model calls, owner settings, memory, state database. It mirrors the former `bot/chatwarden/` modules (see the table below). |

## What stays in Python

The Go bot starts `bot/pybridge.py` only for the parts that need Python. It
is one long-lived helper process that talks JSON lines over stdin and stdout.
The parts are:

- message sinks (`CW_SINK`) other than `console` and `jsonl`: the AT-SPI
  desktop sink (`bot/atspi_send*.py`) and custom `package.module:Class`
  sinks;
- desktop UI sends for groups and private chats (`ui.*`). The helper keeps
  the window-title state, and each reply returns it to Go;
- SILK voice decoding (`silk-python`);
- a custom message source (`CW_DB_BACKEND=package.module:Class` or a
  deployment's `db_backend_local.py`);
- a deployment's `image_codec_local.py` and `emoticon_local.py` hooks.

The plain SQLite store (`CW_PLAIN_DB_DIR`), WAL watching, message reading,
prompts, model and gateway calls, the workers, owner settings, memory and the
state database all run in Go.

If the helper dies, the next call restarts it after a one-second back-off
and replays the `backend.load` and `sink.load` calls it had made. A bridge
error carries the Python exception class name, so log lines read the same
as before (`error=FileNotFoundError` and so on).

If a custom backend fails while listing message shards or resolving their
paths, the snapshot fails as it does in Python. The main loop logs `DB
snapshot error` and retries, so the failure never reads as an empty store.
Other backend calls keep Python's per-call fallbacks. For example, a lookup
that fails is treated as absent.

Replies from the helper start with a record-separator byte (`\x1e`). Any
other line on its stdout is text printed by Python code and goes to the log,
even when it looks like JSON.

## Rules for the port

- Behaviour, prompts, log tags and limits are copied from the Python source.
  User-facing text and gateway request bodies are byte-identical.
- Lengths and slices are in code points (`pystr.Len`, `pystr.Slice`).
- Regexes go through `pyre` unchanged.
- State written by one implementation is readable by the other.
- Where Python's GIL made a dict update atomic, the Go worker holds its
  `mu`. Python's explicit locks map to named mutexes (`sendMu` is
  `_v392_send_lock`, and so on).
- Python dict order is kept where it shows up in logs or prompts. Pending
  items and follow-up leases keep insertion order.
- Nil and empty differ the way `None` and `[]` differ. For example, a parsed
  message always carries a mention list, possibly empty.

## Tests

| Layer | What it compares | Where |
| --- | --- | --- |
| Pure functions | 71,859 calls recorded from the Python bot (parsers, prompt builders, formatters, regex helpers) | `internal/cw/golden_test.go`, `internal/cw/testdata/golden_pure.json.gz` |
| Scenarios | Group and private workers, owner settings: every log line, every gateway request body, the state database rows and `groups.json`, against a fake gateway with frozen clocks | `internal/cw/scenario_test.go`, `internal/cw/testdata/scenarios.json`, `internal/cw/testdata/golden_scenarios.json.gz` |
| Deployment options | Every option, with edge cases for paths, hosts, terms and menu files | `internal/cw/deployoptions_test.go`, `internal/cw/testdata/deploy_options.json` |
| Bridge | Restart and replay, 64 concurrent calls, error types, printed JSON; `PlainBackend` through the helper against the Go backend | `internal/pybridge/bridge_test.go`, `internal/store/bridgebackend_test.go` |
| Linux | inotify WAL watcher | `internal/store/walwatcher_linux_test.go` |
| End to end | Replay store → Go bot → gateway → stand-in model → JSONL sink | `tests/e2e_demo.sh` with `CW_TEST_BOT_BIN` |
All of these run in CI, together with `go vet` and `go test -race`.

The golden and scenario recordings came from the Python bot. They are now
frozen: the generators (`tools/golden/gen_pure.py`, `gen_scenarios.py`) and
the Python-vs-Go runtime parity test were removed with the Python bot. A
behaviour change that is meant to alter a recorded result needs its
recording edited deliberately; new behaviour gets its own Go test.
`TestDeployOptions` rewrites its file when run with `CW_UPDATE_GOLDEN=1`.

## Intentional differences

These differences are deliberate, and the tests cover them or work around
them:

- **Settings cache.** The `groups.json` settings cache is dropped after the
  bot's own writes. Python keys the cache on file mtime, which can serve a
  stale copy right after a write. The scenario harness patches Python the
  same way.
- **Ties.** Ties between equal candidates (member-name matches and similar)
  are broken by wxid. Python breaks them by dict order.
- **Private sessions.** At startup, private sessions are scanned in username
  order. Python uses database row order.
- **Staging a file.** With a non-desktop sink, staging a file for sending
  returns the source path. Python copies it into a desktop staging folder
  that such sinks never read.
- **Owner job claims.** If saving an owner-job claim fails, Go logs it and
  skips that job. In Python the delivery monitor thread would die.
- **Bridge recovery.** The Python helper restarts by itself, as described
  above. There is no Python equivalent because Python has no helper.
- **Panics.** Panics are recovered and logged like uncaught exceptions in
  the worker, reply-dispatch and job goroutines, so one bad event cannot
  stop a group.
- **Shared group config.** When a command changes the personality, the
  worker installs a new copy of the group config instead of writing into
  the map it shares with the runtime. Python writes into the dict, which the
  GIL makes safe. The runtime then picks up the new values from
  `groups.json` on its next hot reload.
- **History-only filter errors.** If the state database cannot say which
  rows were already stored as history only, that group is skipped for one
  poll and its cursor stays where it was. Python raises, and the bot
  restarts.
- **Desktop probe.** If the helper cannot answer the "desktop client
  ready" probe, Go checks the configured marker file itself. Without this, a
  helper restart would read as a logout, pause ingest and rebaseline away
  new messages.
- **Window-title write-back.** A desktop send returns the window-title
  state the helper used. Go keeps that state only if no rename was recorded
  while the send ran. Python does both in one process under one lock.
- **Follow-up gate context.** If reading the recent rows for the follow-up
  gate fails, the gate decides on the message alone. Python's exception
  would end that gate run.

## Go-only features

These came after the Python bot stopped changing. Each sits behind a
setting that is off by default.

- **Image memory** (`CW_V3213_IMAGE_MEMORY=1`, `imagememory.go`). Each
  `[图片]` history row (live or history-only backfill) is recorded in
  `v3213_image_notes` with the image's chatroom and local id, in the same
  transaction as the row. If recording fails, that transaction rolls back
  and the row is saved again without it. After the bot has viewed the
  image, the row gets one short note of what it saw. The recent context
  shows the note in place of the bare marker, but only while the history
  row exists and only for the chatroom the group is bound to now. A
  proactive turn gets the note from a `reason` that starts with `图：`, so
  the gateway's three-field schema is unchanged. A Vision reply stores the
  start of the reply, but only when a Vision call viewed the image (not a
  local answer) and the reply does not say the image could not be seen. A
  proactive turn that viewed an image also sets the same Vision anchor
  that a Vision reply sets, keyed by the image's sender and holding the
  text as sent. The table is created on the first recorded row, so with
  the setting off the state database is unchanged.
- **Memory items** (`CW_V3214_MEMORY_ITEMS=1`, `memoryitems*.go`). The
  v3.172 rebuild job no longer rewrites a member or group document as a
  whole. It sends the subject's active items and its new messages, each
  numbered, to the gateway's `memory_extract` task, which answers with one
  operation per line: add, reinforce or supersede, each citing the message
  it rests on. The code checks every citation (it must exist; a relation
  comes from, and is only reinforced or replaced from, its own group; a
  shared item stays shared; most kinds must share words with the cited
  message; group decisions, plans and jokes must cite two different
  members), drops anything about authority or verification, applies the
  sensitive-text filter, duplicates and the member's forget list, then
  writes the items, the journal and the re-rendered document in one
  transaction with the cursor. A failed call, an unusable answer, or one
  whose every operation cites nothing real changes nothing. The first run
  turns an existing document into legacy items. Plans get an end date only
  from time words in the cited messages, each read relative to when it was
  sent; events stay recent for 30 days. The reply to "更新我的画像" is
  rendered by code from the current group's view. Items fade
  by age only when a subject is over its cap, and archived or expired items
  stay searchable. Prompt blocks are rendered from the live items, so an
  expired plan drops out at once. In a group, a message with a recall cue
  also gets matching older history lines and old items of that group. Any
  member can, with a structured @ in a plain, non-quoting message from a
  database-proven sender, forget items about themself ("忘掉我…"; shared
  items and this group's relations only, with the journal text and kept
  document versions cleared), stop being remembered ("别记我") or undo
  that ("可以记我了", which resumes after the newest stored message and
  skips anything sent before it, even if backfilled later); the replies
  never repeat the forgotten text, and owner-pinned facts stay. "记住我…"
  also needs a database-proven sender when the setting is on. Opt-outs
  and forget terms keep applying to the raw v3.17 notes even after the
  setting is turned off again, and for ten minutes after "可以记我了"
  nothing new is learned (a queue may still hold an opted-out message).
  Lines a member asked to forget, and every line of a member who opted
  out or sent before opting back in, never reach the extraction model or
  group recall, explicit "记住…" text included (judged by when it was
  sent, not when the queued job runs); the v3.172 rebuilds skip them too,
  with the setting on or off. Opting out also deletes group items resting
  on the member's lines. The v3.40 automatic group snapshots (the last
  lines kept around a message such as "就这么定了") are no longer written or
  shown: withdrawals could not be applied to them reliably, since they do
  not record who wrote each title, and group items and documents cover
  what they were for. Snapshots stored before stay in the table unused;
  the owner's group settings, kept in the same table, work as before. A
  snapshot title a v3.172 group document already copied may stay there,
  even across rebuilds (a rebuild starts from the current document). A
  v3.214 group rebuild re-reads the state when it commits, dropping
  operations that cite a line withdrawn while the model ran; a v3.172
  group rebuild overtaken by any opt-out or forget stores nothing and
  keeps its cursor. The state is read once before a scan (never per row
  while a result set holds a pooled connection), matching uses the whole
  message, and when it cannot be read (including only one of its two
  tables existing) nothing is sent or stored. Group items seeded from a
  v3.172 document carry no senders, so an opt-out cannot find them; they
  fade or are superseded like other items. Explicit history lookups
  ("昨天聊了什么"), the recent context window and image notes are chat
  history, not memory, and are not filtered. The tables are created on
  first use, so with the setting off the state database is unchanged.
- **Speaker check** (`CW_V3216_SPEAKER_CHECK=1`, `speakercheck.go`). In a
  group formal or Vision reply, the recent context lines written by the
  current trigger sender get `| 当前触发者` inside their sender brackets,
  and the identity rules tell the model to check a line's sender before it
  credits that line to the person it answers ("你刚说…"), and to check the
  context itself when a member says it mixed people up. Text after a
  "↳ 回复 X:" quote preview is X's, not the row sender's. Members match by
  exact database id (wxid or other ids such as OpenIM); bot, "me" and other
  legacy rows are never marked. With the setting on, sender labels cannot
  contain brackets or the mark text. The proactive prompt gets the same
  rule for its draft. History summaries and private
  chats are unchanged, and with the setting off the prompts are
  byte-identical to before.
- **Private persona** (`CW_V3217_PRIVATE_PERSONA=1`, `privatepersona.go`).
  `/设置 私聊 【名字】|#编号 人格 [<text>|默认]` views, sets or clears one
  contact's private-chat persona, stored by exact wxid under
  `private_personalities` in `groups.json` (validated on every load, at
  most 2,000 characters; the owner's own chat is excluded). A private
  reply then uses that text followed by the shared private-chat rules,
  which the prompt says take precedence. Such a contact gets its own gateway
  session per persona text, so a changed or cleared persona does not
  replay turns held under the old one. Setting it needs no confirmation:
  the owner's text is stored as written, not rewritten by a model. With the
  setting off, commands, help text and prompts are unchanged, and
  `private_personalities` is not validated, so a malformed value cannot
  block startup.
- **Owner reports as plain text** (`CW_V3219_OWNER_PLAINTEXT=1`,
  `ownerplaintext.go`). WeChat shows Markdown literally, so the answer of
  a finished or stopped owner task, and the progress kept from a failed
  one, lose their Markdown syntax before sending: headings, bold,
  strikethrough, inline code marks, quote marks, rules and fences go,
  bullets become `• `, links keep their address and table rows become
  ` / `-separated cells. Lines inside a code fence are kept as written;
  single `*`, `_` and `#` not at a heading are left alone. With the setting
  off, reports are byte-identical.
- **Owner tasks by quote reply** (`CW_V3220_OWNER_QUOTE=1`, `ownerquote.go`).
  A quote reply is an app message (type 49, app type 57), so
  `verifiedOwnerEvent` accepted only plain text and a quoted "执行任务：…"
  was answered as chat. With the setting on, an owner quote reply passes the
  same sender, id, chat and age checks. Routing, stop detection and
  submission use only the outer title (the owner's words, "" without one),
  never the rendered preview, and a quote reply becomes a task only through
  the explicit prefix or a stop command. Such a command skips media routing
  in both workers (`answer` in groups, `turnPrepareInput`/`turnRouteMedia`
  in private chats): any decoded image is released and the reply goes the
  text lane. The quoted message is appended as one line of data (newlines
  shown as ⏎, brackets neutralised, display name at most 60 and body at
  most 1500 characters) after a separate "Bot 核实的附件" line; the whole
  instruction stays within 11500 characters, the quote is left out when the
  owner's words leave no room, and owner words over 12000 characters are
  refused before submission. A quoted file is resolved in the current chat
  by server id (a target-only `server_id` query with the sender-hint check
  in groups, `resolveQuoteTarget` in private chats); the file name, size and MD5 come from that message, never
  from the quote. Without an MD5 nothing is handed over. A download under
  `<account>/msg/file/<YYYY-MM>/` (`name` or `name(N).ext`) is copied only
  when the opened file is the checked one and the copy has exactly the
  declared size and MD5. It is published with a hard link to
  `<data dir>/owner-inbox/<server id>/quoted-file.<ext>` (0600, at most
  200 MB, 1 GB inbox quota, symlinked inbox folders refused); an existing
  copy is reused only when its MD5 matches. Staging, the quota and pruning
  share one lock, and the job monitor prunes copies older than 72 hours.
  The instruction names the copy, under `CW_V3220_OWNER_INBOX_HOST_DIR`
  when set. In groups a verified command that addresses the bot (a mention
  or a quote of the bot) is sent to `answer()` by `textOwnerQuoteCommand`
  right after the commands stage, before pending edits, media waits,
  adjacent media and burst images; it clears the media wait, adjacent
  image, text and (for a mention) app card it supersedes. In groups a quote
  command must address the bot by structure: the bot in the mention list
  or a quote of a bot message. A nickname in the text or a follow-up lease
  never counts; such a quote is answered as chat. Whether a
  file is attached depends on the resolved row (a top-level type 49 file
  message, an XML declaration allowed), not the preview; the target-only lookup is lazy and runs only
  when the quote is included.
  `ownerRecentContext` drops the rendered "\n  ↳ 回复" preview from owner
  history rows (existing rows too), so quoted words never return as owner
  context (an owner line that itself starts with "↳ 回复" after a newline
  is cut too, an accepted limitation). MD5 is a consistency check against the account-wide download
  cache, not a chat-scoped identity: two chats holding identical bytes
  under the same name are indistinguishable (and harmless). With the
  setting off, owner verification, routing, context and instructions are
  unchanged.
- **Links of shared article cards** (`CW_V3221_CARD_URLS=1`, with
  `CW_LLM_REFERENCE_URLS=1`; `cardurls.go`). `referenceURLs` reads only the
  current message, so a quoted article card (its preview is cut at 160
  characters) or a card shared just before a mention never reached the
  gateway. With the setting on, the link of a quoted link card (refer type
  49, app type 5) and of the adjacent shared card injected by
  `matchAdjacentAppContext` is taken from the raw XML (http(s) only, one
  clean match of the link pattern, at most 2000 characters) and appended
  after the links of the current message, up to the same two-link limit.
  The links ride in the per-reply config copy (`_v3221_card_urls`), so the
  call signatures stay the same. When the card link came from a quote, the
  rendered preview line of the current text (which may hold a cut-off copy
  of the link) is left out of the link search. Text replies only: a turn
  that also matches an image goes the vision lane, which sends no links.
  Explicit research requests (Agent Reach) search the whole prompt, so there
  a quoted card link goes first and cut-off copies (prefixes) of it are
  dropped.
  With the setting off, requests are byte-identical.
- **Opening an earlier image again** (`CW_V3222_IMAGE_RELOOK=1`, with
  `CW_V3213_IMAGE_MEMORY=1`; `imagerelook.go`). A v3.213 note holds only what
  the bot said about an image, and `v396PreviousVisionImageRef` reuses the
  image only for a few fixed phrasings, so other follow-ups about a detail
  reached the text model without the image. With the setting on, the newest
  eight images in a group's recent context (recorded for the bound chatroom)
  are shown as `[图片#N]`, and the text prompt says that a reply of only
  `[重看图片:N]` opens image N. The bot maps N to the message id and chatroom
  frozen with that context and queues a second job on the vision lane, which
  decodes the image and answers from it, at most once per message. A member's last viewed image stays available for ten minutes
  when it is not in the context (a quoted old image). The marker is never
  sent: a marker without an offered image, an unknown number or an image that
  cannot be decoded gets a fixed notice. Stickers are not offered. History-summary turns, private chats, Vision prompts and research
  prompts carry no numbers. With the setting off, prompts are
  byte-identical.
- **Model of owner tasks** (`CW_V3223_OWNER_TASK_MODEL=1`,
  `ownertaskmodel.go`). The gateway fixed the model of owner tasks, and
  "/设置 模型" did not list them. With the setting on, the function `任务`
  (also written `管理员任务`) joins the list, the help text, the
  natural-language settings prompt and `全部`; it uses the same test, confirm
  and reset steps. Owner tasks have side effects, so testing, setting and
  resetting this function sends the owner key instead of the gateway key. The
  gateway must accept `任务` on `/v1/admin/model-policy`, test a candidate by
  having the owner agent run one harmless command and nothing else
  (`command_not_run` when it did not), and use the choice for later tasks. A
  gateway without it refuses the request: nothing changes for `任务`, and a
  batch that had already changed other functions says which.
  A task that ends with `model_unavailable` never started: the gateway does
  not swap the owner's choice for another model, and the notice says how to
  reset it. `model_policy_unreadable` is the same when the gateway cannot
  read the choice; the policy then reports `unreadable` for `任务`. The public gateway has no owner agent. With the setting off,
  commands, help and prompts are byte-identical.
  Two fixes to the model settings apply regardless: a batch that fails
  halfway names the functions it changed instead of claiming that nothing
  changed, and a model test that finishes while a natural-language batch is
  running waits for its own confirmation. Such a result also no longer
  replaces an operation that is still waiting to be confirmed; the owner is
  told to send the model command again.
- **Choice of search service** (`CW_V3224_SEARCH_PROVIDER=1`,
  `searchprovider.go`). "/设置 搜索" shows the web search service and the ones
  the gateway offers; "/设置 搜索 <名称>|默认" switches. The gateway owns the
  list, the test and the choice (`/v1/admin/search-policy`, see
  `docs/ARCHITECTURE.md`), so the bot contains no service name. A candidate is
  tested with a real search first and tested again when the owner confirms;
  the result of a test never replaces an operation that is still waiting.
  Only no argument, `默认` or one ASCII name is the exact command; anything
  else after "搜索" is natural language as before. A gateway without the route
  changes nothing and the reply says so. With the setting off, commands, help
  and prompts are byte-identical.
- **Owner tasks for hands-on work only** (`CW_V3226_OWNER_TASK_OPS_ONLY=1`,
  `ownertaskscope.go`). The `owner_intent` prompt counted "requested external
  research" as a task, so an ordinary question that needs a web search started
  an owner task. With the setting on, the prompt asks for work on the owner's
  own machines, accounts or files, and says that anything public information
  can answer is ordinary chat, which can search the web itself, and so is a
  request for a picture. The explicit task prefix, stop commands and quote
  replies are decided before this prompt and do not change. With the setting
  off, the prompt is byte-identical.
- **Sticker cache expiry** (`CW_EMOTICON_CACHE_MAX_AGE_DAYS`, default 0 =
  never, `emoticoncache.go`). The Python bot never removed anything from
  `v312-emoticon-cache`. With a number of days set, a cache hit refreshes the
  file's time, and at most every six hours a background pass removes the
  stickers not used for that long, including those of earlier cache versions.
  Only names this cache writes are touched. Use is not recorded while the
  setting is 0, so the first pass after turning it on goes by the date a
  sticker was converted. A removed sticker is fetched and converted again when
  it comes up, which fails like any other missing sticker if its link has
  expired by then. The log line is
  `[v3.12-emoticon] cache_gc removed=... freed_bytes=... failed=...`.

## Module map

Each module of the former Python bot maps to one Go file, or to a group of
files named after it when the module is large (`ownersettings.go` plus
`ownersettings_*.go`, and so on). Each file opens with a comment saying
which part of the module
it holds. Long Python functions are split into named stages over a small
state struct (`textTurn`, `answerTurn`, `privateTurn`, `replyJob`). The
stages run in the Python order, and an early `return` in Python ends the
chain. Paths below are under `internal/cw` unless they name a package.

| Python module | Go file |
| --- | --- |
| config.py | config.go |
| prompts.py | prompts.go |
| msgfmt.py | store/msgfmt.go |
| db_backend.py | store/dbbackend.go (plain store); custom backends via store/bridgebackend.go |
| db_reader.py | store/dbreader.go, store/dbreader_*.go |
| state.py, reply_dispatch.py | dispatch.go |
| core.py | core_*.go, statedb.go; helpers in pyrt |
| llm_client.py | llmclient.go, llmclientowner.go |
| groups_config.py | groupsconfig*.go |
| history_summary.py | historysummary.go, historysummarycontext.go, historybackfill.go |
| chat_memory.py | chatmemory*.go |
| human_style.py | humanstyle.go |
| reach.py | core_reach.go |
| imagegen.py | imagegen.go |
| prefilter.py, slow_ack.py | prefilter.go |
| wal_watcher.py | store/walwatcher*.go |
| runtime.py | runtime.go, runtimegroups.go, runtimeprivate.go |
| worker.py, worker_reply.py | worker.go, workerreply.go, workeranswer.go, workertrigger.go, workerburst.go, workervoice.go |
| worker_text.py | workertext.go |
| worker_quote.py | workerquote.go |
| worker_media.py | workermedia.go |
| worker_jobs.py | workerjobs.go |
| worker_commands.py | workercommands.go |
| worker_followup.py | workerfollowup.go |
| worker_proactive.py | workerproactive*.go |
| private_worker.py | privateworker*.go |
| private_thread.py | privatethread.go |
| image_pipeline.py, image_codec.py | imagepipeline.go (hooks via the bridge) |
| emoticon_pipeline.py | emoticonpipeline.go (hooks via the bridge) |
| voice_pipeline.py | voicepipeline.go (SILK via the bridge) |
| owner_settings.py | ownersettings*.go |
| owner_jobs.py | ownerjobs.go |
| memory_docs.py | memorydocs*.go |
| decision_client.py | decision.go |
| sinks.py | uisend.go (console, jsonl); other sinks via the bridge |
| a11y_dump.py | Python only (desktop diagnostics) |
| rust_accel.py | Python only: the helper loads it for the optional Rust `emoticon` feature |
