// Port of bot/chatwarden/worker.py (GroupWorker core) and worker_reply.py.
//
// Python's GroupWorker relies on the GIL for its many small dicts. Here
// w.mu guards that per-worker routing state (recent, pending, recent_text,
// recent_app, pending_image_edit, followups, vision anchors, bursts); every
// access takes it for a short section and it is never held across a send,
// a model call or a sleep. The explicit Python locks keep their own mutexes.
package cw

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

// eventQueue is queue.Queue: unbounded FIFO; nil is the stop sentinel.
type eventQueue struct {
	mu    sync.Mutex
	cond  *sync.Cond
	items []*store.Event
}

func newEventQueue() *eventQueue {
	q := &eventQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *eventQueue) Put(ev *store.Event) {
	q.mu.Lock()
	q.items = append(q.items, ev)
	q.mu.Unlock()
	q.cond.Broadcast()
}

// Get waits up to timeout; ok=false means it timed out.
func (q *eventQueue) Get(timeout time.Duration) (*store.Event, bool) {
	deadline := time.Now().Add(timeout)
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 {
		left := time.Until(deadline)
		if left <= 0 {
			return nil, false
		}
		t := time.AfterFunc(left, q.cond.Broadcast)
		q.cond.Wait()
		t.Stop()
	}
	ev := q.items[0]
	q.items = q.items[1:]
	return ev, true
}

// Len is queue.qsize().
func (q *eventQueue) Len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// Locked runs fn with the queue contents (q.queue under q.mutex).
func (q *eventQueue) Locked(fn func(items *[]*store.Event)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	fn(&q.items)
}

// GroupWorker is worker.GroupWorker.
type GroupWorker struct {
	resolved         *store.ResolvedGroup
	groupCfg         pyrt.GroupCfg
	chatName         string
	imagePipeline    *ImagePipeline
	voicePipeline    *VoicePipeline
	emoticonPipeline *EmoticonPipeline
	profiles         any
	botWxid          string
	ownerWxid        string
	imageMaxAge      float64
	pendingWait      float64

	q        *eventQueue
	stopped  chan struct{}
	stopOnce sync.Once

	mu                  sync.Mutex
	recent              map[string]*ImageRef
	recentText          map[string]*recentTextEntry
	pendingImageEdit    map[string]*pendingEdit
	recentApp           map[string]*recentAppEntry
	pending             map[string]*PendingTrigger
	insertSeq           map[string]int64 // dict insertion order of pending/followups
	insertNext          int64
	followups           map[string]*followupLease
	v396LastVision      map[string]*visionAnchor
	v3222LastLooks      map[string]*v3222LastLook
	adjacentQuoteMaxAge float64
	appContextMaxChars  int
	followupTTL         float64
	followupGateQueue   chan *store.Event
	followupGateSlot    chan struct{}
	voiceSlots          chan struct{}
	gateStateMu         sync.Mutex
	followupGateGen     map[string]int64
	replyTextMax        int
	replyVisionMax      int
	replyMax            int
	replyStateMu        sync.Mutex
	replyGeneration     int64
	replySenderMu       sync.Mutex
	replySenderJobs     map[string]int
	replyBlockedSenders map[string]bool
	replyDeferredEvents map[string][]*store.Event
	reachMaxInflight    int
	reachQueue          chan *reachJob
	reachSlots          chan struct{}
	reachStateMu        sync.Mutex
	reachGeneration     int64
	quoteBefore         int
	quoteAfter          int
	quoteMaxChars       int
	replyDispatcher     replySubmitter
	sendMu              sync.Mutex // _v392_send_lock
	welcomeEnabled      bool
	burst               map[string]*burstState
	proactive           proactiveState
}

func newSemaphore(n int) chan struct{} { return make(chan struct{}, n) }

// Test hooks: the scenario harness drives workers synchronously, as the
// Python harness does with its thread shim.
var (
	startWorkerLoops = true
	// Background jobs run like Python threads: a panic is logged and ends
	// only that job.
	goAsync   = pyrt.GoRecover("worker-async")
	afterFunc = func(d time.Duration, f func()) interface{ Stop() bool } { return time.AfterFunc(d, f) }
)

var newReplyDispatcherHook = func(name string, maxOutstanding int, laneLimits, laneMax map[string]int, logger func(string)) (replySubmitter, error) {
	return NewReplyDispatcher(name, maxOutstanding, laneLimits, laneMax, logger)
}

