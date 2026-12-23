// Port of the bot-state database part of bot/chatwarden/core.py (open_db,
// schema, group_messages, recent context).
package cw

import (
	"context"
	"database/sql"
	"strings"
	"sync"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

var (
	stateDBOnce sync.Mutex
	stateDB     *sql.DB
	stateDBPath string
	// stateWriteMu serializes write transactions inside this process, the
	// way Python's per-connection transactions serialize on the file lock.
	stateWriteMu sync.Mutex
)

// dbq is the query surface shared by *sql.DB and *sql.Tx.
type dbq interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

func stateHandle() (*sql.DB, error) {
	stateDBOnce.Lock()
	defer stateDBOnce.Unlock()
	if stateDB != nil && stateDBPath == DB_FILE {
		return stateDB, nil
	}
	if stateDB != nil {
		stateDB.Close()
		stateDB = nil
	}
	db, err := sql.Open("sqlite", pyrt.SqliteDSN(DB_FILE, 20000, false))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if err := ensureStateSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	stateDB, stateDBPath = db, DB_FILE
	return db, nil
}

// resetStateDB closes the cached handle (tests switch DB_FILE).
func resetStateDB() {
	stateDBOnce.Lock()
	defer stateDBOnce.Unlock()
	if stateDB != nil {
		stateDB.Close()
		stateDB = nil
	}
	_V3171_SCHEMA_READY = false
}

var (
	_V3171_SCHEMA_READY bool
	_V3171_SCHEMA_LOCK  sync.Mutex
)

func ensureStateSchema(db *sql.DB) error {
	objects := make([]any, len(_OPEN_DB_SCHEMA_OBJECTS))
	for i, o := range _OPEN_DB_SCHEMA_OBJECTS {
		objects[i] = o
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(objects)), ",")
	var present int
	if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE name IN ("+marks+")", objects...).Scan(&present); err != nil {
		return err
	}
	if present != len(objects) {
		stmts := []string{
			"CREATE TABLE IF NOT EXISTS group_messages (" +
				"id INTEGER PRIMARY KEY AUTOINCREMENT," +
				"chat TEXT NOT NULL," +
				"sender_id TEXT NOT NULL," +
				"content TEXT NOT NULL," +
				"created_at REAL NOT NULL" +
				")",
			"CREATE INDEX IF NOT EXISTS idx_group_messages_chat_id ON group_messages(chat, id)",
			"CREATE TABLE IF NOT EXISTS v317_user_memory (" +
				"chat TEXT NOT NULL," +
				"sender_wxid TEXT NOT NULL," +
				"recent_json TEXT NOT NULL," +
				"facts_json TEXT NOT NULL," +
				"message_count INTEGER NOT NULL," +
				"first_seen REAL NOT NULL," +
				"updated_at REAL NOT NULL," +
				"PRIMARY KEY(chat, sender_wxid)" +
				")",
			"CREATE TABLE IF NOT EXISTS v317_user_memory_meta (" +
				"key TEXT PRIMARY KEY," +
				"value TEXT NOT NULL," +
				"updated_at REAL NOT NULL" +
				")",
			"CREATE TABLE IF NOT EXISTS v340_group_memory (" +
				"chat TEXT PRIMARY KEY," +
				"memories_json TEXT NOT NULL," +
				"memory_count INTEGER NOT NULL," +
				"updated_at REAL NOT NULL" +
				")",
			"CREATE TABLE IF NOT EXISTS v340_group_memory_meta (" +
				"key TEXT PRIMARY KEY," +
				"value TEXT NOT NULL," +
				"updated_at REAL NOT NULL" +
				")",
			"CREATE TABLE IF NOT EXISTS v380_history_cursor (" +
				"chat TEXT NOT NULL," +
				"sender_wxid TEXT NOT NULL," +
				"start_ts REAL NOT NULL," +
				"end_ts REAL NOT NULL," +
				"updated_at REAL NOT NULL," +
				"PRIMARY KEY(chat, sender_wxid)" +
				")",
			"CREATE TABLE IF NOT EXISTS v395_history_backfill_seen (" +
				"chat_username TEXT NOT NULL," +
				"local_id INTEGER NOT NULL," +
				"recorded_at REAL NOT NULL," +
				"PRIMARY KEY(chat_username, local_id)" +
				")",
		}
		for _, s := range stmts {
			if _, err := db.Exec(s); err != nil {
				return err
			}
		}
	}
	return v3171EnsureSchema(db)
}

