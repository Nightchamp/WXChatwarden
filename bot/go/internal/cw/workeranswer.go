// Group worker: the answer path and auxiliary model calls (worker.py).
package cw

import (
	"errors"
	"fmt"
	"strings"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

var errOwnerRouted = errors.New("owner task routed")

// errRelookQueued ends a text job whose answer a Vision job took over (v3.222).
var errRelookQueued = errors.New("image re-look queued")

var bareMentionResidueRe = pyre.MustCompile(`[@＠\s    ⁠]+`)

// answerTurn is the state of one answer as it moves through the stages of
// answer.
type answerTurn struct {
	ev      *store.Event
	name    string // repr of the chat name
	sender  string
	display string
	legacy  string

	ref           *ImageRef
	imagePath     string
	imageError    string
	editReference bool
	refSource     string

	providerPrompt    string
	instruction       string
	question          string
	visualSource      string
	mediaRoute        string
	explicitPrompt    string
	hasExplicitPrompt bool
}

// answer is GroupWorker._answer; ref may be nil. Python runs it as one
// long method; here each stage returns done=true where Python returned.
func (w *GroupWorker) answer(ev *store.Event, ref *ImageRef) error {
	t := &answerTurn{ev: ev, name: pyrt.Repr(w.chatName), sender: ev.SenderUsername, ref: ref}
	t.display = pyrt.OrStr(ev.SenderDisplay, pyrt.OrStr(t.sender, "未识别群成员"))
	t.legacy = w.legacySender(t.sender, t.display)
	if ref != nil {
		t.imagePath, t.imageError = ref.Path, ref.Error
	}
	t.editReference = ref != nil && ref.Path != ""
	if t.editReference {
		t.refSource = "adjacent"
	}
	if v3220QuoteCommand(ev, false) {
		// v3.220: an owner quote command skips media routing.
		if t.ref != nil {
			w.cleanupImageRef(t.ref)
		}
		t.ref, t.imagePath, t.imageError, t.editReference, t.refSource = nil, "", "", false, ""
		t.instruction = w.v343CurrentInstructionText(ev)
		t.question, t.providerPrompt, t.visualSource, t.mediaRoute = t.instruction, t.instruction, "none", "text"
		pyrt.Log(fmt.Sprintf("[v3.220-owner-quote] group=%s local_id=%d media_routing=skipped", t.name, ev.LocalID))
		return w.answerSubmit(t)
	}
	stages := []func(*answerTurn) (bool, error){
		w.answerImageFailed,
		w.answerPrompt,
		w.answerQuestion,
		w.answerImageEdit,
		w.answerRouteMedia,
	}
	for _, stage := range stages {
		if done, err := stage(t); done || err != nil {
			return err
		}
	}
	return w.answerSubmit(t)
}

// answerImageFailed tells the group when the paired image could not be read.
func (w *GroupWorker) answerImageFailed(t *answerTurn) (bool, error) {
	if t.imageError == "" || t.imagePath != "" {
		return false, nil
	}
	if t.ref != nil && t.ref.LocalID != 0 {
		w.v396NoteVisionSource(t.ev, t.ref.LocalID, "decode-failed", "")
	}
	pyrt.Log(fmt.Sprintf("group=%s local_id=%d paired image unavailable; generation suppressed", t.name, t.ev.LocalID))
	return true, w.sendFixed("这张图的本地原图暂时解析失败，我现在看不到图片内容。")
}

// answerPrompt builds the provider prompt and, without a current image,
// resolves a quoted image or sticker (or a pending quoted edit) instead.
func (w *GroupWorker) answerPrompt(t *answerTurn) (bool, error) {
	ev, name := t.ev, t.name
	providerPrompt, err := w.v37PromptForEvent(ev)
	if err != nil {
		return true, err
	}
	t.providerPrompt = w.v315FollowupPrompt(ev, providerPrompt)

	if t.imagePath != "" {
		if ev.Has("_v38_quote_target_event") {
			ev.Del("_v38_quote_target_event")
			pyrt.Log(fmt.Sprintf("[v3.8-quote-image] group=%s local_id=%d quoted_target_vision=skipped reason=current-image-precedence", name, ev.LocalID))
		}
		if ev.Has("_v312_quote_emoticon_target_event") {
			ev.Del("_v312_quote_emoticon_target_event")
			pyrt.Log(fmt.Sprintf("[v3.12-emoticon-group] group=%s local_id=%d quoted_emoticon_vision=skipped reason=current-image-precedence", name, ev.LocalID))
		}
		return false, nil
	}
	pendingEdit, _ := ev.Get("_v323_pending_edit_event").(*store.Event)
	ev.Del("_v323_pending_edit_event")
	if pendingEdit != nil {
		if pr := w.v38QuoteImageRef(pendingEdit); pr != nil {
			t.ref, t.imagePath = pr, pr.Path
			t.editReference = t.imagePath != ""
			t.refSource = "pending-quoted"
		}
	}
	if qr := w.v38QuoteImageRef(ev); qr != nil {
		t.ref, t.imagePath = qr, qr.Path
		t.editReference = t.imagePath != ""
		t.refSource = "quoted"
	}
	if t.imagePath == "" {
		if er := w.v312QuoteEmoticonRef(ev); er != nil {
			t.ref, t.imagePath = er, er.Path
			t.editReference = t.imagePath != ""
			t.refSource = "quoted-emoticon"
		}
	}
	return false, nil
}

// answerQuestion settles the question for the model: a bare mention of a
// quoted image asks about the image itself, and an image burst adds a note.
func (w *GroupWorker) answerQuestion(t *answerTurn) (bool, error) {
	ev, name := t.ev, t.name
	t.instruction = w.v343CurrentInstructionText(ev)
	t.question = w.v380ProviderQuestion(ev)
	t.visualSource = "none"
	if t.imagePath != "" {
		switch {
		case ev.LocalType == 3 || ev.MsgType == "图片":
			t.visualSource = "current"
		case t.refSource == "quoted" || t.refSource == "quoted-emoticon" || t.refSource == "adjacent" || t.refSource == "pending-quoted":
			t.visualSource = t.refSource
		default:
			t.visualSource = "resolved"
		}
	}
	if t.imagePath != "" && (t.refSource == "quoted" || t.refSource == "quoted-emoticon") && ev.GetString("_v36_trigger_kind") == "explicit" {
		residue := t.instruction
		for _, token := range []string{pystr.Strip(ev.BotDisplayName), pystr.Strip(w.botWxid)} {
			if token != "" {
				residue = strings.ReplaceAll(residue, token, " ")
			}
		}
		residue = bareMentionResidueRe.Sub("", residue)
		if residue == "" {
			t.question = "这条消息只有明确@你并引用了一个视觉媒体，没有附加文字。" +
				"被引用的图片/表情本身就是当前用户要你看的对象：必须实际查看它，" +
				"再自然地描述、评价、接梗或回应这个视觉内容。不要把引用位置附近" +
				"的其他群聊话题当成当前被问对象。"
			t.providerPrompt = t.question
			pyrt.Log(fmt.Sprintf("[v3.142-quoted-media-bare-mention] group=%s local_id=%d source=%s quoted_media_is_current_object=yes", name, ev.LocalID, t.refSource))
		} else {
			t.question = w.v313ContextualizeBareMention(ev, t.question)
		}
	} else {
		t.question = w.v313ContextualizeBareMention(ev, t.question)
	}
	if t.question != ev.Text {
		referType := int64(0)
		if qm := v37ParseQuotePayload(ev.RawContent); qm != nil {
			referType = qm.ReferType
		}
		pyrt.Log(fmt.Sprintf("[v3.80-quoted-media-prompt] group=%s local_id=%d refer_type=%d quoted_preview_removed=yes", name, ev.LocalID, referType))
	}
	burstNote := ""
	if t.imagePath != "" && t.refSource == "adjacent" {
		burstNote = w.v3211BurstPromptNote(ev)
	}
	if burstNote != "" {
		t.providerPrompt = t.providerPrompt + "\n\n" + burstNote
		if bi, _ := ev.Get("_v3211_burst_image").(map[string]any); pyrt.Truthy(bi["bare"]) {
			t.question = burstNote
		} else {
			t.question = t.question + "\n\n" + burstNote
		}
	}
	return false, nil
}

// answerImageEdit starts an edit of the referenced image when the trigger
// may edit and the message asks for one.
func (w *GroupWorker) answerImageEdit(t *answerTurn) (bool, error) {
	ev := t.ev
	trigger := ev.GetString("_v36_trigger_kind")
	editAllowed := trigger == "explicit" || (trigger == "quote" && ev.Get("_v350_quote_gate_passed") == true)
	t.explicitPrompt, t.hasExplicitPrompt = ev.Get("_v3153_explicit_imagegen_prompt").(string)
	if t.editReference && t.imagePath != "" && editAllowed && (t.hasExplicitPrompt || imageEditFollowupIntent(t.instruction)) {
		if !imageGenEnabled() {
			w.cleanupImageRef(t.ref)
			return true, w.sendFixed("生图功能现在暂时关闭，其他功能正常。")
		}
		w.v3163MediaRouteShadowObserve(ev, "image_edit", true, t.visualSource, t.hasExplicitPrompt)
		owned := t.ref
		editInstruction := t.instruction
		if t.hasExplicitPrompt {
			editInstruction = t.explicitPrompt
		} else if imageEditNeedsRecentContext(t.instruction) {
			editInstruction = imageEditContextualPrompt(t.instruction, t.providerPrompt)
		}
		if err := w.v323StartImageEdit(ev, owned, pyrt.OrStr(t.refSource, "adjacent"), editInstruction); err != nil {
			w.cleanupImageRef(owned)
			return true, err
		}
		return true, nil
	}
	if ev.Get("_v3153_explicit_imagegen_reference_expected") == true && t.imagePath == "" {
		w.cleanupImageRef(t.ref)
		return true, w.sendFixed("这张引用图暂时解析失败，没法按“生成图片：”直接改图。你可以重新引用图片再试一次。")
	}
	return false, nil
}

// answerRouteMedia applies the decision service's media route: image
// generation and edits start their jobs; a route that does not fit the
// available media falls back to the host's own routing.
func (w *GroupWorker) answerRouteMedia(t *answerTurn) (bool, error) {
	ev, name := t.ev, t.name
	t.mediaRoute = w.v3167MediaRouteActiveDecide(ev, t.imagePath != "", t.visualSource, t.hasExplicitPrompt)
	switch {
	case t.mediaRoute == "imagegen":
		if !imageGenEnabled() {
			w.cleanupImageRef(t.ref)
			return true, w.sendFixed("生图功能现在暂时关闭，其他功能正常。")
		}
		if t.ref != nil {
			w.cleanupImageRef(t.ref)
			t.ref, t.imagePath = nil, ""
		}
		override := pystr.Strip(pyrt.OrStr(t.instruction, t.question))
		override = w.v3192ImagegenPromptWithQuotedText(ev, override)
		if w.v322StartImagegen(ev, imagegenStart{promptOverride: &override}) {
			pyrt.Log(fmt.Sprintf("[v3.167-decision-media-active] group=%s local_id=%d route=imagegen fallback=no", name, ev.LocalID))
			return true, nil
		}
		t.mediaRoute = "host_fallback"
	case t.mediaRoute == "image_edit":
		if t.ref != nil && t.imagePath != "" {
			if !imageGenEnabled() {
				w.cleanupImageRef(t.ref)
				return true, w.sendFixed("生图功能现在暂时关闭，其他功能正常。")
			}
			owned := t.ref
			editInstruction := pystr.Strip(pyrt.OrStr(t.instruction, t.question))
			if imageEditNeedsRecentContext(editInstruction) {
				editInstruction = imageEditContextualPrompt(editInstruction, t.providerPrompt)
			}
			if err := w.v323StartImageEdit(ev, owned, pyrt.OrStr(t.refSource, pyrt.OrStr(t.visualSource, "resolved")), editInstruction); err != nil {
				w.cleanupImageRef(owned)
				return true, err
			}
			pyrt.Log(fmt.Sprintf("[v3.167-decision-media-active] group=%s local_id=%d route=image_edit fallback=no", name, ev.LocalID))
			return true, nil
		}
		t.mediaRoute = "host_fallback"
	case t.mediaRoute == "vision" && t.imagePath == "":
		t.mediaRoute = "host_fallback"
	case t.mediaRoute == "text" && t.imagePath != "":
		t.mediaRoute = "host_fallback"
	case t.mediaRoute != "vision" && t.mediaRoute != "text" && t.mediaRoute != "host_fallback" && t.mediaRoute != "":
		t.mediaRoute = "host_fallback"
	}
	if t.mediaRoute == "vision" || t.mediaRoute == "text" {
		pyrt.Log(fmt.Sprintf("[v3.167-decision-media-active] group=%s local_id=%d route=%s fallback=no", name, ev.LocalID, t.mediaRoute))
	} else {
		t.mediaRoute = "host_fallback"
	}
	return false, nil
}

// answerSubmit freezes the context and queues the reply job on the text or
// vision lane, reserving the sender so their replies stay in order.
func (w *GroupWorker) answerSubmit(t *answerTurn) error {
	ev, name, sender, ref, imagePath := t.ev, t.name, t.sender, t.ref, t.imagePath
	cfgSnapshot := pyrt.CopyMap(w.cfg())
	snap, _ := ev.Get("_v335_context_snapshot").(*ContextSnapshot)
	if snap == nil {
		hist := w.v380ProviderQuestion(ev)
		snap = freezeLLMContextBounded(cfgSnapshot, pyrt.OrStr(sender, t.legacy), t.question, &hist)
	}
	evSnapshot := ev.Copy()
	evSnapshot.Del("_v335_context_snapshot")
	queuedAt := pyrt.Monotonic()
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
		Generation: generation, Event: evSnapshot, ImagePath: imagePath, ProviderPrompt: t.providerPrompt,
		Sender: sender, HasSender: sender != "", Display: t.display, LegacySender: t.legacy, GroupCfg: cfgSnapshot,
		ContextSnapshot: snap, QueuedAt: queuedAt, MediaVisualSource: t.visualSource, MediaRoute: t.mediaRoute,
	}
	if ref != nil {
		work.ImageLocalID, work.HasImageLocalID, work.ImageIsEmoticon = ref.LocalID, true, ref.Emoticon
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
		pyrt.Log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s local_id=%d lane=%s queued=no reason=max-outstanding-or-stopped", name, ev.LocalID, lane))
		if !w.Stopped() {
			return w.sendFixed("当前回复任务排队有点多，这条没有继续挤队列。你稍后再发一次。")
		}
		return nil
	}
	routeAge := 0.0
	if ev.Timestamp != 0 {
		routeAge = pyrt.MaxF(0, pyrt.Now()-float64(ev.Timestamp))
	}
	pyrt.Log(fmt.Sprintf("[v3.35-reply-dispatch] group=%s local_id=%d lane=%s sender_scoped=yes queued=yes route_age=%.2fs", name, ev.LocalID, lane, routeAge))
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
		return nil, pyrt.NewErr("ValueError", "unsupported auxiliary generation task")
	}
	started := pyrt.Monotonic()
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
			return &AuxGeneration{Content: "", Usage: map[string]any{}, Seconds: pyrt.Monotonic() - started, Backend: "gateway:proactive"}, nil
		}
		return nil, err
	}
	data := res.Structured()
	var content string
	switch kind {
	case "welcome":
		content = pyrt.PyStr(data["text"])
	case "personality":
		content = pyrt.PyStr(data["personality"])
	default:
		content = structuredJSON(res)
	}
	usage, _ := res["usage"].(map[string]any)
	toolCount, isInt := exactInt(res["tool_count"])
	if !isInt || toolCount < 0 {
		toolCount = 0
	}
	return &AuxGeneration{Content: content, Usage: map[string]any{
		"prompt_tokens": pyrt.OrAny(usage["input_tokens"], 0), "completion_tokens": pyrt.OrAny(usage["output_tokens"], 0),
		"tool_count": toolCount, "web_used": res["web_used"] == true, "image_viewed": res["image_viewed"] == true,
	}, Seconds: pyrt.Monotonic() - started, Backend: "gateway:" + kind}, nil
}
