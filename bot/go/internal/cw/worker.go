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
	"strings"
	"sync"
	"time"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

// eventQueue is queue.Queue: unbounded FIFO; nil is the stop sentinel.
type eventQueue struct {
	mu    sync.Mutex
	cond  *sync.Cond
	items []*Event
}

func newEventQueue() *eventQueue {
	q := &eventQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *eventQueue) Put(ev *Event) {
	q.mu.Lock()
	q.items = append(q.items, ev)
	q.mu.Unlock()
	q.cond.Broadcast()
}

// Get waits up to timeout; ok=false means it timed out.
func (q *eventQueue) Get(timeout time.Duration) (*Event, bool) {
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
func (q *eventQueue) Locked(fn func(items *[]*Event)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	fn(&q.items)
}

// GroupWorker is worker.GroupWorker.
type GroupWorker struct {
	resolved         *ResolvedGroup
	groupCfg         GroupCfg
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
	adjacentQuoteMaxAge float64
	appContextMaxChars  int
	followupTTL         float64
	followupGateQueue   chan *Event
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
	replyDeferredEvents map[string][]*Event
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
	goAsync   = goRecover("worker-async")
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
func NewGroupWorker(resolved *ResolvedGroup, imagePipeline *ImagePipeline, profiles any, botWxid, ownerWxid string) *GroupWorker {
	w := &GroupWorker{
		resolved: resolved, groupCfg: resolved.GroupCfg, chatName: resolved.ChatName,
		imagePipeline: imagePipeline, profiles: profiles, botWxid: botWxid, ownerWxid: ownerWxid,
		q: newEventQueue(), stopped: make(chan struct{}),
		recent: map[string]*ImageRef{}, recentText: map[string]*recentTextEntry{},
		pendingImageEdit: map[string]*pendingEdit{}, recentApp: map[string]*recentAppEntry{},
		pending: map[string]*PendingTrigger{}, followups: map[string]*followupLease{}, insertSeq: map[string]int64{},
		v396LastVision: map[string]*visionAnchor{}, followupGateGen: map[string]int64{},
		replySenderJobs: map[string]int{}, replyBlockedSenders: map[string]bool{},
		replyDeferredEvents: map[string][]*Event{}, burst: map[string]*burstState{},
	}
	w.refreshNewcomerWelcomeEnabled()
	if imagePipeline != nil && imagePipeline.db != nil {
		w.voicePipeline = NewVoicePipeline(imagePipeline.db, "")
	}
	w.emoticonPipeline = NewEmoticonPipeline("", "")
	decisionInitialize()
	w.imageMaxAge = envFloat("CW_V3_IMAGE_PAIR_MAX_AGE", "120")
	w.pendingWait = envFloat("CW_V3_NEXT_IMAGE_WAIT", "8")
	w.adjacentQuoteMaxAge = maxF(1.0, envFloat("CW_V3_ADJACENT_QUOTE_MAX_AGE", "15"))
	w.appContextMaxChars = maxI(1000, envInt("CW_V321_APP_CONTEXT_MAX_CHARS", "12000"))
	name := repr(w.chatName)
	log(fmt.Sprintf("[v3.21-appmsg] group=%s links=type4+type5 merged_record=type19 miniprogram=unchanged adjacent=%.0fs max_chars=%d record_media=text-only",
		name, w.adjacentQuoteMaxAge, w.appContextMaxChars))
	log("[v3.22-imagegen] group=" + name + " enabled=yes mode=text-to-image async=yes global_concurrency=1 " +
		"backend=imagegen-gateway image_edit=single-reference-v3.23 proactive_trigger=no")
	log("[v3.23-image-edit] group=" + name + " enabled=yes sources=adjacent+quoted-image+quoted-emoticon single_reference=yes " +
		"explicit_mention_required=yes proactive_trigger=no ordinary_stickers=wake-no")

	w.followupTTL = maxF(1.0, envFloat("CW_V36_FOLLOWUP_TTL_SEC", "180"))
	w.followupGateQueue = make(chan *Event, 1)
	w.followupGateSlot = newSemaphore(1)
	w.voiceSlots = newSemaphore(2)
	w.replyTextMax = maxI(1, envInt("CW_V335_TEXT_MAX_OUTSTANDING_PER_GROUP", "8"))
	w.replyVisionMax = maxI(1, envInt("CW_V335_VISION_MAX_OUTSTANDING_PER_GROUP", "4"))
	w.replyMax = w.replyTextMax + w.replyVisionMax
	w.reachMaxInflight = maxI(1, envInt("CW_V325_REACH_MAX_INFLIGHT_PER_GROUP", "2"))
	w.reachQueue = make(chan *reachJob, w.reachMaxInflight)
	w.reachSlots = newSemaphore(w.reachMaxInflight)

	log(fmt.Sprintf("[v3.15-semantic-followup] group=%s ttl=%.0fs turn_limit=none semantic_gate=text-light+media-integrated", name, w.followupTTL))
	log(fmt.Sprintf("[v3.24-followup-gate] group=%s pure_text=yes route=llm-classifier async=yes session=no "+
		"gateway_timeout=4s client_timeout=5s effort=low context=%dx%d media_fallback=v3.15-integrated fail_closed=yes",
		name, FOLLOWUP_GATE_CONTEXT_MESSAGES, FOLLOWUP_GATE_CONTEXT_CHARS))

	w.quoteBefore = maxI(0, envInt("CW_V37_QUOTE_BEFORE", "5"))
	w.quoteAfter = maxI(0, envInt("CW_V37_QUOTE_AFTER", "3"))
	w.quoteMaxChars = maxI(120, envInt("CW_V37_QUOTE_MESSAGE_MAX_CHARS", "500"))
	log(fmt.Sprintf("[v3.7-quote-context] group=%s before=%d after=%d max_chars=%d history_images=text-only",
		name, w.quoteBefore, w.quoteAfter, w.quoteMaxChars))
	log("[v3.8-quote-image] group=" + name + " quoted_target=vision surrounding_history_images=text-only " +
		"exact_quoted_media_over_recent=yes fallback=v3.7-text-only")

	w.initProactive()

	log("[v3.100-newcomer-welcome] group=" + name + " enabled=" + yesNo(w.welcomeEnabled) +
		" source=type10000 async=text-dispatch session=no fallback=fixed")

	w.replyDispatcher, _ = newReplyDispatcherHook("wechat-v335-reply-"+w.chatName, w.replyMax,
		map[string]int{"text": 1, "vision": 2},
		map[string]int{"text": w.replyTextMax, "vision": w.replyVisionMax}, log)
	ownerJobsRegisterGroupWorker(w)
	log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s enabled=yes max_outstanding=%d text_outstanding=%d vision_outstanding=%d "+
		"text_concurrency=1 vision_concurrency=2 same_sender_serial=yes context_snapshot=yes late_send_guard=yes",
		name, w.replyMax, w.replyTextMax, w.replyVisionMax))

	if startWorkerLoops {
		go w.reachRun()
	}
	log(fmt.Sprintf("[v3.29-reach-hardening] group=%s dispatcher=single-thread max_inflight=%d late_send_guard=yes", name, w.reachMaxInflight))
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
func (w *GroupWorker) Update(resolved *ResolvedGroup, profiles any) {
	if resolved != nil {
		w.mu.Lock()
		w.resolved = resolved
		w.groupCfg = resolved.GroupCfg
		w.mu.Unlock()
		w.refreshProactiveEnabled()
		w.refreshNewcomerWelcomeEnabled()
	}
	if profiles != nil {
		w.profiles = profiles
	}
}

func (w *GroupWorker) cfg() GroupCfg {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.groupCfg
}

func (w *GroupWorker) Put(ev *Event) { w.q.Put(ev) }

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
	if senderWxid == "" && display == envStr("CW_OWNER_DISPLAY", "Owner") {
		return "me"
	}
	if senderWxid != "" || display != "" {
		return "other"
	}
	return "unknown"
}

