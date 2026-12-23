// Group worker: reply jobs, per-sender ordering and guarded sends (worker.py, worker_reply.py).
package cw

import (
	"errors"
	"fmt"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pystr"
)

// replyJob is the state of one queued reply as it moves through the stages
// of runReplyJob.
type replyJob struct {
	work           *FormalReplyWork
	ev             *store.Event
	name           string // repr of the chat name
	generation     int64
	imagePath      string
	providerPrompt string
	senderID       string // the sender, or its legacy label
	visualSource   string
	mediaRoute     string

	started         float64
	reply           string
	providerSeconds float64
	imageViewed     bool   // the reply came from a Vision call that viewed imagePath
	relookPath      string // image file this job opened itself (v3.222)
}

// runReplyJob is the reply job body (GroupWorker._run_reply_job). Each stage
// returns done=true where Python's method returned.
func (w *GroupWorker) runReplyJob(work *FormalReplyWork) error {
	j := &replyJob{work: work, ev: work.Event.Copy(), name: pyrt.Repr(w.chatName), generation: work.Generation,
		imagePath: work.ImagePath, providerPrompt: work.ProviderPrompt,
		senderID:   pyrt.OrStr(work.Sender, work.LegacySender),
		mediaRoute: pyrt.OrStr(work.MediaRoute, "host_fallback")}
	j.visualSource = pyrt.OrStr(work.MediaVisualSource, map[bool]string{true: "resolved", false: "none"}[j.imagePath != ""])
	defer func() {
		if j.relookPath != "" && w.imagePipeline != nil {
			w.imagePipeline.Cleanup(j.relookPath)
		}
	}()
	j.ev.Set("_research_context", v3222Plain(work.ContextSnapshot))
	j.ev.Set("_research_group_cfg", work.GroupCfg)
	stages := []func(*replyJob) (bool, error){
		w.replyJobPrepare,
		w.replyJobCallProvider,
		w.replyJobCheckReply,
		w.replyJobReach,
	}
	for _, stage := range stages {
		if done, err := stage(j); done || err != nil {
			return err
		}
	}
	return w.replyJobSend(j)
}

// replyJobPrepare drops a stale job and swaps a thumbnail for the original
// image, telling the group when the original is not ready yet.
func (w *GroupWorker) replyJobPrepare(j *replyJob) (bool, error) {
	ev, name, work := j.ev, j.name, j.work
	if !w.replyJobCurrent(j.generation) {
		pyrt.Log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s local_id=%d dropped=yes reason=stale-before-provider", name, ev.LocalID))
		return true, nil
	}
	if work.Relook != nil {
		if notice := w.v3222Open(j); notice != "" {
			sent, err := w.replySendFixedGuarded(j.generation, ev, notice)
			if err == nil && sent {
				w.followupAfterSuccess(ev)
			}
			return true, err
		}
		if !w.replyJobCurrent(j.generation) { // opening may have waited
			pyrt.Log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s local_id=%d dropped=yes reason=stale-before-provider", name, ev.LocalID))
			return true, nil
		}
	}
	if j.imagePath != "" && work.HasImageLocalID && work.ImageLocalID != 0 {
		w.v396NoteVisionSource(ev, work.ImageLocalID, "attempt", "")
	}
	if j.imagePath == "" || work.Relook != nil { // v3222Open checked the quality
		return false, nil
	}
	upgraded, err := w.v396UpgradeVisionPath(work, j.imagePath)
	if err == nil {
		j.imagePath = upgraded
		return false, nil
	}
	var tiny *ImageResourceIncompleteError
	var text string
	if errors.As(err, &tiny) {
		pyrt.Log(fmt.Sprintf("[v3.96-vision-quality] group=%s local_id=%d provider_suppressed=yes reason=tiny-thumbnail-original-pending error=%s",
			name, ev.LocalID, pyrt.ErrName(err)))
		text = "这张图现在只拿到了低清缩略图，原图还没加载完整。我先不瞎猜，等几秒再让我看一次。"
	} else {
		pyrt.Log(fmt.Sprintf("[v3.96-vision-quality] group=%s local_id=%d provider_suppressed=yes reason=quality-upgrade-error error=%s: %s",
			name, ev.LocalID, pyrt.ErrName(err), pystr.Head(err.Error(), 180)))
		text = "这张图的原图资源暂时没准备好，我现在不硬猜。等几秒再让我看一次。"
	}
	sent, err := w.replySendFixedGuarded(j.generation, ev, text)
	if err != nil {
		return true, err
	}
	if sent {
		w.followupAfterSuccess(ev)
	}
	return true, nil
}