// replySubmitter is the ReplyDispatcher surface a worker uses.
type replySubmitter interface {
	Submit(job *ReplyJob) (bool, error)
	Stop()
}

// NewGroupWorker is GroupWorker.__init__; it starts the worker goroutines.
func NewGroupWorker(resolved *store.ResolvedGroup, imagePipeline *ImagePipeline, profiles any, botWxid, ownerWxid string) *GroupWorker {
	w := &GroupWorker{
		resolved: resolved, groupCfg: resolved.GroupCfg, chatName: resolved.ChatName,
		imagePipeline: imagePipeline, profiles: profiles, botWxid: botWxid, ownerWxid: ownerWxid,
		q: newEventQueue(), stopped: make(chan struct{}),
		recent: map[string]*ImageRef{}, recentText: map[string]*recentTextEntry{},
		pendingImageEdit: map[string]*pendingEdit{}, recentApp: map[string]*recentAppEntry{},
		pending: map[string]*PendingTrigger{}, followups: map[string]*followupLease{}, insertSeq: map[string]int64{},
		v396LastVision: map[string]*visionAnchor{}, v3222LastLooks: map[string]*v3222LastLook{}, followupGateGen: map[string]int64{},
		replySenderJobs: map[string]int{}, replyBlockedSenders: map[string]bool{},
		replyDeferredEvents: map[string][]*store.Event{}, burst: map[string]*burstState{},
	}
	w.refreshNewcomerWelcomeEnabled()
	v3213SetRoom(resolved)
	if imagePipeline != nil && imagePipeline.db != nil {
		w.voicePipeline = NewVoicePipeline(imagePipeline.db, "")
	}
	w.emoticonPipeline = NewEmoticonPipeline("", "")
	decisionInitialize()
	w.imageMaxAge = pyrt.EnvFloat("CW_V3_IMAGE_PAIR_MAX_AGE", "120")
	w.pendingWait = pyrt.EnvFloat("CW_V3_NEXT_IMAGE_WAIT", "8")
	w.adjacentQuoteMaxAge = pyrt.MaxF(1.0, pyrt.EnvFloat("CW_V3_ADJACENT_QUOTE_MAX_AGE", "15"))
	w.appContextMaxChars = pyrt.MaxI(1000, pyrt.EnvInt("CW_V321_APP_CONTEXT_MAX_CHARS", "12000"))
	name := pyrt.Repr(w.chatName)
	pyrt.Log(fmt.Sprintf("[v3.21-appmsg] group=%s links=type4+type5 merged_record=type19 miniprogram=unchanged adjacent=%.0fs max_chars=%d record_media=text-only",
		name, w.adjacentQuoteMaxAge, w.appContextMaxChars))
	pyrt.Log("[v3.22-imagegen] group=" + name + " enabled=yes mode=text-to-image async=yes global_concurrency=1 " +
		"backend=imagegen-gateway image_edit=single-reference-v3.23 proactive_trigger=no")
	pyrt.Log("[v3.23-image-edit] group=" + name + " enabled=yes sources=adjacent+quoted-image+quoted-emoticon single_reference=yes " +
		"explicit_mention_required=yes proactive_trigger=no ordinary_stickers=wake-no")

	w.followupTTL = pyrt.MaxF(1.0, pyrt.EnvFloat("CW_V36_FOLLOWUP_TTL_SEC", "180"))
	w.followupGateQueue = make(chan *store.Event, 1)
	w.followupGateSlot = newSemaphore(1)
	w.voiceSlots = newSemaphore(2)
	w.replyTextMax = pyrt.MaxI(1, pyrt.EnvInt("CW_V335_TEXT_MAX_OUTSTANDING_PER_GROUP", "8"))
	w.replyVisionMax = pyrt.MaxI(1, pyrt.EnvInt("CW_V335_VISION_MAX_OUTSTANDING_PER_GROUP", "4"))
	w.replyMax = w.replyTextMax + w.replyVisionMax
	w.reachMaxInflight = pyrt.MaxI(1, pyrt.EnvInt("CW_V325_REACH_MAX_INFLIGHT_PER_GROUP", "2"))
	w.reachQueue = make(chan *reachJob, w.reachMaxInflight)
	w.reachSlots = newSemaphore(w.reachMaxInflight)

	pyrt.Log(fmt.Sprintf("[v3.15-semantic-followup] group=%s ttl=%.0fs turn_limit=none semantic_gate=text-light+media-integrated", name, w.followupTTL))
	pyrt.Log(fmt.Sprintf("[v3.24-followup-gate] group=%s pure_text=yes route=llm-classifier async=yes session=no "+
		"gateway_timeout=4s client_timeout=5s effort=low context=%dx%d media_fallback=v3.15-integrated fail_closed=yes",
		name, FOLLOWUP_GATE_CONTEXT_MESSAGES, FOLLOWUP_GATE_CONTEXT_CHARS))

	w.quoteBefore = pyrt.MaxI(0, pyrt.EnvInt("CW_V37_QUOTE_BEFORE", "5"))
	w.quoteAfter = pyrt.MaxI(0, pyrt.EnvInt("CW_V37_QUOTE_AFTER", "3"))
	w.quoteMaxChars = pyrt.MaxI(120, pyrt.EnvInt("CW_V37_QUOTE_MESSAGE_MAX_CHARS", "500"))
	pyrt.Log(fmt.Sprintf("[v3.7-quote-context] group=%s before=%d after=%d max_chars=%d history_images=text-only",
		name, w.quoteBefore, w.quoteAfter, w.quoteMaxChars))
	pyrt.Log("[v3.8-quote-image] group=" + name + " quoted_target=vision surrounding_history_images=text-only " +
		"exact_quoted_media_over_recent=yes fallback=v3.7-text-only")

	w.initProactive()

	pyrt.Log("[v3.100-newcomer-welcome] group=" + name + " enabled=" + pyrt.YesNo(w.welcomeEnabled) +
		" source=type10000 async=text-dispatch session=no fallback=fixed")

	w.replyDispatcher, _ = newReplyDispatcherHook("wechat-v335-reply-"+w.chatName, w.replyMax,
		map[string]int{"text": 1, "vision": 2},
		map[string]int{"text": w.replyTextMax, "vision": w.replyVisionMax}, pyrt.Log)
	ownerJobsRegisterGroupWorker(w)
	pyrt.Log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s enabled=yes max_outstanding=%d text_outstanding=%d vision_outstanding=%d "+
		"text_concurrency=1 vision_concurrency=2 same_sender_serial=yes context_snapshot=yes late_send_guard=yes",
		name, w.replyMax, w.replyTextMax, w.replyVisionMax))

	if startWorkerLoops {
		go w.reachRun()
	}
	pyrt.Log(fmt.Sprintf("[v3.29-reach-hardening] group=%s dispatcher=single-thread max_inflight=%d late_send_guard=yes", name, w.reachMaxInflight))
	if startWorkerLoops {
		go w.v3144FollowupGateRun()
		go w.run()
	}
	return w
}

