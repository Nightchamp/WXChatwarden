// Group history: history-only backfill and its dedupe table (history_summary.py).
package cw

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

// BackfillResult is backfill_group_history_events's result.
type BackfillResult struct {
	Scanned, Inserted, Duplicates, BotSkipped int
}

func backfillGroupHistoryEvents(chatName, chatUsername string, events []*store.Event) (BackfillResult, error) {
	chat := pystr.Strip(chatName)
	username := pystr.Strip(chatUsername)
	var res BackfillResult
	if chat == "" || !strings.Contains(username, "@chatroom") {
		return res, errValue("history backfill requires an exact group chatroom identity")
	}
	type prep struct {
		localID int64
		sender  string
		content string
		ts      float64
	}
	var prepared []prep
	bot := pystr.Strip(botWxid())
	for _, ev := range events {
		if ev == nil {
			return res, errValue("history backfill event must be a dict")
		}
		res.Scanned++
		if ev.LocalID <= 0 {
			return res, errValue("history backfill event requires positive local_id")
		}
		sender := pystr.Strip(ev.SenderUsername)
		if sender != "" && bot != "" && sender == bot {
			res.BotSkipped++
			continue
		}
		var content string
		switch {
		case ev.LocalType == 3 || ev.MsgType == "图片":
			content = "[图片]"
		case ev.LocalType == 47:
			content = "[表情]"
		default:
			content = ev.Text
		}
		ts := float64(ev.Timestamp)
		if ts <= 0 {
			return res, errValue(fmt.Sprintf("history backfill event local_id=%d requires original timestamp", ev.LocalID))
		}
		sid := "dbwxid:unknown"
		if sender != "" {
			sid = "dbwxid:" + sender
		}
		prepared = append(prepared, prep{ev.LocalID, sid, content, ts})
	}
	if len(prepared) == 0 {
		return res, nil
	}
	lock := _recent_context_chat_lock(chat)
	lock.Lock()
	defer lock.Unlock()
	// v3.213: with image memory on, image rows are recorded in the same
	// transaction; if that fails, the batch is written again without them.
	base := res
	run := func(withImages bool) (bool, error) {
		res = base
		recorded := false
		err := stateTx(func(tx dbq) error {
			for _, p := range prepared {
				r, err := tx.Exec("INSERT OR IGNORE INTO v395_history_backfill_seen (chat_username, local_id, recorded_at) VALUES (?, ?, ?)", username, p.localID, pyrt.Now())
				if err != nil {
					return err
				}
				if n, _ := r.RowsAffected(); n != 1 {
					res.Duplicates++
					continue
				}
				ins, err := tx.Exec("INSERT INTO group_messages (chat, sender_id, content, created_at) VALUES (?, ?, ?, ?)", chat, p.sender, p.content, p.ts)
				if err != nil {
					return err
				}
				if withImages && p.content == "[图片]" {
					if rowID, err := ins.LastInsertId(); err == nil && rowID > 0 {
						if err := v3213RecordImageRowIn(tx, chat, username, rowID, p.localID, pyrt.Now()); err != nil {
							return err
						}
						recorded = true
					}
				}
				if _, err := _v317_remember_in_conn(tx, chat, p.sender, p.content, p.ts); err != nil {
					return err
				}
				if _, err := _v340_remember_group_in_conn(tx, chat, p.sender, p.content, p.ts); err != nil {
					return err
				}
				res.Inserted++
			}
			return trimGroupMessages(tx, chat)
		})
		return recorded, err
	}
	recorded, err := run(v3213ImageMemoryEnabled())
	var rowErr *v3213RowError
	if errors.As(err, &rowErr) {
		pyrt.Log(fmt.Sprintf("[v3.213-image-note] group=%s backfill row_recorded=no error=%s", pyrt.Repr(chat), pyrt.ErrName(rowErr.err)))
		recorded, err = run(false)
	}
	if err == nil && recorded {
		v3213SchemaCommitted()
		v3213MaybePrune(chat)
	}
	_RECENT_CONTEXT_CACHE_LOCK.Lock()
	delete(_RECENT_CONTEXT_CACHE, chat)
	_RECENT_CONTEXT_CACHE_LOCK.Unlock()
	return res, err
}

// historyBackfillSeenLocalIDs fails closed like Python: a state-DB error is
// returned, not read as "nothing seen".
func historyBackfillSeenLocalIDs(chatUsername string, localIDs []int64) (map[int64]bool, error) {
	username := pystr.Strip(chatUsername)
	uniq := map[int64]bool{}
	for _, v := range localIDs {
		if v > 0 {
			uniq[v] = true
		}
	}
	out := map[int64]bool{}
	if username == "" || len(uniq) == 0 {
		return out, nil
	}
	args := []any{username}
	ids := make([]int64, 0, len(uniq))
	for v := range uniq {
		ids = append(ids, v)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, v := range ids {
		args = append(args, v)
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	db, err := stateRead()
	if err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT local_id FROM v395_history_backfill_seen WHERE chat_username=? AND local_id IN ("+marks+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
