// Memory items (v3.214, Go only; off unless CW_V3214_MEMORY_ITEMS is on).
//
// The v3.172 member and group documents are rewritten as a whole from the
// previous document plus new messages, so details drift from pass to pass and
// nothing records where a line came from or when it stops being true. With
// this setting on, the rebuild job instead extracts single items, each tied to
// the message it came from, and the documents are rendered from the items
// that are still active. Items are reinforced or superseded instead of being
// rewritten, plans expire on the date their own message names, old items
// fade by age when a subject has too many, and a member can make the bot
// forget items about themself or stop remembering them at all.
//
// Scope rules are the v3.172 ones: member items are keyed by the exact wxid
// and come only from that member's own group messages; identity, preference
// and style items are shared across that member's groups, relation items stay
// in the group they were seen in. Group items never leave their group. The
// owner's pinned facts and manual group settings stay where they were.
//
// The tables are created on the first write, so with the setting off the
// state database, prompts and logs are unchanged.
package cw

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

const (
	v3214ItemMaxChars    = 60
	v3214SharedMax       = 24 // active shared items per member
	v3214RelationMax     = 4  // active relation items per member and group
	v3214GroupMax        = 30 // active items per group
	v3214OpsMax          = 30 // accepted operations per extraction
	v3214PromptItemsMax  = 40 // existing items shown to the model
	v3214GraceDays       = 30.0
	v3214HalfLifeDays    = 45.0
	v3214DecayFloor      = 0.1
	v3214KeepSeen        = 5
	v3214EventDays       = 30.0 // an event stays "recent" this long after its date
	v3214DedupeJaccard   = 0.6
	v3214SuppressKeepMax = 50 // forget-suppression rows kept per member
	// After "可以记我了", messages handled in this window are still skipped: a
	// queue in another group may hold one sent while opted out, and live
	// rows carry the time they were handled, not sent.
	v3214OptinGrace = 600.0
)

func v3214Enabled() bool { return pyrt.EnvOn("CW_V3214_MEMORY_ITEMS", "0") }

// v3214Kind describes one item kind: its label in prompts, the document
// section it renders into, and whether a member item is shared across groups.
type v3214Kind struct {
	Key, Label, Section string
	Shared              bool
}

var (
	v3214MemberKinds = []v3214Kind{
		{"identity", "身份", "身份背景", true},
		{"preference", "偏好", "兴趣偏好", true},
		{"style", "风格", "说话风格", true},
		{"relation", "关系", "群内关系和梗", false},
	}
	v3214GroupKinds = []v3214Kind{
		{"overview", "概况", "群概况", false},
		{"topic", "话题", "常聊话题", false},
		{"joke", "梗", "群梗和黑话", false},
		{"decision", "决定", "约定和近期大事", false},
		{"plan", "约定", "约定和近期大事", false},
		{"event", "大事", "约定和近期大事", false},
	}
)

func v3214Kinds(scope string) []v3214Kind {
	if scope == "group" {
		return v3214GroupKinds
	}
	return v3214MemberKinds
}

func v3214KindByLabel(scope, label string) (v3214Kind, bool) {
	for _, k := range v3214Kinds(scope) {
		if k.Label == label || k.Key == label {
			return k, true
		}
	}
	return v3214Kind{}, false
}

func v3214KindByKey(scope, key string) (v3214Kind, bool) {
	for _, k := range v3214Kinds(scope) {
		if k.Key == key {
			return k, true
		}
	}
	return v3214Kind{}, false
}

// v3214Item is one v3214_memory_items row.
type v3214Item struct {
	ID        int64
	Scope     string // member | group
	Subject   string // member: bare wxid; group: group name
	Chat      string // the group the evidence came from
	Kind      string
	Text      string
	Norm      string
	Quote     string
	SourceID  int64 // group_messages id (0 for an explicit request or a seed)
	SubjectAt float64
	Until     float64
	Created   float64
	LastSeen  float64
	Seen      int64
	Status    string // active | superseded | expired | archived
	Origin    string // extract | self | legacy
	Senders   string // group items: cited members, space-separated
}

// --------------------------------------------------------------------- schema

var (
	v3214SchemaMu    sync.Mutex
	v3214SchemaReady string
)

