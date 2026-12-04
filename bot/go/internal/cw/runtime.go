// Port of bot/chatwarden/runtime.py (Runtime): DB ingest, group/private
// dispatch, hot reload and the main loop.
package cw

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"wxchatwarden/bot/internal/pystr"
)

var (
	POLL_SECONDS                 = envFloat("CW_DB_POLL_SECONDS", "0.5")
	WAL_INGEST_MODE              = strings.ToLower(pystr.Strip(envStr("CW_V330_WAL_INGEST_MODE", "primary")))
	WAL_FALLBACK_SECONDS         = maxF(0.5, envFloat("CW_V330_WAL_FALLBACK_SECONDS", "2.0"))
	WAL_SANITY_SECONDS           = maxF(10.0, envFloat("CW_V330_WAL_SANITY_SECONDS", "60.0"))
	WAL_WAIT_SLICE_SECONDS       = maxF(0.05, minF(0.5, envFloat("CW_V330_WAL_WAIT_SLICE_SECONDS", "0.5")))
	PENDING_GROUP_PROBE_SECONDS  = maxF(1.0, envFloat("CW_V338_PENDING_GROUP_PROBE_SECONDS", "5.0"))
	UI_RELOGIN_SETTLE_SECONDS    = maxF(0.0, envFloat("CW_UI_RELOGIN_SETTLE_SECONDS", "2.0"))
	privateEmptyEdgeGraceDefault = "30.0"
	runtimeSleep                 = func(seconds float64) { time.Sleep(time.Duration(seconds * float64(time.Second))) }
)

type groupEntry struct {
	resolved *ResolvedGroup
	cursor   int64
	worker   *GroupWorker
	muted    bool
}

type privateEdge struct {
	signature [4]string
	firstSeen float64
	attempts  int
}

type privateMark struct {
	signature     [4]string
	lastTimestamp int64
}

// Runtime is runtime.Runtime.
type Runtime struct {
	db          *MessageDb
	state       *StateStore
	images      *ImagePipeline
	groups      []GroupCfg
	groupsMtime int64
	groupsHave  bool

	entriesMu sync.Mutex
	entries   map[string]*groupEntry
	order     []string // dict insertion order of entries

	pauseLogged bool
	uiPaused    bool

	walMode         string
	wal             *WalChangeWatcher
	walEnabled      bool
	nextStatScan    float64
	nextSanityScan  float64
	waitingPending  map[string]bool
	nextPendingProb float64

	tableRefreshAfter   map[string]float64
	nameRefreshAfter    map[string]float64
	nameRefreshInterval map[string]float64

	privateEnabled     bool
	privatePollSeconds float64
	privateLastPoll    float64
	privateState       map[string]privateMark
	privateWorkers     map[string]*PrivateWorker
	privateEdgeGrace   float64
	privateEmptyEdges  map[string]privateEdge
}

func isRuntimeErr(err error) bool { return err != nil && errName(err) == "RuntimeError" }

// NewRuntime is Runtime.__init__.
func NewRuntime() (*Runtime, error) {
	db, err := NewMessageDb()
	if err != nil {
		return nil, err
	}
	state, err := NewStateStore("")
	if err != nil {
		return nil, err
	}
	r := &Runtime{
		db: db, state: state, entries: map[string]*groupEntry{},
		waitingPending: map[string]bool{}, tableRefreshAfter: map[string]float64{},
		nameRefreshAfter: map[string]float64{}, nameRefreshInterval: map[string]float64{},
		privateState: map[string]privateMark{}, privateWorkers: map[string]*PrivateWorker{},
		privateEmptyEdges: map[string]privateEdge{},
	}
	r.images = NewImagePipeline(db, "")
	r.images.GC(true)
	if r.groups, err = loadGroupsConfig(); err != nil {
		return nil, err
	}
	r.groupsMtime, r.groupsHave = groupConfigMtime()
	if err := migrateHistory(r.groups); err != nil {
		return nil, err
	}
	if err := r.v317BackfillRawWechatHistory(); err != nil {
		return nil, err
	}
	setGroupExactRouteProvider(r.groupExactRoute)

	r.walMode = WAL_INGEST_MODE
	r.wal = NewWalChangeWatcher(db.dbDir, db.AllKeys(), envFloat("CW_V330_WAL_SETTLE_SECONDS", "0.08"))
	switch r.walMode {
	case "primary", "on", "1", "true":
		r.walEnabled = r.wal.Available()
	}
	t := monotonic()
	r.nextStatScan = t
	r.nextSanityScan = t + WAL_SANITY_SECONDS
	watcher := "unavailable"
	if r.wal.Available() {
		watcher = "inotify"
	}
	line := fmt.Sprintf("[v3.30-wal-ingest] requested=%s enabled=%s watcher=%s watched_dirs=%d settle=%.2fs stat_fallback=%.1fs sanity=%.0fs archive=no gui=no jsonl=no mirror=no",
		repr(r.walMode), yesNo(r.walEnabled), watcher, len(r.wal.WatchedDirs()), r.wal.SettleSeconds, WAL_FALLBACK_SECONDS, WAL_SANITY_SECONDS)
	if r.wal.Error != "" {
		line += " watcher_error=" + r.wal.Error
	}
	log(line)

	switch strings.ToLower(pystr.Strip(envStr("CW_V310_PRIVATE_ENABLED", "1"))) {
	case "0", "false", "no", "off":
	default:
		r.privateEnabled = true
	}
	r.privatePollSeconds = envFloat("CW_V310_PRIVATE_POLL_SECONDS", "0.5")
	r.privateEdgeGrace = maxF(2.0, envFloat("CW_V359_PRIVATE_EMPTY_EDGE_GRACE_SECONDS", privateEmptyEdgeGraceDefault))
	log("[v3.10-private] enabled=" + yesNo(r.privateEnabled) + " scope=all-wxid-1to1 text=reply no-at=yes " +
		"images=vision quotes=exact-target+quoted-image-vision proactive=no send=exact-title-fail-closed")
	return r, nil
}