const _V315_NO_REPLY_MARKER = "[V3.15_FOLLOWUP_NOT_ADDRESSED]"

func (w *GroupWorker) expire() error {
	t := monotonic()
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
	for _, sender := range w.orderedKeys("p:", sortedKeys(w.pending)) {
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
		log(fmt.Sprintf("group=%s pending next-image trigger expired local_id=%d; generation suppressed", repr(w.chatName), ev.LocalID))
		if truthy(ev.Get("_v3206_quoted_image")) {
			log(fmt.Sprintf("[v3.206-pending-expired] group=%s local_id=%d notice=suppressed reason=quoted-image", repr(w.chatName), ev.LocalID))
			continue
		}
		if err := w.sendFixed("我还没收到你说的那张图。"); err != nil {
			return err
		}
	}
	return nil
}

func (w *GroupWorker) runReplyJob(work *FormalReplyWork) error {
	generation := work.Generation
	ev := work.Event.Copy()
	imagePath := work.ImagePath
	providerPrompt := work.ProviderPrompt
	sender := work.Sender
	display := work.Display
	legacy := work.LegacySender
	cfg := work.GroupCfg
	snap := work.ContextSnapshot
	queuedAt := work.QueuedAt
	visualSource := orStr(work.MediaVisualSource, map[bool]string{true: "resolved", false: "none"}[imagePath != ""])
	mediaRoute := orStr(work.MediaRoute, "host_fallback")
	ev.Set("_research_context", snap)
	ev.Set("_research_group_cfg", cfg)
	name := repr(w.chatName)

	if !w.replyJobCurrent(generation) {
		log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s local_id=%d dropped=yes reason=stale-before-provider", name, ev.LocalID))
		return nil
	}
	if imagePath != "" && work.HasImageLocalID && work.ImageLocalID != 0 {
		w.v396NoteVisionSource(ev, work.ImageLocalID, "attempt", "")
	}
	if imagePath != "" {
		upgraded, err := w.v396UpgradeVisionPath(work, imagePath)
		if err != nil {
			var tiny *ImageResourceIncompleteError
			var text string
			if errors.As(err, &tiny) {
				log(fmt.Sprintf("[v3.96-vision-quality] group=%s local_id=%d provider_suppressed=yes reason=tiny-thumbnail-original-pending error=%s",
					name, ev.LocalID, errName(err)))
				text = "这张图现在只拿到了低清缩略图，原图还没加载完整。我先不瞎猜，等几秒再让我看一次。"
			} else {
				log(fmt.Sprintf("[v3.96-vision-quality] group=%s local_id=%d provider_suppressed=yes reason=quality-upgrade-error error=%s: %s",
					name, ev.LocalID, errName(err), pystr.Head(err.Error(), 180)))
				text = "这张图的原图资源暂时没准备好，我现在不硬猜。等几秒再让我看一次。"
			}
			sent, err := w.replySendFixedGuarded(generation, ev, text)
			if err != nil {
				return err
			}
			if sent {
				w.followupAfterSuccess(ev)
			}
			return nil
		}
		imagePath = upgraded
	}

	started := monotonic()
	dbAge := 0.0
	if ev.Timestamp != 0 {
		dbAge = maxF(0, now()-float64(ev.Timestamp))
	}
	dispatchWait := maxF(0, started-queuedAt)
	log(fmt.Sprintf("group=%s trigger local_id=%d from=%s db_age=%.2fs image=%s; calling native backend=gateway dispatch_wait=%.2fs",
		name, ev.LocalID, repr(display), dbAge, yesNo(imagePath != ""), dispatchWait))

	var reply string
	var providerSeconds float64
	err := func() error {
		providerStarted := monotonic()
		instruction := w.v343CurrentInstructionText(ev)
		ownerRoute, ownerContext := false, []OwnerContextItem(nil)
		if imagePath == "" && pystr.Strip(instruction) != "" {
			ownerRoute, ownerContext = ownerTaskRoute(ev, instruction, w.chatName, false)
		}
		if ownerRoute {
			ack, ok, err := ownerJobsSubmit(ev, instruction, w.chatName, false, ownerContext)
			if err != nil {
				e, isLLM := asLLMError(err)
				if !isLLM {
					return err
				}
				log("[wechat-owner-async] submission_failed=" + e.Kind)
				ack, ok = "管理员任务本次未成功提交，没有开始新的执行；请稍后重试。", true
			}
			if ok && ack != "" {
				if _, err := w.replySendFixedGuarded(generation, ev, ack); err != nil {
					return err
				}
			}
			return errOwnerRouted
		}
		var ack *SlowAck
		if imagePath != "" {
			ack = NewSlowAck(slowAckVisionDelay(), func() error {
				_, err := w.replySendFixedGuarded(generation, ev, slowAckVisionText())
				return err
			}, fmt.Sprintf("group=%s local_id=%d lane=vision", name, ev.LocalID)).Start()
		}
		question := w.v380ProviderQuestion(ev)
		r, err := callFormalReply(cfg, providerPrompt, orStr(sender, legacy), imagePath, &question, snap,
			ev.GetString("_v36_trigger_kind") != "followup", "", mediaRoute == "host_fallback")
		if ack != nil {
			ack.Finish()
		}
		if err != nil {
			return err
		}
		reply = r
		providerSeconds = monotonic() - providerStarted
		return nil
	}()
	if err == errOwnerRouted {
		return nil
	}
	if err != nil {
		var ve *VisionGenerationError
		if errors.As(err, &ve) {
			log(fmt.Sprintf("[v3.14-vision-retry] group=%s local_id=%d exhausted_notice=yes error=%s", name, ev.LocalID, errName(err)))
			if _, serr := w.replySendFixedGuarded(generation, ev, "这次识图链路失败了，你可以稍后再试一次。"); serr != nil {
				log(fmt.Sprintf("[v3.14-vision-retry] group=%s exhausted_notice=failed error=%s: %s", name, errName(serr), serr.Error()))
			}
			return nil
		}
		log(fmt.Sprintf("group=%s reply worker error: %s: %s", name, errName(err), err.Error()))
		return nil
	}

	if !w.replyJobCurrent(generation) {
		log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s local_id=%d dropped=yes reason=stale-after-provider", name, ev.LocalID))
		return nil
	}
	if ev.GetString("_v36_trigger_kind") == "followup" && w.v315IsNoReply(reply) {
		log(fmt.Sprintf("[v3.15-semantic-followup] group=%s sender=%s local_id=%d addressed_to_bot=no send=no lease_anchor=unchanged",
			name, repr(sender), ev.LocalID))
		return nil
	}
	explicitPrefix := ev.Has("_v3153_explicit_imagegen_prompt")
	if isImageGenMarker(reply) && mediaRoute == "host_fallback" {
		if imageGenEnabled() {
			gen := generation
			if w.v322StartImagegen(ev, imagegenStart{replyGeneration: &gen, routedReply: reply}) {
				w.v3163MediaRouteShadowObserve(ev, "imagegen", imagePath != "", visualSource, explicitPrefix)
				return nil
			}
			reply = "我识别到你想生图，但这条消息里没有拿到可用的图片描述。请补充一下想生成什么。"
		} else {
			reply = "生图功能现在暂时关闭，其他功能正常。"
			log(fmt.Sprintf("[v3.22-imagegen] group=%s local_id=%d marker_suppressed=yes reason=runtime-disabled", name, ev.LocalID))
		}
	}
	if isInternalImageGenMarkerLike(reply) {
		log(fmt.Sprintf("[v3.74-imagegen-marker-guard] group=%s local_id=%d invalid_marker_suppressed=yes route=imagegen-no", name, ev.LocalID))
		_, err := w.replySendFixedGuarded(generation, ev, "刚才生图路由没拿到有效描述。你再说一次想画什么，我继续。")
		return err
	}
	route := "text"
	if imagePath != "" {
		route = "vision"
	}
	w.v3163MediaRouteShadowObserve(ev, route, imagePath != "", visualSource, explicitPrefix)

	if reachCtx, ok := visionAgentReachContext(reply); ok {
		localID := ev.LocalID
		ackSeconds, sent, err := w.replySendGuarded(generation, BOT_PREFIX+AGENT_REACH_ACK, &localID)
		if err != nil || !sent {
			return err
		}
		reachPrompt, err := buildVisionAgentReachPrompt(providerPrompt, reachCtx)
		if err != nil {
			return err
		}
		log(fmt.Sprintf("[v3.37-vision-reach] group=%s local_id=%d gate=yes visual_context_chars=%d ack_sent=yes send=%.2fs",
			name, ev.LocalID, pystr.Len(reachCtx), ackSeconds))
		if !w.startAgentReachAsync(ev, reachPrompt, orStr(sender, legacy)) {
			_, err := w.replySendFixedGuarded(generation, ev, "当前调查任务排队已满，稍后再试一下。")
			return err
		}
		return nil
	}
	if isVisionAgentReachMarker(reply) {
		log(fmt.Sprintf("[v3.37-vision-reach] group=%s local_id=%d gate=invalid handoff_suppressed=yes", name, ev.LocalID))
		_, err := w.replySendFixedGuarded(generation, ev, "我看出来这张图需要先识别再查，但这次没拿到足够可检索的线索。可以补充店名、地点，或者换张更清楚的图再试。")
		return err
	}
	if isAgentReachMarker(reply) {
		localID := ev.LocalID
		ackSeconds, sent, err := w.replySendGuarded(generation, BOT_PREFIX+AGENT_REACH_ACK, &localID)
		if err != nil || !sent {
			return err
		}
		log(fmt.Sprintf("[v3.11-reach] group=%s local_id=%d gate=yes ack_sent=yes send=%.2fs", name, ev.LocalID, ackSeconds))
		if !w.startAgentReachAsync(ev, providerPrompt, orStr(sender, legacy)) {
			_, err := w.replySendFixedGuarded(generation, ev, "当前调查任务排队已满，稍后再试一下。")
			return err
		}
		return nil
	}
	chunks := splitFormalReply(reply)
	if len(chunks) == 0 {
		log(fmt.Sprintf("[v3.46-formal-reply] group=%s local_id=%d send_suppressed=yes reason=empty-after-split", name, ev.LocalID))
		return nil
	}
	finals := make([]string, len(chunks))
	for i, c := range chunks {
		finals[i] = BOT_PREFIX + c
	}
	localID := ev.LocalID
	sendSeconds, sent, err := w.replySendManyGuarded(generation, finals, &localID)
	if err != nil || !sent {
		return err
	}
	final := BOT_PREFIX + reply
	w.followupAfterSuccess(ev)
	if imagePath != "" && work.HasImageLocalID && work.ImageLocalID != 0 {
		w.v396NoteVisionSource(ev, work.ImageLocalID, "success", final)
	}
	if err := saveMessage(w.chatName, "bot", final); err != nil {
		return err
	}
	log(fmt.Sprintf("group=%s AI reply sent; chunks=%d chars=%d provider=%.2fs send=%.2fs total=%.2fs dispatch_total=%.2fs",
		name, len(chunks), pystr.Len(reply), providerSeconds, sendSeconds, monotonic()-started, monotonic()-queuedAt))
	return nil
}

