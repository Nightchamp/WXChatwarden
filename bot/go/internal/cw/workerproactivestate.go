// Proactive turns: persistent per-group state, cooldowns and send reservations (worker_proactive.py).
package cw

import (
	"context"
	"database/sql"
	"fmt"
	"math"

	"wxchatwarden/bot/internal/pyrt"
)

// ------------------------------------------------------------ v3.9.2 state

func (w *GroupWorker) v392Conn(fn func(ctx context.Context, c *sql.Conn) error) error {
	db, err := pyrt.OpenSQLiteBusy(w.proactive.stateDB, 20000)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, "PRAGMA busy_timeout=20000"); err != nil {
		return err
	}
	return fn(ctx, c)
}

// v392Tx runs fn inside BEGIN IMMEDIATE; fn returns commit=false to roll back.
func (w *GroupWorker) v392Tx(fn func(ctx context.Context, c *sql.Conn) (bool, error)) error {
	return w.v392Conn(func(ctx context.Context, c *sql.Conn) error {
		if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			return err
		}
		commit, err := fn(ctx, c)
		if err != nil || !commit {
			c.ExecContext(ctx, "ROLLBACK")
			return err
		}
		_, err = c.ExecContext(ctx, "COMMIT")
		return err
	})
}

func (w *GroupWorker) v392InitStateDB() error {
	return w.v392Conn(func(ctx context.Context, c *sql.Conn) error {
		if _, err := c.ExecContext(ctx, `
                CREATE TABLE IF NOT EXISTS
                v392_proactive_state (
                    chat_name TEXT PRIMARY KEY,
                    day_key TEXT NOT NULL,
                    send_count INTEGER NOT NULL,
                    last_sent_at REAL NOT NULL,
                    last_proactive_sent_at REAL NOT NULL DEFAULT 0,
                    updated_at REAL NOT NULL
                )
                `); err != nil {
			return err
		}
		rows, err := c.QueryContext(ctx, "PRAGMA table_info(v392_proactive_state)")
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
			if err := rows.Scan(ptrs...); err != nil {
				rows.Close()
				return err
			}
			if pyrt.PyStr(bodyStr(vals[1])) == "last_proactive_sent_at" {
				has = true
			}
		}
		rows.Close()
		if !has {
			_, err = c.ExecContext(ctx, "ALTER TABLE v392_proactive_state ADD COLUMN last_proactive_sent_at REAL NOT NULL DEFAULT 0")
		}
		return err
	})
}

func bodyStr(v any) string {
	switch x := v.(type) {
	case []byte:
		return string(x)
	case string:
		return x
	case nil:
		return ""
	default:
		return fmt.Sprint(x)
	}
}

func (w *GroupWorker) v392NoteAnyBotSend(sentAt float64) error {
	if !w.proactive.stateReady || !w.proactive.enabled.Load() {
		return nil
	}
	if sentAt == 0 {
		sentAt = pyrt.Now()
	}
	today := v392DayKey(sentAt)
	return w.v392Conn(func(ctx context.Context, c *sql.Conn) error {
		_, err := c.ExecContext(ctx, "INSERT INTO v392_proactive_state "+
			"(chat_name, day_key, send_count, last_sent_at, updated_at) "+
			"VALUES (?, ?, 0, ?, ?) "+
			"ON CONFLICT(chat_name) DO UPDATE SET "+
			"last_sent_at=CASE "+
			"WHEN excluded.last_sent_at > v392_proactive_state.last_sent_at "+
			"THEN excluded.last_sent_at ELSE v392_proactive_state.last_sent_at END, "+
			"updated_at=CASE "+
			"WHEN excluded.updated_at > v392_proactive_state.updated_at "+
			"THEN excluded.updated_at ELSE v392_proactive_state.updated_at END",
			w.chatName, today, sentAt, sentAt)
		return err
	})
}

// v39NoteBotSent resets the proactive cooldown after any confirmed send.
func (w *GroupWorker) v39NoteBotSent() { w.v39NoteBotSentAt(pyrt.Monotonic(), 0, true) }

func (w *GroupWorker) v39NoteBotSentAt(sentMono, sentAt float64, persist bool) {
	p := &w.proactive
	p.sentMu.Lock()
	p.lastBotSentMono = sentMono
	p.sentMu.Unlock()
	if !persist {
		return
	}
	if err := w.v392NoteAnyBotSend(sentAt); err != nil {
		pyrt.Log(fmt.Sprintf("[v3.78-proactive-cooldown] group=%s any_bot_send_persist_failed=yes error=%s: %s", pyrt.Repr(w.chatName), pyrt.ErrName(err), err.Error()))
	}
}

