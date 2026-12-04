// Port of bot/chatwarden/reply_dispatch.py and bot/chatwarden/state.py.
package cw

import (
	"database/sql"
	"errors"
	"fmt"
	"sync"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

// ReplyJob is one immutable provider/send job owned by a ReplyDispatcher.
// Run receives the "still current" guard.
type ReplyJob struct {
	Lane      string
	SenderKey string
	LocalID   int64
	Run       func(isCurrent func() bool)
	Cleanup   func()
	QueuedAt  float64
}

// ReplyDispatcher is a bounded per-group scheduler with lane and sender
// isolation (see reply_dispatch.py for the invariants).
type ReplyDispatcher struct {
	Name               string
	MaxOutstanding     int
	LaneLimits         map[string]int
	LaneMaxOutstanding map[string]int

	mu            sync.Mutex
	cond          *sync.Cond
	pending       []*ReplyJob
	activeSenders map[string]bool
	activeLanes   map[string]int
	stopped       bool
	generation    int64
	logger        func(string)
}

func NewReplyDispatcher(name string, maxOutstanding int, laneLimits, laneMax map[string]int, logger func(string)) (*ReplyDispatcher, error) {
	if name == "" {
		name = "reply-dispatch"
	}
	if len(laneLimits) == 0 { // Python: lane_limits or {...}
		laneLimits = map[string]int{"text": 1, "vision": 1}
	}
	d := &ReplyDispatcher{
		Name:               name,
		MaxOutstanding:     pyrt.MaxI(1, maxOutstanding),
		LaneLimits:         map[string]int{},
		LaneMaxOutstanding: map[string]int{},
		activeSenders:      map[string]bool{},
		activeLanes:        map[string]int{},
		logger:             logger,
	}
	for lane, limit := range laneLimits {
		d.LaneLimits[lane] = pyrt.MaxI(1, limit)
	}
	if len(d.LaneLimits) == 0 {
		return nil, pyrt.NewErr("ValueError", "ReplyDispatcher requires at least one lane")
	}
	for lane := range d.LaneLimits {
		v, ok := laneMax[lane]
		if !ok {
			v = d.MaxOutstanding
		}
		d.LaneMaxOutstanding[lane] = pyrt.MaxI(d.LaneLimits[lane], v)
		d.activeLanes[lane] = 0
	}
	d.cond = sync.NewCond(&d.mu)
	workers := 0
	for _, n := range d.LaneLimits {
		workers += n
	}
	for i := 0; i < workers; i++ {
		go d.run()
	}
	return d, nil
}

func (d *ReplyDispatcher) log(message string) {
	if d.logger == nil {
		return
	}
	defer func() { recover() }()
	d.logger(message)
}

func (d *ReplyDispatcher) outstandingLocked() int {
	n := len(d.pending)
	for _, v := range d.activeLanes {
		n += v
	}
	return n
}

func (d *ReplyDispatcher) laneOutstandingLocked(lane string) int {
	n := d.activeLanes[lane]
	for _, j := range d.pending {
		if j.Lane == lane {
			n++
		}
	}
	return n
}

// Submit queues a job; false means it was refused (stopped or full).
func (d *ReplyDispatcher) Submit(job *ReplyJob) (bool, error) {
	if _, ok := d.LaneLimits[job.Lane]; !ok {
		return false, pyrt.NewErr("ValueError", "unsupported reply lane: %s", pyrt.Repr(job.Lane))
	}
	if pystr.Strip(job.SenderKey) == "" {
		return false, pyrt.NewErr("ValueError", "ReplyJob sender_key must be non-empty")
	}
	if job.Cleanup == nil {
		job.Cleanup = func() {}
	}
	if job.QueuedAt == 0 {
		job.QueuedAt = pyrt.Monotonic()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped || d.outstandingLocked() >= d.MaxOutstanding ||
		d.laneOutstandingLocked(job.Lane) >= d.LaneMaxOutstanding[job.Lane] {
		return false, nil
	}
	d.pending = append(d.pending, job)
	d.cond.Broadcast()
	return true, nil
}

func (d *ReplyDispatcher) Stop() {
	d.mu.Lock()
	if d.stopped {
		d.mu.Unlock()
		return
	}
	d.stopped = true
	d.generation++
	dropped := d.pending
	d.pending = nil
	d.cond.Broadcast()
	d.mu.Unlock()
	for _, job := range dropped {
		d.cleanup(job)
	}
}

func (d *ReplyDispatcher) takeRunnableLocked() (*ReplyJob, int64) {
	for i, job := range d.pending {
		if d.activeSenders[job.SenderKey] || d.activeLanes[job.Lane] >= d.LaneLimits[job.Lane] {
			continue
		}
		d.pending = append(d.pending[:i:i], d.pending[i+1:]...)
		d.activeSenders[job.SenderKey] = true
		d.activeLanes[job.Lane]++
		return job, d.generation
	}
	return nil, 0
}

func (d *ReplyDispatcher) isCurrent(generation int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.stopped && generation == d.generation
}

func (d *ReplyDispatcher) cleanup(job *ReplyJob) {
	defer func() {
		if r := recover(); r != nil {
			err := pyrt.PanicErr(r)
			d.log(fmt.Sprintf("[v3.35-reply-dispatch] name=%s local_id=%d cleanup_error=%s: %s", pyrt.Repr(d.Name), job.LocalID, pyrt.ErrName(err), err.Error()))
		}
	}()
	job.Cleanup()
}

func (d *ReplyDispatcher) run() {
	for {
		d.mu.Lock()
		var job *ReplyJob
		var generation int64
		for job == nil {
			if d.stopped && len(d.pending) == 0 {
				d.mu.Unlock()
				return
			}
			job, generation = d.takeRunnableLocked()
			if job == nil {
				d.cond.Wait()
			}
		}
		d.mu.Unlock()
		wait := pyrt.MaxF(0, pyrt.Monotonic()-job.QueuedAt)
		d.log(fmt.Sprintf("[v3.35-reply-dispatch] name=%s local_id=%d lane=%s job_wait=%.2fs started=yes",
			pyrt.Repr(d.Name), job.LocalID, job.Lane, wait))
		func() {
			defer func() {
				if r := recover(); r != nil {
					err := pyrt.PanicErr(r)
					d.log(fmt.Sprintf("[v3.35-reply-dispatch] name=%s local_id=%d lane=%s uncaught=%s: %s",
						pyrt.Repr(d.Name), job.LocalID, job.Lane, pyrt.ErrName(err), err.Error()))
				}
				d.cleanup(job)
				d.mu.Lock()
				delete(d.activeSenders, job.SenderKey)
				d.activeLanes[job.Lane]--
				d.cond.Broadcast()
				d.mu.Unlock()
			}()
			job.Run(func() bool { return d.isCurrent(generation) })
		}()
	}
}

// ------------------------------------------------------------- StateStore

// StateStore is state.StateStore (checkpoints and the seen-chatroom list).
type StateStore struct {
	Path string
	mu   sync.Mutex
	db   *sql.DB
}

func NewStateStore(path string) (*StateStore, error) {
	if path == "" {
		path = "/var/lib/chatwarden/bot.sqlite3"
	}
	db, err := sql.Open("sqlite", pyrt.SqliteDSN(path, 20000, false))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &StateStore{Path: path, db: db}
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS
                    v3_group_checkpoint (
                        chat_name TEXT PRIMARY KEY,
                        chat_username TEXT NOT NULL,
                        table_name TEXT NOT NULL,
                        last_local_id INTEGER NOT NULL,
                        updated_at REAL NOT NULL
                    )`,
		`CREATE TABLE IF NOT EXISTS
                    v3_seen_chatroom (
                        chat_username TEXT PRIMARY KEY,
                        last_name TEXT NOT NULL,
                        first_seen_at REAL NOT NULL,
                        last_seen_at REAL NOT NULL
                    )`,
		`CREATE TABLE IF NOT EXISTS
                    v3_runtime_meta (
                        key TEXT PRIMARY KEY,
                        value TEXT NOT NULL,
                        updated_at REAL NOT NULL
                    )`,
	} {
		if _, err := db.Exec(q); err != nil {
			db.Close()
			return nil, err
		}
	}
	return s, nil
}

func (s *StateStore) SeenChatrooms() (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query("SELECT chat_username, last_name FROM v3_seen_chatroom")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var u, n sql.NullString
		if err := rows.Scan(&u, &n); err != nil {
			return nil, err
		}
		if pystr.Strip(u.String) != "" {
			out[u.String] = n.String
		}
	}
	return out, rows.Err()
}

func (s *StateStore) RememberChatrooms(chatrooms map[string]string) (int, error) {
	clean := map[string]string{}
	var order []string
	for u, n := range chatrooms {
		u = pystr.Strip(u)
		if u == "" {
			continue
		}
		if _, seen := clean[u]; !seen {
			order = append(order, u)
		}
		clean[u] = pystr.Strip(n)
	}
	if len(clean) == 0 {
		return 0, nil
	}
	t := pyrt.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	for _, u := range order {
		if _, err := tx.Exec(`INSERT INTO v3_seen_chatroom(chat_username, last_name, first_seen_at, last_seen_at)
                    VALUES (?, ?, ?, ?)
                    ON CONFLICT(chat_username) DO UPDATE SET
                        last_name=excluded.last_name,
                        last_seen_at=excluded.last_seen_at`, u, clean[u], t, t); err != nil {
			tx.Rollback()
			return 0, err
		}
	}
	return len(clean), tx.Commit()
}

func (s *StateStore) AutoGroupRegistryInitialized() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var v sql.NullString
	err := s.db.QueryRow("SELECT value FROM v3_runtime_meta WHERE key='auto_group_registry_initialized'").Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && v.String == "1", err
}

func (s *StateStore) MarkAutoGroupRegistryInitialized() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO v3_runtime_meta(key, value, updated_at)
                    VALUES ('auto_group_registry_initialized', '1', ?)
                    ON CONFLICT(key) DO UPDATE SET
                        value='1',
                        updated_at=excluded.updated_at`, pyrt.Now())
	return err
}

func (s *StateStore) SetCheckpoint(chatName, chatUsername, tableName string, lastLocalID int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO v3_group_checkpoint(chat_name, chat_username, table_name, last_local_id, updated_at)
                    VALUES (?, ?, ?, ?, ?)
                    ON CONFLICT(chat_name) DO UPDATE SET
                        chat_username=excluded.chat_username,
                        table_name=excluded.table_name,
                        last_local_id=excluded.last_local_id,
                        updated_at=excluded.updated_at`, chatName, chatUsername, tableName, lastLocalID, pyrt.Now())
	return err
}

// Checkpoint is one v3_group_checkpoint row.
type Checkpoint struct {
	ChatName, ChatUsername, TableName string
	LastLocalID                       int64
}

func (s *StateStore) GetCheckpoint(chatName string) (*Checkpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var c Checkpoint
	err := s.db.QueryRow("SELECT chat_name, chat_username, table_name, last_local_id FROM v3_group_checkpoint WHERE chat_name=?",
		chatName).Scan(&c.ChatName, &c.ChatUsername, &c.TableName, &c.LastLocalID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *StateStore) DeleteGroup(chatName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec("DELETE FROM v3_group_checkpoint WHERE chat_name=?", chatName)
	return err
}

// Close releases the database handle.
func (s *StateStore) Close() error { return s.db.Close() }
