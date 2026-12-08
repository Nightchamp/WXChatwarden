// Memory docs: the rebuild scheduler and its jobs (memory_docs.py).
package cw

import (
	"database/sql"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

func memoryDocFallbackSummary(doc, chatName string) string {
	rendered := memoryDocRenderMemberForChat(doc, chatName)
	var items []string
	for _, l := range strings.Split(rendered, "\n") {
		if strings.HasPrefix(l, "- ") {
			items = append(items, l[2:])
		}
	}
	text := strings.Join(items, "；")
	if pystr.Len(text) > MD_SUMMARY_MAX_CHARS {
		return pystr.Head(text, MD_SUMMARY_MAX_CHARS-1) + "…"
	}
	return text
}

func mdLog(scope, subject, reason string, ok bool, started float64, errText string, nNew, chars int) {
	tag := "group=" + pyrt.Repr(subject)
	if scope == "member" {
		tag = "member_hash=" + pyrt.Sha256hex(subject)[:10]
	}
	mid := "ok=no error=" + errText + " "
	if ok {
		mid = fmt.Sprintf("ok=yes new_lines=%d chars=%d ", nNew, chars)
	}
	pyrt.Log("[v3.172-memory-doc] " + "scope=" + scope + " " + tag + " reason=" + reason + " " + mid +
		fmt.Sprintf("seconds=%.1f", pyrt.Monotonic()-started))
}

// ------------------------------------------------------------------ scheduler

func mdBackoff(entry *MemoryDoc) float64 {
	if entry == nil || entry.FailCount == 0 {
		return 0
	}
	return math.Min(6*3600.0, 600.0*math.Pow(2, float64(entry.FailCount-1)))
}

// MemoryDocJob is one (scope, subject, count) entry of due_jobs.
type MemoryDocJob struct {
	Scope, Subject string
	Count          int
}

func memoryDocDueJobs(nowT float64) ([]MemoryDocJob, error) {
	var chats []string
	for _, g := range mdEnabledGroups() {
		chats = append(chats, pyrt.PyStr(g["name"]))
	}
	if len(chats) == 0 {
		return nil, nil
	}
	groupDocs, err := mdAllDocs("group")
	if err != nil {
		return nil, err
	}
	memberDocs, err := mdAllDocs("member")
	if err != nil {
		return nil, err
	}
	var minCursor int64
	if len(groupDocs)+len(memberDocs) > 0 {
		minCursor = 0
		for _, d := range memberDocs {
			minCursor = min(minCursor, d.CursorID)
		}
		for _, d := range groupDocs {
			minCursor = min(minCursor, d.CursorID)
		}
	}
	db, err := mdDB()
	if err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT id, chat, sender_id FROM group_messages WHERE id>? AND chat IN ("+mdPlaceholders(len(chats))+")",
		mdArgs([]any{minCursor}, chats)...)
	if err != nil {
		return nil, err
	}
	groupNew := map[string]int{}
	memberNew := map[string]int{}
	var memberOrder []string
	for rows.Next() {
		var id int64
		var chat, sender sql.NullString
		if err := rows.Scan(&id, &chat, &sender); err != nil {
			rows.Close()
			return nil, err
		}
		wxid := _v317_sender_wxid(sender.String)
		if wxid == "" {
			continue
		}
		var gc, mc int64
		if d := groupDocs[chat.String]; d != nil {
			gc = d.CursorID
		}
		if d := memberDocs[wxid]; d != nil {
			mc = d.CursorID
		}
		if id > gc {
			groupNew[chat.String]++
		}
		if id > mc {
			if _, seen := memberNew[wxid]; !seen {
				memberOrder = append(memberOrder, wxid)
			}
			memberNew[wxid]++
		}
	}
	rows.Close()
	var jobs []MemoryDocJob
	for _, chat := range chats {
		entry := groupDocs[chat]
		if groupNew[chat] < MD_GROUP_MIN_NEW {
			continue
		}
		if entry != nil && entry.Doc != "" && nowT-entry.UpdatedAt < MD_GROUP_MIN_INTERVAL {
			continue
		}
		if entry != nil && nowT-entry.AttemptedAt < mdBackoff(entry) {
			continue
		}
		jobs = append(jobs, MemoryDocJob{"group", chat, groupNew[chat]})
	}
	var members []MemoryDocJob
	for _, wxid := range memberOrder {
		count := memberNew[wxid]
		entry := memberDocs[wxid]
		if count < MD_MEMBER_MIN_NEW {
			continue
		}
		// v3.214 opt-out holds whatever the setting (no rows: never true).
		if v3214OptedOut(db, wxid) {
			continue
		}
		if entry != nil && entry.Doc != "" && nowT-entry.UpdatedAt < MD_MEMBER_MIN_INTERVAL {
			continue
		}
		if entry != nil && nowT-entry.AttemptedAt < mdBackoff(entry) {
			continue
		}
		members = append(members, MemoryDocJob{"member", wxid, count})
	}
	sort.SliceStable(members, func(i, j int) bool { return members[i].Count > members[j].Count })
	return append(jobs, members...), nil
}