func v3171EnsureSchema(db dbq) error {
	_V3171_SCHEMA_LOCK.Lock()
	defer _V3171_SCHEMA_LOCK.Unlock()
	if _V3171_SCHEMA_READY {
		return nil
	}
	rows, err := db.Query("PRAGMA table_info(v317_user_memory)")
	if err != nil {
		return err
	}
	has := false
	cols, _ := rows.Columns()
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if rows.Scan(ptrs...) == nil && len(vals) > 1 && store.AnyStr(vals[1]) == "pinned_json" {
			has = true
		}
	}
	rows.Close()
	if !has {
		if _, err := db.Exec("ALTER TABLE v317_user_memory ADD COLUMN pinned_json TEXT NOT NULL DEFAULT '[]'"); err != nil {
			if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
				return err
			}
		}
	}
	_V3171_SCHEMA_READY = true
	return nil
}

// stateRead returns the shared state handle for reads (core.open_db for
// SELECT-only use).
func stateRead() (*sql.DB, error) { return stateHandle() }

// stateTx runs fn in one write transaction (`with core.open_db() as conn:`
// around writes): commit on success, rollback on error.
func stateTx(fn func(tx dbq) error) error {
	db, err := stateHandle()
	if err != nil {
		return err
	}
	stateWriteMu.Lock()
	defer stateWriteMu.Unlock()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	tx := &connQ{ctx: ctx, c: conn}
	// A panic in fn must not hand the connection back to the pool inside
	// BEGIN IMMEDIATE (every later writer would wait out the busy timeout):
	// roll back, then let the panic continue, as `with open_db()` does.
	committed := false
	defer func() {
		if r := recover(); r != nil {
			if !committed {
				conn.ExecContext(ctx, "ROLLBACK")
				tx.rolledBack()
			}
			panic(r)
		}
	}()
	if err := fn(tx); err != nil {
		conn.ExecContext(ctx, "ROLLBACK")
		tx.rolledBack()
		return err
	}
	committed = true
	if _, err = conn.ExecContext(ctx, "COMMIT"); err != nil {
		conn.ExecContext(ctx, "ROLLBACK")
		tx.rolledBack()
	}
	return err
}

// onRollback registers fn to run if the surrounding stateTx does not
// commit (DDL inside it is then undone too). Outside a stateTx it is a
// no-op: autocommit statements cannot be rolled back.
func onRollback(q dbq, fn func()) {
	if c, ok := q.(*connQ); ok {
		c.undo = append(c.undo, fn)
	}
}

func (q *connQ) rolledBack() {
	for _, fn := range q.undo {
		fn()
	}
}

type connQ struct {
	ctx  context.Context
	c    *sql.Conn
	undo []func()
}

func (q *connQ) Exec(query string, args ...any) (sql.Result, error) {
	return q.c.ExecContext(q.ctx, query, args...)
}

func (q *connQ) Query(query string, args ...any) (*sql.Rows, error) {
	return q.c.QueryContext(q.ctx, query, args...)
}

func (q *connQ) QueryRow(query string, args ...any) *sql.Row {
	return q.c.QueryRowContext(q.ctx, query, args...)
}

var (
	_TRIM_CHAT   = map[string]float64{}
	_TRIM_GLOBAL float64
	_TRIM_MU     sync.Mutex
)

const (
	_TRIM_CHAT_EVERY_SEC   = 60.0
	_TRIM_GLOBAL_EVERY_SEC = 600.0
)