var errOwnerRouted = errors.New("owner task routed")

var bareMentionResidueRe = pyre.MustCompile(`[@＠\s    ⁠]+`)

// answer is GroupWorker._answer; ref may be nil.
func (w *GroupWorker) answer(ev *Event, ref *ImageRef) error {
	name := repr(w.chatName)
	sender := ev.SenderUsername
	display := orStr(ev.SenderDisplay, orStr(sender, "未识别群成员"))
	legacy := w.legacySender(sender, display)
	imagePath, imageError := "", ""
	if ref != nil {
		imagePath, imageError = ref.Path, ref.Error
	}
	editReference := ref != nil && ref.Path != ""
	refSource := ""
	if editReference {
		refSource = "adjacent"
	}
	if imageError != "" && imagePath == "" {
		if ref != nil && ref.LocalID != 0 {
			w.v396NoteVisionSource(ev, ref.LocalID, "decode-failed", "")
		}
		log(fmt.Sprintf("group=%s local_id=%d paired image unavailable; generation suppressed", name, ev.LocalID))
		return w.sendFixed("这张图的本地原图暂时解析失败，我现在看不到图片内容。")
	}

	providerPrompt, err := w.v37PromptForEvent(ev)
	if err != nil {
		return err
	}
	providerPrompt = w.v315FollowupPrompt(ev, providerPrompt)

	if imagePath != "" {
		if ev.Has("_v38_quote_target_event") {
			ev.Del("_v38_quote_target_event")
			log(fmt.Sprintf("[v3.8-quote-image] group=%s local_id=%d quoted_target_vision=skipped reason=current-image-precedence", name, ev.LocalID))
		}
		if ev.Has("_v312_quote_emoticon_target_event") {
			ev.Del("_v312_quote_emoticon_target_event")
			log(fmt.Sprintf("[v3.12-emoticon-group] group=%s local_id=%d quoted_emoticon_vision=skipped reason=current-image-precedence", name, ev.LocalID))
		}
	} else {
		pendingEdit, _ := ev.Get("_v323_pending_edit_event").(*Event)
		ev.Del("_v323_pending_edit_event")
		if pendingEdit != nil {
			if pr := w.v38QuoteImageRef(pendingEdit); pr != nil {
				ref, imagePath = pr, pr.Path
				editReference = imagePath != ""
				refSource = "pending-quoted"
			}
		}
		if qr := w.v38QuoteImageRef(ev); qr != nil {
			ref, imagePath = qr, qr.Path
			editReference = imagePath != ""
			refSource = "quoted"
		}
		if imagePath == "" {
			if er := w.v312QuoteEmoticonRef(ev); er != nil {
				ref, imagePath = er, er.Path
				editReference = imagePath != ""
				refSource = "quoted-emoticon"
			}
		}
	}

	instruction := w.v343CurrentInstructionText(ev)
	question := w.v380ProviderQuestion(ev)
	visualSource := "none"
	if imagePath != "" {
		switch {
		case ev.LocalType == 3 || ev.MsgType == "图片":
			visualSource = "current"
		case refSource == "quoted" || refSource == "quoted-emoticon" || refSource == "adjacent" || refSource == "pending-quoted":
			visualSource = refSource
		default:
			visualSource = "resolved"
		}
	}
	if imagePath != "" && (refSource == "quoted" || refSource == "quoted-emoticon") && ev.GetString("_v36_trigger_kind") == "explicit" {
		residue := instruction
		for _, token := range []string{pystr.Strip(ev.BotDisplayName), pystr.Strip(w.botWxid)} {
			if token != "" {
				residue = strings.ReplaceAll(residue, token, " ")
			}
		}
		residue = bareMentionResidueRe.Sub("", residue)
		if residue == "" {
			question = "这条消息只有明确@你并引用了一个视觉媒体，没有附加文字。" +
				"被引用的图片/表情本身就是当前用户要你看的对象：必须实际查看它，" +
				"再自然地描述、评价、接梗或回应这个视觉内容。不要把引用位置附近" +
				"的其他群聊话题当成当前被问对象。"
			providerPrompt = question
			log(fmt.Sprintf("[v3.142-quoted-media-bare-mention] group=%s local_id=%d source=%s quoted_media_is_current_object=yes", name, ev.LocalID, refSource))
		} else {
			question = w.v313ContextualizeBareMention(ev, question)
		}
	} else {
		question = w.v313ContextualizeBareMention(ev, question)
	}
	if question != ev.Text {
		referType := int64(0)
		if qm := v37ParseQuotePayload(ev.RawContent); qm != nil {
			referType = qm.ReferType
		}
		log(fmt.Sprintf("[v3.80-quoted-media-prompt] group=%s local_id=%d refer_type=%d quoted_preview_removed=yes", name, ev.LocalID, referType))
	}
	burstNote := ""
	if imagePath != "" && refSource == "adjacent" {
		burstNote = w.v3211BurstPromptNote(ev)
	}
	if burstNote != "" {
		providerPrompt = providerPrompt + "\n\n" + burstNote
		if bi, _ := ev.Get("_v3211_burst_image").(map[string]any); truthy(bi["bare"]) {
			question = burstNote
		} else {
			question = question + "\n\n" + burstNote
		}
	}
	trigger := ev.GetString("_v36_trigger_kind")
	editAllowed := trigger == "explicit" || (trigger == "quote" && ev.Get("_v350_quote_gate_passed") == true)
	explicitPrompt, hasExplicitPrompt := ev.Get("_v3153_explicit_imagegen_prompt").(string)
	if editReference && imagePath != "" && editAllowed && (hasExplicitPrompt || imageEditFollowupIntent(instruction)) {
		if !imageGenEnabled() {
			w.cleanupImageRef(ref)
			return w.sendFixed("生图功能现在暂时关闭，其他功能正常。")
		}
		w.v3163MediaRouteShadowObserve(ev, "image_edit", true, visualSource, hasExplicitPrompt)
		owned := ref
		editInstruction := instruction
		if hasExplicitPrompt {
			editInstruction = explicitPrompt
		} else if imageEditNeedsRecentContext(instruction) {
			editInstruction = imageEditContextualPrompt(instruction, providerPrompt)
		}
		if err := w.v323StartImageEdit(ev, owned, orStr(refSource, "adjacent"), editInstruction); err != nil {
			w.cleanupImageRef(owned)
			return err
		}
		return nil
	}
	if ev.Get("_v3153_explicit_imagegen_reference_expected") == true && imagePath == "" {
		w.cleanupImageRef(ref)
		return w.sendFixed("这张引用图暂时解析失败，没法按“生成图片：”直接改图。你可以重新引用图片再试一次。")
	}

	mediaRoute := w.v3167MediaRouteActiveDecide(ev, imagePath != "", visualSource, hasExplicitPrompt)
	switch {
	case mediaRoute == "imagegen":
		if !imageGenEnabled() {
			w.cleanupImageRef(ref)
			return w.sendFixed("生图功能现在暂时关闭，其他功能正常。")
		}
		if ref != nil {
			w.cleanupImageRef(ref)
			ref, imagePath = nil, ""
		}
		override := pystr.Strip(orStr(instruction, question))
		override = w.v3192ImagegenPromptWithQuotedText(ev, override)
		if w.v322StartImagegen(ev, imagegenStart{promptOverride: &override}) {
			log(fmt.Sprintf("[v3.167-decision-media-active] group=%s local_id=%d route=imagegen fallback=no", name, ev.LocalID))
			return nil
		}
		mediaRoute = "host_fallback"
	case mediaRoute == "image_edit":
		if ref != nil && imagePath != "" {
			if !imageGenEnabled() {
				w.cleanupImageRef(ref)
				return w.sendFixed("生图功能现在暂时关闭，其他功能正常。")
			}
			owned := ref
			editInstruction := pystr.Strip(orStr(instruction, question))
			if imageEditNeedsRecentContext(editInstruction) {
				editInstruction = imageEditContextualPrompt(editInstruction, providerPrompt)
			}
			if err := w.v323StartImageEdit(ev, owned, orStr(refSource, orStr(visualSource, "resolved")), editInstruction); err != nil {
				w.cleanupImageRef(owned)
				return err
			}
			log(fmt.Sprintf("[v3.167-decision-media-active] group=%s local_id=%d route=image_edit fallback=no", name, ev.LocalID))
			return nil
		}
		mediaRoute = "host_fallback"
	case mediaRoute == "vision" && imagePath == "":
		mediaRoute = "host_fallback"
	case mediaRoute == "text" && imagePath != "":
		mediaRoute = "host_fallback"
	case mediaRoute != "vision" && mediaRoute != "text" && mediaRoute != "host_fallback" && mediaRoute != "":
		mediaRoute = "host_fallback"
	}
	if mediaRoute == "vision" || mediaRoute == "text" {
		log(fmt.Sprintf("[v3.167-decision-media-active] group=%s local_id=%d route=%s fallback=no", name, ev.LocalID, mediaRoute))
	} else {
		mediaRoute = "host_fallback"
	}

	cfgSnapshot := copyMap(w.cfg())
	snap, _ := ev.Get("_v335_context_snapshot").(*ContextSnapshot)
	if snap == nil {
		hist := w.v380ProviderQuestion(ev)
		snap = freezeLLMContextBounded(cfgSnapshot, orStr(sender, legacy), question, &hist)
	}
	evSnapshot := ev.Copy()
	evSnapshot.Del("_v335_context_snapshot")
	queuedAt := monotonic()
	lane := "text"
	if imagePath != "" {
		lane = "vision"
	}
	senderKey := w.v335ReplySenderKey(ev)
	owned := ref

	w.replyStateMu.Lock()
	if w.Stopped() {
		w.replyStateMu.Unlock()
		if owned != nil {
			w.cleanupImageRef(owned)
		}
		return nil
	}
	generation := w.replyGeneration
	w.replyStateMu.Unlock()

	w.v335ReserveSender(senderKey)
	work := &FormalReplyWork{
		Generation: generation, Event: evSnapshot, ImagePath: imagePath, ProviderPrompt: providerPrompt,
		Sender: sender, HasSender: sender != "", Display: display, LegacySender: legacy, GroupCfg: cfgSnapshot,
		ContextSnapshot: snap, QueuedAt: queuedAt, MediaVisualSource: visualSource, MediaRoute: mediaRoute,
	}
	if ref != nil {
		work.ImageLocalID, work.HasImageLocalID = ref.LocalID, true
	}
	cleanup := func() {
		if owned != nil {
			w.cleanupImageRef(owned)
		}
	}
	submitted, _ := w.replyDispatcher.Submit(&ReplyJob{
		Lane: lane, SenderKey: senderKey, LocalID: ev.LocalID, QueuedAt: queuedAt, Cleanup: cleanup,
		Run: func(func() bool) {
			defer w.v335ReplyJobFinished(senderKey)
			if err := w.runReplyJob(work); err != nil {
				panic(err)
			}
		},
	})
	if !submitted {
		w.v335CancelSenderReservation(senderKey)
		cleanup()
		log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s local_id=%d lane=%s queued=no reason=max-outstanding-or-stopped", name, ev.LocalID, lane))
		if !w.Stopped() {
			return w.sendFixed("当前回复任务排队有点多，这条没有继续挤队列。你稍后再发一次。")
		}
		return nil
	}
	routeAge := 0.0
	if ev.Timestamp != 0 {
		routeAge = maxF(0, now()-float64(ev.Timestamp))
	}
	log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s local_id=%d lane=%s sender_scoped=yes queued=yes route_age=%.2fs", name, ev.LocalID, lane, routeAge))
	return nil
}