func v3214EnsureSchema(q dbq) error {
	v3214SchemaMu.Lock()
	ready := v3214SchemaReady == DB_FILE
	v3214SchemaMu.Unlock()
	if ready {
		return nil
	}
	for _, stmt := range []string{
		"CREATE TABLE IF NOT EXISTS v3214_memory_items (" +
			"id INTEGER PRIMARY KEY AUTOINCREMENT," +
			"scope TEXT NOT NULL," +
			"subject TEXT NOT NULL," +
			"chat TEXT NOT NULL DEFAULT ''," +
			"kind TEXT NOT NULL," +
			"text TEXT NOT NULL," +
			"norm TEXT NOT NULL," +
			"quote TEXT NOT NULL DEFAULT ''," +
			"source_id INTEGER NOT NULL DEFAULT 0," +
			"subject_at REAL NOT NULL DEFAULT 0," +
			"until_at REAL NOT NULL DEFAULT 0," +
			"created_at REAL NOT NULL," +
			"last_seen_at REAL NOT NULL," +
			"updated_at REAL NOT NULL," +
			"seen_count INTEGER NOT NULL DEFAULT 1," +
			"status TEXT NOT NULL DEFAULT 'active'," +
			"superseded_by INTEGER NOT NULL DEFAULT 0," +
			"origin TEXT NOT NULL DEFAULT 'extract'," +
			// group items: the members whose lines it cites, space-separated,
			// so a member's forget request finds every item resting on them.
			"senders TEXT NOT NULL DEFAULT ''" +
			")",
		"CREATE INDEX IF NOT EXISTS idx_v3214_items_subject ON v3214_memory_items(scope, subject, status)",
		"CREATE INDEX IF NOT EXISTS idx_v3214_items_chat ON v3214_memory_items(chat, status)",
		// Journal of what each run did, for audit; forgotten items keep no text.
		"CREATE TABLE IF NOT EXISTS v3214_memory_journal (" +
			"id INTEGER PRIMARY KEY AUTOINCREMENT," +
			"at REAL NOT NULL," +
			"scope TEXT NOT NULL," +
			"subject TEXT NOT NULL," +
			"item_id INTEGER NOT NULL DEFAULT 0," +
			"action TEXT NOT NULL," +
			"reason TEXT NOT NULL DEFAULT ''," +
			"detail TEXT NOT NULL DEFAULT ''" +
			")",
		// Words a member asked the bot to forget, so the same fact is not
		// learned again from later messages.
		"CREATE TABLE IF NOT EXISTS v3214_memory_suppress (" +
			"id INTEGER PRIMARY KEY AUTOINCREMENT," +
			"scope TEXT NOT NULL," +
			"subject TEXT NOT NULL," +
			"terms TEXT NOT NULL," +
			"created_at REAL NOT NULL" +
			")",
		"CREATE TABLE IF NOT EXISTS v3214_memory_optout (" +
			"wxid TEXT PRIMARY KEY," +
			"created_at REAL NOT NULL," +
			// 0 while opted out; the opt-in time after "可以记我了", before
			// which nothing is learned again.
			"since REAL NOT NULL DEFAULT 0" +
			")",
	} {
		if _, err := q.Exec(stmt); err != nil {
			return err
		}
	}
	key := DB_FILE
	onRollback(q, func() {
		v3214SchemaMu.Lock()
		if v3214SchemaReady == key {
			v3214SchemaReady = ""
		}
		v3214SchemaMu.Unlock()
	})
	v3214SchemaMu.Lock()
	v3214SchemaReady = key
	v3214SchemaMu.Unlock()
	return nil
}

// v3214TablesExist reports whether the item tables were ever created, so a
// read never creates them.
func v3214TablesExist(q dbq) bool {
	v3214SchemaMu.Lock()
	ready := v3214SchemaReady == DB_FILE
	v3214SchemaMu.Unlock()
	if ready {
		return true
	}
	var name sql.NullString
	return q.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name='v3214_memory_items'").Scan(&name) == nil
}

// v3214TablesExistErr is v3214TablesExist that tells a missing table (never
// used: false, nil) from a failed read (an error).
func v3214TablesExistErr(q dbq) (bool, error) {
	v3214SchemaMu.Lock()
	ready := v3214SchemaReady == DB_FILE
	v3214SchemaMu.Unlock()
	if ready {
		return true, nil
	}
	var n int
	if err := q.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN ('v3214_memory_optout', 'v3214_memory_suppress')").Scan(&n); err != nil {
		return false, err
	}
	switch n {
	case 0:
		return false, nil // never used
	case 2:
		return true, nil
	}
	return false, mdErr("privacy_tables_partial") // one of the two: not "never used"
}

// --------------------------------------------------------------------- text

