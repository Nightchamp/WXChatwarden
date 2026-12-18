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

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

var (
	POLL_SECONDS                 = pyrt.EnvFloat("CW_DB_POLL_SECONDS", "0.5")
	WAL_INGEST_MODE              = strings.ToLower(pystr.Strip(pyrt.EnvStr("CW_V330_WAL_INGEST_MODE", "primary")))
	WAL_FALLBACK_SECONDS         = pyrt.MaxF(0.5, pyrt.EnvFloat("CW_V330_WAL_FALLBACK_SECONDS", "2.0"))
	WAL_SANITY_SECONDS           = pyrt.MaxF(10.0, pyrt.EnvFloat("CW_V330_WAL_SANITY_SECONDS", "60.0"))
	WAL_WAIT_SLICE_SECONDS       = pyrt.MaxF(0.05, pyrt.MinF(0.5, pyrt.EnvFloat("CW_V330_WAL_WAIT_SLICE_SECONDS", "0.5")))
	PENDING_GROUP_PROBE_SECONDS  = pyrt.MaxF(1.0, pyrt.EnvFloat("CW_V338_PENDING_GROUP_PROBE_SECONDS", "5.0"))
	UI_RELOGIN_SETTLE_SECONDS    = pyrt.MaxF(0.0, pyrt.EnvFloat("CW_UI_RELOGIN_SETTLE_SECONDS", "2.0"))
	privateEmptyEdgeGraceDefault = "30.0"
	runtimeSleep                 = func(seconds float64) { time.Sleep(time.Duration(seconds * float64(time.Second))) }
)