// ChatName, Stopped, ReplyGeneration and ReplySendManyGuarded implement
// OwnerGroupWorker.
func (w *GroupWorker) ChatName() string { return w.chatName }

func (w *GroupWorker) Stopped() bool {
	select {
	case <-w.stopped:
		return true
	default:
		return false
	}
}

func (w *GroupWorker) ReplyGeneration() int64 {
	w.replyStateMu.Lock()
	defer w.replyStateMu.Unlock()
	return w.replyGeneration
}

func (w *GroupWorker) ReplySendManyGuarded(generation int64, texts []string) (bool, error) {
	_, ok, err := w.replySendManyGuarded(generation, texts, nil)
	return ok, err
}

// Update is GroupWorker.update.
func (w *GroupWorker) Update(resolved *store.ResolvedGroup, profiles any) {
	if resolved != nil {
		w.mu.Lock()
		w.resolved = resolved
		w.groupCfg = resolved.GroupCfg
		w.mu.Unlock()
		v3213SetRoom(resolved)
		w.refreshProactiveEnabled()
		w.refreshNewcomerWelcomeEnabled()
	}
	if profiles != nil {
		w.profiles = profiles
	}
}

func (w *GroupWorker) cfg() pyrt.GroupCfg {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.groupCfg
}

func (w *GroupWorker) Put(ev *store.Event) { w.q.Put(ev) }

func (w *GroupWorker) setStopped() { w.stopOnce.Do(func() { close(w.stopped) }) }