var auxProtocols = map[string]string{
	"welcome":            "把最终欢迎语放在官方结构化结果 text 字段，不输出其它字段。",
	"personality":        "把最终人格提示词放在官方结构化结果 personality 字段，不输出其它字段。",
	"personality_random": "官方结构化结果只能包含 personality 和 summary。",
	"proactive":          "官方结构化结果只能包含 decision、draft、reason；SILENT 的 draft 必须为空。",
}

// proactiveSem is core._PROACTIVE_SEM.
var proactiveSem = newSemaphore(1)

// AuxGeneration is the result tuple of _call_auxiliary_generation.
type AuxGeneration struct {
	Content       string
	Usage         map[string]any
	Seconds       float64
	Backend       string
	FormatRetryOK bool
}

func (w *GroupWorker) callAuxiliaryGeneration(kind, prompt, imagePath string) (*AuxGeneration, error) {
	protocol, ok := auxProtocols[kind]
	if !ok {
		return nil, newErr("ValueError", "unsupported auxiliary generation task")
	}
	started := monotonic()
	if kind == "proactive" {
		select {
		case proactiveSem <- struct{}{}:
			defer func() { <-proactiveSem }()
		default:
			return nil, llmErr("proactive_busy")
		}
	}
	res, err := callLLMAuxiliary(kind, prompt+"\n\n输出协议以官方 schema 为准："+protocol, kind == "personality" || kind == "personality_random", imagePath)
	if err != nil {
		if e, ok := asLLMError(err); ok && kind == "proactive" && e.Kind == "invalid_structured_output" {
			return &AuxGeneration{Content: "", Usage: map[string]any{}, Seconds: monotonic() - started, Backend: "gateway:proactive"}, nil
		}
		return nil, err
	}
	data := res.Structured()
	var content string
	switch kind {
	case "welcome":
		content = pyStr(data["text"])
	case "personality":
		content = pyStr(data["personality"])
	default:
		content = structuredJSON(res)
	}
	usage, _ := res["usage"].(map[string]any)
	toolCount, isInt := exactInt(res["tool_count"])
	if !isInt || toolCount < 0 {
		toolCount = 0
	}
	return &AuxGeneration{Content: content, Usage: map[string]any{
		"prompt_tokens": orAny(usage["input_tokens"], 0), "completion_tokens": orAny(usage["output_tokens"], 0),
		"tool_count": toolCount, "web_used": res["web_used"] == true, "image_viewed": res["image_viewed"] == true,
	}, Seconds: monotonic() - started, Backend: "gateway:" + kind}, nil
}