type groupEntry struct {
	resolved *store.ResolvedGroup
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
	db          *store.MessageDb
	state       *StateStore
	images      *ImagePipeline
	groups      []pyrt.GroupCfg
	groupsMtime int64
	groupsHave  bool

	entriesMu sync.Mutex
	entries   map[string]*groupEntry
	order     []string // dict insertion order of entries

	pauseLogged bool
	uiPaused    bool

	walMode         string
	wal             *store.WalChangeWatcher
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

func isRuntimeErr(err error) bool { return err != nil && pyrt.ErrName(err) == "RuntimeError" }

// NewRuntime is Runtime.__init__.
func NewRuntime() (*Runtime, error) {
	db, err := store.NewMessageDb(storeNameSink)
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
	oqAccountRoot = db.AccountRootDir
	oqSelfWxid = r.selfWxid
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
	r.wal = store.NewWalChangeWatcher(db.DBDir(), db.AllKeys(), pyrt.EnvFloat("CW_V330_WAL_SETTLE_SECONDS", "0.08"))
	switch r.walMode {
	case "primary", "on", "1", "true":
		r.walEnabled = r.wal.Available()
	}
	t := pyrt.Monotonic()
	r.nextStatScan = t
	r.nextSanityScan = t + WAL_SANITY_SECONDS
	watcher := "unavailable"
	if r.wal.Available() {
		watcher = "inotify"
	}
	line := fmt.Sprintf("[v3.30-wal-ingest] requested=%s enabled=%s watcher=%s watched_dirs=%d settle=%.2fs stat_fallback=%.1fs sanity=%.0fs archive=no gui=no jsonl=no mirror=no",
		pyrt.Repr(r.walMode), pyrt.YesNo(r.walEnabled), watcher, len(r.wal.WatchedDirs()), r.wal.SettleSeconds, WAL_FALLBACK_SECONDS, WAL_SANITY_SECONDS)
	if r.wal.Error != "" {
		line += " watcher_error=" + r.wal.Error
	}
	pyrt.Log(line)

	switch strings.ToLower(pystr.Strip(pyrt.EnvStr("CW_V310_PRIVATE_ENABLED", "1"))) {
	case "0", "false", "no", "off":
	default:
		r.privateEnabled = true
	}
	r.privatePollSeconds = pyrt.EnvFloat("CW_V310_PRIVATE_POLL_SECONDS", "0.5")
	r.privateEdgeGrace = pyrt.MaxF(2.0, pyrt.EnvFloat("CW_V359_PRIVATE_EMPTY_EDGE_GRACE_SECONDS", privateEmptyEdgeGraceDefault))
	pyrt.Log("[v3.10-private] enabled=" + pyrt.YesNo(r.privateEnabled) + " scope=all-wxid-1to1 text=reply no-at=yes " +
		"images=vision quotes=exact-target+quoted-image-vision proactive=no send=exact-title-fail-closed")
	return r, nil
}

// selfWxid is Runtime.self_wxid: CW_BOT_WXID, or the store's account id
// when that is unset or empty.
func (r *Runtime) selfWxid() string { return pyrt.OrStr(botWxid(), r.db.AccountWxid()) }

func (r *Runtime) ownerWxidOr() string { return pyrt.OrStr(ownerWxid(), "wxid_example0284") }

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

func (r *Runtime) mutedGate(chatName string, e *groupEntry, snap *store.Snapshot) bool {
	cursor := e.cursor
	if groupMuted(chatName) {
		if !e.muted {
			e.muted = true
			pyrt.Log(fmt.Sprintf("[v3.177-muted] group=%s ingest=off cursor=%d", pyrt.Repr(chatName), cursor))
		}
		return true
	}
	if !e.muted {
		return false
	}
	latest, err := r.db.MaxLocalID(e.resolved, snap)
	if err != nil {
		pyrt.Log(fmt.Sprintf("[v3.177-muted] group=%s rebase_error=%s", pyrt.Repr(chatName), pyrt.ErrName(err)))
		return true
	}
	e.muted = false
	e.cursor = max(cursor, latest)
	if err := r.state.SetCheckpoint(chatName, e.resolved.ChatUsername, e.resolved.TableName, e.cursor); err != nil {
		panic(err)
	}
	pyrt.Log(fmt.Sprintf("[v3.177-muted] group=%s ingest=on rebase_from=%d to=%d replay=no", pyrt.Repr(chatName), cursor, e.cursor))
	return true
}

// groupTouched is _v330_group_touched; changed nil means unknown.
func (r *Runtime) groupTouched(resolved *store.ResolvedGroup, snap *store.Snapshot, changed map[string]bool) bool {
	if changed == nil {
		return true
	}
	norm := map[string]bool{}
	for k := range changed {
		norm[store.NormaliseRelKey(k)] = true
	}
	for _, d := range snap.DBs {
		if norm[store.NormaliseRelKey(d.RelKey)] && d.Tables[resolved.TableName] {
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
		t := pyrt.Monotonic()
		if len(r.waitingPending) > 0 && t >= r.nextPendingProb {
			r.nextPendingProb = t + PENDING_GROUP_PROBE_SECONDS
			return nil, "pending-probe"
		}
		if t >= r.nextStatScan {
			r.nextStatScan = t + WAL_FALLBACK_SECONDS
			if changed := r.wal.ScanForChanges(); len(changed) > 0 {
				pyrt.Log("[v3.30-wal-ingest] watcher_miss=yes recovered_by=stat changed=" + strings.Join(pyrt.SortedKeys(changed), ","))
				return changed, "stat-fallback"
			}
		}
		t = pyrt.Monotonic()
		if t >= r.nextSanityScan {
			r.nextSanityScan = t + WAL_SANITY_SECONDS
			return nil, "sanity"
		}
		timeout := pyrt.MinF(WAL_WAIT_SLICE_SECONDS, pyrt.MinF(pyrt.MaxF(0, r.nextStatScan-t), pyrt.MaxF(0, r.nextSanityScan-t)))
		var changed map[string]bool
		if r.wal.Available() {
			changed = r.wal.Wait(timeout)
		} else if timeout > 0 {
			runtimeSleep(timeout)
		}
		if r.wal.ConsumeForceFullScan() {
			r.nextStatScan = pyrt.Monotonic() + WAL_FALLBACK_SECONDS
			r.nextSanityScan = pyrt.Monotonic() + WAL_SANITY_SECONDS
			return nil, "watcher-recovery"
		}
		if len(changed) > 0 {
			r.nextStatScan = pyrt.Monotonic() + WAL_FALLBACK_SECONDS
			return changed, "wal"
		}
		if pyrt.FileExists(PAUSE_FILE) || r.configChanged() {
			return map[string]bool{}, "control"
		}
	}
}

func (r *Runtime) resetWalTimers() {
	r.wal.Wait(0)
	r.wal.ConsumeForceFullScan()
	t := pyrt.Monotonic()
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
			pyrt.Log("[v3.70-ui-login] main=no ingest_paused=yes checkpoint=held")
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
			pyrt.Log(fmt.Sprintf("[v3.70-ui-login] private_rebaseline_error=%s: %s", pyrt.ErrName(err), err.Error()))
		}
		if r.walEnabled {
			r.resetWalTimers()
		}
		return nil
	})
	if err != nil {
		pyrt.Log(fmt.Sprintf("[v3.70-ui-login] resume_rebaseline_error=%s: %s; ingest_paused=yes", pyrt.ErrName(err), err.Error()))
		return false
	}
	r.uiPaused = false
	pyrt.Log("[v3.70-ui-login] main=yes history_backfill=yes rebaseline=yes replay=no ingest_resumed=yes")
	return true
}