func (r *Runtime) v317BackfillRawWechatHistory() error {
	if v317RawWechatBackfillDone() {
		return nil
	}
	snap, err := r.db.Snapshot(false, nil, false, false)
	if err != nil {
		return err
	}
	stats := map[string]BackfillStats{}
	var order []string
	for _, cfg := range r.groups {
		resolved, err := r.db.ResolveGroup(cfg, snap)
		if err != nil {
			if !isRuntimeErr(err) || cfg["pending"] != true {
				return err
			}
			log(fmt.Sprintf("[v3.38-pending-group] group=%s raw_backfill=skipped state=waiting reason=%s", repr(cfgString(cfg, "name")), errName(err)))
			continue
		}
		chat := resolved.ChatName
		target, err := r.db.MaxLocalID(resolved, snap)
		if err != nil {
			return err
		}
		var cursor int64
		var events []*Event
		for cursor < target {
			batch, err := r.db.EventsAfter(resolved, cursor, snap, 500)
			if err != nil {
				return err
			}
			if len(batch) == 0 {
				return newErr("RuntimeError", "v3.17 raw history backfill stalled for %s at local_id=%d target=%d", repr(chat), cursor, target)
			}
			events = append(events, batch...)
			next := int64(0)
			for _, ev := range batch {
				next = max(next, ev.LocalID)
			}
			if next <= cursor {
				return newErr("RuntimeError", "v3.17 raw history backfill made no progress for %s at local_id=%d", repr(chat), cursor)
			}
			cursor = next
		}
		st, err := v317ReplaceGroupMemoryFromEvents(chat, events)
		if err != nil {
			return err
		}
		if _, seen := stats[chat]; !seen {
			order = append(order, chat)
		}
		stats[chat] = st
		log(fmt.Sprintf("[v3.17-user-memory] raw_backfill_group=yes group=%s scanned=%d remembered=%d users=%d max_local_id=%d",
			repr(chat), st.Scanned, st.Remembered, st.Users, target))
	}
	if err := v317FinishRawWechatBackfill(stats); err != nil {
		return err
	}
	var scanned, remembered, users int
	for _, st := range stats {
		scanned += st.Scanned
		remembered += st.Remembered
		users += st.Users
	}
	log(fmt.Sprintf("[v3.17-user-memory] raw_backfill_v2=yes groups=%d scanned=%d remembered=%d users_sum=%d source=raw-wechat-msg-tables",
		len(stats), scanned, remembered, users))
	return nil
}

// selfWxid is Runtime.self_wxid: CW_BOT_WXID, or the store's account id
// when that is unset or empty.
func (r *Runtime) selfWxid() string { return orStr(botWxid(), r.db.AccountWxid()) }

func (r *Runtime) ownerWxidOr() string { return orStr(ownerWxid(), "wxid_example0284") }

func (r *Runtime) entry(name string) *groupEntry {
	r.entriesMu.Lock()
	defer r.entriesMu.Unlock()
	return r.entries[pystr.Strip(name)]
}

func (r *Runtime) setEntry(name string, e *groupEntry) {
	r.entriesMu.Lock()
	defer r.entriesMu.Unlock()
	if _, ok := r.entries[name]; !ok {
		r.order = append(r.order, name)
	}
	r.entries[name] = e
}

func (r *Runtime) popEntry(name string) *groupEntry {
	r.entriesMu.Lock()
	defer r.entriesMu.Unlock()
	e := r.entries[name]
	delete(r.entries, name)
	for i, n := range r.order {
		if n == name {
			r.order = append(r.order[:i:i], r.order[i+1:]...)
			break
		}
	}
	return e
}

func (r *Runtime) entryNames() []string {
	r.entriesMu.Lock()
	defer r.entriesMu.Unlock()
	return append([]string(nil), r.order...)
}

// groupExactRoute is _v3128_group_exact_route.
func (r *Runtime) groupExactRoute(logical, currentTitle string) (map[string]any, error) {
	e := r.entry(logical)
	if e == nil || e.resolved == nil {
		return nil, nil
	}
	user := pystr.Strip(e.resolved.ChatUsername)
	if user == "" {
		return nil, nil
	}
	route, err := r.db.V3128GroupUIRoute(user, currentTitle)
	if err != nil || route == nil {
		return nil, err
	}
	raw, err := json.Marshal(route)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, json.Unmarshal(raw, &out)
}

// groupWorker is _v3170_group_worker.
func (r *Runtime) groupWorker(chatName string) OwnerSettingsWorker {
	if e := r.entry(chatName); e != nil && e.worker != nil {
		return e.worker
	}
	return nil
}

func (r *Runtime) mutedGate(chatName string, e *groupEntry, snap *Snapshot) bool {
	cursor := e.cursor
	if groupMuted(chatName) {
		if !e.muted {
			e.muted = true
			log(fmt.Sprintf("[v3.177-muted] group=%s ingest=off cursor=%d", repr(chatName), cursor))
		}
		return true
	}
	if !e.muted {
		return false
	}
	latest, err := r.db.MaxLocalID(e.resolved, snap)
	if err != nil {
		log(fmt.Sprintf("[v3.177-muted] group=%s rebase_error=%s", repr(chatName), errName(err)))
		return true
	}
	e.muted = false
	e.cursor = max(cursor, latest)
	if err := r.state.SetCheckpoint(chatName, e.resolved.ChatUsername, e.resolved.TableName, e.cursor); err != nil {
		panic(err)
	}
	log(fmt.Sprintf("[v3.177-muted] group=%s ingest=on rebase_from=%d to=%d replay=no", repr(chatName), cursor, e.cursor))
	return true
}