func (w *GroupWorker) v313TrueMention(ev *Event) bool {
	bot := pystr.Strip(w.botWxid)
	if bot == "" || ev.MentionedWxids == nil {
		return false
	}
	for _, item := range ev.MentionedWxids {
		if pystr.Strip(item) == bot {
			log(fmt.Sprintf("[v3.13-true-mention] group=%s local_id=%d explicit=yes source=msgsource-atuserlist legacy_name_trigger=no", repr(w.chatName), ev.LocalID))
			return true
		}
	}
	display := pystr.Strip(ev.BotDisplayName)
	body := w.v343CurrentInstructionText(ev)
	if display != "" && display != bot && strings.Contains(body, display) {
		log(fmt.Sprintf("[v3.84-bot-nickname-trigger] group=%s local_id=%d explicit=yes source=current-body-group-nickname structured_mention=no", repr(w.chatName), ev.LocalID))
		return true
	}
	return false
}

var emoticonWordRe = pyre.MustCompile(`(?:表情|贴纸|sticker|emoji)`, pyre.I)

func quotedIsEmoticon(qm *QuoteMeta) bool {
	return isEmoticonEvent(&Event{LocalType: 49, RawContent: qm.Content})
}

func (w *GroupWorker) handleText(ev *Event) error {
	name := repr(w.chatName)
	sender := ev.SenderUsername
	w.v3144NoteSenderActivity(sender)
	explicit := w.v313TrueMention(ev)
	if explicit {
		w.mu.Lock()
		superseded := w.pending[sender]
		delete(w.pending, sender)
		w.mu.Unlock()
		if superseded != nil {
			log(fmt.Sprintf("[v3.206-pending-superseded] group=%s old_local_id=%d local_id=%d", name, superseded.Event.LocalID, ev.LocalID))
		}
	}
	var burstEntry *burstEntry
	if explicit {
		burstEntry = w.v3211TakeBurst(sender)
	}
	intentText := w.v343CurrentInstructionText(ev)
	mediaText := _v3161_structured_own_mention_body(ev, w.botWxid, intentText)

	explicitPrompt, isExplicitImagegen := imageGenExplicitPrompt(intentText, ev.BotDisplayName, w.botWxid)
	if isExplicitImagegen {
		ev.Set("_v3153_explicit_imagegen_prompt", explicitPrompt)
		if explicitPrompt == "" {
			return w.sendFixed("请在“生成图片：”后面写上你想生成或修改的内容。")
		}
		ev.Set("_v36_trigger_kind", "explicit")
		qm, _ := w.v37QuoteMetadata(ev)
		referType := int64(0)
		if qm != nil {
			referType = qm.ReferType
		}
		quotedVisual := referType == 3 || referType == 47
		if referType == 49 && qm != nil {
			quotedVisual = quotedIsEmoticon(qm)
		}
		if quotedVisual {
			if !explicit {
				log(fmt.Sprintf("[v3.153-explicit-imagegen] group=%s local_id=%d wake=yes quoted_reference=yes mention_required=no", name, ev.LocalID))
			}
			explicit = true
			ev.Set("_v3153_explicit_imagegen_reference_expected", true)
		} else {
			if !imageGenEnabled() {
				return w.sendFixed("生图功能现在暂时关闭，其他功能正常。")
			}
			log(fmt.Sprintf("[v3.153-explicit-imagegen] group=%s local_id=%d route=text-to-image mention_required=no llm_gate=no", name, ev.LocalID))
			w.v3163MediaRouteShadowObserve(ev, "imagegen", false, "none", true)
			w.v322StartImagegen(ev, imagegenStart{promptOverride: &explicitPrompt})
			return nil
		}
	}
	if handled, err := w.v3109HandlePersonalityCommand(ev, explicit, intentText); handled || err != nil {
		return err
	}
	if handled, err := w.v3172HandleProfileRequest(ev, explicit, mediaText); handled || err != nil {
		return err
	}
	if !explicit {
		qm, _ := w.v37QuoteMetadata(ev)
		if qm != nil && imageEditIntent(intentText) {
			w.mu.Lock()
			w.pendingImageEdit[sender] = &pendingEdit{event: ev.Copy(), created: monotonic()}
			w.mu.Unlock()
			log(fmt.Sprintf("[v3.23.1-image-edit] group=%s local_id=%d candidate=yes waiting_for_explicit_mention=yes ttl=15s", name, ev.LocalID))
		}
	}
	if explicit {
		w.mu.Lock()
		cand := w.pendingImageEdit[sender]
		delete(w.pendingImageEdit, sender)
		w.mu.Unlock()
		if cand != nil && monotonic()-cand.created <= 15.0 && cand.event != nil {
			ev.Set("_v323_pending_edit_event", cand.event)
			log(fmt.Sprintf("[v3.23.1-image-edit] group=%s local_id=%d candidate_consumed=yes", name, ev.LocalID))
		}
	}
	w.mu.Lock()
	_, waiting := w.pending[sender]
	w.mu.Unlock()
	if !explicit && waiting {
		w.mu.Lock()
		old := w.recent[sender]
		delete(w.recent, sender)
		delete(w.pending, sender)
		delete(w.recentText, sender)
		w.mu.Unlock()
		w.cleanupImageRef(old)
		return nil
	}
	if !explicit {
		w.rememberAdjacentText(ev)
	}
	switch {
	case explicit:
		ev.Set("_v36_trigger_kind", "explicit")
		qm, _ := w.v37QuoteMetadata(ev)
		if qm == nil {
			if w.v3118MatchAdjacentHistoryRequest(ev) {
				return w.answer(ev, nil)
			}
			if ctx := w.matchAdjacentAppContext(ev); ctx != "" {
				ev.Set("_v321_adjacent_app_context", ctx)
			}
			if img := w.matchAdjacentQuotedImage(ev); img != nil {
				return w.answer(ev, img)
			}
			if img := w.consumeQueuedForwardImage(ev); img != nil {
				return w.answer(ev, img)
			}
		} else {
			w.mu.Lock()
			delete(w.recentText, sender)
			delete(w.recentApp, sender)
			w.mu.Unlock()
		}
	case w.eventQuotesBot(ev):
		ev.Set("_v36_trigger_kind", "quote")
		w.mu.Lock()
		delete(w.recentText, sender)
		w.mu.Unlock()
		log(fmt.Sprintf("[v3.50-quoted-bot-gate] group=%s sender=%s local_id=%d quote/reply candidate=yes reply_policy=quoted-bot-default", name, repr(sender), ev.LocalID))
		if !w.v350GateQuotedBotReply(ev) {
			return nil
		}
	default:
		if w.followupState(sender) == nil {
			w.mu.Lock()
			old := w.recent[sender]
			delete(w.recent, sender)
			delete(w.pending, sender)
			w.mu.Unlock()
			w.cleanupImageRef(old)
			if _, detail := w.v321AppDetail(ev); detail == "" {
				w.mu.Lock()
				delete(w.recentApp, sender)
				w.mu.Unlock()
			}
			w.v39NoteOrdinaryHuman(ev)
			return nil
		}
		ev.Set("_v36_trigger_kind", "followup")
		log(fmt.Sprintf("[v3.15-semantic-followup] group=%s sender=%s follow-up trigger semantic_gate=light-pending", name, repr(sender)))
	}

	w.mu.Lock()
	recent := w.recent[sender]
	delete(w.recent, sender)
	w.mu.Unlock()

	quotePayload := v37ParseQuotePayload(ev.RawContent)
	exactQuotedMedia := false
	if quotePayload != nil {
		switch quotePayload.ReferType {
		case 3, 47:
			exactQuotedMedia = true
		case 49:
			exactQuotedMedia = quotedIsEmoticon(quotePayload)
		}
	}
	if recent != nil && exactQuotedMedia {
		log(fmt.Sprintf("[v3.90-quoted-media-precedence] group=%s local_id=%d recent_local_id=%d recent_suppressed=yes reason=exact-quoted-media",
			name, ev.LocalID, recent.LocalID))
		w.cleanupImageRef(recent)
		recent = nil
	}
	if recent != nil {
		if monotonic()-recent.Created <= w.imageMaxAge {
			if _adjacent_media_reference_intent(mediaText) {
				w.v3211TakeBurst(sender)
				log(fmt.Sprintf("group=%s matched PREVIOUS adjacent image local_id=%d", name, recent.LocalID))
				return w.answer(ev, recent)
			}
			log(fmt.Sprintf("[v3.123-adjacent-vision-gate] group=%s local_id=%d recent_local_id=%d recent_suppressed=yes reason=current-text-not-visual",
				name, ev.LocalID, recent.LocalID))
			w.cleanupImageRef(recent)
			recent = nil
		}
		if recent != nil {
			w.cleanupImageRef(recent)
		}
	}
	if img := w.v3211MatchBurstImage(ev, burstEntry, mediaText, quotePayload); img != nil {
		return w.answer(ev, img)
	}
	trigger := ev.GetString("_v36_trigger_kind")
	if trigger == "explicit" || trigger == "quote" {
		if prev := w.v396PreviousVisionImageRef(ev); prev != nil {
			log(fmt.Sprintf("[v3.158-vision-continuation-priority] group=%s local_id=%d vision_local_id=%d bypass_next_image_wait=yes",
				name, ev.LocalID, prev.LocalID))
			return w.answer(ev, prev)
		}
	}
	stickerTarget := _v3192_sticker_make_target(mediaText)
	if stickerTarget {
		log(fmt.Sprintf("[v3.192-sticker-make-target] group=%s local_id=%d bypass_next_emoticon_wait=yes", name, ev.LocalID))
	}
	if !stickerTarget && emoticonWordRe.Has(mediaText) {
		if explicit {
			if qm, _ := w.v37QuoteMetadata(ev); qm != nil && (qm.ReferType == 47 || (qm.ReferType == 49 && quotedIsEmoticon(qm))) {
				log(fmt.Sprintf("[v3.12-emoticon-group] group=%s local_id=%d quoted_target=emoticon-media bypass_next_emoticon_wait=yes", name, ev.LocalID))
				return w.answer(ev, nil)
			}
		}
		w.mu.Lock()
		w.setPendingLocked(sender, &PendingTrigger{Event: ev, Created: monotonic()})
		w.mu.Unlock()
		log(fmt.Sprintf("[v3.12-emoticon-group] group=%s local_id=%d waiting_for_next_emoticon=yes from=%s up_to=%.1fs",
			name, ev.LocalID, repr(orStr(ev.SenderDisplay, sender)), w.pendingWait))
		return nil
	}
	imageIntent := _wants_next_image(mediaText)
	if !imageIntent && explicit && _v3168_explicit_deictic_image_question(mediaText) {
		imageIntent = true
		log(fmt.Sprintf("[v3.168-deictic-next-image] group=%s local_id=%d explicit=yes wait_for_next_image=yes", name, ev.LocalID))
	}
	createIntent := _TEXT_TO_IMAGE_CREATE_INTENT.Has(mediaText)
	if imageIntent && createIntent {
		log(fmt.Sprintf("[v3.22.1-imagegen-route] group=%s local_id=%d bypass_next_image_wait=yes reason=text-to-image-create-intent", name, ev.LocalID))
	} else if imageIntent {
		var qm *QuoteMeta
		if explicit {
			qm, _ = w.v37QuoteMetadata(ev)
		} else if trigger == "quote" && ev.Get("_v350_quote_gate_passed") == true {
			qm, _ = ev.Get("_v350_quoted_bot_meta").(*QuoteMeta)
		}
		if qm != nil && (qm.ReferType == 3 || qm.ReferType == 47) {
			log(fmt.Sprintf("[v3.8-quote-image] group=%s local_id=%d bypass_next_image_wait=yes", name, ev.LocalID))
			return w.answer(ev, nil)
		}
		if quoted := v37ParseQuotePayload(ev.RawContent); quoted != nil && (quoted.ReferType == 3 || quoted.ReferType == 47) {
			ev.Set("_v3206_quoted_image", true)
		}
		w.mu.Lock()
		w.setPendingLocked(sender, &PendingTrigger{Event: ev, Created: monotonic()})
		w.mu.Unlock()
		log(fmt.Sprintf("group=%s waiting for NEXT DB image from=%s up_to=%.1fs", name, repr(orStr(ev.SenderDisplay, sender)), w.pendingWait))
		return nil
	}
	if trigger == "followup" {
		w.v3144SubmitFollowupGate(ev)
		return nil
	}
	if prev := w.v396PreviousVisionImageRef(ev); prev != nil {
		return w.answer(ev, prev)
	}
	return w.answer(ev, nil)
}