// v3214Norm is the dedupe key: lower case, letters and digits only.
func v3214Norm(text string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(text) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// v3214StopGrams are two-character runs too common to tie an item to a
// message or to match a forget request.
var v3214StopGrams = pyrt.StrSet(
	"我是", "我的", "我们", "你们", "他们", "她们", "什么", "怎么", "这个", "那个", "一个", "一下",
	"就是", "是不", "不是", "没有", "可以", "觉得", "感觉", "因为", "所以", "然后", "但是", "还是",
	"已经", "现在", "今天", "时候", "自己", "喜欢", "关于", "说过", "的事", "那条", "这条", "那件",
	"这件", "件事", "事情", "的那", "了吧", "一直", "比较", "有点", "真的", "其实",
)

// v3214Terms are the matching units of a text: lower-case ASCII words of two
// or more characters and two-character runs of CJK text.
func v3214Terms(text string) []string {
	var terms []string
	seen := map[string]bool{}
	add := func(t string) {
		if t != "" && !seen[t] {
			seen[t] = true
			terms = append(terms, t)
		}
	}
	var word []rune
	var cjk []rune
	flushWord := func() {
		if len(word) >= 2 {
			add(strings.ToLower(string(word)))
		}
		word = word[:0]
	}
	flushCJK := func() {
		for i := 0; i+1 < len(cjk); i++ {
			g := string(cjk[i : i+2])
			if !v3214StopGrams[g] {
				add(g)
			}
		}
		cjk = cjk[:0]
	}
	for _, r := range text {
		switch {
		case r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r)):
			flushCJK()
			word = append(word, r)
		case unicode.Is(unicode.Han, r):
			flushWord()
			cjk = append(cjk, r)
		default:
			flushWord()
			flushCJK()
		}
	}
	flushWord()
	flushCJK()
	return terms
}

func v3214TermSet(text string) map[string]bool {
	out := map[string]bool{}
	for _, t := range v3214Terms(text) {
		out[t] = true
	}
	return out
}

// v3214Hits counts how many of terms occur in text (by substring, so a
// two-character term also matches inside a longer word).
func v3214Hits(terms []string, text string) int {
	lowered := strings.ToLower(text)
	n := 0
	for _, t := range terms {
		if strings.Contains(lowered, t) {
			n++
		}
	}
	return n
}

// v3214Need is the number of term hits a match needs.
func v3214Need(terms []string) int {
	if len(terms) <= 2 {
		return 1
	}
	return 2
}

func v3214Jaccard(a, b string) float64 {
	sa, sb := v3214TermSet(a), v3214TermSet(b)
	if len(sa) == 0 || len(sb) == 0 {
		return 0
	}
	inter := 0
	for t := range sa {
		if sb[t] {
			inter++
		}
	}
	return float64(inter) / float64(len(sa)+len(sb)-inter)
}

// v3214CleanText trims an item to one plain line; "" when it cannot be kept.
func v3214CleanText(text string) string { return v3214CleanTextMax(text, v3214ItemMaxChars) }

// v3214CleanTextMax is v3214CleanText with a given length limit; legacy seeds
// use a longer one so a valid v3.172 line is never dropped.
func v3214CleanTextMax(text string, maxChars int) string {
	value := strings.Join(strings.Fields(strings.ReplaceAll(text, "\n", " ")), " ")
	value = strings.TrimLeft(value, "-*•· ")
	value = pystr.Strip(value)
	if value == "" || pystr.Len(value) > maxChars {
		return ""
	}
	return mdCleanItem(value)
}

// --------------------------------------------------------------------- scoring

func v3214Score(it v3214Item, now float64) float64 {
	age := (now - it.LastSeen) / 86400
	decay := 1.0
	if age > v3214GraceDays {
		decay = math.Max(v3214DecayFloor, math.Pow(0.5, (age-v3214GraceDays)/v3214HalfLifeDays))
	}
	score := (1 + math.Log1p(float64(it.Seen))) * decay
	if it.Origin == "self" {
		score *= 1.5
	}
	return score
}

// v3214Protected items go to the end of the eviction order.
func v3214Protected(it v3214Item) bool {
	return it.Seen >= v3214KeepSeen || it.Origin == "self"
}

// v3214Live reports whether an item is still in force at now.
func v3214Live(it v3214Item, now float64) bool {
	return it.Status == "active" && (it.Until <= 0 || it.Until >= now)
}

func v3214SortByScore(items []v3214Item, now float64) {
	sort.SliceStable(items, func(i, j int) bool {
		si, sj := v3214Score(items[i], now), v3214Score(items[j], now)
		if si != sj {
			return si > sj
		}
		if items[i].LastSeen != items[j].LastSeen {
			return items[i].LastSeen > items[j].LastSeen
		}
		return items[i].ID > items[j].ID
	})
}

// --------------------------------------------------------------------- store

const v3214ItemCols = "id, scope, subject, chat, kind, text, norm, quote, source_id, subject_at, until_at, " +
	"created_at, last_seen_at, seen_count, status, origin, senders"