// catchErr runs fn and turns a panic into an error, as a Python except.
func catchErr(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = pyrt.PanicErr(r)
		}
	}()
	return fn()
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
		names[i] = pyrt.Repr(pyrt.CfgString(cfg, "name"))
	}
	pyrt.Log("groups.json reloaded: " + strings.Join(names, ", "))
	return true, nil
}

func (r *Runtime) startupRetry(err error, stage string) (*store.Snapshot, error) {
	pyrt.Log(fmt.Sprintf("[v3.191-snapshot-retry] stage=%s error=%s: %s discard_snapshot=yes full_reload=yes retry=1",
		stage, pyrt.ErrName(err), pystr.Head(err.Error(), 120)))
	r.db.V3191DiscardSnapshots()
	return r.db.Snapshot(true, nil, false, true)
}

func (r *Runtime) startupSnapshot() (*store.Snapshot, error) {
	snap, err := r.db.Snapshot(true, nil, false, false)
	if err == nil || !pyrt.IsSQLiteError(err) {
		return snap, err
	}
	if snap, err = r.startupRetry(err, "snapshot"); err != nil {
		return nil, err
	}
	pyrt.Log("[v3.191-snapshot-retry] stage=snapshot retry=ok")
	return snap, nil
}

func (r *Runtime) startupSync(initial *store.Snapshot) (*store.Snapshot, error) {
	err := r.syncGroups(initial, "startup-baseline", false)
	if err == nil || !pyrt.IsSQLiteError(err) {
		return initial, err
	}
	if initial, err = r.startupRetry(err, "startup-baseline"); err != nil {
		return nil, err
	}
	if err := r.syncGroups(initial, "startup-baseline", false); err != nil {
		return nil, err
	}
	pyrt.Log("[v3.191-snapshot-retry] stage=startup-baseline retry=ok")
	return initial, nil
}

func (r *Runtime) groupNames() string {
	names := make([]string, len(r.groups))
	for i, cfg := range r.groups {
		names[i] = pyrt.Repr(pyrt.CfgString(cfg, "name"))
	}
	return strings.Join(names, ", ")
}