func (r *Runtime) autoRegisterGroups(snap *Snapshot, reason string) (int, error) {
	joined, err := r.db.CurrentJoinedChatrooms(snap.Names)
	if err != nil {
		return 0, err
	}
	configured := map[string]GroupCfg{}
	for _, cfg := range r.groups {
		if u := pystr.Strip(cfgString(cfg, "chat_username")); u != "" {
			configured[u] = cfg
		}
	}
	initialized, err := r.state.AutoGroupRegistryInitialized()
	if err != nil {
		return 0, err
	}
	if !initialized {
		baseline := map[string]string{}
		for k, v := range joined {
			baseline[k] = v
		}
		for u, cfg := range configured {
			if _, ok := baseline[u]; !ok {
				baseline[u] = pystr.Strip(cfgString(cfg, "name"))
			}
		}
		if _, err := r.state.RememberChatrooms(baseline); err != nil {
			return 0, err
		}
		if err := r.state.MarkAutoGroupRegistryInitialized(); err != nil {
			return 0, err
		}
		log(fmt.Sprintf("[v3.127-auto-group-register] state=baseline reason=%s joined=%d configured=%d remembered=%d auto_registered=0",
			reason, len(joined), len(configured), len(baseline)))
		return 0, nil
	}
	seen, err := r.state.SeenChatrooms()
	if err != nil {
		return 0, err
	}
	configuredSeen := map[string]string{}
	for u, cfg := range configured {
		if _, ok := seen[u]; !ok {
			configuredSeen[u] = pystr.Strip(cfgString(cfg, "name"))
		}
	}
	if len(configuredSeen) > 0 {
		if _, err := r.state.RememberChatrooms(configuredSeen); err != nil {
			return 0, err
		}
		for k, v := range configuredSeen {
			seen[k] = v
		}
	}
	created := 0
	for _, u := range sortedKeys(joined) {
		if _, ok := seen[u]; ok {
			continue
		}
		if _, ok := configured[u]; ok {
			continue
		}
		display := pystr.Strip(joined[u])
		if display == "" {
			log(fmt.Sprintf("[v3.127-auto-group-register] chatroom=%s state=waiting-title reason=%s", repr(u), reason))
			continue
		}
		res, err := autoRegisterGroupConfig(u, display)
		if err != nil {
			log(fmt.Sprintf("[v3.127-auto-group-register] chatroom=%s title=%s state=register-error reason=%s error=%s: %s",
				repr(u), repr(display), reason, errName(err), err.Error()))
			continue
		}
		if _, err := r.state.RememberChatrooms(map[string]string{u: display}); err != nil {
			return created, err
		}
		seen[u] = display
		if res.Created {
			created++
			log(fmt.Sprintf("[v3.127-auto-group-register] chatroom=%s title=%s logical_name=%s state=registered reason=%s pending=yes",
				repr(u), repr(display), repr(cfgString(res.Group, "name")), reason))
		} else {
			log(fmt.Sprintf("[v3.127-auto-group-register] chatroom=%s title=%s state=already-configured", repr(u), repr(display)))
		}
	}
	return created, nil
}

// groupTouched is _v330_group_touched; changed nil means unknown.
func (r *Runtime) groupTouched(resolved *ResolvedGroup, snap *Snapshot, changed map[string]bool) bool {
	if changed == nil {
		return true
	}
	norm := map[string]bool{}
	for k := range changed {
		norm[normaliseRelKey(k)] = true
	}
	for _, d := range snap.DBs {
		if norm[normaliseRelKey(d.RelKey)] && d.Tables[resolved.TableName] {
			return true
		}
	}
	return false
}

func (r *Runtime) configChanged() bool {
	m, have := groupConfigMtime()
	return m != r.groupsMtime || have != r.groupsHave
}

// waitForWork is _v330_wait_for_work; a nil map means "unknown".
func (r *Runtime) waitForWork(groupChanged bool) (map[string]bool, string) {
	if groupChanged {
		return nil, "config"
	}
	if !r.walEnabled {
		return nil, "legacy-poll"
	}
	for {
		t := monotonic()
		if len(r.waitingPending) > 0 && t >= r.nextPendingProb {
			r.nextPendingProb = t + PENDING_GROUP_PROBE_SECONDS
			return nil, "pending-probe"
		}
		if t >= r.nextStatScan {
			r.nextStatScan = t + WAL_FALLBACK_SECONDS
			if changed := r.wal.ScanForChanges(); len(changed) > 0 {
				log("[v3.30-wal-ingest] watcher_miss=yes recovered_by=stat changed=" + strings.Join(sortedKeys(changed), ","))
				return changed, "stat-fallback"
			}
		}
		t = monotonic()
		if t >= r.nextSanityScan {
			r.nextSanityScan = t + WAL_SANITY_SECONDS
			return nil, "sanity"
		}
		timeout := minF(WAL_WAIT_SLICE_SECONDS, minF(maxF(0, r.nextStatScan-t), maxF(0, r.nextSanityScan-t)))
		var changed map[string]bool
		if r.wal.Available() {
			changed = r.wal.Wait(timeout)
		} else if timeout > 0 {
			runtimeSleep(timeout)
		}
		if r.wal.ConsumeForceFullScan() {
			r.nextStatScan = monotonic() + WAL_FALLBACK_SECONDS
			r.nextSanityScan = monotonic() + WAL_SANITY_SECONDS
			return nil, "watcher-recovery"
		}
		if len(changed) > 0 {
			r.nextStatScan = monotonic() + WAL_FALLBACK_SECONDS
			return changed, "wal"
		}
		if fileExists(PAUSE_FILE) || r.configChanged() {
			return map[string]bool{}, "control"
		}
	}
}

func (r *Runtime) resetWalTimers() {
	r.wal.Wait(0)
	r.wal.ConsumeForceFullScan()
	t := monotonic()
	r.nextStatScan = t + WAL_FALLBACK_SECONDS
	r.nextSanityScan = t + WAL_SANITY_SECONDS
}

// uiLoginGate is _v370_ui_login_gate.
func (r *Runtime) uiLoginGate() bool {
	if sink, err := messageSink(); err == nil && sink != nil {
		return true
	}
	if !wechatUIReady() {
		if !r.uiPaused {
			log("[v3.70-ui-login] main=no ingest_paused=yes checkpoint=held")
		}
		r.uiPaused = true
		return false
	}
	if !r.uiPaused {
		return true
	}
	if UI_RELOGIN_SETTLE_SECONDS > 0 {
		runtimeSleep(UI_RELOGIN_SETTLE_SECONDS)
	}
	err := catchErr(func() error {
		snap, err := r.db.Snapshot(true, nil, false, true)
		if err != nil {
			return err
		}
		if err := r.syncGroups(snap, "ui-main-resume", true); err != nil {
			return err
		}
		if err := catchErr(func() error { return r.baselinePrivate(snap, "ui-main-resume") }); err != nil {
			log(fmt.Sprintf("[v3.70-ui-login] private_rebaseline_error=%s: %s", errName(err), err.Error()))
		}
		if r.walEnabled {
			r.resetWalTimers()
		}
		return nil
	})
	if err != nil {
		log(fmt.Sprintf("[v3.70-ui-login] resume_rebaseline_error=%s: %s; ingest_paused=yes", errName(err), err.Error()))
		return false
	}
	r.uiPaused = false
	log("[v3.70-ui-login] main=yes history_backfill=yes rebaseline=yes replay=no ingest_resumed=yes")
	return true
}