func trimGroupMessages(q dbq, chat string) error {
	if GROUP_MESSAGES_PER_CHAT <= 0 {
		_, err := q.Exec("DELETE FROM group_messages WHERE id < ("+
			"SELECT id FROM group_messages ORDER BY id DESC LIMIT 1 OFFSET ?"+
			")", GROUP_MESSAGES_KEEP-1)
		return err
	}
	t := pyrt.Monotonic()
	_TRIM_MU.Lock()
	doChat := false
	if chat != "" {
		last, ok := _TRIM_CHAT[chat]
		if !ok || t-last >= _TRIM_CHAT_EVERY_SEC {
			_TRIM_CHAT[chat] = t
			doChat = true
		}
	}
	doGlobal := !(_TRIM_GLOBAL != 0 && t-_TRIM_GLOBAL < _TRIM_GLOBAL_EVERY_SEC)
	if doGlobal {
		_TRIM_GLOBAL = t
	}
	_TRIM_MU.Unlock()
	if doChat {
		if _, err := q.Exec("DELETE FROM group_messages WHERE chat=? AND id < ("+
			"SELECT id FROM group_messages WHERE chat=? "+
			"ORDER BY id DESC LIMIT 1 OFFSET ?"+
			")", chat, chat, GROUP_MESSAGES_PER_CHAT-1); err != nil {
			return err
		}
	}
	if !doGlobal {
		return nil
	}
	if _, err := q.Exec("DELETE FROM group_messages WHERE id < ("+
		"SELECT id FROM group_messages ORDER BY id DESC LIMIT 1 OFFSET ?"+
		")", GROUP_MESSAGES_MAX_TOTAL-1); err != nil {
		return err
	}
	if GROUP_MESSAGES_MAX_AGE_DAYS > 0 {
		if _, err := q.Exec("DELETE FROM group_messages WHERE created_at < ?",
			pyrt.Now()-float64(GROUP_MESSAGES_MAX_AGE_DAYS)*86400.0); err != nil {
			return err
		}
	}
	return nil
}

// _v317_clean_text is core._v317_clean_text.
func _v317_clean_text(content string, maxChars int) string {
	text := pystr.Strip(pystr.JoinSplit(content))
	if text == "" || text == "[图片]" || text == "[表情]" {
		return ""
	}
	return pystr.Head(text, pyrt.MaxI(1, maxChars))
}

func v317Clean(content string) string { return _v317_clean_text(content, _V317_RECENT_MAX_CHARS) }

// Recent-context hot cache.
type ctxRow struct {
	sender  string
	content string
	id      int64 // group_messages.id; 0 when unknown
}

var (
	CONTEXT_MESSAGES = pyrt.MinI(
		pyrt.MaxI(1, pyrt.MaxI(9, pyrt.EnvInt("BOT_CONTEXT_MESSAGES", "9"))),
		_V35_CONTEXT_MESSAGES,
	)
	_CONTEXT_MESSAGE_MAX_CHARS = pyrt.MinI(
		pyrt.MaxI(120, pyrt.EnvInt("BOT_CONTEXT_MESSAGE_MAX_CHARS", "800")),
		_V35_MESSAGE_MAX_CHARS,
	)
	_RECENT_CONTEXT_CACHE_MAX  = pyrt.MaxI(8, pyrt.MaxI(9, pyrt.EnvInt("BOT_CONTEXT_MESSAGES", "9")))
	_RECENT_CONTEXT_CACHE      = map[string][]ctxRow{}
	_RECENT_CONTEXT_CACHE_LOCK sync.Mutex
	_RECENT_CONTEXT_CHAT_LOCKS = map[string]*sync.Mutex{}
)

func _recent_context_chat_lock(chat string) *sync.Mutex {
	_RECENT_CONTEXT_CACHE_LOCK.Lock()
	defer _RECENT_CONTEXT_CACHE_LOCK.Unlock()
	l := _RECENT_CONTEXT_CHAT_LOCKS[chat]
	if l == nil {
		l = &sync.Mutex{}
		_RECENT_CONTEXT_CHAT_LOCKS[chat] = l
	}
	return l
}

// saveMessage is core.save_message.
func saveMessage(chatName, senderID, content string) error {
	_, err := saveMessageID(chatName, senderID, content)
	return err
}

// saveMessageID is saveMessage that also returns the new group_messages id.
func saveMessageID(chatName, senderID, content string) (int64, error) {
	return saveMessageWith(chatName, senderID, content, nil)
}