// Stop is GroupWorker.stop.
func (w *GroupWorker) Stop() {
	w.replyStateMu.Lock()
	w.setStopped()
	w.replyGeneration++
	w.replyStateMu.Unlock()
	if w.replyDispatcher != nil {
		w.replyDispatcher.Stop()
	}
	w.gateStateMu.Lock()
	w.followupGateGen = map[string]int64{}
	w.gateStateMu.Unlock()
	select {
	case w.followupGateQueue <- nil:
	default:
	}
	w.reachStateMu.Lock()
	w.setStopped()
	w.reachGeneration++
	w.reachStateMu.Unlock()
	// Drop queued-but-not-started Reach work immediately.
	for drained := false; !drained; {
		select {
		case job := <-w.reachQueue:
			if job != nil {
				select {
				case <-w.reachSlots:
				default:
				}
			}
		default:
			drained = true
		}
	}
	select {
	case w.reachQueue <- nil:
	default:
	}
	ownerJobsUnregisterGroupWorker(w)
	w.q.Put(nil)
}

func (w *GroupWorker) legacySender(senderWxid, display string) string {
	if senderWxid != "" && senderWxid == w.ownerWxid {
		return "me"
	}
	if senderWxid == "" && display == ownerDisplay() {
		return "me"
	}
	if senderWxid != "" || display != "" {
		return "other"
	}
	return "unknown"
}

const _V315_NO_REPLY_MARKER = "[V3.15_FOLLOWUP_NOT_ADDRESSED]"

func (w *GroupWorker) expire() error {
	t := pyrt.Monotonic()
	w.followupPrune(t)
	w.v396PruneLastVision(t)
	w.v3211PruneBurst(t)
	w.mu.Lock()
	for sender, cached := range w.recentApp {
		if cached.created > 0 && t-cached.created <= w.adjacentQuoteMaxAge {
			continue
		}
		delete(w.recentApp, sender)
	}
	var stale []*ImageRef
	for sender, ref := range w.recent {
		if t-ref.Created <= w.imageMaxAge {
			continue
		}
		delete(w.recent, sender)
		stale = append(stale, ref)
	}
	var expired []string
	for _, sender := range w.orderedKeys("p:", pyrt.SortedKeys(w.pending)) {
		if t-w.pending[sender].Created > w.pendingWait {
			expired = append(expired, sender)
		}
	}
	w.mu.Unlock()
	for _, ref := range stale {
		w.cleanupImageRef(ref)
	}
	// Remove and notify one trigger at a time, as Python does: if a notice
	// fails, the triggers not reached yet stay pending for the next tick.
	for _, sender := range expired {
		w.mu.Lock()
		p := w.pending[sender]
		delete(w.pending, sender)
		w.mu.Unlock()
		if p == nil {
			continue
		}
		ev := p.Event
		pyrt.Log(fmt.Sprintf("group=%s pending next-image trigger expired local_id=%d; generation suppressed", pyrt.Repr(w.chatName), ev.LocalID))
		if pyrt.Truthy(ev.Get("_v3206_quoted_image")) {
			pyrt.Log(fmt.Sprintf("[v3.206-pending-expired] group=%s local_id=%d notice=suppressed reason=quoted-image", pyrt.Repr(w.chatName), ev.LocalID))
			continue
		}
		if err := w.sendFixed("我还没收到你说的那张图。"); err != nil {
			return err
		}
	}
	return nil
}

func senderKeyOf(sender string) string {
	if sender != "" {
		return "dbwxid:" + sender
	}
	return "dbwxid:unknown"
}