// catchErr runs fn and turns a panic into an error, as a Python except.
func catchErr(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = panicErr(r)
		}
	}()
	return fn()
}

func (r *Runtime) backfillGroupHistory(e *groupEntry, resolved *ResolvedGroup, snap *Snapshot, target int64) error {
	start := e.cursor
	var res BackfillResult
	if target <= start {
		return nil
	}
	cursor := start
	for cursor < target {
		batch, err := r.db.EventsAfter(resolved, cursor, snap, 500)
		if err != nil {
			return err
		}
		var eligible []*Event
		for _, ev := range batch {
			if cursor < ev.LocalID && ev.LocalID <= target {
				eligible = append(eligible, ev)
			}
		}
		if len(eligible) == 0 {
			return newErr("RuntimeError", "history-only backfill made no progress for %s at local_id=%d target=%d", repr(resolved.ChatName), cursor, target)
		}
		st, err := backfillGroupHistoryEvents(resolved.ChatName, resolved.ChatUsername, eligible)
		if err != nil {
			return err
		}
		res.Scanned += st.Scanned
		res.Inserted += st.Inserted
		res.Duplicates += st.Duplicates
		res.BotSkipped += st.BotSkipped
		next := int64(0)
		for _, ev := range eligible {
			next = max(next, ev.LocalID)
		}
		if next <= cursor {
			return newErr("RuntimeError", "history-only backfill cursor did not advance for %s at local_id=%d", repr(resolved.ChatName), cursor)
		}
		cursor = next
	}
	log(fmt.Sprintf("[v3.95-history-only-backfill] group=%s from=%d to=%d scanned=%d inserted=%d duplicates=%d bot_skipped=%d "+
		"route=no replay=no vision=no reach=no imagegen=no proactive=no",
		repr(resolved.ChatName), start, target, res.Scanned, res.Inserted, res.Duplicates, res.BotSkipped))
	return nil
}

func (r *Runtime) filterHistoryOnlyEvents(resolved *ResolvedGroup, events []*Event) ([]*Event, error) {
	if len(events) == 0 {
		return events, nil
	}
	ids := make([]int64, len(events))
	for i, ev := range events {
		ids[i] = ev.LocalID
	}
	seen, err := historyBackfillSeenLocalIDs(resolved.ChatUsername, ids)
	if err != nil {
		return nil, err
	}
	if len(seen) == 0 {
		return events, nil
	}
	var filtered []*Event
	for _, ev := range events {
		if !seen[ev.LocalID] {
			filtered = append(filtered, ev)
		}
	}
	log(fmt.Sprintf("[v3.95-history-only-backfill] group=%s live_dispatch_suppressed=%d reason=already-history-only",
		repr(resolved.ChatName), len(events)-len(filtered)))
	return filtered, nil
}

type entryOpts struct {
	includeLatest  bool
	cursorOverride *int64
	skipCheckpoint bool
	skipReady      bool
}

func (r *Runtime) newEntry(cfg GroupCfg, snap *Snapshot, reason string, opt entryOpts) (*groupEntry, error) {
	resolved, err := r.db.ResolveGroup(cfg, snap)
	if err != nil {
		return nil, err
	}
	maxID, err := r.db.MaxLocalID(resolved, snap)
	if err != nil {
		return nil, err
	}
	cursor := maxID
	if opt.cursorOverride != nil {
		cursor = *opt.cursorOverride
	} else if opt.includeLatest && maxID > 0 {
		cursor = max(0, maxID-1)
	}
	worker := NewGroupWorker(resolved, r.images, nil, r.selfWxid(), r.ownerWxidOr())
	title := resolved.ChatName
	if v, ok := snap.Names[resolved.ChatUsername]; ok {
		title = v
	}
	updateGroupUITitle(resolved.ChatName, pystr.Strip(orStr(title, resolved.ChatName)))
	if !opt.skipCheckpoint {
		if err := r.state.SetCheckpoint(resolved.ChatName, resolved.ChatUsername, resolved.TableName, cursor); err != nil {
			return nil, err
		}
	}
	if !opt.skipReady {
		log(fmt.Sprintf("group=%s ready reason=%s; chatroom=%s; table=%s; checkpoint_local_id=%d",
			repr(resolved.ChatName), reason, repr(resolved.ChatUsername), repr(resolved.TableName), cursor))
	}
	return &groupEntry{resolved: resolved, cursor: cursor, worker: worker}, nil
}

func (r *Runtime) startupEntry(cfg GroupCfg, snap *Snapshot) (*groupEntry, error) {
	chat := cfgString(cfg, "name")
	if groupMuted(chat) {
		e, err := r.newEntry(cfg, snap, "startup-muted-baseline", entryOpts{})
		if err != nil {
			return nil, err
		}
		e.muted = true
		return e, nil
	}
	cp, err := r.state.GetCheckpoint(chat)
	if err != nil {
		return nil, err
	}
	if cp == nil {
		return r.newEntry(cfg, snap, "startup-baseline", entryOpts{includeLatest: cfg["pending"] == true})
	}
	resolved, err := r.db.ResolveGroup(cfg, snap)
	if err != nil {
		return nil, err
	}
	same := cp.ChatUsername == resolved.ChatUsername && cp.TableName == resolved.TableName
	target, err := r.db.MaxLocalID(resolved, snap)
	if err != nil {
		return nil, err
	}
	previous := cp.LastLocalID
	if !same || previous < 0 || previous > target {
		why := "checkpoint-ahead"
		if !same {
			why = "identity-change"
		}
		log(fmt.Sprintf("[v3.139-cold-start-backfill] group=%s recovered=no reason=%s checkpoint=%d target=%d", repr(chat), why, previous, target))
		return r.newEntry(cfg, snap, "startup-baseline", entryOpts{})
	}
	e, err := r.newEntry(cfg, snap, "startup-recovery", entryOpts{cursorOverride: &previous, skipCheckpoint: true, skipReady: true})
	if err != nil {
		return nil, err
	}
	if target > previous {
		if err := r.backfillGroupHistory(e, resolved, snap, target); err != nil {
			e.worker.Stop()
			return nil, err
		}
	}
	e.cursor = target
	e.resolved = resolved
	if err := r.state.SetCheckpoint(chat, resolved.ChatUsername, resolved.TableName, target); err != nil {
		return nil, err
	}
	log(fmt.Sprintf("[v3.139-cold-start-backfill] group=%s recovered=yes from=%d to=%d route=no replay=no", repr(chat), previous, target))
	log(fmt.Sprintf("group=%s ready reason=startup-recovered; chatroom=%s; table=%s; checkpoint_local_id=%d",
		repr(chat), repr(resolved.ChatUsername), repr(resolved.TableName), target))
	return e, nil
}