// saveMessageWith is saveMessageID that also runs inTx, if given, inside the
// same write transaction right after the insert; an error from it rolls the
// whole transaction back.
func saveMessageWith(chatName, senderID, content string, inTx func(tx dbq, rowID int64) error) (int64, error) {
	var rowID int64
	lock := _recent_context_chat_lock(chatName)
	lock.Lock()
	_RECENT_CONTEXT_CACHE_LOCK.Lock()
	_, cachePresent := _RECENT_CONTEXT_CACHE[chatName]
	_RECENT_CONTEXT_CACHE_LOCK.Unlock()
	err := stateTx(func(tx dbq) error {
		t := pyrt.Now()
		res, err := tx.Exec("INSERT INTO group_messages (chat, sender_id, content, created_at) VALUES (?, ?, ?, ?)",
			chatName, senderID, content, t)
		if err != nil {
			return err
		}
		if id, err := res.LastInsertId(); err == nil {
			rowID = id
		}
		if inTx != nil && rowID > 0 {
			if err := inTx(tx, rowID); err != nil {
				return err
			}
		}
		if _, err := _v317_remember_in_conn(tx, chatName, senderID, content, t); err != nil {
			return err
		}
		if _, err := _v340_remember_group_in_conn(tx, chatName, senderID, content, t); err != nil {
			return err
		}
		return trimGroupMessages(tx, chatName)
	})
	if err == nil && cachePresent {
		_RECENT_CONTEXT_CACHE_LOCK.Lock()
		rows := append([]ctxRow(nil), _RECENT_CONTEXT_CACHE[chatName]...)
		rows = append(rows, ctxRow{sender: senderID, content: content, id: rowID})
		if len(rows) > _RECENT_CONTEXT_CACHE_MAX {
			rows = rows[len(rows)-_RECENT_CONTEXT_CACHE_MAX:]
		}
		_RECENT_CONTEXT_CACHE[chatName] = rows
		_RECENT_CONTEXT_CACHE_LOCK.Unlock()
	}
	lock.Unlock()
	if err != nil {
		return 0, err
	}
	if strings.HasPrefix(chatName, "private:") {
		_v3194_private_record(chatName, senderID, content)
	}
	return rowID, nil
}

func _v3194_private_record(chatName, senderID, content string) {
	defer func() {
		if r := recover(); r != nil {
			pyrt.Log("[v3.194-private-thread] record_failed=RuntimeError")
		}
	}()
	stored, err := privateThreadRecord(chatName, senderID, content)
	if err != nil {
		pyrt.Log("[v3.194-private-thread] record_failed=" + pyrt.ErrName(err))
		return
	}
	if stored && senderID == "bot" {
		privateThreadMaybeCompressAsync(chatName)
	}
}

func _v3194_private_recent(chatName string, cfg pyrt.GroupCfg) (string, bool) {
	if !privateThreadEnabled() {
		return "", false
	}
	_, rows, err := privateThreadSnapshot(chatName)
	if err != nil {
		pyrt.Log("[v3.194-private-thread] recent_failed=" + pyrt.ErrName(err))
		return "", false
	}
	if len(rows) == 0 {
		return "", false
	}
	return privateThreadRenderRows(rows, cfg), true
}

// recentContext is core.recent_context.
func recentContext(chatName string, cfg pyrt.GroupCfg) string {
	return recentContextFor(chatName, cfg, "")
}

// recentContextFor is recentContext that, with the v3.216 speaker check on,
// marks the group lines written by triggerSender.
func recentContextFor(chatName string, cfg pyrt.GroupCfg, triggerSender string) string {
	rendered, _ := recentContextImages(chatName, cfg, triggerSender, false)
	return rendered
}

