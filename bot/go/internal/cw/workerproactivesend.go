// Proactive turns: the shadow timer, the decision and the guarded send (worker_proactive.py).
package cw

import (
	"fmt"
	"strings"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

func (w *GroupWorker) v39ShadowTimerFire(generation int64) {
	p := &w.proactive
	name := pyrt.Repr(w.chatName)
	p.mu.Lock()
	if !p.enabled.Load() || w.Stopped() || generation != p.generation || p.burstJudged || p.inflight {
		p.mu.Unlock()
		return
	}
	t := pyrt.Monotonic()
	active := w.v39ActiveMessages(t)
	if len(active) < p.activityMin {
		p.mu.Unlock()
		pyrt.Log(fmt.Sprintf("[v3.9-proactive-live] group=%s candidate_expired=yes active=%d wechat_send=no", name, len(active)))
		return
	}
	ok, reason, meta, err := w.v392SendGate(t)
	if err != nil {
		p.mu.Unlock()
		pyrt.Log(fmt.Sprintf("[v3.9-proactive-live] group=%s candidate_suppressed=yes reason=state-error error=%s: %s wechat_send=no", name, pyrt.ErrName(err), err.Error()))
		return
	}
	if !ok {
		p.mu.Unlock()
		extra := ""
		switch reason {
		case "bot-cooldown":
			extra = fmt.Sprintf(" bot_gap=%.1fs", meta.botGap)
		case "send-cooldown":
			extra = fmt.Sprintf(" proactive_gap=%.1fs", meta.proactiveGap)
		case "daily-cap":
			extra = fmt.Sprintf(" daily=%d/%d", meta.sendCount, p.dailyCap)
		}
		pyrt.Log(fmt.Sprintf("[v3.9-proactive-live] group=%s candidate_suppressed=yes reason=%s%s wechat_send=no", name, reason, extra))
		return
	}
	window := append([]proactiveHuman(nil), active[pyrt.MaxI(0, len(active)-p.window):]...)
	visuals := w.v39ActiveVisuals(t)
	var visualItem *proactiveVisual
	if len(visuals) > 0 {
		v := visuals[len(visuals)-1]
		visualItem = &v
	}
	snapshotLast := lastLocalID(window, nil)
	if visualItem != nil {
		snapshotLast = max(snapshotLast, visualItem.localID)
	}
	senders := map[string]bool{}
	for _, it := range active {
		if it.senderUsername != "" {
			senders[it.senderUsername] = true
		}
	}
	participants := len(senders)
	pmode := prefilterMode()
	prefilterReason := ""
	if pmode != "off" {
		texts := make([]string, len(window))
		for i, it := range window {
			texts[i] = it.text
		}
		func() {
			defer func() { recover() }()
			prefilterReason = prefilterProactiveRule(texts, visualItem != nil)
		}()
	}
	if prefilterReason != "" && pmode == "active" {
		p.burstJudged = true
		p.humansSinceJudgment = 0
		p.lastJudgedMono = t
		p.lastOutcome = "SILENT"
		p.timer = nil
		p.mu.Unlock()
		pyrt.Log(fmt.Sprintf("[v3.205-prefilter] kind=proactive group=%s window=%d rule=skip reason=%s model_call=skipped wechat_send=no", name, len(window), prefilterReason))
		return
	}
	p.burstJudged = true
	p.humansSinceJudgment = 0
	p.lastJudgedMono = t
	p.lastOutcome = "PENDING"
	p.inflight = true
	p.timer = nil
	p.mu.Unlock()

	visualRef := w.v39MaterializeProactiveVisual(visualItem)
	defer func() {
		if visualRef != nil {
			w.cleanupImageRef(visualRef)
		}
		p.mu.Lock()
		p.inflight = false
		p.mu.Unlock()
	}()
	var promptVisual *proactiveVisual
	if visualRef != nil {
		promptVisual = visualItem
	}
	prompt := w.v39ShadowPrompt(window, len(active), participants, promptVisual)
	visualType := int64(0)
	if promptVisual != nil {
		visualType = promptVisual.localType
	}
	if err := w.v39ProactiveDecideAndSend(prompt, visualRef, visualType, window, len(active), participants, snapshotLast, prefilterReason); err != nil {
		w.v39RecordOutcome("ERROR")
		pyrt.Log(fmt.Sprintf("[v3.9-proactive-live] group=%s decision_or_send_error=%s: %s wechat_send=no-or-unknown", name, pyrt.ErrName(err), err.Error()))
	}
}

func usageShown(u map[string]any, key, alt string) string {
	if v, ok := u[key]; ok {
		return pyStrAny(v)
	}
	if v, ok := u[alt]; ok {
		return pyStrAny(v)
	}
	return "?"
}

func (w *GroupWorker) v39ProactiveDecideAndSend(prompt string, visualRef *ImageRef, visualType int64, window []proactiveHuman, activeCount, participants int, snapshotLast int64, prefilterReason string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = pyrt.PanicErr(r)
		}
	}()
	p := &w.proactive
	name := pyrt.Repr(w.chatName)
	imagePath := ""
	if visualRef != nil {
		imagePath = visualRef.Path
	}
	d, err := w.v39GenerateShadowDecision(prompt, imagePath)
	if err != nil {
		return err
	}
	if prefilterReason != "" {
		pyrt.Log(fmt.Sprintf("[v3.205-prefilter] kind=proactive group=%s window=%d rule=skip reason=%s model=%s agree=%s mode=shadow",
			name, len(window), prefilterReason, d.decision, pyrt.YesNo(strings.ToUpper(d.decision) != "SPEAK")))
	}
	logDraft, logReason := v39Clip(d.draft, 320), v39Clip(d.reason, 240)
	visualID := int64(0)
	if visualRef != nil {
		visualID = visualRef.LocalID
	}
	tools, _ := pyrt.PyInt(pyrt.OrAny(d.usage["tool_count"], 0))
	pyrt.Log(fmt.Sprintf("[v3.9-proactive-live] group=%s decision=%s window=%d active=%d participants=%d preferred_multi_person=%s prompt=%s completion=%s "+
		"multimodal=%s visual_local_id=%d image_viewed=%s web_used=%s tools=%d slot_wait=%.2fs provider=%.2fs route=%s session=no format_retry=%s",
		name, d.decision, len(window), activeCount, participants, pyrt.YesNo(participants >= p.preferredParticipants),
		usageShown(d.usage, "prompt_tokens", "input_tokens"), usageShown(d.usage, "completion_tokens", "output_tokens"),
		pyrt.YesNo(visualRef != nil), visualID, pyrt.YesNo(d.usage["image_viewed"] == true), pyrt.YesNo(d.usage["web_used"] == true),
		tools, d.slotWait, d.elapsed, d.route, pyrt.YesNo(d.formatRetried)))
	if logDraft != "" {
		pyrt.Log(fmt.Sprintf("[v3.9-proactive-live] group=%s draft=%s", name, pyrt.Repr(logDraft)))
	}
	if logReason != "" {
		pyrt.Log(fmt.Sprintf("[v3.9-proactive-live] group=%s reason=%s", name, pyrt.Repr(logReason)))
	}
	// v3.213: an image the model actually viewed leaves a note, whatever it
	// decided.
	viewedImage := visualRef != nil && visualType == 3 && d.usage["image_viewed"] == true && v3213ImageMemoryEnabled()
	if viewedImage && (d.decision == "SPEAK" || d.decision == "SILENT") {
		w.v3213NoteImage(visualRef.LocalID, "proactive", v3213ProactiveNote(d.reason))
	}
	if d.decision != "SPEAK" {
		w.v39RecordOutcome("SILENT")
		pyrt.Log("[v3.9-proactive-live] group=" + name + " wechat_send=no")
		return nil
	}
	if pystr.Strip(d.draft) == "" {
		w.v39RecordOutcome("NO_SEND")
		pyrt.Log("[v3.9-proactive-live] group=" + name + " send_suppressed=yes reason=empty-draft wechat_send=no")
		return nil
	}
	p.mu.Lock()
	currentLast := lastLocalID(p.recentHumans, w.v39ActiveVisuals(pyrt.Monotonic()))
	p.mu.Unlock()
	if currentLast != snapshotLast {
		w.v39RecordOutcome("NO_SEND")
		pyrt.Log(fmt.Sprintf("[v3.9-proactive-live] group=%s send_suppressed=yes reason=conversation-advanced-during-generation snapshot_last=%d current_last=%d wechat_send=no",
			name, snapshotLast, currentLast))
		return nil
	}
	final := BOT_PREFIX + pystr.Strip(d.draft)
	var res *v392Reservation
	var sendSeconds, sendStarted float64
	done, err := func() (bool, error) {
		w.sendMu.Lock()
		defer w.sendMu.Unlock()
		ok, reason, _, err := w.v392SendGate(pyrt.Monotonic())
		if err != nil {
			return false, err
		}
		if !ok {
			w.v39RecordOutcome("NO_SEND")
			pyrt.Log("[v3.9-proactive-live] group=" + name + " send_suppressed=yes reason=" + reason + " wechat_send=no")
			return true, nil
		}
		r, reserveReason, err := w.v392ReserveSend()
		if err != nil {
			return false, err
		}
		if r == nil {
			w.v39RecordOutcome("NO_SEND")
			pyrt.Log("[v3.9-proactive-live] group=" + name + " send_suppressed=yes reason=" + reserveReason + " wechat_send=no")
			return true, nil
		}
		res = r
		sendStarted = pyrt.Monotonic()
		s, err := focusAndSend(w.chatName, final)
		if err != nil {
			if rerr := w.v392RollbackReservation(res); rerr != nil {
				pyrt.Log(fmt.Sprintf("[v3.9-proactive-live] group=%s quota_rollback_failed=yes error=%s: %s", name, pyrt.ErrName(rerr), rerr.Error()))
			}
			return false, err
		}
		sendSeconds = s
		sentMono := pyrt.Monotonic()
		w.v39NoteBotSentAt(sentMono, pyrt.Now(), true)
		p.sentMu.Lock()
		p.lastProactiveSentMono = sentMono
		p.sentMu.Unlock()
		if cerr := w.v392ConfirmSend(res, pyrt.Now()); cerr != nil {
			pyrt.Log(fmt.Sprintf("[v3.41-proactive-cooldown] group=%s persist_confirm_failed=yes error=%s: %s", name, pyrt.ErrName(cerr), cerr.Error()))
		}
		return false, nil
	}()
	if err != nil || done {
		return err
	}
	p.mu.Lock()
	p.humansSinceJudgment = 0
	p.sentMu.Lock()
	p.lastJudgedMono = p.lastProactiveSentMono
	p.sentMu.Unlock()
	p.lastOutcome = "SENT"
	p.mu.Unlock()
	if err := saveMessage(w.chatName, "bot", final); err != nil {
		pyrt.Log(fmt.Sprintf("[v3.9-proactive-live] group=%s context_save_failed=yes error=%s: %s", name, pyrt.ErrName(err), err.Error()))
	}
	if viewedImage {
		// v3.213: the image's sender can follow up on this turn the way they
		// can after a Vision reply (correction, visual continuation, or a
		// quote of exactly this text).
		// The anchor holds the text as delivered, which a quote carries.
		w.v396NoteVisionAnchor(visualRef.Sender, visualRef.LocalID, "success", _normalize_outgoing_bot_text(final))
	}
	pyrt.Log(fmt.Sprintf("[v3.9-proactive-live] group=%s proactive_sent=yes daily=%d/%s send=%.2fs total_post_decision=%.2fs followup_lease_opened=no wechat_send=yes",
		name, res.sendCount, p.dailyCapLabel, sendSeconds, pyrt.Monotonic()-sendStarted))
	return nil
}