func (r *Runtime) logStartupReadiness() {
	ready := 0
	for _, cfg := range r.groups {
		chat := cfgString(cfg, "name")
		e := r.entry(chat)
		if e == nil {
			status := "missing"
			if r.waitingPending[chat] {
				status = "waiting-pending"
			}
			log(fmt.Sprintf("[v3.139-startup-ready] group=%s status=%s", repr(chat), status))
			continue
		}
		ready++
		log(fmt.Sprintf("[v3.139-startup-ready] group=%s status=ready chatroom=%s table=%s checkpoint_local_id=%d",
			repr(chat), repr(e.resolved.ChatUsername), repr(e.resolved.TableName), e.cursor))
	}
	log(fmt.Sprintf("[v3.139-startup-ready] summary ready=%d configured=%d waiting_pending=%d complete=%s",
		ready, len(r.groups), len(r.waitingPending), yesNo(ready == len(r.groups))))
}

// syncGroups is Runtime.sync_groups.
func (r *Runtime) syncGroups(snap *Snapshot, reason string, rebaseline bool) error {
	wanted := map[string]GroupCfg{}
	var wantedOrder []string
	for _, cfg := range r.groups {
		name := cfgString(cfg, "name")
		if _, ok := wanted[name]; !ok {
			wantedOrder = append(wantedOrder, name)
		}
		wanted[name] = cfg
	}
	for name := range r.waitingPending {
		if _, ok := wanted[name]; !ok {
			delete(r.waitingPending, name)
		}
	}
	for _, name := range r.entryNames() {
		if _, ok := wanted[name]; ok {
			continue
		}
		e := r.popEntry(name)
		e.worker.Stop()
		clearGroupUITitle(name)
		if err := r.state.DeleteGroup(name); err != nil {
			return err
		}
		log(fmt.Sprintf("group=%s removed from v3 runtime", repr(name)))
	}
	for _, name := range wantedOrder {
		cfg := wanted[name]
		e := r.entry(name)
		if e == nil {
			if cfg["pending"] == true {
				if _, err := r.db.ResolveGroup(cfg, snap); err != nil {
					if !isRuntimeErr(err) {
						return err
					}
					r.waitingPending[name] = true
					log(fmt.Sprintf("[v3.38-pending-group] group=%s state=waiting runtime_healthy=yes reason=%s", repr(name), errName(err)))
					continue
				}
			}
			var ne *groupEntry
			var err error
			if reason == "startup-baseline" {
				ne, err = r.startupEntry(cfg, snap)
			} else {
				cp, cerr := r.state.GetCheckpoint(name)
				if cerr != nil {
					return cerr
				}
				ne, err = r.newEntry(cfg, snap, reason, entryOpts{includeLatest: cfg["pending"] == true && cp == nil})
			}
			if err != nil {
				return err
			}
			r.setEntry(name, ne)
			delete(r.waitingPending, name)
			continue
		}
		resolved, err := r.db.ResolveGroup(cfg, snap)
		if err != nil {
			return err
		}
		if resolved.ChatUsername != e.resolved.ChatUsername || resolved.TableName != e.resolved.TableName {
			e.worker.Stop()
			ne, err := r.newEntry(cfg, snap, "identity-change", entryOpts{})
			if err != nil {
				return err
			}
			r.setEntry(name, ne)
			continue
		}
		e.resolved = resolved
		e.worker.Update(resolved, nil)
		if rebaseline {
			cursor, err := r.db.MaxLocalID(resolved, snap)
			if err != nil {
				return err
			}
			if err := r.backfillGroupHistory(e, resolved, snap, cursor); err != nil {
				return err
			}
			e.cursor = cursor
			if err := r.state.SetCheckpoint(name, resolved.ChatUsername, resolved.TableName, cursor); err != nil {
				return err
			}
			log(fmt.Sprintf("group=%s re-baselined safely; checkpoint_local_id=%d", repr(name), cursor))
		}
	}
	return nil
}

func tableMissing(err error) bool {
	t := err.Error()
	return strings.Contains(t, "message table ") && strings.Contains(t, "not found in keyed shards")
}

