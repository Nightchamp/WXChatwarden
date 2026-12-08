// Long-term memory: fact extraction and remembering from messages (chat_memory.py).
package cw

import (
	"database/sql"
	"errors"
	"strings"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

// _v317_sender_wxid is chat_memory._v317_sender_wxid.
func _v317_sender_wxid(senderID string) string {
	raw := pystr.Strip(senderID)
	if strings.HasPrefix(raw, "dbwxid:") {
		raw = pystr.Strip(strings.SplitN(raw, ":", 2)[1])
	}
	if raw == "" || raw == "unknown" || raw == "bot" {
		return ""
	}
	if _DB_PRIMARY_BOT_WXID != "" && raw == _DB_PRIMARY_BOT_WXID {
		return ""
	}
	if !strings.HasPrefix(raw, "wxid_") {
		return ""
	}
	return raw
}

func v317SenderWxid(s string) string { return _v317_sender_wxid(s) }

func loadsList(raw string) ([]any, bool) {
	if raw == "" {
		raw = "[]"
	}
	v, err := pyjson.Loads([]byte(raw))
	if err != nil {
		return nil, false
	}
	list, ok := v.([]any)
	return list, ok
}

// _v317_parse_list is chat_memory._v317_parse_list.
func _v317_parse_list(raw string) []string {
	list, ok := loadsList(raw)
	out := []string{}
	if !ok {
		return out
	}
	for _, item := range list {
		s := pystr.Strip(pyrt.PyStr(pyjson.ToPlain(item)))
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

var digits7Re = pyre.MustCompile(`\d{7,}`)

// _v317_is_sensitive_text is chat_memory._v317_is_sensitive_text.
func _v317_is_sensitive_text(content string) bool {
	text := v317Clean(content)
	if text == "" {
		return false
	}
	lowered := strings.ToLower(text)
	for _, m := range _V317_SENSITIVE_MARKERS {
		if strings.Contains(lowered, m) {
			return true
		}
	}
	return digits7Re.Has(text)
}

var occupationRe = pyre.MustCompile(`^我是.{0,16}(?:设计师|程序员|工程师|医生|老师|学生|律师|` +
	`摄影师|产品经理|运营|销售|自由职业者|厨师|建筑师|会计|` +
	`研究员|老板)[。！!？?]?$`)

// _v317_fact_candidate is chat_memory._v317_fact_candidate.
func _v317_fact_candidate(content string) string {
	text := _v317_clean_text(content, _V317_RECENT_MAX_CHARS)
	if text == "" || _v317_is_sensitive_text(text) {
		return ""
	}
	explicit := pyrt.AnyIn(text, _V317_FACT_MARKERS)
	occupation := occupationRe.Match(text) != nil
	if !explicit && !occupation {
		return ""
	}
	return pystr.Head(text, _V317_FACT_MAX_CHARS)
}

// _v340_parse_memories is chat_memory._v340_parse_memories.
func _v340_parse_memories(raw string) []GroupMemory {
	list, ok := loadsList(raw)
	out := []GroupMemory{}
	if !ok {
		return out
	}
	for _, it := range list {
		obj, ok := it.(*pyjson.Object)
		if !ok {
			continue
		}
		get := func(k string) any { v, _ := obj.Get(k); return pyjson.ToPlain(v) }
		anchor := pystr.Strip(pyrt.PyStr(pyrt.OrAny(get("anchor"), "")))
		msgs, ok := get("messages").([]any)
		if anchor == "" || !ok {
			continue
		}
		var clean []GroupMemoryMessage
		for _, m := range msgs {
			mm, ok := m.(map[string]any)
			if !ok {
				continue
			}
			sender := pystr.Strip(pyrt.PyStr(pyrt.OrAny(mm["sender"], "")))
			text := pystr.Strip(pyrt.PyStr(pyrt.OrAny(mm["text"], "")))
			if sender == "" || text == "" {
				continue
			}
			at, _ := pyrt.PyFloatOf(mm["at"])
			clean = append(clean, GroupMemoryMessage{Sender: sender, Text: pystr.Head(text, _V340_MESSAGE_MAX_CHARS), At: at})
		}
		if len(clean) == 0 {
			continue
		}
		at := 0.0
		if v := get("at"); pyrt.Truthy(v) {
			if f, ok := pyrt.PyFloatOf(v); ok {
				at = f
			}
		}
		if len(clean) > _V340_EPISODE_MESSAGES {
			clean = clean[len(clean)-_V340_EPISODE_MESSAGES:]
		}
		out = append(out, GroupMemory{
			ID:           pystr.Strip(pyrt.PyStr(pyrt.OrAny(get("id"), ""))),
			At:           at,
			Anchor:       pystr.Head(anchor, _V340_ANCHOR_MAX_CHARS),
			Messages:     clean,
			Manual:       get("manual") == true,
			HasManual:    true,
			AnchorSender: pystr.Strip(pyrt.PyStr(pyrt.OrAny(get("anchor_sender"), ""))),
		})
	}
	return out
}

var groupPlanRe = pyre.MustCompile(`(?:周[一二三四五六日天]|周末|今晚|明天|后天|下周)` +
	`.{0,40}(?:一起|集合|聚餐|约饭|活动|安排|就去|定在)`)

// _v340_group_memory_candidate is chat_memory._v340_group_memory_candidate.
func _v340_group_memory_candidate(content string) bool {
	text := _v317_clean_text(content, _V340_ANCHOR_MAX_CHARS)
	if strings.Contains(text, "↳ 回复") {
		text = pystr.Strip(strings.SplitN(text, "↳ 回复", 2)[0])
	}
	if text == "" || _v317_is_sensitive_text(text) {
		return false
	}
	questionLike := pyrt.AnyIn(text, []string{"什么", "谁", "哪个", "哪儿", "哪里", "怎么", "吗", "？", "?"})
	assertive := pyrt.AnyIn(text, []string{"就这么定", "那就定", "决定了", "以后就", "以后统一", "统一叫", "约定好", "结论是", "共识是"})
	if questionLike && !assertive {
		return false
	}
	if pyrt.AnyIn(text, _V340_DIRECT_MARKERS) {
		return true
	}
	collective := pyrt.AnyIn(text, _V340_COLLECTIVE_MARKERS)
	durable := pyrt.AnyIn(text, _V340_DURABLE_MARKERS)
	if collective && durable {
		return true
	}
	return (collective || strings.Contains(text, "一起")) && groupPlanRe.Has(text)
}

func _v340_item_from_messages(messages []GroupMemoryMessage, anchor string, timestamp float64) *GroupMemory {
	var clean []GroupMemoryMessage
	for _, m := range messages {
		sender := pystr.Strip(m.Sender)
		text := _v317_clean_text(m.Text, _V340_MESSAGE_MAX_CHARS)
		if sender == "" || text == "" || _v317_is_sensitive_text(text) {
			continue
		}
		clean = append(clean, GroupMemoryMessage{Sender: sender, Text: text, At: m.At})
	}
	if len(clean) == 0 {
		return nil
	}
	if len(clean) > _V340_EPISODE_MESSAGES {
		clean = clean[len(clean)-_V340_EPISODE_MESSAGES:]
	}
	list := make([]any, len(clean))
	for i, m := range clean {
		list[i] = pyjson.NewObject().Set("sender", m.Sender).Set("text", m.Text)
	}
	fp := pyjson.MustDumps(list, pyjson.Options{SortKeys: true})
	if timestamp == 0 {
		timestamp = pyrt.Now()
	}
	return &GroupMemory{
		ID:       pyrt.Sha256hex(fp)[:16],
		At:       timestamp,
		Anchor:   pystr.Head(anchor, _V340_ANCHOR_MAX_CHARS),
		Messages: clean,
	}
}

// _v340_build_episode snapshots the latest lines of a group. v3.214: lines of
// members who opted out or asked to forget them are left out; priv is loaded
// by the caller before this result set takes a connection.
func _v340_build_episode(q dbq, priv *v3214State, chat, anchor string, timestamp float64) (*GroupMemory, error) {
	rows, err := q.Query("SELECT sender_id, content, created_at FROM group_messages WHERE chat=? ORDER BY id DESC LIMIT ?", chat, _V340_EPISODE_MESSAGES)
	if err != nil {
		return nil, err
	}
	var msgs []GroupMemoryMessage
	for rows.Next() {
		var s, c sql.NullString
		var cr sql.NullFloat64
		if err := rows.Scan(&s, &c, &cr); err != nil {
			rows.Close()
			return nil, err
		}
		if priv.Hidden(_v317_sender_wxid(s.String), c.String, cr.Float64) {
			continue
		}
		msgs = append(msgs, GroupMemoryMessage{Sender: pyrt.OrStr(pystr.Strip(s.String), "unknown"), Text: c.String, At: cr.Float64})
	}
	rows.Close()
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	return _v340_item_from_messages(msgs, anchor, timestamp), nil
}

func _v340_remember_group_in_conn(q dbq, chatName, senderID, content string, timestamp float64) (bool, error) {
	chat := pystr.Strip(chatName)
	if chat == "" || strings.HasPrefix(chat, "private:") {
		return false, nil
	}
	if _v317_sender_wxid(senderID) == "" {
		return false, nil
	}
	// v3.214, whatever the setting: no snapshot triggered by a member who
	// opted out or by a line they asked to forget; an unreadable state stores
	// nothing.
	priv, err := v3214Privacy(q)
	if err != nil {
		return false, nil
	}
	anchor := _v317_clean_text(content, _V340_ANCHOR_MAX_CHARS)
	if strings.Contains(anchor, "↳ 回复") {
		anchor = pystr.Strip(strings.SplitN(anchor, "↳ 回复", 2)[0])
	}
	if anchor == "" || !_v340_group_memory_candidate(anchor) {
		return false, nil
	}
	t := timestamp
	if t == 0 {
		t = pyrt.Now()
	}
	if priv.Hidden(_v317_sender_wxid(senderID), content, t) {
		return false, nil
	}
	item, err := _v340_build_episode(q, priv, chat, anchor, t)
	if err != nil || item == nil {
		return false, err
	}
	item.AnchorSender = pystr.Strip(senderID) // v3.214: the title's author
	var raw sql.NullString
	var cnt sql.NullInt64
	err = q.QueryRow("SELECT memories_json, memory_count FROM v340_group_memory WHERE chat=?", chat).Scan(&raw, &cnt)
	var memories []GroupMemory
	count := int64(0)
	if err == nil {
		memories = _v340_parse_memories(raw.String)
		count = cnt.Int64
		if count < 0 {
			count = 0
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	var kept []GroupMemory
	for _, m := range memories {
		if m.ID != item.ID {
			kept = append(kept, m)
		}
	}
	kept = append(kept, *item)
	var manual, automatic []GroupMemory
	for _, m := range kept {
		if m.Manual {
			manual = append(manual, m)
		} else {
			automatic = append(automatic, m)
		}
	}
	if len(manual) > _V3171_MANUAL_GROUP_MAX {
		manual = manual[len(manual)-_V3171_MANUAL_GROUP_MAX:]
	}
	if len(automatic) > _V340_MEMORY_MAX {
		automatic = automatic[len(automatic)-_V340_MEMORY_MAX:]
	}
	final := append(manual, automatic...)
	_, err = q.Exec("INSERT INTO v340_group_memory (chat, memories_json, memory_count, updated_at) VALUES (?, ?, ?, ?) "+
		"ON CONFLICT(chat) DO UPDATE SET memories_json=excluded.memories_json,memory_count=excluded.memory_count,updated_at=excluded.updated_at",
		chat, dumpsMemories(final), count+1, t)
	return err == nil, err
}

func _v317_remember_in_conn(q dbq, chatName, senderID, content string, timestamp float64) (bool, error) {
	chat := pystr.Strip(chatName)
	wxid := _v317_sender_wxid(senderID)
	text := v317Clean(content)
	if chat == "" || wxid == "" || text == "" || _v317_is_sensitive_text(text) {
		return false, nil
	}
	t := timestamp
	if t == 0 {
		t = pyrt.Now()
	}
	// v3.214: no raw memory while opted out, from before opting back in, or
	// of something the member asked to forget. Checked even with the setting
	// off, so turning it off never undoes a member's request; a database
	// that never had the feature has no such rows (one cached schema read).
	if !v3214RawAllowed(q, wxid, t, text, content) {
		return false, nil
	}
	var r0, r1 sql.NullString
	var cnt sql.NullInt64
	var first sql.NullFloat64
	err := q.QueryRow("SELECT recent_json, facts_json, message_count, first_seen FROM v317_user_memory WHERE chat=? AND sender_wxid=?", chat, wxid).
		Scan(&r0, &r1, &cnt, &first)
	recent := []string{}
	facts := []string{}
	count := int64(0)
	firstSeen := t
	if err == nil {
		recent = _v317_parse_list(r0.String)
		facts = _v317_parse_list(r1.String)
		count = cnt.Int64
		if count < 0 {
			count = 0
		}
		fs := t
		if first.Valid && first.Float64 != 0 {
			fs = first.Float64
		}
		firstSeen = pyrt.MinF(fs, t)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	recent = removeFirst(recent, text)
	recent = append(recent, text)
	if len(recent) > _V317_RECENT_MAX {
		recent = recent[len(recent)-_V317_RECENT_MAX:]
	}
	if fact := _v317_fact_candidate(text); fact != "" {
		facts = removeFirst(facts, fact)
		facts = append(facts, fact)
		if len(facts) > _V317_FACT_MAX {
			facts = facts[len(facts)-_V317_FACT_MAX:]
		}
	}
	_, err = q.Exec("INSERT INTO v317_user_memory (chat, sender_wxid, recent_json, facts_json, message_count, "+
		"first_seen, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?) "+
		"ON CONFLICT(chat, sender_wxid) DO UPDATE SET recent_json=excluded.recent_json,facts_json=excluded.facts_json,"+
		"message_count=excluded.message_count,first_seen=excluded.first_seen,updated_at=excluded.updated_at",
		chat, wxid, dumpsList(recent), dumpsList(facts), count+1, firstSeen, t)
	return err == nil, err
}

func _v317_backfill_if_needed(q dbq) (bool, int, int, error) {
	var marker sql.NullString
	err := q.QueryRow("SELECT value FROM v317_user_memory_meta WHERE key=?", "backfill-v1").Scan(&marker)
	if err == nil {
		return false, 0, 0, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, 0, 0, err
	}
	rows, err := q.Query("SELECT chat, sender_id, content, created_at FROM group_messages WHERE sender_id LIKE 'dbwxid:%' ORDER BY id ASC")
	if err != nil {
		return false, 0, 0, err
	}
	type row struct {
		chat, sender, content string
		created               float64
	}
	var all []row
	for rows.Next() {
		var c, s, ct sql.NullString
		var cr sql.NullFloat64
		if err := rows.Scan(&c, &s, &ct, &cr); err != nil {
			rows.Close()
			return false, 0, 0, err
		}
		all = append(all, row{c.String, s.String, ct.String, cr.Float64})
	}
	rows.Close()
	remembered := 0
	users := map[string]bool{}
	for _, r := range all {
		ok, err := _v317_remember_in_conn(q, r.chat, r.sender, r.content, r.created)
		if err != nil {
			return false, 0, 0, err
		}
		if ok {
			remembered++
			users[r.chat+"\x00"+_v317_sender_wxid(r.sender)] = true
		}
	}
	value := pyjson.MustDumps(pyjson.NewObject().Set("messages", remembered).Set("users", len(users)), pyjson.Options{})
	_, err = q.Exec("INSERT OR REPLACE INTO v317_user_memory_meta (key, value, updated_at) VALUES (?, ?, ?)", "backfill-v1", value, pyrt.Now())
	return true, remembered, len(users), err
}