// replyJobCallProvider submits an owner task or asks the model for the
// reply. Provider failures are logged here (with a notice for vision) and
// end the job without an error, as in Python.
func (w *GroupWorker) replyJobCallProvider(j *replyJob) (bool, error) {
	ev, name := j.ev, j.name
	work := j.work
	j.started = pyrt.Monotonic()
	dbAge := 0.0
	if ev.Timestamp != 0 {
		dbAge = pyrt.MaxF(0, pyrt.Now()-float64(ev.Timestamp))
	}
	dispatchWait := pyrt.MaxF(0, j.started-work.QueuedAt)
	pyrt.Log(fmt.Sprintf("group=%s trigger local_id=%d from=%s db_age=%.2fs image=%s; calling native backend=gateway dispatch_wait=%.2fs",
		name, ev.LocalID, pyrt.Repr(work.Display), dbAge, pyrt.YesNo(j.imagePath != ""), dispatchWait))

	err := func() error {
		providerStarted := pyrt.Monotonic()
		instruction := w.v343CurrentInstructionText(ev)
		ownerRoute, ownerContext := false, []OwnerContextItem(nil)
		if j.imagePath == "" && pystr.Strip(instruction) != "" {
			ownerRoute, ownerContext = ownerTaskRoute(ev, instruction, w.chatName, false)
		}
		if ownerRoute && oqIsQuoteEvent(ev) {
			ev.Set(oqTargetKey, oqTargetResolver(ev, w.oqQuoteTarget))
		}
		if ownerRoute {
			ack, ok, err := ownerJobsSubmit(ev, instruction, w.chatName, false, ownerContext)
			if err != nil {
				e, isLLM := asLLMError(err)
				if !isLLM {
					return err
				}
				pyrt.Log("[wechat-owner-async] submission_failed=" + e.Kind)
				ack, ok = "管理员任务本次未成功提交，没有开始新的执行；请稍后重试。", true
			}
			if ok && ack != "" {
				if _, err := w.replySendFixedGuarded(j.generation, ev, ack); err != nil {
					return err
				}
			}
			return errOwnerRouted
		}
		images, offer := w.v3222Offer(j)
		r, viewed, err := w.replyJobAsk(j, offer)
		if err != nil {
			return err
		}
		if v3222RelookEnabled() {
			queued := false
			if r, viewed, queued = w.v3222Settle(j, images, r, viewed); queued {
				return errRelookQueued
			}
		}
		j.imageViewed = viewed
		j.reply = r
		j.providerSeconds = pyrt.Monotonic() - providerStarted
		return nil
	}()
	if err == errOwnerRouted || err == errRelookQueued {
		return true, nil
	}
	if err != nil {
		var ve *VisionGenerationError
		if errors.As(err, &ve) {
			pyrt.Log(fmt.Sprintf("[v3.14-vision-retry] group=%s local_id=%d exhausted_notice=yes error=%s", name, ev.LocalID, pyrt.ErrName(err)))
			if _, serr := w.replySendFixedGuarded(j.generation, ev, "这次识图链路失败了，你可以稍后再试一次。"); serr != nil {
				pyrt.Log(fmt.Sprintf("[v3.14-vision-retry] group=%s exhausted_notice=failed error=%s: %s", name, pyrt.ErrName(serr), serr.Error()))
			}
			return true, nil
		}
		pyrt.Log(fmt.Sprintf("group=%s reply worker error: %s: %s", name, pyrt.ErrName(err), err.Error()))
		return true, nil
	}
	return false, nil
}