// syncPendingGroups is Runtime.sync_pending_groups.
func (r *Runtime) syncPendingGroups(snap *Snapshot, reason string) (int, error) {
	if len(r.waitingPending) == 0 {
		return 0, nil
	}
	pendingByName := map[string]GroupCfg{}
	for _, cfg := range r.groups {
		if cfg["pending"] == true {
			pendingByName[cfgString(cfg, "name")] = cfg
		}
	}
	activated := 0
	for _, name := range sortedKeys(r.waitingPending) {
		cfg, ok := pendingByName[name]
		if !ok || r.entry(name) != nil {
			delete(r.waitingPending, name)
			continue
		}
		candidate := snap
		if _, err := r.db.ResolveGroup(cfg, candidate); err != nil {
			if !isRuntimeErr(err) {
				return activated, err
			}
			t := monotonic()
			if tableMissing(err) {
				if t < r.tableRefreshAfter[name] {
					continue
				}
				r.tableRefreshAfter[name] = t + 5.0
				candidate, err = r.db.Snapshot(false, nil, false, true)
				if err != nil {
					return activated, err
				}
				if _, err := r.db.ResolveGroup(cfg, candidate); err != nil {
					if !isRuntimeErr(err) {
						return activated, err
					}
					continue
				}
			} else {
				if t < r.nameRefreshAfter[name] {
					continue
				}
				interval, ok := r.nameRefreshInterval[name]
				if !ok {
					interval = 5.0
				}
				r.nameRefreshAfter[name] = t + interval
				r.nameRefreshInterval[name] = minF(60.0, maxF(5.0, interval*2.0))
				candidate, err = r.db.Snapshot(true, nil, false, false)
				if err != nil {
					return activated, err
				}
				if _, rerr := r.db.ResolveGroup(cfg, candidate); rerr != nil {
					if !isRuntimeErr(rerr) {
						return activated, rerr
					}
					if !tableMissing(rerr) || t < r.tableRefreshAfter[name] {
						continue
					}
					r.tableRefreshAfter[name] = t + 5.0
					candidate, err = r.db.Snapshot(true, nil, false, true)
					if err != nil {
						return activated, err
					}
					if _, err := r.db.ResolveGroup(cfg, candidate); err != nil {
						if !isRuntimeErr(err) {
							return activated, err
						}
						continue
					}
				}
			}
		}
		e, err := r.newEntry(cfg, candidate, reason, entryOpts{includeLatest: true})
		if err != nil {
			return activated, err
		}
		r.setEntry(name, e)
		delete(r.waitingPending, name)
		delete(r.tableRefreshAfter, name)
		delete(r.nameRefreshAfter, name)
		delete(r.nameRefreshInterval, name)
		activated++
		log(fmt.Sprintf("[v3.38-pending-group] group=%s state=bound chatroom=%s checkpoint_local_id=%d latest_message_replay=yes older_history_replay=no",
			repr(name), repr(e.resolved.ChatUsername), e.cursor))
	}
	return activated, nil
}

func (r *Runtime) baselinePrivate(snap *Snapshot, reason string) error {
	if !r.privateEnabled {
		return nil
	}
	sessions, err := r.db.V310PrivateSessions(snap)
	if err != nil {
		return err
	}
	catchErr(func() error { notePrivateSessions(sessions); return nil })
	r.privateState = map[string]privateMark{}
	for u, item := range sessions {
		r.privateState[u] = privateMark{item.Signature, item.LastTimestamp}
	}
	r.privateEmptyEdges = map[string]privateEdge{}
	log(fmt.Sprintf("[v3.10-private] baseline reason=%s sessions=%d replay=no", reason, len(r.privateState)))
	return nil
}

func (r *Runtime) privateWorkerFor(resolved *ResolvedPrivate) *PrivateWorker {
	w := r.privateWorkers[resolved.ChatUsername]
	if w == nil {
		w = NewPrivateWorker(resolved, r.images, nil, r.selfWxid())
		w.GroupWorkerLookup = r.groupWorker
		r.privateWorkers[resolved.ChatUsername] = w
	} else if err := w.Update(resolved, nil); err != nil {
		panic(err)
	}
	return w
}

// pollPrivate is _v310_poll_private.
func (r *Runtime) pollPrivate(snap *Snapshot) (int, error) {
	if !r.privateEnabled {
		return 0, nil
	}
	t := monotonic()
	if t-r.privateLastPoll < r.privatePollSeconds {
		return 0, nil
	}
	r.privateLastPoll = t
	sessions, err := r.db.V310PrivateSessions(snap)
	if err != nil {
		return 0, err
	}
	catchErr(func() error { notePrivateSessions(sessions); return nil })
	total := 0
	wallNow := now()
	refreshed := false
	for _, username := range sortedKeys(sessions) {
		item := sessions[username]
		previous, hasPrev := r.privateState[username]
		var previousTimestamp int64
		sameSecond := false
		if !hasPrev {
			if wallNow-float64(item.LastTimestamp) > 30.0 {
				r.privateState[username] = privateMark{item.Signature, item.LastTimestamp}
				delete(r.privateEmptyEdges, username)
				continue
			}
			previousTimestamp = item.LastTimestamp - 1
		} else {
			if item.Signature == previous.signature {
				continue
			}
			previousTimestamp = previous.lastTimestamp
			sameSecond = item.LastTimestamp == previousTimestamp
		}
		if r.db.directQueryEnabled && !refreshed {
			s, err := r.db.Snapshot(false, nil, false, true)
			if err != nil {
				return total, err
			}
			snap = s
			refreshed = true
		}
		var resolved *ResolvedPrivate
		var events []*Event
		err := catchErr(func() error {
			var err error
			resolved, err = r.db.V310ResolvePrivate(username, snap)
			if err != nil {
				return err
			}
			if sameSecond {
				events, err = r.db.V310PrivateLatestAt(resolved, item.LastTimestamp, snap)
			} else {
				events, err = r.db.V310PrivateEventsSince(resolved, previousTimestamp, snap, 100)
			}
			return err
		})
		if err != nil {
			log(fmt.Sprintf("[v3.10-private] peer=%s read_error=%s: %s", repr(username), errName(err), err.Error()))
			r.privateState[username] = privateMark{item.Signature, item.LastTimestamp}
			delete(r.privateEmptyEdges, username)
			continue
		}
		edgeTS := item.LastTimestamp
		visible := false
		for _, ev := range events {
			if ev.Timestamp >= edgeTS {
				visible = true
				break
			}
		}
		if !visible {
			firstSeen, attempts := t, 1
			if edge, ok := r.privateEmptyEdges[username]; ok && edge.signature == item.Signature {
				firstSeen = edge.firstSeen
				if firstSeen == 0 {
					firstSeen = t
				}
				attempts = edge.attempts + 1
			}
			age := maxF(0, t-firstSeen)
			if age < r.privateEdgeGrace {
				r.privateEmptyEdges[username] = privateEdge{item.Signature, firstSeen, attempts}
				if attempts == 1 {
					log(fmt.Sprintf("[v3.59-private-edge] peer=%s session_changed=yes message_edge=not-visible checkpoint=deferred", repr(username)))
				}
				continue
			}
			r.privateState[username] = privateMark{item.Signature, item.LastTimestamp}
			delete(r.privateEmptyEdges, username)
			log(fmt.Sprintf("[v3.59-private-edge] peer=%s session_changed=yes message_edge=not-visible checkpoint=baselined age=%.2fs", repr(username), age))
			continue
		}
		delete(r.privateEmptyEdges, username)
		r.privateState[username] = privateMark{item.Signature, item.LastTimestamp}
		if !resolved.SendSafe {
			log(fmt.Sprintf("[v3.10-private] peer=%s chat=%s reply_suppressed=yes reason=%s", repr(username), repr(resolved.ChatName), resolved.SendSafeReason))
			continue
		}
		var incoming []*Event
		for _, ev := range events {
			if ev.SenderUsername != username {
				continue
			}
			text := pystr.Strip(ev.Text)
			raw := ev.RawContent
			isQuote := strings.Contains(raw, "<refermsg>") && strings.Contains(raw, "<svrid>")
			isText := ev.LocalType == 1 && text != ""
			if !(isText || ev.IsImage || isQuote || ev.LocalType == 47) {
				continue
			}
			incoming = append(incoming, ev)
		}
		if len(incoming) == 0 {
			continue
		}
		w := r.privateWorkerFor(resolved)
		for _, ev := range incoming {
			w.Put(ev)
			total++
		}
		log(fmt.Sprintf("[v3.10-private] chat=%s peer=%s new_incoming=%d worker_q=%d", repr(resolved.ChatName), repr(username), len(incoming), w.q.Len()))
	}
	return total, nil
}