// recentContextImages is recentContextFor that, with number set, also numbers
// a group's newest images (v3.222) and returns them.
func recentContextImages(chatName string, cfg pyrt.GroupCfg, triggerSender string, number bool) (string, []v3222Image) {
	if strings.HasPrefix(chatName, "private:") {
		triggerSender = ""
	}
	if strings.HasPrefix(chatName, "private:") {
		if rendered, ok := _v3194_private_recent(chatName, cfg); ok {
			return rendered, nil
		}
		number = false
	}
	rows := func() []ctxRow {
		lock := _recent_context_chat_lock(chatName)
		lock.Lock()
		defer lock.Unlock()
		_RECENT_CONTEXT_CACHE_LOCK.Lock()
		rows := append([]ctxRow(nil), _RECENT_CONTEXT_CACHE[chatName]...)
		_RECENT_CONTEXT_CACHE_LOCK.Unlock()
		if len(rows) == 0 {
			loaded, err := readRecentRows(chatName, CONTEXT_MESSAGES)
			if err != nil {
				// Raise like Python, before caching: the context freeze
				// recovers it and falls back, and a truncated window is
				// never cached.
				panic(err)
			}
			rows = loaded
			_RECENT_CONTEXT_CACHE_LOCK.Lock()
			_RECENT_CONTEXT_CACHE[chatName] = append([]ctxRow(nil), rows...)
			_RECENT_CONTEXT_CACHE_LOCK.Unlock()
		}
		return rows
	}()
	if len(rows) > CONTEXT_MESSAGES {
		rows = rows[len(rows)-CONTEXT_MESSAGES:]
	}
	room := v3213ContextRoom(chatName, cfg)
	notes := v3213NotesForRows(chatName, room, rows)
	var numbered map[int64]v3222Image
	if number {
		numbered = v3222NumberImages(chatName, room, rows)
	}
	var images []v3222Image
	var out []string
	for _, r := range rows {
		label := v3216MarkTrigger(senderContextLabel(r.sender, cfg), r.sender, triggerSender)
		msg := pystr.Strip(r.content)
		if pystr.Len(msg) > _CONTEXT_MESSAGE_MAX_CHARS {
			msg = pystr.Head(msg, _CONTEXT_MESSAGE_MAX_CHARS) + "…"
		}
		if note, ok := notes[r.id]; ok {
			msg = v3213RenderNote(note)
		}
		if im, ok := numbered[r.id]; ok {
			msg = v3222Label(msg, im.n)
			images = append(images, im)
		}
		out = append(out, "["+label+"] "+msg)
	}
	return strings.Join(out, "\n"), images
}

// readRecentRows returns the newest rows of one chat in ascending order.
func readRecentRows(chat string, limit int) ([]ctxRow, error) {
	db, err := stateRead()
	if err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT id, sender_id, content FROM group_messages WHERE chat=? ORDER BY id DESC LIMIT ?", chat, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ctxRow
	for rows.Next() {
		var id sql.NullInt64
		var s, c sql.NullString
		if err := rows.Scan(&id, &s, &c); err != nil {
			return nil, err
		}
		out = append(out, ctxRow{sender: s.String, content: c.String, id: id.Int64})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// _followup_gate_rows is core._followup_gate_rows.
func _followup_gate_rows(chat string) []ctxRow {
	// A read error leaves the gate without context (it then decides on the
	// message alone) rather than taking down the gate goroutine.
	rows, _ := readRecentRows(chat, FOLLOWUP_GATE_CONTEXT_MESSAGES)
	for i := range rows {
		rows[i].content = pystr.Strip(rows[i].content)
	}
	return rows
}

func _render_followup_rows(rows []ctxRow, cfg pyrt.GroupCfg) string {
	var out []string
	for _, r := range rows {
		label := senderContextLabel(r.sender, cfg)
		msg := pystr.Strip(r.content)
		if pystr.Len(msg) > FOLLOWUP_GATE_CONTEXT_CHARS {
			msg = pystr.Head(msg, FOLLOWUP_GATE_CONTEXT_CHARS) + "…"
		}
		out = append(out, "["+label+"] "+msg)
	}
	return strings.Join(out, "\n")
}

func _followup_gate_context(chat string, cfg pyrt.GroupCfg) string {
	return _render_followup_rows(_followup_gate_rows(chat), cfg)
}

// _wechat_recent_bot_reply_texts is core._wechat_recent_bot_reply_texts.
func _wechat_recent_bot_reply_texts(chatName string, limit int) []string {
	name := pystr.Strip(chatName)
	wanted := pyrt.MaxI(1, limit)
	if name == "" {
		return []string{}
	}
	db, err := stateRead()
	if err != nil {
		return []string{}
	}
	rows, err := db.Query("SELECT content FROM group_messages WHERE chat=? AND sender_id='bot' ORDER BY id DESC LIMIT ?", name, pyrt.MaxI(wanted*3, wanted))
	if err != nil {
		return []string{}
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c sql.NullString
		if rows.Scan(&c) != nil {
			continue
		}
		current := pystr.Strip(strings.SplitN(c.String, "↳ 回复", 2)[0])
		if current == "" || strings.HasPrefix(current, "[") {
			continue
		}
		out = append(out, current)
		if len(out) >= wanted {
			break
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	if out == nil {
		out = []string{}
	}
	return out
}