// replyJobAsk makes one model call for the job, through Vision when it has an
// image (with the slow-reply notice running), and adds extra to the prompt.
func (w *GroupWorker) replyJobAsk(j *replyJob, extra string) (string, bool, error) {
	ev, work := j.ev, j.work
	var ack *SlowAck
	if j.imagePath != "" {
		ack = NewSlowAck(slowAckVisionDelay(), func() error {
			_, err := w.replySendFixedGuarded(j.generation, ev, slowAckVisionText())
			return err
		}, fmt.Sprintf("group=%s local_id=%d lane=vision", j.name, ev.LocalID)).Start()
	}
	snap := work.ContextSnapshot
	if extra == "" { // no rule that explains the image numbers
		snap = v3222Plain(snap)
	}
	if work.Relook != nil {
		extra += v3222VisionNote
	}
	question := w.v380ProviderQuestion(ev)
	r, viewed, err := callFormalReplyViewed(v3221WithCardURLs(work.GroupCfg, ev, "group="+j.name), j.providerPrompt+extra, j.senderID, j.imagePath, &question, snap,
		ev.GetString("_v36_trigger_kind") != "followup", "", j.mediaRoute == "host_fallback")
	if ack != nil {
		ack.Finish()
	}
	return r, viewed, err
}

// replyJobCheckReply drops a stale or declined reply and handles an image
// generation marker in the model's answer.
func (w *GroupWorker) replyJobCheckReply(j *replyJob) (bool, error) {
	ev, name := j.ev, j.name
	if !w.replyJobCurrent(j.generation) {
		pyrt.Log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s local_id=%d dropped=yes reason=stale-after-provider", name, ev.LocalID))
		return true, nil
	}
	if ev.GetString("_v36_trigger_kind") == "followup" && w.v315IsNoReply(j.reply) {
		pyrt.Log(fmt.Sprintf("[v3.15-semantic-followup] group=%s sender=%s local_id=%d addressed_to_bot=no send=no lease_anchor=unchanged",
			name, pyrt.Repr(j.work.Sender), ev.LocalID))
		return true, nil
	}
	explicitPrefix := ev.Has("_v3153_explicit_imagegen_prompt")
	if isImageGenMarker(j.reply) && j.mediaRoute == "host_fallback" {
		if imageGenEnabled() {
			gen := j.generation
			if w.v322StartImagegen(ev, imagegenStart{replyGeneration: &gen, routedReply: j.reply}) {
				w.v3163MediaRouteShadowObserve(ev, "imagegen", j.imagePath != "", j.visualSource, explicitPrefix)
				return true, nil
			}
			j.reply = "我识别到你想生图，但这条消息里没有拿到可用的图片描述。请补充一下想生成什么。"
			j.imageViewed = false
		} else {
			j.reply = "生图功能现在暂时关闭，其他功能正常。"
			j.imageViewed = false
			pyrt.Log(fmt.Sprintf("[v3.22-imagegen] group=%s local_id=%d marker_suppressed=yes reason=runtime-disabled", name, ev.LocalID))
		}
	}
	if isImageGenMarker(j.reply) {
		// A text or Vision route chosen by the decision service never starts
		// generation; say how to ask instead of sending the marker.
		pyrt.Log(fmt.Sprintf("[v3.215-imagegen-howto] group=%s local_id=%d marker_suppressed=yes route=%s", name, ev.LocalID, pyrt.OrStr(j.mediaRoute, "none")))
		j.reply = imageGenRouteNotice()
		j.imageViewed = false
	}
	if isInternalImageGenMarkerLike(j.reply) {
		pyrt.Log(fmt.Sprintf("[v3.74-imagegen-marker-guard] group=%s local_id=%d invalid_marker_suppressed=yes route=imagegen-no", name, ev.LocalID))
		_, err := w.replySendFixedGuarded(j.generation, ev, "刚才生图路由没拿到有效描述。你再说一次想画什么，我继续。")
		return true, err
	}
	route := "text"
	if j.imagePath != "" {
		route = "vision"
	}
	w.v3163MediaRouteShadowObserve(ev, route, j.imagePath != "", j.visualSource, explicitPrefix)
	return false, nil
}