// reloadConfigs is Runtime.reload_configs (profiles are a constant shim).
func (r *Runtime) reloadConfigs() (bool, error) {
	m, have := groupConfigMtime()
	if m == r.groupsMtime && have == r.groupsHave {
		return false, nil
	}
	groups, err := loadGroupsConfig()
	if err != nil {
		return false, err
	}
	r.groups, r.groupsMtime, r.groupsHave = groups, m, have
	names := make([]string, len(groups))
	for i, cfg := range groups {
		names[i] = repr(cfgString(cfg, "name"))
	}
	log("groups.json reloaded: " + strings.Join(names, ", "))
	return true, nil
}

func (r *Runtime) startupRetry(err error, stage string) (*Snapshot, error) {
	log(fmt.Sprintf("[v3.191-snapshot-retry] stage=%s error=%s: %s discard_snapshot=yes full_reload=yes retry=1",
		stage, errName(err), pystr.Head(err.Error(), 120)))
	r.db.V3191DiscardSnapshots()
	return r.db.Snapshot(true, nil, false, true)
}

func (r *Runtime) startupSnapshot() (*Snapshot, error) {
	snap, err := r.db.Snapshot(true, nil, false, false)
	if err == nil || !isSQLiteError(err) {
		return snap, err
	}
	if snap, err = r.startupRetry(err, "snapshot"); err != nil {
		return nil, err
	}
	log("[v3.191-snapshot-retry] stage=snapshot retry=ok")
	return snap, nil
}

func (r *Runtime) startupSync(initial *Snapshot) (*Snapshot, error) {
	err := r.syncGroups(initial, "startup-baseline", false)
	if err == nil || !isSQLiteError(err) {
		return initial, err
	}
	if initial, err = r.startupRetry(err, "startup-baseline"); err != nil {
		return nil, err
	}
	if err := r.syncGroups(initial, "startup-baseline", false); err != nil {
		return nil, err
	}
	log("[v3.191-snapshot-retry] stage=startup-baseline retry=ok")
	return initial, nil
}

func (r *Runtime) groupNames() string {
	names := make([]string, len(r.groups))
	for i, cfg := range r.groups {
		names[i] = repr(cfgString(cfg, "name"))
	}
	return strings.Join(names, ", ")
}

// Run is Runtime.run; it returns only on a fatal startup error.
func (r *Runtime) Run() error {
	ingest := fmt.Sprintf("ingest=legacy-poll; poll=%.2fs; ", POLL_SECONDS)
	if r.walEnabled {
		ingest = fmt.Sprintf("ingest=wal-inotify; stat_fallback=%.1fs; sanity=%.0fs; ", WAL_FALLBACK_SECONDS, WAL_SANITY_SECONDS)
	}
	log("DB-native v3.5 session-diet starting; " + ingest + "checkpoint=monotonic-local-id; " +
		"images=message-resource-v2-wxgf; vision_format=jpeg-fastpath; " +
		"wechat_ui=send-only; core=pure-v3.5; legacy=none; " +
		fmt.Sprintf("session_diet=rotating-%dturn-local6x500; ", SESSION_TURN_LIMIT) +
		"screenshot_fallback=disabled")
	log("groups=" + r.groupNames() + "; trigger=" + repr(TRIGGER))
	for {
		sink, err := messageSink()
		if err != nil {
			return err
		}
		if sink != nil || fileExists(BUS_FILE) {
			break
		}
		log("waiting for D-Bus send channel")
		runtimeSleep(2)
	}
	initial, err := r.startupSnapshot()
	if err != nil {
		return err
	}
	registered, err := r.autoRegisterGroups(initial, "startup")
	if err != nil {
		return err
	}
	if registered > 0 {
		if _, err := r.reloadConfigs(); err != nil {
			return err
		}
		if initial, err = r.db.Snapshot(true, nil, false, true); err != nil {
			return err
		}
	}
	r.nextStatScan = monotonic() + WAL_FALLBACK_SECONDS
	r.nextSanityScan = monotonic() + WAL_SANITY_SECONDS
	if initial, err = r.startupSync(initial); err != nil {
		return err
	}
	r.logStartupReadiness()
	if err := catchErr(func() error { return r.baselinePrivate(initial, "startup") }); err != nil {
		log(fmt.Sprintf("[v3.10-private] startup_baseline_error=%s: %s; private_disabled_for_process=yes", errName(err), err.Error()))
		r.privateEnabled = false
	}
	ownerJobsEnsureStarted()
	log(fmt.Sprintf("all groups ready; shared_snapshot_dbs=%d; AT-SPI ingest disabled; DB-native image decode enabled", len(initial.DBs)))
	if err := catchErr(func() error { memoryDocsStartService(); return nil }); err != nil {
		log("[v3.172-memory-doc] scheduler_start_failed=" + errName(err))
	}
	for {
		if err := catchErr(r.loopOnce); err != nil {
			// Python lets an unexpected exception end run(); the container
			// supervisor restarts the bot child. Keep that contract.
			return err
		}
	}
}

