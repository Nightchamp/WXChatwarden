// Long-term memory: backfill from raw history and migration (chat_memory.py).
package cw

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pystr"
)

func v317RawWechatBackfillDone() bool {
	db, err := stateRead()
	if err != nil {
		return false
	}
	var v sql.NullString
	return db.QueryRow("SELECT value FROM v317_user_memory_meta WHERE key=?", "raw-wechat-backfill-v2").Scan(&v) == nil
}

// BackfillStats is v317_replace_group_memory_from_events's result.
type BackfillStats struct {
	Scanned, Remembered, Users int
	Oldest, Newest             float64
}

func v317ReplaceGroupMemoryFromEvents(chatName string, events []*store.Event) (BackfillStats, error) {
	chat := pystr.Strip(chatName)
	var st BackfillStats
	if chat == "" {
		return st, errValue("v3.17 raw backfill requires a chat name")
	}
	users := map[string]bool{}
	err := stateTx(func(tx dbq) error {
		rows, err := tx.Query("SELECT sender_wxid, pinned_json, first_seen FROM v317_user_memory WHERE chat=? AND pinned_json != '[]'", chat)
		if err != nil {
			return err
		}
		type pinnedRow struct {
			wxid, pinned string
			first        sql.NullFloat64
		}
		var pinnedRows []pinnedRow
		for rows.Next() {
			var p pinnedRow
			var w, pj sql.NullString
			if err := rows.Scan(&w, &pj, &p.first); err != nil {
				rows.Close()
				return err
			}
			p.wxid, p.pinned = w.String, pj.String
			pinnedRows = append(pinnedRows, p)
		}
		rows.Close()
		if _, err := tx.Exec("DELETE FROM v317_user_memory WHERE chat=?", chat); err != nil {
			return err
		}
		for _, p := range pinnedRows {
			first := pyrt.Now()
			if p.first.Valid && p.first.Float64 != 0 {
				first = p.first.Float64
			}
			if _, err := tx.Exec("INSERT INTO v317_user_memory (chat, sender_wxid, recent_json, facts_json, pinned_json, "+
				"message_count, first_seen, updated_at) VALUES (?, ?, '[]', '[]', ?, 0, ?, ?)",
				chat, p.wxid, p.pinned, first, pyrt.Now()); err != nil {
				return err
			}
		}
		for _, ev := range events {
			if ev == nil {
				continue
			}
			st.Scanned++
			ts := float64(ev.Timestamp)
			if ts > 0 {
				if st.Oldest <= 0 || ts < st.Oldest {
					st.Oldest = ts
				}
				st.Newest = pyrt.MaxF(st.Newest, ts)
			}
			sender := pystr.Strip(ev.SenderUsername)
			ok, err := _v317_remember_in_conn(tx, chat, sender, ev.Text, ts)
			if err != nil {
				return err
			}
			if ok {
				st.Remembered++
				if w := _v317_sender_wxid(sender); w != "" {
					users[w] = true
				}
			}
		}
		return nil
	})
	st.Users = len(users)
	return st, err
}

func v317FinishRawWechatBackfill(stats map[string]BackfillStats) error {
	obj := pyjson.NewObject()
	for _, chat := range pyrt.SortedKeys(stats) {
		s := stats[chat]
		obj.Set(chat, pyjson.NewObject().
			Set("scanned", s.Scanned).Set("remembered", s.Remembered).Set("users", s.Users).
			Set("oldest", pyjson.Float(s.Oldest)).Set("newest", pyjson.Float(s.Newest)))
	}
	value := pyjson.MustDumps(obj, pyjson.Options{SortKeys: true})
	return stateTx(func(tx dbq) error {
		_, err := tx.Exec("INSERT OR REPLACE INTO v317_user_memory_meta (key, value, updated_at) VALUES (?, ?, ?)", "raw-wechat-backfill-v2", value, pyrt.Now())
		return err
	})
}