func senderKeyOf(sender string) string {
	if sender != "" {
		return "dbwxid:" + sender
	}
	return "dbwxid:unknown"
}

// handle is GroupWorker._handle.
func (w *GroupWorker) handle(ev *Event) error {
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
		if err := saveMessage(w.chatName, senderKeyOf(sender), "[图片]"); err != nil {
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
	log("group-worker started for=" + repr(w.chatName))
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
	log("group-worker stopped for=" + repr(w.chatName))
}

func (w *GroupWorker) dispatchQueued(ev *Event) {
	defer func() {
		if r := recover(); r != nil {
			err, ok := r.(error)
			if !ok {
				err = newErr("RuntimeError", "%v", r)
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
	name := repr(w.chatName)
	var ve *VisionGenerationError
	if errors.As(err, &ve) {
		log(fmt.Sprintf("[v3.14-vision-retry] group=%s exhausted_notice=yes error=%s", name, errName(err)))
		if serr := w.sendFixed("这次识图链路失败了，你可以稍后再试一次。"); serr != nil {
			log(fmt.Sprintf("[v3.14-vision-retry] group=%s exhausted_notice=failed error=%s: %s", name, errName(serr), serr.Error()))
		}
		return
	}
	log(fmt.Sprintf("group=%s worker error: %s: %s", name, errName(err), err.Error()))
}

// ------------------------------------------------------------ worker_reply

func (w *GroupWorker) sendFixed(text string) error {
	final := BOT_PREFIX + text
	w.sendMu.Lock()
	seconds, err := focusAndSend(w.chatName, final)
	if err == nil {
		w.v39NoteBotSent()
	}
	w.sendMu.Unlock()
	if err != nil {
		return err
	}
	if err := saveMessage(w.chatName, "bot", final); err != nil {
		return err
	}
	log(fmt.Sprintf("group=%s fixed reply sent; send=%.2fs", repr(w.chatName), seconds))
	return nil
}

func (w *GroupWorker) v335ReplySenderKey(ev *Event) string {
	return orStr(ev.SenderUsername, "__unknown__")
}

func (w *GroupWorker) v335ReserveSender(key string) {
	w.replySenderMu.Lock()
	w.replySenderJobs[key]++
	w.replyBlockedSenders[key] = true
	w.replySenderMu.Unlock()
}

func (w *GroupWorker) v335CancelSenderReservation(key string) {
	w.replySenderMu.Lock()
	defer w.replySenderMu.Unlock()
	remaining := maxI(0, w.replySenderJobs[key]-1)
	if remaining > 0 {
		w.replySenderJobs[key] = remaining
		return
	}
	delete(w.replySenderJobs, key)
	delete(w.replyBlockedSenders, key)
}

func (w *GroupWorker) v335ReplyJobFinished(key string) {
	w.replySenderMu.Lock()
	remaining := maxI(0, w.replySenderJobs[key]-1)
	if remaining > 0 {
		w.replySenderJobs[key] = remaining
		w.replySenderMu.Unlock()
		return
	}
	delete(w.replySenderJobs, key)
	blocked := w.replyBlockedSenders[key]
	w.replySenderMu.Unlock()
	if !blocked || w.Stopped() {
		return
	}
	marker := &Event{}
	marker.Set("_v335_control", "resume_sender")
	marker.Set("sender_key", key)
	w.q.Put(marker)
}

func (w *GroupWorker) v335DeferIfBlocked(ev *Event) bool {
	key := w.v335ReplySenderKey(ev)
	w.replySenderMu.Lock()
	blocked := w.replyBlockedSenders[key]
	w.replySenderMu.Unlock()
	if !blocked {
		return false
	}
	deferred := ev.Copy()
	if _, ok := deferred.Get("_v335_context_snapshot").(*ContextSnapshot); !ok {
		func() {
			defer func() {
				if r := recover(); r != nil {
					log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s local_id=%d context_freeze_failed=yes error=RuntimeError: %v",
						repr(w.chatName), deferred.LocalID, r))
				}
			}()
			deferred.Set("_v335_context_snapshot", freezeLLMContextBounded(copyMap(w.cfg()), orStr(deferred.SenderUsername, "other"), deferred.Text, nil))
		}()
	}
	w.replySenderMu.Lock()
	if !w.replyBlockedSenders[key] {
		w.replySenderMu.Unlock()
		return false
	}
	w.replyDeferredEvents[key] = append(w.replyDeferredEvents[key], deferred)
	count := len(w.replyDeferredEvents[key])
	w.replySenderMu.Unlock()
	log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s local_id=%d sender_deferred=yes pending=%d", repr(w.chatName), deferred.LocalID, count))
	return true
}

func (w *GroupWorker) v335ResumeSender(key string) error {
	if key == "" {
		return nil
	}
	w.replySenderMu.Lock()
	if w.replySenderJobs[key] > 0 {
		w.replySenderMu.Unlock()
		return nil
	}
	delete(w.replyBlockedSenders, key)
	deferred := w.replyDeferredEvents[key]
	delete(w.replyDeferredEvents, key)
	w.replySenderMu.Unlock()
	if len(deferred) > 0 {
		log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s sender_resume=yes deferred=%d", repr(w.chatName), len(deferred)))
	}
	for i, ev := range deferred {
		if w.Stopped() {
			return nil
		}
		if err := w.handle(ev); err != nil {
			return err
		}
		w.replySenderMu.Lock()
		if w.replyBlockedSenders[key] {
			if rest := deferred[i+1:]; len(rest) > 0 {
				w.replyDeferredEvents[key] = append(append([]*Event(nil), rest...), w.replyDeferredEvents[key]...)
			}
			w.replySenderMu.Unlock()
			return nil
		}
		w.replySenderMu.Unlock()
	}
	return nil
}

func (w *GroupWorker) replyJobCurrent(generation int64) bool {
	if w.Stopped() {
		return false
	}
	w.replyStateMu.Lock()
	defer w.replyStateMu.Unlock()
	return generation == w.replyGeneration
}

func localIDText(id *int64) string {
	if id == nil {
		return "None"
	}
	return fmt.Sprint(*id)
}

// replySendGuarded returns (seconds, sent, err); sent=false is Python None.
func (w *GroupWorker) replySendGuarded(generation int64, final string, localID *int64) (float64, bool, error) {
	return w.replySendManyGuarded(generation, []string{final}, localID)
}

func (w *GroupWorker) replySendManyGuarded(generation int64, finals []string, localID *int64) (float64, bool, error) {
	var items []string
	for _, f := range finals {
		if f != "" {
			items = append(items, f)
		}
	}
	if len(items) == 0 {
		return 0, false, nil
	}
	w.sendMu.Lock()
	defer w.sendMu.Unlock()
	total := 0.0
	for i, final := range items {
		w.replyStateMu.Lock()
		stale := w.Stopped() || generation != w.replyGeneration
		w.replyStateMu.Unlock()
		if stale {
			log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s local_id=%s send_dropped=yes reason=stale-before-send chunks_sent=%d/%d",
				repr(w.chatName), localIDText(localID), i, len(items)))
			return 0, false, nil
		}
		s, err := focusAndSend(w.chatName, final)
		if err != nil {
			return 0, false, err
		}
		total += s
		w.v39NoteBotSent()
	}
	return total, true, nil
}

func (w *GroupWorker) replySendFixedGuarded(generation int64, ev *Event, text string) (bool, error) {
	final := BOT_PREFIX + text
	localID := ev.LocalID
	seconds, sent, err := w.replySendGuarded(generation, final, &localID)
	if err != nil || !sent {
		return false, err
	}
	if err := saveMessage(w.chatName, "bot", final); err != nil {
		return false, err
	}
	log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s local_id=%d fixed_reply_sent=yes send=%.2fs", repr(w.chatName), ev.LocalID, seconds))
	return true, nil
}

// structuredJSON is json.dumps(result["structured"], ensure_ascii=False).
// The content is only parsed again (proactive, random personality), so
// the key order of the decoded map does not matter.
func structuredJSON(res LLMResult) string {
	return pyjson.MustDumps(res["structured"], pyjson.Options{})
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
