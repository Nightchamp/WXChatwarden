// Port of bot/chatwarden/chat_memory.py.
package cw

import (
	"database/sql"
	"errors"
	"strings"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pystr"
)

func _v3171_member_map_get(mapping map[string]any, wxid string) string {
	if mapping == nil {
		return ""
	}
	return pystr.Strip(pyrt.PyStr(pyrt.OrAny(pyrt.OrAny(mapping[wxid], mapping["dbwxid:"+wxid]), "")))
}

// MemberMemory is member_memory_snapshot's result.
type MemberMemory struct {
	Recent       []string
	Facts        []string
	Pinned       []string
	MessageCount int64
}

func memberMemorySnapshot(chatName, wxid string) (MemberMemory, error) {
	chat := pystr.Strip(chatName)
	wxid = pystr.Strip(wxid)
	db, err := stateRead()
	if err != nil {
		return MemberMemory{}, err
	}
	var recent, facts, pinned sql.NullString
	var count sql.NullInt64
	err = db.QueryRow("SELECT recent_json, facts_json, pinned_json, message_count FROM v317_user_memory WHERE chat=? AND sender_wxid=?", chat, wxid).
		Scan(&recent, &facts, &pinned, &count)
	if errors.Is(err, sql.ErrNoRows) {
		return MemberMemory{Recent: []string{}, Facts: []string{}, Pinned: []string{}}, nil
	}
	if err != nil {
		return MemberMemory{}, err
	}
	return MemberMemory{
		Recent: _v317_parse_list(recent.String), Facts: _v317_parse_list(facts.String),
		Pinned: _v317_parse_list(pinned.String), MessageCount: count.Int64,
	}, nil
}

// errValue is a Python ValueError with a short code.
func errValue(code string) error { return pyrt.NewErr("ValueError", "%s", code) }

func dumpsList(items []string) string {
	if items == nil {
		items = []string{}
	}
	return pyjson.MustDumps(items, pyjson.Options{})
}

func memberMemoryEdit(chatName, wxid, action, text, kind string, index int, haveIndex bool) error {
	chat := pystr.Strip(chatName)
	wxid = pystr.Strip(wxid)
	if chat == "" || wxid == "" || strings.HasPrefix(chat, "private:") {
		return errors.New("exact group and member required")
	}
	lock := _recent_context_chat_lock(chat)
	lock.Lock()
	defer lock.Unlock()
	return stateTx(func(tx dbq) error {
		var r0, r1, r2 sql.NullString
		err := tx.QueryRow("SELECT recent_json, facts_json, pinned_json FROM v317_user_memory WHERE chat=? AND sender_wxid=?", chat, wxid).Scan(&r0, &r1, &r2)
		found := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if action == "clear" {
			_, err := tx.Exec("DELETE FROM v317_user_memory WHERE chat=? AND sender_wxid=?", chat, wxid)
			return err
		}
		t := pyrt.Now()
		facts := []string{}
		pinned := []string{}
		if found {
			facts = _v317_parse_list(r1.String)
			pinned = _v317_parse_list(r2.String)
		}
		switch action {
		case "pin_add":
			value := _v317_clean_text(text, _V317_FACT_MAX_CHARS)
			if value == "" {
				return errValue("empty")
			}
			if _v317_is_sensitive_text(value) {
				return errValue("sensitive")
			}
			pinned = removeFirst(pinned, value)
			if len(pinned) >= _V3171_PINNED_MAX {
				return errValue("full")
			}
			pinned = append(pinned, value)
		case "delete":
			var target *[]string
			if kind == "pinned" {
				target = &pinned
			} else if kind == "fact" {
				target = &facts
			}
			if target == nil || !haveIndex || index < 0 || index >= len(*target) {
				return errValue("index")
			}
			*target = append((*target)[:index], (*target)[index+1:]...)
		default:
			return pyrt.NewErr("RuntimeError", "unsupported member memory action %s", pyrt.Repr(action))
		}
		if !found {
			_, err = tx.Exec("INSERT INTO v317_user_memory (chat, sender_wxid, recent_json, facts_json, pinned_json, "+
				"message_count, first_seen, updated_at) VALUES (?, ?, '[]', '[]', ?, 0, ?, ?)",
				chat, wxid, dumpsList(pinned), t, t)
		} else {
			_, err = tx.Exec("UPDATE v317_user_memory SET facts_json=?, pinned_json=?, updated_at=? WHERE chat=? AND sender_wxid=?",
				dumpsList(facts), dumpsList(pinned), t, chat, wxid)
		}
		return err
	})
}

func removeFirst(items []string, value string) []string {
	for i, it := range items {
		if it == value {
			return append(items[:i:i], items[i+1:]...)
		}
	}
	return items
}