// Run is Runtime.run; it returns only on a fatal startup error.
func (r *Runtime) Run() error {
	ingest := fmt.Sprintf("ingest=legacy-poll; poll=%.2fs; ", POLL_SECONDS)
	if r.walEnabled {
		ingest = fmt.Sprintf("ingest=wal-inotify; stat_fallback=%.1fs; sanity=%.0fs; ", WAL_FALLBACK_SECONDS, WAL_SANITY_SECONDS)
	}
	pyrt.Log("DB-native v3.5 session-diet starting; " + ingest + "checkpoint=monotonic-local-id; " +
		"images=message-resource-v2-wxgf; vision_format=jpeg-fastpath; " +
		"wechat_ui=send-only; core=pure-v3.5; legacy=none; " +
		fmt.Sprintf("session_diet=rotating-%dturn-local6x500; ", SESSION_TURN_LIMIT) +
		"screenshot_fallback=disabled")
	pyrt.Log("groups=" + r.groupNames() + "; trigger=" + pyrt.Repr(TRIGGER))
	for {
		sink, err := messageSink()
		if err != nil {
			return err
		}
		if sink != nil || pyrt.FileExists(BUS_FILE) {
			break
		}
		pyrt.Log("waiting for D-Bus send channel")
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
	r.nextStatScan = pyrt.Monotonic() + WAL_FALLBACK_SECONDS
	r.nextSanityScan = pyrt.Monotonic() + WAL_SANITY_SECONDS
	if initial, err = r.startupSync(initial); err != nil {
		return err
	}
	r.logStartupReadiness()
	if err := catchErr(func() error { return r.baselinePrivate(initial, "startup") }); err != nil {
		pyrt.Log(fmt.Sprintf("[v3.10-private] startup_baseline_error=%s: %s; private_disabled_for_process=yes", pyrt.ErrName(err), err.Error()))
		r.privateEnabled = false
	}
	ownerJobsEnsureStarted()
	pyrt.Log(fmt.Sprintf("all groups ready; shared_snapshot_dbs=%d; AT-SPI ingest disabled; DB-native image decode enabled", len(initial.DBs)))
	if err := catchErr(func() error { memoryDocsStartService(); return nil }); err != nil {
		pyrt.Log("[v3.172-memory-doc] scheduler_start_failed=" + pyrt.ErrName(err))
	}
	for {
		if err := catchErr(r.loopOnce); err != nil {
			// Python lets an unexpected exception end run(); the container
			// supervisor restarts the bot child. Keep that contract.
			return err
		}
	}
}

// loopOnce is one iteration of the main while-loop: gates, wait for work,
// snapshot, refresh configuration and private chats, ingest each group.
func (r *Runtime) loopOnce() error {
	if proceed, err := r.loopGates(); !proceed || err != nil {
		return err
	}
	groupChanged, err := r.reloadConfigs()
	if err != nil {
		return err
	}
	changed, wake := r.waitForWork(groupChanged)
	if wake == "control" {
		return nil
	}
	pollStarted := pyrt.Monotonic()
	snap, groupChanged, err := r.loopSnapshot(changed, wake, groupChanged)
	if err != nil || snap == nil {
		return err
	}
	r.loopRefresh(snap, groupChanged)
	totalNew, err := r.ingestGroups(snap, changed)
	if err != nil {
		return err
	}
	elapsed := pyrt.Monotonic() - pollStarted
	if totalNew > 0 {
		pyrt.Log(fmt.Sprintf("poll complete; new=%d; wake=%s; dbs=%d; refreshed=%d; reused=%d; refresh=%.2fs; scan=%.2fs",
			totalNew, wake, len(snap.DBs), snap.RefreshedDBs, snap.ReusedDBs, snap.RefreshSeconds, elapsed))
		if r.walEnabled && (wake == "stat-fallback" || wake == "sanity" || wake == "watcher-recovery") {
			pyrt.Log(fmt.Sprintf("[v3.30-wal-ingest] fallback_caught=yes reason=%s new=%d watcher_miss_possible=yes", wake, totalNew))
		}
	}
	r.images.GC(false)
	if !r.walEnabled {
		runtimeSleep(pyrt.MaxF(0.05, POLL_SECONDS-elapsed))
	}
	return nil
}

// loopGates holds ingest while the desktop client is logged out or the
// pause file exists, and rebaselines everything when a pause ends.
func (r *Runtime) loopGates() (bool, error) {
	if !r.uiLoginGate() {
		runtimeSleep(0.5)
		return false, nil
	}
	if pyrt.FileExists(PAUSE_FILE) {
		if !r.pauseLogged {
			pyrt.Log("paused by " + PAUSE_FILE)
			r.pauseLogged = true
		}
		runtimeSleep(0.5)
		return false, nil
	}
	if !r.pauseLogged {
		return true, nil
	}
	snap, err := r.db.Snapshot(true, nil, false, true)
	if err != nil {
		return false, err
	}
	pyrt.Log("resumed; history-backfilling then re-baselining all group checkpoints without replay")
	if err := r.syncGroups(snap, "resume", true); err != nil {
		return false, err
	}
	if err := catchErr(func() error { return r.baselinePrivate(snap, "resume") }); err != nil {
		pyrt.Log(fmt.Sprintf("[v3.10-private] resume_baseline_error=%s: %s", pyrt.ErrName(err), err.Error()))
	}
	if r.walEnabled {
		r.resetWalTimers()
	}
	r.pauseLogged = false
	return true, nil
}

// loopSnapshot takes the poll's snapshot, then registers newly joined
// groups and activates pending ones, re-snapshotting after either. A nil
// snapshot with no error means the snapshot failed and the pass is over.
func (r *Runtime) loopSnapshot(changed map[string]bool, wake string, groupChanged bool) (*store.Snapshot, bool, error) {
	var changedKeys []string
	if changed != nil {
		changedKeys = pyrt.SortedKeys(changed)
	}
	snap, err := r.db.Snapshot(groupChanged || wake == "pending-probe", changedKeys, changed != nil, false)
	if err != nil {
		pyrt.Log(fmt.Sprintf("DB snapshot error: %s: %s", pyrt.ErrName(err), err.Error()))
		runtimeSleep(POLL_SECONDS)
		return nil, groupChanged, nil
	}
	if r.walEnabled {
		r.wal.UpdateRelKeys(r.db.AllKeys())
	}
	probe := changed == nil
	for k := range changed {
		if strings.HasPrefix(store.NormaliseRelKey(k), "contact/contact.db") {
			probe = true
		}
	}
	registered := 0
	if probe {
		if registered, err = r.autoRegisterGroups(snap, wake); err != nil {
			return nil, groupChanged, err
		}
	}
	if registered > 0 {
		reloaded, err := r.reloadConfigs()
		if err != nil {
			return nil, groupChanged, err
		}
		groupChanged = reloaded || groupChanged
		if snap, err = r.freshSnapshot(); err != nil {
			return nil, groupChanged, err
		}
	}
	activated, err := r.syncPendingGroups(snap, "pending-discovery")
	if err != nil {
		return nil, groupChanged, err
	}
	if activated > 0 {
		if snap, err = r.freshSnapshot(); err != nil {
			return nil, groupChanged, err
		}
	}
	return snap, groupChanged, nil
}

// freshSnapshot takes a full snapshot and updates the watched keys.
func (r *Runtime) freshSnapshot() (*store.Snapshot, error) {
	snap, err := r.db.Snapshot(true, nil, false, true)
	if err != nil {
		return nil, err
	}
	if r.walEnabled {
		r.wal.UpdateRelKeys(r.db.AllKeys())
	}
	return snap, nil
}

// loopRefresh applies a groups.json hot reload, polls private chats and
// updates each group's desktop window title.
func (r *Runtime) loopRefresh(snap *store.Snapshot, groupChanged bool) {
	if groupChanged {
		if err := catchErr(func() error { return r.syncGroups(snap, "groups-hot-reload", false) }); err != nil {
			pyrt.Log(fmt.Sprintf("group hot-reload resolution error: %s: %s", pyrt.ErrName(err), err.Error()))
		}
	}
	if err := catchErr(func() error { _, err := r.pollPrivate(snap); return err }); err != nil {
		pyrt.Log(fmt.Sprintf("[v3.10-private] poll_error=%s: %s", pyrt.ErrName(err), err.Error()))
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
}

// ingestGroups reads each touched group's new messages, hands them to its
// worker and advances the checkpoint.
func (r *Runtime) ingestGroups(snap *store.Snapshot, changed map[string]bool) (int, error) {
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
			pyrt.Log(fmt.Sprintf("group=%s DB read error: %s: %s", pyrt.Repr(name), pyrt.ErrName(err), err.Error()))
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
			pyrt.Log(fmt.Sprintf("group=%s history-only filter error: %s: %s; retry_next_poll=yes", pyrt.Repr(name), pyrt.ErrName(err), err.Error()))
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
			return totalNew, err
		}
		totalNew += len(dispatch)
		pyrt.Log(fmt.Sprintf("group=%s new=%d checkpoint=%d worker_q=%d", pyrt.Repr(name), len(dispatch), e.cursor, e.worker.q.Len()))
	}
	return totalNew, nil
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
func ErrName(err error) string { return pyrt.ErrName(err) }