// MemoryDocService is memory_docs.MemoryDocService.
type MemoryDocService struct {
	clock        func() float64
	stop         chan struct{}
	stopOnce     sync.Once
	started      bool
	mu           sync.Mutex
	explicitAt   map[string]float64
	explicitLock sync.Mutex
	jobTimes     []float64
	lastJob      float64
}

func newMemoryDocService(clock func() float64) *MemoryDocService {
	if clock == nil {
		clock = pyrt.Monotonic
	}
	return &MemoryDocService{clock: clock, stop: make(chan struct{}), explicitAt: map[string]float64{}, lastJob: -1e9}
}

func (s *MemoryDocService) Start() {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.mu.Unlock()
	go s.loop()
	pyrt.Log("[v3.172-memory-doc] scheduler=started " +
		fmt.Sprintf("member_min_new=%d member_interval=%ds ", MD_MEMBER_MIN_NEW, int(MD_MEMBER_MIN_INTERVAL)) +
		fmt.Sprintf("group_interval=%ds hourly_cap=%d", int(MD_GROUP_MIN_INTERVAL), MD_HOURLY_JOB_CAP))
}

func (s *MemoryDocService) Stop() { s.stopOnce.Do(func() { close(s.stop) }) }

func (s *MemoryDocService) ExplicitAllowed(wxid string) bool {
	t := s.clock()
	s.explicitLock.Lock()
	defer s.explicitLock.Unlock()
	if last, ok := s.explicitAt[wxid]; ok && t-last < MD_EXPLICIT_COOLDOWN {
		return false
	}
	s.explicitAt[wxid] = t
	return true
}

func (s *MemoryDocService) RunAsync(fn func() (any, error), callback func(any, error)) {
	go func() {
		res, err := func() (res any, err error) {
			defer func() {
				if r := recover(); r != nil {
					res, err = nil, pyrt.PanicErr(r)
				}
			}()
			return fn()
		}()
		callback(res, err)
	}()
}

func (s *MemoryDocService) loop() {
	t := time.NewTicker(time.Duration(MD_TICK_SECONDS * float64(time.Second)))
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			func() {
				defer func() {
					if r := recover(); r != nil {
						pyrt.Log("[v3.172-memory-doc] tick_error=RuntimeError")
					}
				}()
				if _, _, err := s.Tick(); err != nil {
					pyrt.Log("[v3.172-memory-doc] tick_error=" + pyrt.ErrName(err))
				}
			}()
		}
	}
}

// Tick runs at most one due job; it returns its scope and subject.
func (s *MemoryDocService) Tick() (string, string, error) {
	t := s.clock()
	if pyrt.FileExists(PAUSE_FILE) || llmBusy() {
		return "", "", nil
	}
	if t-s.lastJob < MD_JOB_GAP_SECONDS {
		return "", "", nil
	}
	kept := s.jobTimes[:0]
	for _, x := range s.jobTimes {
		if t-x < 3600.0 {
			kept = append(kept, x)
		}
	}
	s.jobTimes = kept
	if len(s.jobTimes) >= MD_HOURLY_JOB_CAP {
		return "", "", nil
	}
	jobs, err := memoryDocDueJobs(pyrt.Now())
	if err != nil {
		return "", "", err
	}
	if len(jobs) == 0 {
		return "", "", nil
	}
	job := jobs[0]
	s.lastJob = t
	s.jobTimes = append(s.jobTimes, t)
	var rerr error
	if job.Scope == "group" {
		_, rerr = memoryDocRebuildGroup(job.Subject, false, "")
	} else {
		_, _, rerr = memoryDocRebuildMember(job.Subject, "", "", false, false, "")
	}
	if _, ok := mdKind(rerr); rerr != nil && !ok {
		return "", "", rerr
	}
	return job.Scope, job.Subject, nil
}

func memoryDocsStartService() *MemoryDocService {
	if os.Getenv("CW_MEMORY_DOCS_SCHEDULER") == "0" {
		pyrt.Log("[v3.172-memory-doc] scheduler=disabled-by-env")
		return nil
	}
	svc := memoryDocsService()
	svc.Start()
	return svc
}

func memoryDocsService() *MemoryDocService {
	mdServiceLock.Lock()
	defer mdServiceLock.Unlock()
	if mdServiceInst == nil {
		mdServiceInst = newMemoryDocService(nil)
	}
	return mdServiceInst
}
