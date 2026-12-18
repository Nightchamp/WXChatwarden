// Private worker: handling one incoming private message (private_worker.py).
//
// PrivateWorker._handle is one long function in Python. Here it runs as a
// sequence of stages over one privateTurn: classify the message, prepare
// its input (voice, sticker, image, quote, adjacent edit), route media
// (image generation, edit, vision or text), generate the reply and deliver
// it. Each stage returns done=true where Python's function returned.
package cw

import (
	"fmt"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

// privateTurn is the state of one private message as it moves through the
// stages of handle.
type privateTurn struct {
	ev   *store.Event
	name string // repr of the chat name
	peer string // repr of the peer wxid

	currentText       string
	quoteMeta         *QuoteMeta
	explicitPrompt    string
	explicitImagegen  bool
	referenceExpected bool

	directImage    bool
	directEmoticon bool
	directVoice    bool
	ordinaryText   bool
	appType        int64
	appDetail      string
	adjacentEdit   *store.Event

	imagePath      string
	kind           string
	providerPrompt string
	contextText    string
	visualSource   string
	mediaRoute     string
	ownerQuote     bool // v3.220: an owner quote command skips media routing

	formalCfg       pyrt.GroupCfg
	snap            *ContextSnapshot
	started         float64
	providerSeconds float64
	reply           string
}

func (t *privateTurn) supportedApp() bool { return t.appDetail != "" }

// handle is PrivateWorker._handle.
func (pw *PrivateWorker) handle(ev *store.Event) error {
	if ev.SenderUsername != pw.peerWxid {
		return nil
	}
	// The labels are taken before the gate, as Python reads them on entry.
	t := &privateTurn{ev: ev, name: pw.name(), peer: pyrt.Repr(pw.peerWxid)}
	if done, err := pw.gateTurn(ev); done || err != nil {
		return err
	}
	pw.classifyText(t)
	stages := []func(*privateTurn) (bool, error){
		pw.turnExplicitPrompt,
		pw.turnClassifyMedia,
		pw.turnStandaloneImagegen,
		pw.turnTrackRecentImage,
		pw.turnPrepareInput,
		pw.turnRouteMedia,
		pw.turnGenerateReply,
		pw.turnDeliver,
	}
	for _, stage := range stages {
		if done, err := stage(t); done || err != nil {
			return err
		}
	}
	return nil
}

// gateTurn runs owner /设置 commands and the per-contact reply switch.
func (pw *PrivateWorker) gateTurn(ev *store.Event) (bool, error) {
	owner := pystr.Strip(ownerWxid())
	isOwner := owner != "" && pw.peerWxid == owner
	if isOwner && ev.LocalType == 1 {
		handled := false
		if err := osCatch(func() error { handled = pw.ownerSettings().Handle(ev.Text); return nil }); err != nil {
			return true, err
		}
		if handled {
			return true, nil
		}
	}
	if !isOwner && !privateReplyEnabled(pw.peerWxid) {
		source := "default"
		if _, ok := privateContactOverrides()[pw.peerWxid]; ok {
			source = "contact"
		}
		pyrt.Log(fmt.Sprintf("[v3.193-private-gate] reply=no source=%s local_type=%d", source, ev.LocalType))
		return true, nil
	}
	return false, nil
}

// classifyText reads the message text, its quote and any "生成图片：" prompt.
func (pw *PrivateWorker) classifyText(t *privateTurn) {
	ev := t.ev
	t.currentText = privateCurrentText(ev)
	t.quoteMeta = v37ParseQuotePayload(ev.RawContent)
	t.explicitPrompt, t.explicitImagegen = imageGenExplicitPrompt(t.currentText, ev.BotDisplayName, pw.botWxid)
}

// turnExplicitPrompt answers an empty "生成图片：" at once, and records
// whether a quoted message must provide the reference image.
func (pw *PrivateWorker) turnExplicitPrompt(t *privateTurn) (bool, error) {
	if !t.explicitImagegen {
		return false, nil
	}
	if t.explicitPrompt == "" {
		return true, pw.sendNotice("请在“生成图片：”后面写上你想生成或修改的内容。")
	}
	t.ev.Set("_v3153_explicit_imagegen_prompt", t.explicitPrompt)
	var referType int64
	if t.quoteMeta != nil {
		referType = t.quoteMeta.ReferType
	}
	t.referenceExpected = referType == 3 || referType == 47
	if referType == 49 && t.quoteMeta != nil {
		t.referenceExpected = quotedIsEmoticon(t.quoteMeta)
	}
	return false, nil
}

// turnClassifyMedia reads what kind of media the message carries.
func (pw *PrivateWorker) turnClassifyMedia(t *privateTurn) (bool, error) {
	ev := t.ev
	t.directImage = privateIsImage(ev)
	t.directEmoticon = isEmoticonEvent(ev)
	t.directVoice = ev.LocalType == 34
	t.ordinaryText = ev.LocalType == 1 && t.currentText != ""
	t.appType, t.appDetail = pw.appDetail(ev)
	return false, nil
}

// turnStandaloneImagegen handles "生成图片：…" without a quote.
func (pw *PrivateWorker) turnStandaloneImagegen(t *privateTurn) (bool, error) {
	ev := t.ev
	if !t.explicitImagegen || t.quoteMeta != nil {
		return false, nil
	}
	if !imageGenEnabled() {
		return true, pw.sendNotice(imagegenOffNotice)
	}
	if err := saveMessage(pw.contextName, "dbwxid:"+pw.peerWxid, t.currentText); err != nil {
		return true, err
	}
	pyrt.Log(fmt.Sprintf("[v3.153-explicit-imagegen-private] chat=%s local_id=%d route=text-to-image llm_gate=no", t.name, ev.LocalID))
	pw.mediaRouteShadowObserve(ev, "imagegen", false, "none", true)
	_, err := pw.startImagegen(ev, t.currentText, "", &t.explicitPrompt)
	return true, err
}

// turnTrackRecentImage keeps the last image for an adjacent edit request,
// and drops messages of unsupported types.
func (pw *PrivateWorker) turnTrackRecentImage(t *privateTurn) (bool, error) {
	ev := t.ev
	switch {
	case t.directImage:
		pw.recentImage = &recentTextEntry{event: ev.Copy(), created: pyrt.Monotonic()}
	case t.ordinaryText && t.quoteMeta == nil:
		recent := pw.recentImage
		pw.recentImage = nil
		if imageEditIntent(t.currentText) && recent != nil && pyrt.Monotonic()-recent.created <= pw.recentImageTTL && recent.event != nil {
			t.adjacentEdit = recent.event
		}
	case t.quoteMeta != nil || t.directEmoticon || t.directVoice || t.supportedApp():
		pw.recentImage = nil
	}
	if !(t.directImage || t.directEmoticon || t.directVoice || t.quoteMeta != nil || t.ordinaryText || t.supportedApp()) {
		pyrt.Log(fmt.Sprintf("[v3.10-private] chat=%s peer=%s local_id=%d ignored=unsupported-message", t.name, t.peer, ev.LocalID))
		return true, nil
	}
	return false, nil
}

// turnPrepareInput turns the message into the provider prompt, the text
// saved to context, and an image when there is one.
func (pw *PrivateWorker) turnPrepareInput(t *privateTurn) (bool, error) {
	ev, name, peer := t.ev, t.name, t.peer
	t.kind = "text"
	t.providerPrompt = t.currentText
	t.contextText = t.currentText
	if v3220QuoteCommand(ev, true) {
		t.ownerQuote = true
		pyrt.Log(fmt.Sprintf("[v3.220-owner-quote] chat=%s local_id=%d media_routing=skipped", name, ev.LocalID))
		return false, nil
	}
	switch {
	case t.supportedApp():
		t.kind = "link-card"
		if t.appType == 19 {
			t.kind = "merged-record"
		}
		t.currentText, t.providerPrompt, t.contextText = t.appDetail, t.appDetail, t.appDetail
	case t.directVoice:
		t.kind = "voice"
		voice, err := pw.transcribeVoice(ev)
		if err != nil {
			pyrt.Log(fmt.Sprintf("[v3.135-voice-private] chat=%s peer=%s local_id=%d listen_failed=yes error=%s wechat_asr=no", name, peer, ev.LocalID, pyrt.ErrName(err)))
			if err := saveMessage(pw.contextName, "dbwxid:"+pw.peerWxid, "[语音]"); err != nil {
				return true, err
			}
			return true, pw.sendNotice("这条语音我暂时没听清，你再发一次试试。")
		}
		transcript := pystr.Strip(voice.Transcript)
		if !voice.SpeechDetected || transcript == "" {
			if err := saveMessage(pw.contextName, "dbwxid:"+pw.peerWxid, "[语音：未识别到可懂语音]"); err != nil {
				return true, err
			}
			return true, pw.sendNotice("这条语音里我没听到清楚可辨的说话内容。")
		}
		t.currentText, t.providerPrompt, t.contextText = transcript, transcript, "[语音] "+transcript
		pyrt.Log(fmt.Sprintf("[v3.135-voice-private] chat=%s peer=%s local_id=%d transcript_chars=%d route=private-formal wechat_asr=no",
			name, peer, ev.LocalID, pystr.Len(transcript)))
	case t.directEmoticon:
		t.kind = "emoticon"
		t.contextText = "[表情]"
		t.providerPrompt = "对方刚刚发来一个微信表情。" +
			"请结合表情图片内容和当前私聊语境自然回复；" +
			"重点理解它表达的情绪、态度或梗，不要机械描述画面。"
		p, err := pw.emoticonPipeline.DecodeEvent(ev)
		if err != nil {
			pyrt.Log(fmt.Sprintf("[v3.12-emoticon] chat=%s local_id=%d direct_vision=failed error=%s: %s fallback=text-only",
				name, ev.LocalID, pyrt.ErrName(err), pystr.Head(err.Error(), 180)))
			t.providerPrompt = "对方刚刚发来一个微信表情，但图像资源暂时无法解析。" +
				"不要猜测具体图像内容；请根据当前私聊语境简短自然回应。"
		} else {
			t.imagePath = p
		}
	case t.directImage:
		t.kind = "image"
		t.contextText = pyrt.OrStr(t.currentText, "[图片]")
		if t.providerPrompt == "" || t.providerPrompt == "[图片]" || t.providerPrompt == "图片" {
			t.providerPrompt = "对方刚刚发来一张图片。请结合图片内容自然回复。"
		}
		p, err := pw.imagePipeline.DecodeEvent(ev, false)
		if err != nil {
			pyrt.Log(fmt.Sprintf("[v3.10-private] chat=%s local_id=%d image_decode=failed error=%s: %s reply_suppressed=yes", name, ev.LocalID, pyrt.ErrName(err), err.Error()))
			return true, nil
		}
		t.imagePath = p
	case t.quoteMeta != nil:
		pw.prepareQuote(t)
	case t.adjacentEdit != nil:
		t.kind = "adjacent-image-edit"
		p, err := pw.imagePipeline.DecodeEvent(t.adjacentEdit, false)
		if err != nil {
			pyrt.Log(fmt.Sprintf("[v3.23-image-edit-private] chat=%s local_id=%d adjacent_reference_decode=failed error=%s: %s", name, ev.LocalID, pyrt.ErrName(err), err.Error()))
			return true, pw.sendNotice("刚才那张参考图暂时解析失败，没法用它生成新图。")
		}
		t.imagePath = p
	default:
		if t.providerPrompt == "" {
			return true, nil
		}
	}
	return false, nil
}

// transcribeVoice decodes and transcribes a voice message, always removing
// the decoded audio.
func (pw *PrivateWorker) transcribeVoice(ev *store.Event) (v *VoiceTranscript, err error) {
	audio := ""
	defer func() {
		if r := recover(); r != nil {
			v, err = nil, pyrt.PanicErr(r)
		}
		if audio != "" {
			pw.voicePipeline.Cleanup(audio)
		}
	}()
	if pw.voicePipeline == nil {
		return nil, pyrt.NewErr("RuntimeError", "voice pipeline unavailable")
	}
	audio, err = pw.voicePipeline.DecodeEvent(ev)
	if err != nil {
		return nil, err
	}
	return callVoiceTranscript(audio)
}

// prepareQuote builds the prompt for a quoted message and decodes a quoted
// image or sticker for vision.
func (pw *PrivateWorker) prepareQuote(t *privateTurn) {
	ev, name := t.ev, t.name
	t.kind = "quote"
	target := pw.resolveQuoteTarget(t.quoteMeta)
	t.providerPrompt = pw.quotePrompt(t.currentText, t.quoteMeta, target)
	t.contextText = pyrt.OrStr(t.currentText, "[引用消息]")
	switch {
	case target != nil && privateIsImage(target):
		t.kind = "quote-image"
		p, err := pw.imagePipeline.DecodeEvent(target, false)
		if err != nil {
			pyrt.Log(fmt.Sprintf("[v3.10-private] chat=%s local_id=%d quoted_image_vision=failed error=%s: %s fallback=text-only", name, ev.LocalID, pyrt.ErrName(err), err.Error()))
		} else {
			t.imagePath = p
			pyrt.Log(fmt.Sprintf("[v3.10-private] chat=%s local_id=%d quote_target_local_id=%d quoted_image_vision=yes", name, ev.LocalID, target.LocalID))
		}
	case target != nil && isEmoticonEvent(target):
		t.kind = "quote-emoticon"
		p, err := pw.emoticonPipeline.DecodeEvent(target)
		if err != nil {
			pyrt.Log(fmt.Sprintf("[v3.12-emoticon] chat=%s local_id=%d quoted_emoticon_vision=failed error=%s: %s fallback=text-only",
				name, ev.LocalID, pyrt.ErrName(err), pystr.Head(err.Error(), 180)))
		} else {
			t.imagePath = p
			pyrt.Log(fmt.Sprintf("[v3.12-emoticon] chat=%s local_id=%d quote_target_local_id=%d quoted_emoticon_vision=yes", name, ev.LocalID, target.LocalID))
		}
	}
}

// turnRouteMedia sends edit and generation requests to their jobs, saves
// the user's message to context, and settles the media route for the reply.
func (pw *PrivateWorker) turnRouteMedia(t *privateTurn) (bool, error) {
	ev, name := t.ev, t.name
	if t.ownerQuote {
		t.visualSource, t.mediaRoute = "none", "text"
		return false, saveMessage(pw.contextName, "dbwxid:"+pw.peerWxid, t.contextText)
	}
	if t.referenceExpected && t.imagePath == "" {
		return true, pw.sendNotice("这张引用图暂时解析失败，没法按“生成图片：”直接改图。你可以重新引用图片再试一次。")
	}
	if t.explicitImagegen && t.quoteMeta != nil && !t.referenceExpected && t.kind != "quote-image" && t.kind != "quote-emoticon" {
		if !imageGenEnabled() {
			return true, pw.sendNotice(imagegenOffNotice)
		}
		if err := saveMessage(pw.contextName, "dbwxid:"+pw.peerWxid, t.contextText); err != nil {
			return true, err
		}
		pyrt.Log(fmt.Sprintf("[v3.153-explicit-imagegen-private] chat=%s local_id=%d route=text-to-image quoted_nonvisual=yes llm_gate=no", name, ev.LocalID))
		pw.mediaRouteShadowObserve(ev, "imagegen", false, "none", true)
		_, err := pw.startImagegen(ev, t.currentText, "", &t.explicitPrompt)
		return true, err
	}
	if err := saveMessage(pw.contextName, "dbwxid:"+pw.peerWxid, t.contextText); err != nil {
		return true, err
	}

	editKind := t.kind == "quote-image" || t.kind == "adjacent-image-edit" || (t.explicitImagegen && t.kind == "quote-emoticon")
	if t.imagePath != "" && editKind && (t.explicitImagegen || imageEditIntent(t.currentText)) {
		source := "adjacent"
		switch t.kind {
		case "quote-image":
			source = "quoted"
		case "quote-emoticon":
			source = "quoted-emoticon"
		}
		if !imageGenEnabled() {
			pw.cleanup(t.imagePath)
			return true, pw.sendNotice(imagegenOffNotice)
		}
		owned := t.imagePath
		pw.mediaRouteShadowObserve(ev, "image_edit", true, source, t.explicitImagegen)
		instruction := t.currentText
		if t.explicitImagegen {
			instruction = t.explicitPrompt
		}
		if err := pw.startImageEdit(ev, instruction, owned, source); err != nil {
			pw.cleanup(owned)
			return true, err
		}
		return true, nil
	}

	t.visualSource = privateVisualSource(t.kind, t.imagePath)
	t.mediaRoute = pw.mediaRouteActiveDecide(ev, t.imagePath != "", t.visualSource, t.explicitImagegen)
	switch {
	case t.mediaRoute == "imagegen":
		if !imageGenEnabled() {
			pw.cleanup(t.imagePath)
			return true, pw.sendNotice(imagegenOffNotice)
		}
		started, err := pw.startImagegen(ev, t.currentText, "", &t.currentText)
		if err != nil {
			return true, err
		}
		if started {
			if t.imagePath != "" {
				pw.cleanup(t.imagePath)
				t.imagePath = ""
			}
			pyrt.Log(fmt.Sprintf("[v3.167-decision-media-active] chat=%s local_id=%d route=imagegen private=yes fallback=no", name, ev.LocalID))
			return true, nil
		}
		t.mediaRoute = "host_fallback"
	case t.mediaRoute == "image_edit":
		if t.imagePath != "" {
			if !imageGenEnabled() {
				pw.cleanup(t.imagePath)
				return true, pw.sendNotice(imagegenOffNotice)
			}
			owned := t.imagePath
			if err := pw.startImageEdit(ev, t.currentText, owned, t.visualSource); err != nil {
				pw.cleanup(owned)
				return true, err
			}
			pyrt.Log(fmt.Sprintf("[v3.167-decision-media-active] chat=%s local_id=%d route=image_edit private=yes fallback=no", name, ev.LocalID))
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
		pyrt.Log(fmt.Sprintf("[v3.167-decision-media-active] chat=%s local_id=%d route=%s private=yes fallback=no", name, ev.LocalID, t.mediaRoute))
	} else {
		t.mediaRoute = "host_fallback"
	}
	return false, nil
}

// privateVisualSource names where the reply's image came from.
func privateVisualSource(kind, imagePath string) string {
	if imagePath == "" {
		return "none"
	}
	switch kind {
	case "image", "emoticon":
		return "current"
	case "quote-image":
		return "quoted"
	case "quote-emoticon":
		return "quoted-emoticon"
	case "adjacent-image-edit":
		return "adjacent"
	}
	return "resolved"
}

// turnGenerateReply freezes context, routes owner tasks, calls the model,
// and handles image-generation markers in its answer.
func (pw *PrivateWorker) turnGenerateReply(t *privateTurn) (bool, error) {
	ev, name, peer := t.ev, t.name, t.peer
	dbAge := 0.0
	if ev.Timestamp != 0 {
		dbAge = pyrt.MaxF(0, pyrt.Now()-float64(ev.Timestamp))
	}
	pw.mu.Lock()
	t.formalCfg = pyrt.CopyMap(pw.privateCfg)
	if v3217PrivatePersonaEnabled() {
		persona := privatePersonality(pw.peerWxid)
		t.formalCfg["personality"] = v3217PersonaWith(pyrt.CfgString(t.formalCfg, "personality"), persona)
		if persona != "" {
			t.formalCfg["v3217_session_tag"] = v3217SessionTag(persona)
		}
	}
	pw.mu.Unlock()
	if pw.Stopped() {
		return true, nil
	}
	t.snap = freezeLLMContextBounded(t.formalCfg, pw.peerWxid, t.currentText, nil)
	if pw.Stopped() {
		return true, nil
	}
	pyrt.Log(fmt.Sprintf("[v3.10-private] chat=%s peer=%s local_id=%d kind=%s image=%s quote=%s db_age=%.2fs calling native backend=gateway",
		name, peer, ev.LocalID, t.kind, pyrt.YesNo(t.imagePath != ""), pyrt.YesNo(t.quoteMeta != nil), dbAge))

	t.started = pyrt.Monotonic()
	providerStarted := pyrt.Monotonic()
	ownerRouted, err := pw.callProvider(t)
	if err != nil || ownerRouted {
		return true, err
	}
	t.providerSeconds = pyrt.Monotonic() - providerStarted
	if pw.Stopped() {
		pyrt.Log("[v3.131-llm-private] stale_after_provider=yes send=no")
		return true, nil
	}
	t.reply = pystr.Strip(t.reply)
	if t.reply == "" {
		pyrt.Log("[v3.10-private] chat=" + name + " reply_suppressed=empty")
		return true, nil
	}
	if isImageGenMarker(t.reply) && t.mediaRoute == "host_fallback" {
		if imageGenEnabled() {
			ok, err := pw.startImagegen(ev, t.currentText, t.reply, nil)
			if err != nil {
				return true, err
			}
			if ok {
				pw.mediaRouteShadowObserve(ev, "imagegen", t.imagePath != "", t.visualSource, t.explicitImagegen)
				return true, nil
			}
			t.reply = "我识别到你想生图，但这条消息里没有拿到可用的图片描述。请补充一下想生成什么。"
		} else {
			t.reply = imagegenOffNotice
			pyrt.Log(fmt.Sprintf("[v3.22-imagegen-private] chat=%s local_id=%d marker_suppressed=yes reason=runtime-disabled", name, ev.LocalID))
		}
	}
	if isImageGenMarker(t.reply) {
		// A text or Vision route chosen by the decision service never starts
		// generation; say how to ask instead of sending the marker.
		pyrt.Log(fmt.Sprintf("[v3.215-imagegen-howto-private] chat=%s local_id=%d marker_suppressed=yes route=%s", name, ev.LocalID, pyrt.OrStr(t.mediaRoute, "none")))
		t.reply = imageGenRouteNotice()
	}
	if isInternalImageGenMarkerLike(t.reply) {
		pyrt.Log(fmt.Sprintf("[v3.74-imagegen-marker-guard-private] chat=%s local_id=%d invalid_marker_suppressed=yes route=imagegen-no", name, ev.LocalID))
		return true, pw.sendNotice("刚才生图路由没拿到有效描述。你再说一次想画什么，我继续。")
	}
	route := "text"
	if t.imagePath != "" {
		route = "vision"
	}
	pw.mediaRouteShadowObserve(ev, route, t.imagePath != "", t.visualSource, t.explicitImagegen)
	return false, nil
}

// callProvider submits an owner task, or asks the model for the reply,
// with a slow-vision notice while an image is being read. The image is
// removed afterwards either way.
func (pw *PrivateWorker) callProvider(t *privateTurn) (ownerRouted bool, err error) {
	ev, name := t.ev, t.name
	defer pw.cleanup(t.imagePath)
	ownerRoute, ownerContext := false, []OwnerContextItem(nil)
	if t.imagePath == "" && pystr.Strip(t.currentText) != "" {
		ownerRoute, ownerContext = ownerTaskRoute(ev, t.currentText, pw.contextName, true)
	}
	if ownerRoute && oqIsQuoteEvent(ev) {
		ev.Set(oqTargetKey, oqTargetResolver(ev, pw.oqQuoteTarget))
	}
	if ownerRoute {
		ack, ok, err := ownerJobsSubmit(ev, t.currentText, pw.ChatName(), true, ownerContext)
		if err != nil {
			e, isLLM := asLLMError(err)
			if !isLLM {
				return true, err
			}
			pyrt.Log("[wechat-owner-async] private_submission_failed=" + e.Kind)
			ack, ok = "管理员任务没有成功提交；请稍后重试。", true
		}
		if ok && ack != "" && !pw.Stopped() {
			if _, err := pw.send(BOT_PREFIX + ack); err != nil {
				return true, err
			}
			return true, saveMessage(pw.contextName, "bot", BOT_PREFIX+ack)
		}
		return true, nil
	}
	var ack *SlowAck
	if t.imagePath != "" {
		ack = NewSlowAck(slowAckVisionDelay(), pw.sendVisionAck,
			fmt.Sprintf("chat=%s local_id=%d lane=private-vision", name, ev.LocalID)).Start()
	}
	question := t.currentText
	r, err := callFormalReply(v3221WithCardURLs(t.formalCfg, ev, "chat="+name), t.providerPrompt, pw.peerWxid, t.imagePath, &question, t.snap, true, "private", t.mediaRoute == "host_fallback")
	if ack != nil {
		ack.Finish()
	}
	t.reply = r
	return false, err
}

// turnDeliver hands research requests to Agent Reach, then sends the reply
// in chunks and saves it to context.
func (pw *PrivateWorker) turnDeliver(t *privateTurn) (bool, error) {
	ev, name, peer := t.ev, t.name, t.peer
	routed, done, err := pw.deliverReach(t)
	if done || err != nil {
		return true, err
	}
	reply := t.reply
	if routed {
		chunks := splitAgentReachReply(reply, 0)
		if len(chunks) == 0 {
			return true, pyrt.NewErr("RuntimeError", "Agent Reach reply became empty before private send")
		}
		// Chunks are prefixed before the chat name is read, as in Python.
		finals := prefixedChunks(chunks)
		sendSeconds, ok, err := privateFocusAndSendMany(pw.ChatName(), finals, pw.isCurrent)
		if err != nil || !ok {
			return true, err
		}
		if err := saveMessage(pw.contextName, "bot", BOT_PREFIX+reply); err != nil {
			return true, err
		}
		pyrt.Log(fmt.Sprintf("[v3.11.1-reach-private] chat=%s peer=%s local_id=%d reply_sent=yes chunks=%d chars=%d provider=%.2fs send=%.2fs total=%.2fs",
			name, peer, ev.LocalID, len(chunks), pystr.Len(reply), t.providerSeconds, sendSeconds, pyrt.Monotonic()-t.started))
		return true, nil
	}
	chunks := splitFormalReply(reply)
	if len(chunks) == 0 {
		return true, pyrt.NewErr("RuntimeError", "private formal reply became empty before send")
	}
	// Chunks are prefixed before the chat name is read, as in Python.
	finals := prefixedChunks(chunks)
	sendSeconds, ok, err := privateFocusAndSendMany(pw.ChatName(), finals, pw.isCurrent)
	if err != nil {
		return true, err
	}
	if !ok {
		pyrt.Log("[v3.131-llm-private] stale_before_send=yes save=no")
		return true, nil
	}
	if err := saveMessage(pw.contextName, "bot", BOT_PREFIX+reply); err != nil {
		return true, err
	}
	pyrt.Log(fmt.Sprintf("[v3.10-private] chat=%s peer=%s kind=%s reply_sent=yes chunks=%d chars=%d provider=%.2fs send=%.2fs total=%.2fs",
		name, peer, t.kind, len(chunks), pystr.Len(reply), t.providerSeconds, sendSeconds, pyrt.Monotonic()-t.started))
	return true, nil
}

// deliverReach runs the Agent Reach hand-off when the model asked for it.
// routed reports that t.reply now holds the research answer.
func (pw *PrivateWorker) deliverReach(t *privateTurn) (routed, done bool, err error) {
	ev, name, peer := t.ev, t.name, t.peer
	reachPrompt, reachMode := "", ""
	visionCtx, hasVisionCtx := visionAgentReachContext(t.reply)
	switch {
	case hasVisionCtx:
		p, err := buildVisionAgentReachPrompt(t.providerPrompt, visionCtx)
		if err != nil {
			return false, true, err
		}
		reachPrompt, reachMode = p, "vision-handoff"
	case isVisionAgentReachMarker(t.reply):
		pyrt.Log(fmt.Sprintf("[v3.37-vision-reach-private] chat=%s local_id=%d gate=invalid handoff_suppressed=yes", name, ev.LocalID))
		return false, true, pw.sendNotice("我看出来这张图需要先识别再查，但这次没拿到足够可检索的线索。" + "可以补充店名、地点，或者换张更清楚的图再试。")
	case isAgentReachMarker(t.reply):
		reachPrompt, reachMode = t.providerPrompt, "text-gate"
	}
	if reachMode == "" {
		return false, false, nil
	}
	ackSeconds, ok, err := privateFocusAndSendMany(pw.ChatName(), []string{BOT_PREFIX + AGENT_REACH_ACK}, pw.isCurrent)
	if err != nil {
		return true, true, err
	}
	if !ok {
		return true, true, nil
	}
	extra := ""
	if hasVisionCtx {
		extra = fmt.Sprintf("visual_context_chars=%d ", pystr.Len(visionCtx))
	}
	pyrt.Log(fmt.Sprintf("[v3.11-reach-private] chat=%s peer=%s local_id=%d gate=yes mode=%s %sack_sent=yes send=%.2fs",
		name, peer, ev.LocalID, reachMode, extra, ackSeconds))
	reachStarted := pyrt.Monotonic()
	r, err := callAgentReach(v3221WithCardURLs(t.formalCfg, ev, "chat="+name), reachPrompt, pw.peerWxid, t.snap)
	if err != nil {
		if _, _, serr := privateFocusAndSendMany(pw.ChatName(), []string{BOT_PREFIX + "刚才调查链路出了点问题，没能查完。你可以再试一次。"}, pw.isCurrent); serr != nil {
			return true, true, serr
		}
		pyrt.Log(fmt.Sprintf("[v3.11-reach-private] chat=%s local_id=%d failed=%s: %s", name, ev.LocalID, pyrt.ErrName(err), err.Error()))
		return true, true, nil
	}
	t.reply = r
	reachSeconds := pyrt.Monotonic() - reachStarted
	t.providerSeconds += reachSeconds
	pyrt.Log(fmt.Sprintf("[v3.11-reach-private] chat=%s local_id=%d completed=yes reach=%.2fs", name, ev.LocalID, reachSeconds))
	return true, false, nil
}

// prefixedChunks adds the bot prefix to every chunk.
func prefixedChunks(chunks []string) []string {
	finals := make([]string, len(chunks))
	for i, c := range chunks {
		finals[i] = BOT_PREFIX + c
	}
	return finals
}
