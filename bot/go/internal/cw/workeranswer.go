// Group worker: the answer path and auxiliary model calls (worker.py).
package cw

import (
	"errors"
	"fmt"
	"strings"

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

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