func _v340_backfill_if_needed(q dbq, groups []pyrt.GroupCfg) (bool, map[string][3]int, error) {
	var marker sql.NullString
	err := q.QueryRow("SELECT value FROM v340_group_memory_meta WHERE key=?", "local-group-backfill-v1").Scan(&marker)
	if err == nil {
		return false, nil, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, nil, err
	}
	var names []string
	for _, g := range groups {
		if g == nil {
			continue
		}
		name := pystr.Strip(pyrt.CfgString(g, "name"))
		if name != "" && !strings.HasPrefix(name, "private:") && !containsString(names, name) {
			names = append(names, name)
		}
	}
	stats := map[string][3]int{}
	statsObj := pyjson.NewObject()
	// v3.214, whatever the setting: lines of members who opted out or asked to
	// forget them are not snapshotted (loaded before any result set).
	priv, err := v3214Privacy(q)
	if err != nil {
		return false, nil, err
	}
	for _, chat := range names {
		rows, err := q.Query("SELECT sender_id, content, created_at FROM group_messages WHERE chat=? ORDER BY id", chat)
		if err != nil {
			return false, nil, err
		}
		type row struct {
			sender, content string
			created         float64
		}
		var all []row
		for rows.Next() {
			var s, c sql.NullString
			var cr sql.NullFloat64
			if err := rows.Scan(&s, &c, &cr); err != nil {
				rows.Close()
				return false, nil, err
			}
			all = append(all, row{s.String, c.String, cr.Float64})
		}
		rows.Close()
		var rolling []GroupMemoryMessage
		var memories []GroupMemory
		candidates := 0
		for _, r := range all {
			sender := pystr.Strip(r.sender)
			if priv.Hidden(_v317_sender_wxid(sender), r.content, r.created) {
				continue
			}
			text := _v317_clean_text(r.content, _V340_MESSAGE_MAX_CHARS)
			if text != "" && !_v317_is_sensitive_text(text) {
				rolling = append(rolling, GroupMemoryMessage{Sender: pyrt.OrStr(sender, "unknown"), Text: text, At: r.created})
				if len(rolling) > _V340_EPISODE_MESSAGES {
					rolling = rolling[len(rolling)-_V340_EPISODE_MESSAGES:]
				}
			}
			if _v317_sender_wxid(sender) != "" && _v340_group_memory_candidate(r.content) {
				anchor := _v317_clean_text(r.content, _V340_ANCHOR_MAX_CHARS)
				if strings.Contains(anchor, "↳ 回复") {
					anchor = pystr.Strip(strings.SplitN(anchor, "↳ 回复", 2)[0])
				}
				created := r.created
				item := _v340_item_from_messages(rolling, anchor, created)
				if item != nil {
					item.AnchorSender = sender // v3.214: the title's author
				}
				if created == 0 && item != nil {
					// float(created_at or 0.0) -> 0.0 -> "time.time()" inside
					// _v340_item_from_messages, matching Python.
				}
				if item != nil {
					var kept []GroupMemory
					for _, m := range memories {
						if m.ID != item.ID {
							kept = append(kept, m)
						}
					}
					memories = append(kept, *item)
					if len(memories) > _V340_MEMORY_MAX {
						memories = memories[len(memories)-_V340_MEMORY_MAX:]
					}
					candidates++
				}
			}
		}
		if len(memories) > 0 {
			if _, err := q.Exec("INSERT INTO v340_group_memory (chat, memories_json, memory_count, updated_at) VALUES (?, ?, ?, ?) "+
				"ON CONFLICT(chat) DO UPDATE SET memories_json=excluded.memories_json,memory_count=excluded.memory_count,updated_at=excluded.updated_at",
				chat, dumpsMemories(memories), candidates, pyrt.Now()); err != nil {
				return false, nil, err
			}
		}
		stats[chat] = [3]int{len(all), len(memories), candidates}
		statsObj.Set(chat, pyjson.NewObject().Set("scanned", len(all)).Set("memories", len(memories)).Set("candidates", candidates))
	}
	value := pyjson.MustDumps(statsObj, pyjson.Options{SortKeys: true})
	_, err = q.Exec("INSERT OR REPLACE INTO v340_group_memory_meta (key, value, updated_at) VALUES (?, ?, ?)", "local-group-backfill-v1", value, pyrt.Now())
	return true, stats, err
}

// migrateHistory is core.migrate_history.
func migrateHistory(groups []pyrt.GroupCfg) error {
	var backfilled, groupBackfilled bool
	var messages, users int
	var groupStats map[string][3]int
	err := stateTx(func(tx dbq) error {
		var err error
		backfilled, messages, users, err = _v317_backfill_if_needed(tx)
		if err != nil {
			return err
		}
		groupBackfilled, groupStats, err = _v340_backfill_if_needed(tx, groups)
		return err
	})
	if err != nil {
		return err
	}
	if backfilled {
		pyrt.Log("[v3.17-user-memory] " +
			fmt.Sprintf("backfill=yes messages=%d users=%d ", messages, users) +
			"scope=per-chat-sender")
	}
	if groupBackfilled {
		scanned, mems := 0, 0
		for _, s := range groupStats {
			scanned += s[0]
			mems += s[1]
		}
		pyrt.Log("[v3.40-group-memory] backfill=yes " +
			fmt.Sprintf("groups=%d scanned=%d memories=%d ", len(groupStats), scanned, mems) +
			"source=group_messages")
	}
	return nil
}