// replyJobReach acknowledges a research request and hands it to the Agent
// Reach queue.
func (w *GroupWorker) replyJobReach(j *replyJob) (bool, error) {
	ev, name := j.ev, j.name
	if reachCtx, ok := visionAgentReachContext(j.reply); ok {
		localID := ev.LocalID
		ackSeconds, sent, err := w.replySendGuarded(j.generation, BOT_PREFIX+AGENT_REACH_ACK, &localID)
		if err != nil || !sent {
			return true, err
		}
		reachPrompt, err := buildVisionAgentReachPrompt(j.providerPrompt, reachCtx)
		if err != nil {
			return true, err
		}
		pyrt.Log(fmt.Sprintf("[v3.37-vision-reach] group=%s local_id=%d gate=yes visual_context_chars=%d ack_sent=yes send=%.2fs",
			name, ev.LocalID, pystr.Len(reachCtx), ackSeconds))
		if !w.startAgentReachAsync(ev, reachPrompt, j.senderID) {
			_, err := w.replySendFixedGuarded(j.generation, ev, "当前调查任务排队已满，稍后再试一下。")
			return true, err
		}
		return true, nil
	}
	if isVisionAgentReachMarker(j.reply) {
		pyrt.Log(fmt.Sprintf("[v3.37-vision-reach] group=%s local_id=%d gate=invalid handoff_suppressed=yes", name, ev.LocalID))
		_, err := w.replySendFixedGuarded(j.generation, ev, "我看出来这张图需要先识别再查，但这次没拿到足够可检索的线索。可以补充店名、地点，或者换张更清楚的图再试。")
		return true, err
	}
	if isAgentReachMarker(j.reply) {
		localID := ev.LocalID
		ackSeconds, sent, err := w.replySendGuarded(j.generation, BOT_PREFIX+AGENT_REACH_ACK, &localID)
		if err != nil || !sent {
			return true, err
		}
		pyrt.Log(fmt.Sprintf("[v3.11-reach] group=%s local_id=%d gate=yes ack_sent=yes send=%.2fs", name, ev.LocalID, ackSeconds))
		if !w.startAgentReachAsync(ev, j.providerPrompt, j.senderID) {
			_, err := w.replySendFixedGuarded(j.generation, ev, "当前调查任务排队已满，稍后再试一下。")
			return true, err
		}
		return true, nil
	}
	return false, nil
}