func v392DayKey(epoch float64) string { return localStamp(epoch, "2006-01-02") }

type v392Row struct {
	dayKey                                 string
	sendCount                              int64
	lastSent, lastProactiveSent, updatedAt float64
}

func scanV392Row(row *sql.Row) (*v392Row, error) {
	var day sql.NullString
	var count sql.NullInt64
	var a, b, u sql.NullFloat64
	if err := row.Scan(&day, &count, &a, &b, &u); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &v392Row{day.String, count.Int64, a.Float64, b.Float64, u.Float64}, nil
}

type v392State struct {
	raw                       *v392Row
	dayKey                    string
	sendCount                 int64
	lastSentAt, lastProactive float64
}

func (w *GroupWorker) v392ReadState() (*v392State, error) {
	if !w.proactive.stateReady {
		return nil, pyrt.NewErr("RuntimeError", "proactive state DB unavailable")
	}
	var row *v392Row
	latest := 0.0
	err := w.v392Conn(func(ctx context.Context, c *sql.Conn) error {
		var err error
		row, err = scanV392Row(c.QueryRowContext(ctx, "SELECT day_key, send_count, last_sent_at, last_proactive_sent_at, updated_at "+
			"FROM v392_proactive_state WHERE chat_name=?", w.chatName))
		if err != nil {
			return err
		}
		var m sql.NullFloat64
		if c.QueryRowContext(ctx, "SELECT MAX(created_at) FROM group_messages WHERE chat=? AND sender_id='bot'", w.chatName).Scan(&m) == nil {
			latest = m.Float64
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	today := v392DayKey(pyrt.Now())
	if row == nil {
		return &v392State{dayKey: today, lastSentAt: latest}, nil
	}
	count := row.sendCount
	if row.dayKey != today {
		count = 0
	}
	return &v392State{raw: row, dayKey: today, sendCount: count, lastSentAt: math.Max(row.lastSent, latest), lastProactive: row.lastProactiveSent}, nil
}

type gateMeta struct {
	botGap, proactiveGap float64
	sendCount            int64
}

func (w *GroupWorker) v392SendGate(nowMono float64) (bool, string, gateMeta, error) {
	p := &w.proactive
	if !p.enabled.Load() {
		return false, "disabled", gateMeta{}, nil
	}
	p.sentMu.Lock()
	lastBot, lastPro := p.lastBotSentMono, p.lastProactiveSentMono
	p.sentMu.Unlock()
	if lastBot > 0 && nowMono-lastBot < p.anyBotCooldown {
		return false, "bot-cooldown", gateMeta{botGap: pyrt.MaxF(0, nowMono-lastBot)}, nil
	}
	if lastPro > 0 && nowMono-lastPro < p.sendCooldown {
		return false, "send-cooldown", gateMeta{proactiveGap: pyrt.MaxF(0, nowMono-lastPro)}, nil
	}
	st, err := w.v392ReadState()
	if err != nil {
		return false, "", gateMeta{}, err
	}
	meta := gateMeta{sendCount: st.sendCount}
	if st.lastSentAt != 0 {
		if gap := pyrt.MaxF(0, pyrt.Now()-st.lastSentAt); gap < p.anyBotCooldown {
			meta.botGap = gap
			return false, "bot-cooldown", meta, nil
		}
	}
	if st.lastProactive != 0 {
		if gap := pyrt.MaxF(0, pyrt.Now()-st.lastProactive); gap < p.sendCooldown {
			meta.proactiveGap = gap
			return false, "send-cooldown", meta, nil
		}
	}
	if p.dailyCap > 0 && st.sendCount >= int64(p.dailyCap) {
		return false, "daily-cap", meta, nil
	}
	return true, "ok", meta, nil
}

type v392Reservation struct {
	previous   *v392Row
	reservedAt float64
	dayKey     string
	sendCount  int64
}

func (w *GroupWorker) v392ReserveSend() (*v392Reservation, string, error) {
	p := &w.proactive
	nowEpoch := pyrt.Now()
	today := v392DayKey(nowEpoch)
	var res *v392Reservation
	reason := ""
	err := w.v392Tx(func(ctx context.Context, c *sql.Conn) (bool, error) {
		row, err := scanV392Row(c.QueryRowContext(ctx, "SELECT day_key, send_count, last_sent_at, last_proactive_sent_at, updated_at "+
			"FROM v392_proactive_state WHERE chat_name=?", w.chatName))
		if err != nil {
			return false, err
		}
		var dayCount int64
		lastSent, lastPro := 0.0, 0.0
		if row != nil {
			if row.dayKey == today {
				dayCount = row.sendCount
			}
			lastSent, lastPro = row.lastSent, row.lastProactiveSent
		}
		if lastSent != 0 && nowEpoch-lastSent < p.anyBotCooldown {
			reason = "bot-cooldown"
			return false, nil
		}
		if lastPro != 0 && nowEpoch-lastPro < p.sendCooldown {
			reason = "send-cooldown"
			return false, nil
		}
		if p.dailyCap > 0 && dayCount >= int64(p.dailyCap) {
			reason = "daily-cap"
			return false, nil
		}
		newCount := dayCount + 1
		if _, err := c.ExecContext(ctx, "INSERT INTO v392_proactive_state "+
			"(chat_name, day_key, send_count, last_sent_at, updated_at) "+
			"VALUES (?, ?, ?, ?, ?) "+
			"ON CONFLICT(chat_name) DO UPDATE SET "+
			"day_key=excluded.day_key, send_count=excluded.send_count, "+
			"last_sent_at=excluded.last_sent_at, updated_at=excluded.updated_at",
			w.chatName, today, newCount, lastSent, nowEpoch); err != nil {
			return false, err
		}
		res = &v392Reservation{previous: row, reservedAt: nowEpoch, dayKey: today, sendCount: newCount}
		reason = "ok"
		return true, nil
	})
	if err != nil {
		return nil, "", err
	}
	return res, reason, nil
}

func (w *GroupWorker) v392ConfirmSend(res *v392Reservation, sentAt float64) error {
	if res == nil {
		return pyrt.NewErr("RuntimeError", "proactive send confirmation requires reservation")
	}
	if sentAt == 0 {
		sentAt = pyrt.Now()
	}
	return w.v392Tx(func(ctx context.Context, c *sql.Conn) (bool, error) {
		var day sql.NullString
		var count sql.NullInt64
		err := c.QueryRowContext(ctx, "SELECT day_key, send_count FROM v392_proactive_state WHERE chat_name=?", w.chatName).Scan(&day, &count)
		if err == sql.ErrNoRows {
			return false, pyrt.NewErr("RuntimeError", "proactive send reservation disappeared before confirmation")
		}
		if err != nil {
			return false, err
		}
		if day.String != res.dayKey || count.Int64 != res.sendCount {
			return false, pyrt.NewErr("RuntimeError", "proactive send reservation changed before confirmation")
		}
		_, err = c.ExecContext(ctx, "UPDATE v392_proactive_state SET last_sent_at=?, last_proactive_sent_at=?, updated_at=? WHERE chat_name=?",
			sentAt, sentAt, sentAt, w.chatName)
		return err == nil, err
	})
}

func (w *GroupWorker) v392RollbackReservation(res *v392Reservation) error {
	if res == nil {
		return nil
	}
	return w.v392Tx(func(ctx context.Context, c *sql.Conn) (bool, error) {
		var day sql.NullString
		var count sql.NullInt64
		var last sql.NullFloat64
		err := c.QueryRowContext(ctx, "SELECT day_key, send_count, last_sent_at FROM v392_proactive_state WHERE chat_name=?", w.chatName).Scan(&day, &count, &last)
		if err == sql.ErrNoRows {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if math.Abs(last.Float64-res.reservedAt) > 0.001 {
			return false, nil // another send advanced the state; never roll it back
		}
		if res.previous == nil {
			_, err = c.ExecContext(ctx, "DELETE FROM v392_proactive_state WHERE chat_name=?", w.chatName)
		} else {
			pr := res.previous
			_, err = c.ExecContext(ctx, "UPDATE v392_proactive_state SET day_key=?, send_count=?, last_sent_at=?, last_proactive_sent_at=?, updated_at=? WHERE chat_name=?",
				pr.dayKey, pr.sendCount, pr.lastSent, pr.lastProactiveSent, pyrt.Now(), w.chatName)
		}
		return err == nil, err
	})
}

// ------------------------------------------------------------ timer fire

func lastLocalID(humans []proactiveHuman, visuals []proactiveVisual) int64 {
	var a, b int64
	if len(humans) > 0 {
		a = humans[len(humans)-1].localID
	}
	if len(visuals) > 0 {
		b = visuals[len(visuals)-1].localID
	}
	return max(a, b)
}