func v3214ScanItems(rows *sql.Rows) ([]v3214Item, error) {
	defer rows.Close()
	var out []v3214Item
	for rows.Next() {
		var it v3214Item
		if err := rows.Scan(&it.ID, &it.Scope, &it.Subject, &it.Chat, &it.Kind, &it.Text, &it.Norm, &it.Quote,
			&it.SourceID, &it.SubjectAt, &it.Until, &it.Created, &it.LastSeen, &it.Seen, &it.Status, &it.Origin, &it.Senders); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// v3214LoadItems returns a subject's items with the given statuses ("" = all).
func v3214LoadItems(q dbq, scope, subject string, statuses ...string) ([]v3214Item, error) {
	query := "SELECT " + v3214ItemCols + " FROM v3214_memory_items WHERE scope=? AND subject=?"
	args := []any{scope, subject}
	if len(statuses) > 0 {
		query += " AND status IN (" + mdPlaceholders(len(statuses)) + ")"
		for _, s := range statuses {
			args = append(args, s)
		}
	}
	rows, err := q.Query(query+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	return v3214ScanItems(rows)
}

func v3214Insert(q dbq, it *v3214Item, now float64) error {
	res, err := q.Exec("INSERT INTO v3214_memory_items (scope, subject, chat, kind, text, norm, quote, source_id, "+
		"subject_at, until_at, created_at, last_seen_at, updated_at, seen_count, status, origin, senders) "+
		"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'active', ?, ?)",
		it.Scope, it.Subject, it.Chat, it.Kind, it.Text, v3214Norm(it.Text), it.Quote, it.SourceID,
		it.SubjectAt, it.Until, it.Created, it.LastSeen, now, max(int64(1), it.Seen), it.Origin, it.Senders)
	if err != nil {
		return err
	}
	it.ID, err = res.LastInsertId()
	it.Status = "active"
	it.Norm = v3214Norm(it.Text)
	return err
}

func v3214SetStatus(q dbq, id int64, status string, supersededBy int64, now float64) error {
	_, err := q.Exec("UPDATE v3214_memory_items SET status=?, superseded_by=?, updated_at=? WHERE id=?",
		status, supersededBy, now, id)
	return err
}

func v3214Journal(q dbq, scope, subject string, itemID int64, action, reason, detail string) error {
	_, err := q.Exec("INSERT INTO v3214_memory_journal (at, scope, subject, item_id, action, reason, detail) VALUES (?, ?, ?, ?, ?, ?, ?)",
		pyrt.Now(), scope, subject, itemID, action, reason, detail)
	return err
}

// v3214Expire marks a subject's plans and events whose date has passed. They
// stay searchable for recall but are no longer rendered.
func v3214Expire(q dbq, scope, subject string, now float64) (int64, error) {
	res, err := q.Exec("UPDATE v3214_memory_items SET status='expired', updated_at=? "+
		"WHERE scope=? AND subject=? AND status='active' AND until_at>0 AND until_at<?", now, scope, subject, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// v3214Bucket groups items that share one cap.
func v3214Bucket(it v3214Item) (string, int) {
	if it.Scope == "group" {
		return "group", v3214GroupMax
	}
	if k, ok := v3214KindByKey("member", it.Kind); ok && !k.Shared {
		return "relation\x00" + it.Chat, v3214RelationMax
	}
	return "shared", v3214SharedMax
}

// v3214Evict archives the lowest-scoring active items of each bucket that is
// over its cap; protected items are archived last.
func v3214Evict(q dbq, scope, subject string, now float64, reason string) (int, error) {
	items, err := v3214LoadItems(q, scope, subject, "active")
	if err != nil {
		return 0, err
	}
	buckets := map[string][]v3214Item{}
	caps := map[string]int{}
	for _, it := range items {
		b, c := v3214Bucket(it)
		buckets[b] = append(buckets[b], it)
		caps[b] = c
	}
	archived := 0
	for b, list := range buckets {
		if len(list) <= caps[b] {
			continue
		}
		sort.SliceStable(list, func(i, j int) bool {
			pi, pj := v3214Protected(list[i]), v3214Protected(list[j])
			if pi != pj {
				return pi
			}
			si, sj := v3214Score(list[i], now), v3214Score(list[j], now)
			if si != sj {
				return si > sj
			}
			if list[i].LastSeen != list[j].LastSeen {
				return list[i].LastSeen > list[j].LastSeen
			}
			return list[i].ID > list[j].ID
		})
		for _, it := range list[caps[b]:] {
			if err := v3214SetStatus(q, it.ID, "archived", 0, now); err != nil {
				return archived, err
			}
			if err := v3214Journal(q, scope, subject, it.ID, "archive", reason, ""); err != nil {
				return archived, err
			}
			archived++
		}
	}
	return archived, nil
}

// --------------------------------------------------------------------- opt-out

// v3214State caches, per database, who opted out (since=0), when each
// opted-in member came back (since>0), and each member's forget terms. It is
// loaded through the caller's handle on first use (which may be a write
// transaction) and dropped after every write that changes it.
type v3214State struct {
	since    map[string]float64 // present: has an opt-out row
	suppress map[string][][]string
}

var (
	v3214StateMu      sync.Mutex
	v3214StateDB      string
	v3214StateV       *v3214State
	v3214StatePending int    // writes in flight: nothing loaded meanwhile is cached
	v3214StateGen     uint64 // bumped on every invalidation
)

// v3214StateWrite runs a write that changes the cached state. While it runs
// and until the cache is dropped after its commit, loads read the database
// but are not cached, so no writer can act on a state from before the write.
func v3214StateWrite(fn func() error) error {
	v3214StateMu.Lock()
	v3214StatePending++
	v3214StateV = nil
	v3214StateGen++
	v3214StateMu.Unlock()
	defer func() {
		v3214StateMu.Lock()
		v3214StateV = nil
		v3214StateGen++
		v3214StatePending--
		v3214StateMu.Unlock()
	}()
	return fn()
}

// v3214PrivacyMark returns the state generation, which every opt-out and
// forget write bumps when it starts and when it ends.
func v3214PrivacyMark() uint64 {
	v3214StateMu.Lock()
	defer v3214StateMu.Unlock()
	return v3214StateGen
}

// v3214PrivacyUnchanged reports that no opt-out or forget write started or
// ran since mark was taken.
func v3214PrivacyUnchanged(mark uint64) bool {
	v3214StateMu.Lock()
	defer v3214StateMu.Unlock()
	return v3214StatePending == 0 && v3214StateGen == mark
}

// v3214LoadState returns the cached state, or reads it through q. The mutex
// is never held across a query, so a reader waiting on SQLite cannot block a
// writer that only needs the cache; a load is cached only if no write ran or
// started meanwhile.
func v3214LoadState(q dbq) (*v3214State, bool) {
	v3214StateMu.Lock()
	if v3214StateV != nil && v3214StateDB == DB_FILE && v3214StatePending == 0 {
		st := v3214StateV
		v3214StateMu.Unlock()
		return st, true
	}
	gen, db := v3214StateGen, DB_FILE
	v3214StateMu.Unlock()
	st := &v3214State{since: map[string]float64{}, suppress: map[string][][]string{}}
	exists, err := v3214TablesExistErr(q)
	if err != nil {
		return nil, false // not cached; the caller decides
	}
	if exists {
		if err := v3214ReadState(q, st); err != nil {
			return nil, false // nothing partial is used or cached
		}
	}
	v3214StateMu.Lock()
	if v3214StatePending == 0 && v3214StateGen == gen && DB_FILE == db {
		v3214StateV, v3214StateDB = st, db
	}
	v3214StateMu.Unlock()
	return st, true
}

// v3214ReadState fills st from the opt-out and forget tables; any query,
// scan or iteration error fails the whole read.
func v3214ReadState(q dbq, st *v3214State) error {
	rows, err := q.Query("SELECT wxid, since FROM v3214_memory_optout")
	if err != nil {
		return err
	}
	for rows.Next() {
		var w string
		var s float64
		if err := rows.Scan(&w, &s); err != nil {
			rows.Close()
			return err
		}
		st.since[w] = s
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	rows, err = q.Query("SELECT subject, terms FROM v3214_memory_suppress WHERE scope='member'")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var w, raw string
		if err := rows.Scan(&w, &raw); err != nil {
			return err
		}
		if terms := strings.Fields(raw); len(terms) > 0 {
			st.suppress[w] = append(st.suppress[w], terms)
		}
	}
	return rows.Err()
}

// v3214ResetOptoutCache drops the cached state; the next use reloads it.
func v3214ResetOptoutCache() {
	v3214StateMu.Lock()
	v3214StateV = nil
	v3214StateGen++
	v3214StateMu.Unlock()
}

// v3214OptedOut reports whether a member asked not to be remembered.
func v3214OptedOut(q dbq, wxid string) bool {
	if wxid == "" {
		return false
	}
	st, ok := v3214LoadState(q)
	if !ok {
		return false
	}
	since, has := st.since[wxid]
	return has && since == 0
}

// v3214RawAllowed reports whether a member's message may enter the raw v3.17
// notes: not while opted out, not if it was sent before the member opted back
// in (a late backfill), and not if it repeats something they asked to forget,
// in the original message or the cleaned text. An unreadable state allows
// nothing.
func v3214RawAllowed(q dbq, wxid string, sent float64, texts ...string) bool {
	st, ok := v3214LoadState(q)
	if !ok {
		return false
	}
	for _, text := range texts {
		if st.Hidden(wxid, text, sent) {
			return false
		}
	}
	return true
}

// v3214OptedOutRead is v3214OptedOut on the read handle; false on any error.
// It does not depend on the setting: turning the feature off never brings
// back a member who opted out (a database without the tables has no rows).
func v3214OptedOutRead(wxid string) bool {
	db, err := stateRead()
	if err != nil {
		return false
	}
	return v3214OptedOut(db, wxid)
}

// ------------------------------------------------------------------- suppress

func v3214Suppressed(q dbq, scope, subject, text string) (bool, error) {
	rows, err := q.Query("SELECT terms FROM v3214_memory_suppress WHERE scope=? AND subject=?", scope, subject)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		terms := strings.Fields(raw)
		if len(terms) > 0 && v3214Hits(terms, text) >= v3214Need(terms) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// ------------------------------------------------------------------- render

// v3214LiveItems loads a subject's items for rendering; ok is false when the
// subject has no items at all (the caller then keeps the stored v3.172 doc).
func v3214LiveItems(scope, subject string) ([]v3214Item, bool, error) {
	db, err := stateRead()
	if err != nil {
		return nil, false, err
	}
	if !v3214TablesExist(db) {
		return nil, false, nil
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM v3214_memory_items WHERE scope=? AND subject=?", scope, subject).Scan(&n); err != nil {
		return nil, false, err
	}
	if n == 0 {
		return nil, false, nil
	}
	items, err := v3214LoadItems(db, scope, subject, "active")
	return items, true, err
}

// v3214RenderMember composes a v3.172-layout member document from active
// items; relation items carry their [群:<name>] tag. chat limits relation
// items to one group ("" keeps all of them).
func v3214RenderMember(items []v3214Item, chat string, now float64) string {
	var live []v3214Item
	chats := map[string]bool{}
	for _, it := range items {
		if !v3214Live(it, now) {
			continue
		}
		k, ok := v3214KindByKey("member", it.Kind)
		if !ok {
			continue
		}
		if !k.Shared {
			if chat != "" && it.Chat != chat {
				continue
			}
			chats[it.Chat] = true
		}
		live = append(live, it)
	}
	v3214SortByScore(live, now)
	budget := memoryDocMemberBudget(pyrt.MaxI(1, len(chats))) - 30
	parsed := mdParsed{}
	for _, s := range MD_MEMBER_SECTIONS {
		parsed[s] = []string{}
	}
	used := 0
	for _, it := range live {
		k, _ := v3214KindByKey("member", it.Kind)
		n := pystr.Len(it.Text)
		if used+n > budget {
			continue
		}
		used += n
		line := it.Text
		if !k.Shared {
			line = "[群:" + it.Chat + "] " + it.Text
		}
		parsed[k.Section] = append(parsed[k.Section], line)
	}
	return memoryDocCompose(parsed, MD_MEMBER_SECTIONS)
}

// v3214RenderGroup composes a v3.172-layout group document. Lines in the
// plans section start with their date.
func v3214RenderGroup(items []v3214Item, now float64) string {
	var live []v3214Item
	for _, it := range items {
		if v3214Live(it, now) {
			live = append(live, it)
		}
	}
	v3214SortByScore(live, now)
	budget := MD_GROUP_MAX_CHARS - 40
	parsed := mdParsed{}
	for _, s := range MD_GROUP_SECTIONS {
		parsed[s] = []string{}
	}
	used := 0
	type dated struct {
		at   float64
		line string
	}
	var plans []dated
	for _, it := range live {
		k, ok := v3214KindByKey("group", it.Kind)
		if !ok {
			continue
		}
		line := it.Text
		at := 0.0
		if k.Section == "约定和近期大事" {
			at = it.SubjectAt
			if at <= 0 {
				at = it.Created
			}
			line = localStamp(at, "01-02") + " " + it.Text
		}
		n := pystr.Len(line)
		if used+n > budget {
			continue
		}
		used += n
		if k.Section == "约定和近期大事" {
			plans = append(plans, dated{at, line})
			continue
		}
		parsed[k.Section] = append(parsed[k.Section], line)
	}
	sort.SliceStable(plans, func(i, j int) bool { return plans[i].at < plans[j].at })
	for _, p := range plans {
		parsed["约定和近期大事"] = append(parsed["约定和近期大事"], p.line)
	}
	return memoryDocCompose(parsed, MD_GROUP_SECTIONS)
}

// v3214MemberDocFor renders a member's document from items for one group
// ("" = all groups); ok is false when the member has no items.
func v3214MemberDocFor(wxid, chat string) (string, bool, error) {
	items, ok, err := v3214LiveItems("member", wxid)
	if err != nil || !ok {
		return "", ok, err
	}
	return v3214RenderMember(items, chat, pyrt.Now()), true, nil
}

func v3214GroupDocFor(chat string) (string, bool, error) {
	items, ok, err := v3214LiveItems("group", chat)
	if err != nil || !ok {
		return "", ok, err
	}
	return v3214RenderGroup(items, pyrt.Now()), true, nil
}

// --------------------------------------------------------------------- seed

// v3214SeedFromDoc turns an existing v3.172 document into legacy items the
// first time a subject is processed, so switching the setting on loses
// nothing. Legacy items have no quote; they fade and can be superseded like
// any other item.
func v3214SeedFromDoc(q dbq, scope, subject string, entry *MemoryDoc, now float64) (int, error) {
	if entry == nil || entry.Doc == "" {
		return 0, nil
	}
	var n int
	if err := q.QueryRow("SELECT COUNT(*) FROM v3214_memory_items WHERE scope=? AND subject=?", scope, subject).Scan(&n); err != nil {
		return 0, err
	}
	if n > 0 {
		return 0, nil
	}
	at := entry.UpdatedAt
	if at <= 0 {
		at = now
	}
	sections := MD_MEMBER_SECTIONS
	if scope == "group" {
		sections = MD_GROUP_SECTIONS
	}
	parsed := memoryDocParse(entry.Doc, sections)
	if parsed == nil {
		return 0, nil
	}
	seeded := 0
	for _, section := range sections {
		for _, line := range parsed[section] {
			it := v3214Item{Scope: scope, Subject: subject, Created: at, LastSeen: at, Seen: 1, Origin: "legacy"}
			text := line
			switch {
			case scope == "member" && section == MD_RELATION_SECTION:
				m := mdStoredTagRe.Match(line)
				if m == nil {
					continue
				}
				it.Chat, it.Kind = m.Group(1), "relation"
				text = mdStoredTagRe.Sub("", line)
			case scope == "member":
				for _, k := range v3214MemberKinds {
					if k.Section == section {
						it.Kind = k.Key
					}
				}
			case section == "约定和近期大事":
				it.Chat, it.Kind = subject, "decision"
				if date, rest, ok := v3214LeadingDate(text, at); ok {
					it.Kind, it.SubjectAt, it.Until = "event", date, v3214EndOfDay(date)+v3214EventDays*86400
					text = rest
				}
			default:
				it.Chat = subject
				for _, k := range v3214GroupKinds {
					if k.Section == section {
						it.Kind = k.Key
						break
					}
				}
			}
			if it.Text = v3214CleanTextMax(text, MD_GROUP_MAX_CHARS); it.Text == "" || it.Kind == "" {
				continue
			}
			if err := v3214Insert(q, &it, now); err != nil {
				return seeded, err
			}
			if err := v3214Journal(q, scope, subject, it.ID, "seed", "legacy_doc", it.Text); err != nil {
				return seeded, err
			}
			seeded++
		}
	}
	return seeded, nil
}

var v3214LeadDateRe = pyre.MustCompile(`^(\d{1,2})[-/.月](\d{1,2})日?\s*[：:，,]?\s*`)

// v3214LeadingDate parses a "MM-DD" prefix of a legacy plans line, in the
// year that puts it closest before ref (plus a month of slack).
func v3214LeadingDate(text string, ref float64) (float64, string, bool) {
	m := v3214LeadDateRe.Match(text)
	if m == nil {
		return 0, text, false
	}
	month, _ := pystr.Atoi(m.Group(1))
	day, _ := pystr.Atoi(m.Group(2))
	if month < 1 || month > 12 || day < 1 || day > 31 {
		return 0, text, false
	}
	base := time.Unix(int64(ref), 0).Local()
	d := time.Date(base.Year(), time.Month(month), day, 12, 0, 0, 0, time.Local)
	if d.Sub(base) > 31*24*time.Hour {
		d = d.AddDate(-1, 0, 0)
	}
	rest := pystr.Strip(v3214LeadDateRe.Sub("", text))
	return float64(d.Unix()), rest, rest != ""
}

// --------------------------------------------------------------------- misc

func v3214CountByStatus(items []v3214Item) map[string]int {
	out := map[string]int{}
	for _, it := range items {
		out[it.Status]++
	}
	return out
}

func v3214LogSubject(scope, subject string) string {
	if scope == "member" {
		return "member_hash=" + pyrt.Sha256hex(subject)[:10]
	}
	return "group=" + pyrt.Repr(subject)
}

func v3214Log(scope, subject, msg string) {
	pyrt.Log(fmt.Sprintf("[v3.214-memory-items] scope=%s %s %s", scope, v3214LogSubject(scope, subject), msg))
}

var errV3214Disabled = errors.New("memory items disabled")

// v3214OptinSince is when a member last opted back in (0 if never).
func v3214OptinSince(wxid string) float64 {
	db, err := stateRead()
	if err != nil || !v3214TablesExist(db) {
		return 0
	}
	var since float64
	if db.QueryRow("SELECT since FROM v3214_memory_optout WHERE wxid=?", wxid).Scan(&since) != nil {
		return 0
	}
	return since
}

// v3214DocInTx reads a subject's stored v3.172 document inside tx (nil when
// there is none or the table does not exist yet).
func v3214DocInTx(tx dbq, scope, subject string) (*MemoryDoc, error) {
	var name sql.NullString
	if tx.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name='v3172_memory_doc'").Scan(&name) != nil {
		return nil, nil
	}
	d, err := scanMemoryDoc(tx.QueryRow("SELECT doc, cursor_id, updated_at, attempted_at, fail_count "+
		"FROM v3172_memory_doc WHERE scope=? AND subject=?", scope, subject), nil)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return d, err
}

// v3214Privacy loads the opt-out and forget state once, whatever the setting
// (a database that never had the feature has an empty state). Loading may
// need its own query, so a caller loads it before opening a result set and
// then checks each row in memory: a lookup per row while the set holds a
// pooled connection could wait on the pool forever. An unreadable state is
// an error, and callers then keep the lines out (fail closed).
func v3214Privacy(q dbq) (*v3214State, error) {
	if q == nil {
		db, err := stateRead()
		if err != nil {
			return nil, err
		}
		q = db
	}
	st, ok := v3214LoadState(q)
	if !ok {
		return nil, mdErr("privacy_state")
	}
	return st, nil
}

// v3214SentAt is when a message was sent, or now when that is unknown.
func v3214SentAt(sent float64) float64 {
	if sent > 0 {
		return sent
	}
	return pyrt.Now()
}

// OptedOut reports whether the member has opted out (and not back in).
func (st *v3214State) OptedOut(wxid string) bool {
	since, has := st.since[wxid]
	return has && since == 0
}

// v340TitleLine reports whether a snapshot line is where its title came from.
// Both are cut from the same cleaned message: the title to 240 characters,
// possibly ending before a quoted part, the line to 160. So the line either
// starts with the whole title, or is the title's full 160-character head. A
// short line that merely appears inside the title ("好") is not its source.
func v340TitleLine(title, text string) bool {
	if title == "" || text == "" {
		return false
	}
	return strings.HasPrefix(text, title) ||
		(strings.HasPrefix(title, text) && pystr.Len(text) >= _V340_MESSAGE_MAX_CHARS)
}

// v340MaybeTitleLine is the loose test: the line could be where the title
// came from (one starts with the other, ignoring a space the 160-character
// cut may have left and parsing then dropped). Used only to decide caution:
// to hide a title, or to stop keeping a withdrawn line's text in one.
func v340MaybeTitleLine(title, text string) bool {
	t := strings.TrimSpace(text)
	if title == "" || t == "" {
		return false
	}
	return strings.HasPrefix(title, t) || strings.HasPrefix(t, title)
}

// EpisodeView filters a stored v3.40 group snapshot before it is shown to a
// model. Stored snapshots are never rewritten for a withdrawal (doing that
// safely would need to know who wrote each title, which older snapshots do
// not record), so this is where opt-outs and forget requests take effect.
// A line is dropped when its sender opted out, sent it before opting back
// in, or asked to forget it. Older snapshots keep no time per line; their
// lines then count as sent at time 0, so a member who ever opted out has
// none of them shown.
//
// The second result reports that the title must not be shown: a withdrawn
// line could be its source; its recorded author withdrew it; or, with no
// author recorded, no visible line is clearly its source; or it matches any
// member's forget request (the title is kept longer than a line).
func (st *v3214State) EpisodeView(m GroupMemory) ([]GroupMemoryMessage, bool) {
	var out []GroupMemoryMessage
	titleHidden, titleFound := false, false
	for _, x := range m.Messages {
		if st.Hidden(_v317_sender_wxid(x.Sender), x.Text, x.At) {
			titleHidden = titleHidden || v340MaybeTitleLine(m.Anchor, x.Text)
			continue
		}
		titleFound = titleFound || v340TitleLine(m.Anchor, x.Text)
		out = append(out, x)
	}
	if m.AnchorSender != "" {
		titleHidden = titleHidden || st.Hidden(_v317_sender_wxid(m.AnchorSender), m.Anchor, m.At)
	} else if m.Anchor != "" && !titleFound {
		titleHidden = true
	}
	for _, list := range st.suppress {
		for _, terms := range list {
			if !titleHidden && m.Anchor != "" && v3214Hits(terms, m.Anchor) >= v3214Need(terms) {
				titleHidden = true
			}
		}
	}
	return out, titleHidden
}

// Forgotten reports whether text matches what the member asked to forget.
func (st *v3214State) Forgotten(wxid, text string) bool {
	for _, terms := range st.suppress[wxid] {
		if v3214Hits(terms, text) >= v3214Need(terms) {
			return true
		}
	}
	return false
}

// Hidden reports whether one line must stay out of memory input, recall and
// stored group snapshots: its sender opted out, sent it before opting back
// in (or within the grace window after), or asked to forget it. Callers pass
// the full original text, not a shortened copy.
func (st *v3214State) Hidden(wxid, text string, sent float64) bool {
	if wxid == "" {
		return false
	}
	if since, has := st.since[wxid]; has && (since == 0 || sent < since) {
		return true
	}
	return st.Forgotten(wxid, text)
}