// replyJobSend sends the reply in chunks, opens or refreshes the follow-up
// lease, and saves the reply to context.
func (w *GroupWorker) replyJobSend(j *replyJob) error {
	ev, name, work := j.ev, j.name, j.work
	chunks := splitFormalReply(j.reply)
	if len(chunks) == 0 {
		pyrt.Log(fmt.Sprintf("[v3.46-formal-reply] group=%s local_id=%d send_suppressed=yes reason=empty-after-split", name, ev.LocalID))
		return nil
	}
	localID := ev.LocalID
	sendSeconds, sent, err := w.replySendManyGuarded(j.generation, prefixedChunks(chunks), &localID)
	if err != nil || !sent {
		return err
	}
	final := BOT_PREFIX + j.reply
	w.followupAfterSuccess(ev)
	if j.imagePath != "" && work.HasImageLocalID && work.ImageLocalID != 0 {
		w.v396NoteVisionSource(ev, work.ImageLocalID, "success", final)
		if j.imageViewed {
			w.v3213NoteImage(work.ImageLocalID, "vision", j.reply)
			if !work.ImageIsEmoticon {
				w.v3222NoteLook(ev.SenderUsername, work.ImageLocalID, j.reply)
			}
		}
	}
	if err := saveMessage(w.chatName, "bot", final); err != nil {
		return err
	}
	pyrt.Log(fmt.Sprintf("group=%s AI reply sent; chunks=%d chars=%d provider=%.2fs send=%.2fs total=%.2fs dispatch_total=%.2fs",
		name, len(chunks), pystr.Len(j.reply), j.providerSeconds, sendSeconds, pyrt.Monotonic()-j.started, pyrt.Monotonic()-work.QueuedAt))
	return nil
}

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
	pyrt.Log(fmt.Sprintf("group=%s fixed reply sent; send=%.2fs", pyrt.Repr(w.chatName), seconds))
	return nil
}

func (w *GroupWorker) v335ReplySenderKey(ev *store.Event) string {
	return pyrt.OrStr(ev.SenderUsername, "__unknown__")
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
	remaining := pyrt.MaxI(0, w.replySenderJobs[key]-1)
	if remaining > 0 {
		w.replySenderJobs[key] = remaining
		return
	}
	delete(w.replySenderJobs, key)
	delete(w.replyBlockedSenders, key)
}

func (w *GroupWorker) v335ReplyJobFinished(key string) {
	w.replySenderMu.Lock()
	remaining := pyrt.MaxI(0, w.replySenderJobs[key]-1)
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
	marker := &store.Event{}
	marker.Set("_v335_control", "resume_sender")
	marker.Set("sender_key", key)
	w.q.Put(marker)
}

func (w *GroupWorker) v335DeferIfBlocked(ev *store.Event) bool {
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
					pyrt.Log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s local_id=%d context_freeze_failed=yes error=RuntimeError: %v",
						pyrt.Repr(w.chatName), deferred.LocalID, r))
				}
			}()
			deferred.Set("_v335_context_snapshot", freezeLLMContextBounded(pyrt.CopyMap(w.cfg()), pyrt.OrStr(deferred.SenderUsername, "other"), deferred.Text, nil))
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
	pyrt.Log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s local_id=%d sender_deferred=yes pending=%d", pyrt.Repr(w.chatName), deferred.LocalID, count))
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
		pyrt.Log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s sender_resume=yes deferred=%d", pyrt.Repr(w.chatName), len(deferred)))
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
				w.replyDeferredEvents[key] = append(append([]*store.Event(nil), rest...), w.replyDeferredEvents[key]...)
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
			pyrt.Log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s local_id=%s send_dropped=yes reason=stale-before-send chunks_sent=%d/%d",
				pyrt.Repr(w.chatName), localIDText(localID), i, len(items)))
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

func (w *GroupWorker) replySendFixedGuarded(generation int64, ev *store.Event, text string) (bool, error) {
	final := BOT_PREFIX + text
	localID := ev.LocalID
	seconds, sent, err := w.replySendGuarded(generation, final, &localID)
	if err != nil || !sent {
		return false, err
	}
	if err := saveMessage(w.chatName, "bot", final); err != nil {
		return false, err
	}
	pyrt.Log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s local_id=%d fixed_reply_sent=yes send=%.2fs", pyrt.Repr(w.chatName), ev.LocalID, seconds))
	return true, nil
}

// structuredJSON is json.dumps(result["structured"], ensure_ascii=False).
// The content is only parsed again (proactive, random personality), so
// the key order of the decoded map does not matter.
func structuredJSON(res LLMResult) string {
	return pyjson.MustDumps(res["structured"], pyjson.Options{})
}