// loopOnce is one iteration of the main while-loop.
func (r *Runtime) loopOnce() error {
	if !r.uiLoginGate() {
		runtimeSleep(0.5)
		return nil
	}
	if fileExists(PAUSE_FILE) {
		if !r.pauseLogged {
			log("paused by " + PAUSE_FILE)
			r.pauseLogged = true
		}
		runtimeSleep(0.5)
		return nil
	}
	if r.pauseLogged {
		snap, err := r.db.Snapshot(true, nil, false, true)
		if err != nil {
			return err
		}
		log("resumed; history-backfilling then re-baselining all group checkpoints without replay")
		if err := r.syncGroups(snap, "resume", true); err != nil {
			return err
		}
		if err := catchErr(func() error { return r.baselinePrivate(snap, "resume") }); err != nil {
			log(fmt.Sprintf("[v3.10-private] resume_baseline_error=%s: %s", errName(err), err.Error()))
		}
		if r.walEnabled {
			r.resetWalTimers()
		}
		r.pauseLogged = false
	}
	groupChanged, err := r.reloadConfigs()
	if err != nil {
		return err
	}
	changed, wake := r.waitForWork(groupChanged)
	if wake == "control" {
		return nil
	}
	pollStarted := monotonic()
	var changedKeys []string
	if changed != nil {
		changedKeys = sortedKeys(changed)
	}
	snap, err := r.db.Snapshot(groupChanged || wake == "pending-probe", changedKeys, changed != nil, false)
	if err != nil {
		log(fmt.Sprintf("DB snapshot error: %s: %s", errName(err), err.Error()))
		runtimeSleep(POLL_SECONDS)
		return nil
	}
	if r.walEnabled {
		r.wal.UpdateRelKeys(r.db.AllKeys())
	}
	probe := changed == nil
	for k := range changed {
		if strings.HasPrefix(normaliseRelKey(k), "contact/contact.db") {
			probe = true
		}
	}
	registered := 0
	if probe {
		if registered, err = r.autoRegisterGroups(snap, wake); err != nil {
			return err
		}
	}
	if registered > 0 {
		reloaded, err := r.reloadConfigs()
		if err != nil {
			return err
		}
		groupChanged = reloaded || groupChanged
		if snap, err = r.db.Snapshot(true, nil, false, true); err != nil {
			return err
		}
		if r.walEnabled {
			r.wal.UpdateRelKeys(r.db.AllKeys())
		}
	}
	activated, err := r.syncPendingGroups(snap, "pending-discovery")
	if err != nil {
		return err
	}
	if activated > 0 {
		if snap, err = r.db.Snapshot(true, nil, false, true); err != nil {
			return err
		}
		if r.walEnabled {
			r.wal.UpdateRelKeys(r.db.AllKeys())
		}
	}
	if groupChanged {
		if err := catchErr(func() error { return r.syncGroups(snap, "groups-hot-reload", false) }); err != nil {
			log(fmt.Sprintf("group hot-reload resolution error: %s: %s", errName(err), err.Error()))
		}
	}
	if err := catchErr(func() error { _, err := r.pollPrivate(snap); return err }); err != nil {
		log(fmt.Sprintf("[v3.10-private] poll_error=%s: %s", errName(err), err.Error()))
	}
	for _, name := range r.entryNames() {
		e := r.entry(name)
		if e == nil {
			continue
		}
		if title := pystr.Strip(snap.Names[e.resolved.ChatUsername]); title != "" {
			updateGroupUITitle(name, title)
		}
	}
	totalNew := 0
	for _, name := range r.entryNames() {
		e := r.entry(name)
		if e == nil {
			continue
		}
		if r.mutedGate(name, e, snap) || !r.groupTouched(e.resolved, snap, changed) {
			continue
		}
		events, err := r.db.EventsAfter(e.resolved, e.cursor, snap, 200)
		if err != nil {
			log(fmt.Sprintf("group=%s DB read error: %s: %s", repr(name), errName(err), err.Error()))
			continue
		}
		if len(events) == 0 {
			continue
		}
		dispatch, err := r.filterHistoryOnlyEvents(e.resolved, events)
		if err != nil {
			// Python raises here and the bot restarts. Skipping this group
			// for one pass, cursor unmoved, retries without replying to
			// rows already stored as history only.
			log(fmt.Sprintf("group=%s history-only filter error: %s: %s; retry_next_poll=yes", repr(name), errName(err), err.Error()))
			continue
		}
		for _, ev := range dispatch {
			e.worker.Put(ev)
		}
		next := int64(0)
		for _, ev := range events {
			next = max(next, ev.LocalID)
		}
		e.cursor = max(e.cursor, next)
		if err := r.state.SetCheckpoint(name, e.resolved.ChatUsername, e.resolved.TableName, e.cursor); err != nil {
			return err
		}
		totalNew += len(dispatch)
		log(fmt.Sprintf("group=%s new=%d checkpoint=%d worker_q=%d", repr(name), len(dispatch), e.cursor, e.worker.q.Len()))
	}
	elapsed := monotonic() - pollStarted
	if totalNew > 0 {
		log(fmt.Sprintf("poll complete; new=%d; wake=%s; dbs=%d; refreshed=%d; reused=%d; refresh=%.2fs; scan=%.2fs",
			totalNew, wake, len(snap.DBs), snap.RefreshedDBs, snap.ReusedDBs, snap.RefreshSeconds, elapsed))
		if r.walEnabled && (wake == "stat-fallback" || wake == "sanity" || wake == "watcher-recovery") {
			log(fmt.Sprintf("[v3.30-wal-ingest] fallback_caught=yes reason=%s new=%d watcher_miss_possible=yes", wake, totalNew))
		}
	}
	r.images.GC(false)
	if !r.walEnabled {
		runtimeSleep(maxF(0.05, POLL_SECONDS-elapsed))
	}
	return nil
}

var _ = sort.Strings

// Main is runtime.main().
func Main() error {
	if err := requirePureContract(); err != nil {
		return err
	}
	r, err := NewRuntime()
	if err != nil {
		return err
	}
	return r.Run()
}

// requirePureContract is core.require_pure_contract; the Go port has no
// legacy core or avatar/screenshot ingest to enable.
func requirePureContract() error { return nil }

// ErrName exposes the Python-style exception class name of err.
func ErrName(err error) string { return errName(err) }