func containsString(items []string, v string) bool {
	for _, it := range items {
		if it == v {
			return true
		}
	}
	return false
}

// GroupMemoryMessage is one message of a group-memory episode.
type GroupMemoryMessage struct {
	Sender string
	Text   string
}

// GroupMemory is one v3.40 group-memory item.
type GroupMemory struct {
	ID        string
	At        float64
	Anchor    string
	Messages  []GroupMemoryMessage
	Manual    bool
	HasManual bool
	// v3.214: who wrote the title (the triggering message's sender id; empty
	// in snapshots stored before this was kept) and whether a withdrawal
	// left the title's author in doubt, so it must not be shown.
	AnchorSender string
	TitleHidden  bool
}

func (m GroupMemory) object() *pyjson.Object {
	msgs := make([]any, len(m.Messages))
	for i, x := range m.Messages {
		msgs[i] = pyjson.NewObject().Set("sender", x.Sender).Set("text", x.Text)
	}
	o := pyjson.NewObject().Set("id", m.ID).Set("at", pyjson.Float(m.At)).Set("anchor", m.Anchor).Set("messages", msgs)
	if m.HasManual {
		o.Set("manual", m.Manual)
	}
	if m.AnchorSender != "" {
		o.Set("anchor_sender", m.AnchorSender)
	}
	if m.TitleHidden {
		o.Set("title_hidden", true)
	}
	return o
}

func dumpsMemories(items []GroupMemory) string {
	list := make([]any, len(items))
	for i, m := range items {
		list[i] = m.object()
	}
	return pyjson.MustDumps(list, pyjson.Options{})
}

func groupMemorySnapshot(chatName string) ([]GroupMemory, error) {
	chat := pystr.Strip(chatName)
	db, err := stateRead()
	if err != nil {
		return nil, err
	}
	var raw sql.NullString
	err = db.QueryRow("SELECT memories_json FROM v340_group_memory WHERE chat=?", chat).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return []GroupMemory{}, nil
	}
	if err != nil {
		return nil, err
	}
	return _v340_parse_memories(raw.String), nil
}

func groupMemoryEdit(chatName, action, text, memoryID string) error {
	chat := pystr.Strip(chatName)
	if chat == "" || strings.HasPrefix(chat, "private:") {
		return errors.New("exact group required")
	}
	lock := _recent_context_chat_lock(chat)
	lock.Lock()
	defer lock.Unlock()
	return stateTx(func(tx dbq) error {
		var raw sql.NullString
		var cnt sql.NullInt64
		err := tx.QueryRow("SELECT memories_json, memory_count FROM v340_group_memory WHERE chat=?", chat).Scan(&raw, &cnt)
		var memories []GroupMemory
		count := int64(0)
		if err == nil {
			memories = _v340_parse_memories(raw.String)
			count = cnt.Int64
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		t := pyrt.Now()
		switch action {
		case "add":
			value := _v317_clean_text(text, _V340_MESSAGE_MAX_CHARS)
			if value == "" {
				return errValue("empty")
			}
			if _v317_is_sensitive_text(value) {
				return errValue("sensitive")
			}
			manual := 0
			for _, m := range memories {
				if m.Manual {
					if m.Anchor == value {
						return errValue("duplicate")
					}
					manual++
				}
			}
			if manual >= _V3171_MANUAL_GROUP_MAX {
				return errValue("full")
			}
			memories = append(memories, GroupMemory{
				ID:       "manual-" + pyrt.Sha256hex(chat + "\x00" + value + "\x00" + pyjson.FloatRepr(t))[:16],
				At:       t,
				Anchor:   value,
				Messages: []GroupMemoryMessage{{Sender: _V3171_GROUP_SETTING_SENDER, Text: value}},
				Manual:   true, HasManual: true,
			})
			count++
		case "delete":
			var kept []GroupMemory
			for _, m := range memories {
				if m.ID != memoryID {
					kept = append(kept, m)
				}
			}
			if memoryID == "" || len(kept) == len(memories) {
				return errValue("missing")
			}
			memories = kept
		default:
			return pyrt.NewErr("RuntimeError", "unsupported group memory action %s", pyrt.Repr(action))
		}
		_, err = tx.Exec("INSERT INTO v340_group_memory (chat, memories_json, memory_count, updated_at) VALUES (?, ?, ?, ?) "+
			"ON CONFLICT(chat) DO UPDATE SET memories_json=excluded.memories_json,memory_count=excluded.memory_count,updated_at=excluded.updated_at",
			chat, dumpsMemories(memories), count, t)
		return err
	})
}