// handle is GroupWorker._handle.
func (w *GroupWorker) handle(ev *store.Event) error {
	if err := w.expire(); err != nil {
		return err
	}
	if w.cfg()["muted"] == true {
		return nil
	}
	if title := pystr.Strip(ev.ChatDisplayName); title != "" {
		updateGroupUITitle(w.chatName, title)
	}
	sender := ev.SenderUsername
	text := ev.Text
	if sender != "" && sender == w.botWxid {
		return nil
	}
	if (sender == "" || sender == "unknown") && looksLikeOurMessage(w.chatName, text) {
		return nil
	}
	if ev.LocalType == 10000 {
		if err := saveMessage(w.chatName, senderKeyOf(sender), text); err != nil {
			return err
		}
		return w.v3100HandleSystemMessage(ev)
	}
	if w.v335DeferIfBlocked(ev) {
		return nil
	}
	w.followupNoteIntervening(sender)
	w.v3211NoteMessage(ev)
	if ev.LocalType == 34 {
		return w.handleVoice(ev)
	}
	if ev.LocalType == 3 || ev.MsgType == "图片" {
		w.mu.Lock()
		delete(w.recentApp, sender)
		w.mu.Unlock()
		if err := w.v3213SaveImageMarker(senderKeyOf(sender), ev.LocalID); err != nil {
			return err
		}
		w.v39NoteVisualContext(ev)
		return w.handleImage(ev)
	}
	if ev.LocalType == 47 {
		w.mu.Lock()
		delete(w.recentApp, sender)
		w.mu.Unlock()
		ev = ev.Copy()
		ev.Text = "[表情]"
		if err := saveMessage(w.chatName, senderKeyOf(sender), "[表情]"); err != nil {
			return err
		}
		w.v39NoteVisualContext(ev)
		return w.handleEmoticon(ev)
	}
	w.rememberAdjacentApp(ev)
	if err := saveMessage(w.chatName, senderKeyOf(sender), text); err != nil {
		return err
	}
	return w.handleText(ev)
}

// run is GroupWorker._run.
func (w *GroupWorker) run() {
	pyrt.Log("group-worker started for=" + pyrt.Repr(w.chatName))
	for !w.Stopped() {
		ev, ok := w.q.Get(250 * time.Millisecond)
		if !ok {
			if err := w.expire(); err != nil {
				w.logWorkerError(err)
			}
			continue
		}
		if ev == nil {
			break
		}
		w.dispatchQueued(ev)
	}
	w.mu.Lock()
	refs := make([]*ImageRef, 0, len(w.recent))
	for _, r := range w.recent {
		refs = append(refs, r)
	}
	w.mu.Unlock()
	for _, r := range refs {
		w.cleanupImageRef(r)
	}
	pyrt.Log("group-worker stopped for=" + pyrt.Repr(w.chatName))
}

func (w *GroupWorker) dispatchQueued(ev *store.Event) {
	defer func() {
		if r := recover(); r != nil {
			err, ok := r.(error)
			if !ok {
				err = pyrt.NewErr("RuntimeError", "%v", r)
			}
			w.logWorkerError(err)
		}
	}()
	var err error
	switch {
	case ev.GetString("_v3144_control") == "followup_gate_result":
		err = w.v3144ResumeFollowupGate(ev)
	case ev.GetString("_v3205_control") == "voice_result":
		err = w.v3205ResumeVoice(ev)
	case ev.GetString("_v335_control") == "resume_sender":
		err = w.v335ResumeSender(ev.GetString("sender_key"))
	default:
		err = w.handle(ev)
	}
	if err != nil {
		w.logWorkerError(err)
	}
}

func (w *GroupWorker) logWorkerError(err error) {
	name := pyrt.Repr(w.chatName)
	var ve *VisionGenerationError
	if errors.As(err, &ve) {
		pyrt.Log(fmt.Sprintf("[v3.14-vision-retry] group=%s exhausted_notice=yes error=%s", name, pyrt.ErrName(err)))
		if serr := w.sendFixed("这次识图链路失败了，你可以稍后再试一次。"); serr != nil {
			pyrt.Log(fmt.Sprintf("[v3.14-vision-retry] group=%s exhausted_notice=failed error=%s: %s", name, pyrt.ErrName(serr), serr.Error()))
		}
		return
	}
	pyrt.Log(fmt.Sprintf("group=%s worker error: %s: %s", name, pyrt.ErrName(err), err.Error()))
}

// orderedKeys returns keys in Python dict insertion order (w.mu held).
func (w *GroupWorker) orderedKeys(prefix string, keys []string) []string {
	sort.SliceStable(keys, func(i, j int) bool { return w.insertSeq[prefix+keys[i]] < w.insertSeq[prefix+keys[j]] })
	return keys
}

// noteInsertLocked records a new key's position; an existing key keeps it,
// as assigning to an existing dict key does.
func (w *GroupWorker) noteInsertLocked(prefix, key string, exists bool) {
	if !exists {
		w.insertNext++
		w.insertSeq[prefix+key] = w.insertNext
	}
}

func (w *GroupWorker) setPendingLocked(sender string, p *PendingTrigger) {
	_, exists := w.pending[sender]
	w.noteInsertLocked("p:", sender, exists)
	w.pending[sender] = p
}
