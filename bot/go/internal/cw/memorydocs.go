// Port of bot/chatwarden/memory_docs.py.
package cw

import (
	"database/sql"
	"errors"
	"strings"
	"sync"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

var (
	MD_MEMBER_SECTIONS     = []string{"身份背景", "兴趣偏好", "说话风格", "群内关系和梗"}
	MD_GROUP_SECTIONS      = []string{"群概况", "常聊话题", "群梗和黑话", "约定和近期大事"}
	MD_RELATION_SECTION    = "群内关系和梗"
	MD_MEMBER_TARGET       = "200–300"
	MD_MEMBER_MAX_CHARS    = 360
	MD_MEMBER_EXTRA_GROUP  = 60
	MD_GROUP_TARGET        = "400"
	MD_GROUP_MAX_CHARS     = 480
	MD_SUMMARY_MAX_CHARS   = 150
	MD_MEMBER_MIN_NEW      = 30
	MD_MEMBER_MIN_INTERVAL = 6 * 3600.0
	MD_GROUP_MIN_NEW       = 20
	MD_GROUP_MIN_INTERVAL  = 24 * 3600.0
	MD_EXPLICIT_COOLDOWN   = 600.0
	MD_MEMBER_INPUT_MAX    = 150
	MD_GROUP_INPUT_MAX     = 400
	MD_LINE_MAX_CHARS      = 120
	MD_TICK_SECONDS        = 60.0
	MD_JOB_GAP_SECONDS     = 30.0
	MD_HOURLY_JOB_CAP      = 40
	MD_HISTORY_KEEP        = 3
	MD_SUMMARY_MARKER      = "@@摘要@@"
	mdTagRe                = pyre.MustCompile(`^\[G(\d{1,2})\]\s*`)
	mdStoredTagRe          = pyre.MustCompile(`^\[群:([^\]]{1,80})\]\s*`)
	mdHeadingRe            = pyre.MustCompile(`^#{2,3}\s*(.+?)\s*$`)
	mdForbidden            = []string{"wxid_", "@chatroom", "dbwxid", "<think>", "/home/", "/opt/"}
	mdMediaOnly            = pyrt.StrSet("[图片]", "[表情]", "[语音]", "[视频]", "[文件]")
	mdSummaryTagRe         = pyre.MustCompile(`\[G\d{1,2}\]\s*`)
	mdNewlineRe            = pyre.MustCompile(`\s*\n\s*`)
	mdFenceOpenRe          = pyre.MustCompile("^```[a-zA-Z]*\\n?")
	mdFenceCloseRe         = pyre.MustCompile("\\n?```$")
	mdDocLock              sync.Mutex
	mdSubjectLocks         = map[string]*sync.Mutex{}
	mdSubjectLocksGuard    sync.Mutex
	mdSchemaReady          string
	mdSchemaLock           sync.Mutex
	mdServiceInst          *MemoryDocService
	mdServiceLock          sync.Mutex
)

// MemoryDocError is memory_docs.MemoryDocError.
type MemoryDocError struct{ Kind string }

func (e *MemoryDocError) Error() string  { return "memory doc failed: " + e.Kind }
func (e *MemoryDocError) PyName() string { return "MemoryDocError" }

func mdErr(kind string) error { return &MemoryDocError{Kind: kind} }

// MemoryDoc is one v3172_memory_doc row.
type MemoryDoc struct {
	Doc         string
	CursorID    int64
	UpdatedAt   float64
	AttemptedAt float64
	FailCount   int64
}

func mdEnsureSchema(q dbq) error {
	mdSchemaLock.Lock()
	defer mdSchemaLock.Unlock()
	if mdSchemaReady == DB_FILE {
		return nil
	}
	if _, err := q.Exec("CREATE TABLE IF NOT EXISTS v3172_memory_doc (" +
		"scope TEXT NOT NULL," +
		"subject TEXT NOT NULL," +
		"doc TEXT NOT NULL DEFAULT ''," +
		"cursor_id INTEGER NOT NULL DEFAULT 0," +
		"updated_at REAL NOT NULL DEFAULT 0," +
		"attempted_at REAL NOT NULL DEFAULT 0," +
		"fail_count INTEGER NOT NULL DEFAULT 0," +
		"history_json TEXT NOT NULL DEFAULT '[]'," +
		"PRIMARY KEY(scope, subject)" +
		")"); err != nil {
		return err
	}
	key := DB_FILE
	mdSchemaReady = key
	onRollback(q, func() {
		mdSchemaLock.Lock()
		if mdSchemaReady == key {
			mdSchemaReady = ""
		}
		mdSchemaLock.Unlock()
	})
	return nil
}

// mdDB returns the state handle with the doc schema ensured.
func mdDB() (*sql.DB, error) {
	db, err := stateRead()
	if err != nil {
		return nil, err
	}
	mdSchemaLock.Lock()
	ready := mdSchemaReady == DB_FILE
	mdSchemaLock.Unlock()
	if !ready {
		if err := stateTx(func(tx dbq) error { return mdEnsureSchema(tx) }); err != nil {
			return nil, err
		}
	}
	return db, nil
}

func mdSubjectLock(scope, subject string) *sync.Mutex {
	mdSubjectLocksGuard.Lock()
	defer mdSubjectLocksGuard.Unlock()
	key := scope + "\x00" + subject
	l := mdSubjectLocks[key]
	if l == nil {
		l = &sync.Mutex{}
		mdSubjectLocks[key] = l
	}
	return l
}

func scanMemoryDoc(sc interface{ Scan(...any) error }, subject *string) (*MemoryDoc, error) {
	var doc sql.NullString
	var cursor, fails sql.NullInt64
	var upd, att sql.NullFloat64
	var subj sql.NullString
	var err error
	if subject != nil {
		err = sc.Scan(&subj, &doc, &cursor, &upd, &att, &fails)
		*subject = subj.String
	} else {
		err = sc.Scan(&doc, &cursor, &upd, &att, &fails)
	}
	if err != nil {
		return nil, err
	}
	return &MemoryDoc{doc.String, cursor.Int64, upd.Float64, att.Float64, fails.Int64}, nil
}

// memoryDocGet is memory_docs.get_doc; nil when absent.
func memoryDocGet(scope, subject string) (*MemoryDoc, error) {
	db, err := mdDB()
	if err != nil {
		return nil, err
	}
	row := db.QueryRow("SELECT doc, cursor_id, updated_at, attempted_at, fail_count "+
		"FROM v3172_memory_doc WHERE scope=? AND subject=?", scope, subject)
	d, err := scanMemoryDoc(row, nil)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return d, err
}

func mdAllDocs(scope string) (map[string]*MemoryDoc, error) {
	db, err := mdDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT subject, doc, cursor_id, updated_at, attempted_at, fail_count "+
		"FROM v3172_memory_doc WHERE scope=?", scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*MemoryDoc{}
	for rows.Next() {
		var subj string
		d, err := scanMemoryDoc(rows, &subj)
		if err != nil {
			return nil, err
		}
		out[subj] = d
	}
	return out, rows.Err()
}

func mdStoreSuccess(scope, subject, doc string, cursorID int64) error {
	if _, err := mdDB(); err != nil {
		return err
	}
	t := pyrt.Now()
	mdDocLock.Lock()
	defer mdDocLock.Unlock()
	return stateTx(func(tx dbq) error { return mdStoreSuccessTx(tx, scope, subject, doc, cursorID, t) })
}

// mdStoreSuccessIf is mdStoreSuccess that refuses (privacy_changed) when the
// v3.214 opt-out or forget state changed since mark: the result may rest on
// lines withdrawn while the model ran. Checked inside the write transaction,
// which opt-out and forget writes are serialised with.
func mdStoreSuccessIf(scope, subject, doc string, cursorID int64, mark uint64) error {
	if _, err := mdDB(); err != nil {
		return err
	}
	t := pyrt.Now()
	mdDocLock.Lock()
	defer mdDocLock.Unlock()
	return stateTx(func(tx dbq) error {
		if !v3214PrivacyUnchanged(mark) {
			return mdErr("privacy_changed")
		}
		return mdStoreSuccessTx(tx, scope, subject, doc, cursorID, t)
	})
}

// mdStoreSuccessTx is mdStoreSuccess inside the caller's transaction; the
// caller holds mdDocLock and has ensured the schema.
func mdStoreSuccessTx(tx dbq, scope, subject, doc string, cursorID int64, t float64) error {
	{
		var prev, hist sql.NullString
		err := tx.QueryRow("SELECT doc, history_json FROM v3172_memory_doc WHERE scope=? AND subject=?", scope, subject).Scan(&prev, &hist)
		history := []any{}
		if err == nil {
			raw := hist.String
			if raw == "" {
				raw = "[]"
			}
			if v, lerr := pyjson.Loads([]byte(raw)); lerr == nil {
				if list, ok := v.([]any); ok {
					for _, h := range list {
						if _, ok := h.(*pyjson.Object); ok {
							history = append(history, h)
						}
					}
				}
			}
			if prev.String != "" {
				history = append(history, pyjson.NewObject().Set("doc", prev.String).Set("replaced_at", pyjson.Float(t)))
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if len(history) > MD_HISTORY_KEEP {
			history = history[len(history)-MD_HISTORY_KEEP:]
		}
		_, err = tx.Exec("INSERT INTO v3172_memory_doc "+
			"(scope, subject, doc, cursor_id, updated_at, attempted_at, fail_count, history_json) "+
			"VALUES (?, ?, ?, ?, ?, ?, 0, ?) "+
			"ON CONFLICT(scope, subject) DO UPDATE SET doc=excluded.doc, "+
			"cursor_id=excluded.cursor_id, updated_at=excluded.updated_at, "+
			"attempted_at=excluded.attempted_at, fail_count=0, "+
			"history_json=excluded.history_json",
			scope, subject, doc, cursorID, t, t, pyjson.MustDumps(history, pyjson.Options{}))
		return err
	}
}

func mdStoreFailure(scope, subject string) error {
	if _, err := mdDB(); err != nil {
		return err
	}
	t := pyrt.Now()
	mdDocLock.Lock()
	defer mdDocLock.Unlock()
	return stateTx(func(tx dbq) error {
		_, err := tx.Exec("INSERT INTO v3172_memory_doc (scope, subject, attempted_at, fail_count) "+
			"VALUES (?, ?, ?, 1) ON CONFLICT(scope, subject) DO UPDATE SET "+
			"attempted_at=excluded.attempted_at, fail_count=fail_count+1", scope, subject, t)
		return err
	})
}

func memoryDocDelete(scope, subject string) error {
	if _, err := mdDB(); err != nil {
		return err
	}
	// The subject lock first (as a rebuild takes it), so an in-flight
	// rebuild cannot write the cleared profile back.
	lock := mdSubjectLock(scope, subject)
	lock.Lock()
	defer lock.Unlock()
	mdDocLock.Lock()
	defer mdDocLock.Unlock()
	return stateTx(func(tx dbq) error {
		if _, err := tx.Exec("DELETE FROM v3172_memory_doc WHERE scope=? AND subject=?", scope, subject); err != nil {
			return err
		}
		// v3.214: clearing a profile also drops its items, if any exist.
		return v3214DeleteSubject(tx, scope, subject, "owner_clear")
	})
}

// ----------------------------------------------------------------- execution

// mdCallModel is replaceable in tests.
var mdCallModel = func(prompt string, explicit bool) (string, error) {
	res, err := executeAuxiliary("history_summary", prompt, explicit, "")
	if err != nil {
		if e, ok := asLLMError(err); ok {
			return "", mdErr("provider_" + e.Kind)
		}
		return "", err
	}
	if v := res.Structured()["summary"]; pyrt.Truthy(v) {
		return pyrt.PyStr(v), nil
	}
	return "", nil
}

func mdKind(err error) (string, bool) {
	var e *MemoryDocError
	if errors.As(err, &e) {
		return e.Kind, true
	}
	return "", false
}

// memoryDocRebuildMember is memory_docs.rebuild_member; it returns (doc, summary).
func memoryDocRebuildMember(wxid, currentChat, extraText string, wantSummary, explicit bool, reason string) (string, string, error) {
	return memoryDocRebuildMemberAt(wxid, currentChat, extraText, 0, wantSummary, explicit, reason)
}

// memoryDocRebuildMemberAt is memoryDocRebuildMember with the time the
// explicit text was sent (0: now). v3.214 judges the grace window after
// opting back in by that time, not by when the queued job runs.
func memoryDocRebuildMemberAt(wxid, currentChat, extraText string, extraSent float64, wantSummary, explicit bool, reason string) (string, string, error) {
	if v3214Enabled() {
		return v3214RebuildMember(wxid, currentChat, extraText, extraSent, wantSummary, explicit, reason)
	}
	if reason == "" {
		reason = "scheduled"
	}
	wxid = _v317_sender_wxid("dbwxid:" + wxid)
	if wxid == "" {
		return "", "", mdErr("invalid_member")
	}
	started := pyrt.Monotonic()
	lock := mdSubjectLock("member", wxid)
	lock.Lock()
	// A v3.214 opt-out also holds with the setting off. Checked under the
	// subject lock, which opting out also takes and which this rebuild keeps
	// through the model call, so an opt-out cannot slip in between.
	if priv, err := v3214Privacy(nil); err != nil || priv.OptedOut(wxid) {
		lock.Unlock()
		if err != nil {
			return "", "", err
		}
		return "", "", mdErr("opted_out")
	}
	// Released early below, and by the defer if anything panics.
	locked := true
	unlock := func() {
		if locked {
			locked = false
			lock.Unlock()
		}
	}
	defer unlock()
	var doc, summary string
	var maxID int64
	var nNew int
	err := func() error {
		mp, err := memoryDocBuildMemberPrompt(wxid, currentChat, extraText, extraSent, wantSummary)
		if err != nil {
			return err
		}
		raw, err := mdCallModel(mp.Prompt, explicit)
		if err != nil {
			return err
		}
		docText, summaryText := raw, ""
		if i := strings.Index(raw, MD_SUMMARY_MARKER); i >= 0 {
			docText, summaryText = raw[:i], raw[i+len(MD_SUMMARY_MARKER):]
		}
		doc, err = memoryDocValidateMember(docText, mp.TagMap, mp.NGroups)
		if err != nil {
			return err
		}
		if wantSummary {
			summary = memoryDocValidateSummary(summaryText)
		}
		maxID, nNew = mp.MaxID, mp.NNew
		return nil
	}()
	if err != nil {
		mdStoreFailure("member", wxid)
		unlock()
		if kind, ok := mdKind(err); ok {
			mdLog("member", wxid, reason, false, started, kind, 0, 0)
			return "", "", err
		}
		mdLog("member", wxid, reason, false, started, pyrt.ErrName(err), 0, 0)
		return "", "", mdErr("internal")
	}
	serr := mdStoreSuccess("member", wxid, doc, maxID)
	unlock()
	if serr != nil {
		return "", "", serr
	}
	mdLog("member", wxid, reason, true, started, "", nNew, pystr.Len(doc))
	if wantSummary && summary == "" {
		summary = memoryDocFallbackSummary(doc, currentChat)
	}
	return doc, summary, nil
}

func memoryDocRebuildGroup(chatName string, explicit bool, reason string) (string, error) {
	if v3214Enabled() {
		return v3214RebuildGroup(chatName, explicit, reason)
	}
	if reason == "" {
		reason = "scheduled"
	}
	chat := pystr.Strip(chatName)
	started := pyrt.Monotonic()
	lock := mdSubjectLock("group", chat)
	lock.Lock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			lock.Unlock()
		}
	}
	defer unlock()
	var doc string
	var maxID int64
	var nNew int
	// v3.214, whatever the setting: an opt-out or forget that lands while the
	// model runs voids this result (the cursor stays, so it is retried).
	mark := v3214PrivacyMark()
	err := func() error {
		prompt, mid, n, err := memoryDocBuildGroupPrompt(chat)
		if err != nil {
			return err
		}
		raw, err := mdCallModel(prompt, explicit)
		if err != nil {
			return err
		}
		doc, err = memoryDocValidateGroup(raw)
		maxID, nNew = mid, n
		return err
	}()
	if err != nil {
		mdStoreFailure("group", chat)
		unlock()
		if kind, ok := mdKind(err); ok {
			mdLog("group", chat, reason, false, started, kind, 0, 0)
			return "", err
		}
		mdLog("group", chat, reason, false, started, pyrt.ErrName(err), 0, 0)
		return "", mdErr("internal")
	}
	serr := mdStoreSuccessIf("group", chat, doc, maxID, mark)
	unlock()
	if serr != nil {
		if kind, ok := mdKind(serr); ok {
			mdStoreFailure("group", chat)
			mdLog("group", chat, reason, false, started, kind, 0, 0)
		}
		return "", serr
	}
	mdLog("group", chat, reason, true, started, "", nNew, pystr.Len(doc))
	return doc, nil
}
