// Private worker: handling one incoming private message (private_worker.py).
package cw

import (
	"fmt"

	"wxchatwarden/bot/internal/pystr"
)

// handle is PrivateWorker._handle.
func (pw *PrivateWorker) handle(ev *Event) error {
	if ev.SenderUsername != pw.peerWxid {
		return nil
	}
	name := pw.name()
	peer := repr(pw.peerWxid)
	owner := pystr.Strip(ownerWxid())
	isOwner := owner != "" && pw.peerWxid == owner
	if isOwner && ev.LocalType == 1 {
		handled := false
		if err := osCatch(func() error { handled = pw.ownerSettings().Handle(ev.Text); return nil }); err != nil {
			return err
		}
		if handled {
			return nil
		}
	}
	if !isOwner && !privateReplyEnabled(pw.peerWxid) {
		source := "default"
		if _, ok := privateContactOverrides()[pw.peerWxid]; ok {
			source = "contact"
		}
		log(fmt.Sprintf("[v3.193-private-gate] reply=no source=%s local_type=%d", source, ev.LocalType))
		return nil
	}
	currentText := privateCurrentText(ev)
	quoteMeta := v37ParseQuotePayload(ev.RawContent)
	explicitPrompt, explicitImagegen := imageGenExplicitPrompt(currentText, ev.BotDisplayName, pw.botWxid)
	referenceExpected := false
	if explicitImagegen {
		if explicitPrompt == "" {
			return pw.sendNotice("请在“生成图片：”后面写上你想生成或修改的内容。")
		}
		ev.Set("_v3153_explicit_imagegen_prompt", explicitPrompt)
		var referType int64
		if quoteMeta != nil {
			referType = quoteMeta.ReferType
		}
		referenceExpected = referType == 3 || referType == 47
		if referType == 49 && quoteMeta != nil {
			referenceExpected = quotedIsEmoticon(quoteMeta)
		}
	}
	directImage := privateIsImage(ev)
	directEmoticon := isEmoticonEvent(ev)
	directVoice := ev.LocalType == 34
	ordinaryText := ev.LocalType == 1 && currentText != ""
	appType, appDetail := pw.appDetail(ev)
	supportedApp := appDetail != ""
	var adjacentEdit *Event

	if explicitImagegen && quoteMeta == nil {
		if !imageGenEnabled() {
			return pw.sendNotice(imagegenOffNotice)
		}
		if err := saveMessage(pw.contextName, "dbwxid:"+pw.peerWxid, currentText); err != nil {
			return err
		}
		log(fmt.Sprintf("[v3.153-explicit-imagegen-private] chat=%s local_id=%d route=text-to-image llm_gate=no", name, ev.LocalID))
		pw.mediaRouteShadowObserve(ev, "imagegen", false, "none", true)
		_, err := pw.startImagegen(ev, currentText, "", &explicitPrompt)
		return err
	}

	switch {
	case directImage:
		pw.recentImage = &recentTextEntry{event: ev.Copy(), created: monotonic()}
	case ordinaryText && quoteMeta == nil:
		recent := pw.recentImage
		pw.recentImage = nil
		if imageEditIntent(currentText) && recent != nil && monotonic()-recent.created <= pw.recentImageTTL && recent.event != nil {
			adjacentEdit = recent.event
		}
	case quoteMeta != nil || directEmoticon || directVoice || supportedApp:
		pw.recentImage = nil
	}

	if !(directImage || directEmoticon || directVoice || quoteMeta != nil || ordinaryText || supportedApp) {
		log(fmt.Sprintf("[v3.10-private] chat=%s peer=%s local_id=%d ignored=unsupported-message", name, peer, ev.LocalID))
		return nil
	}

	imagePath := ""
	kind := "text"
	providerPrompt := currentText
	contextText := currentText

	switch {
	case supportedApp:
		kind = "link-card"
		if appType == 19 {
			kind = "merged-record"
		}
		currentText, providerPrompt, contextText = appDetail, appDetail, appDetail
	case directVoice:
		kind = "voice"
		voice, err := func() (v *VoiceTranscript, err error) {
			audio := ""
			defer func() {
				if r := recover(); r != nil {
					v, err = nil, panicErr(r)
				}
				if audio != "" {
					pw.voicePipeline.Cleanup(audio)
				}
			}()
			if pw.voicePipeline == nil {
				return nil, newErr("RuntimeError", "voice pipeline unavailable")
			}
			audio, err = pw.voicePipeline.DecodeEvent(ev)
			if err != nil {
				return nil, err
			}
			return callVoiceTranscript(audio)
		}()
		if err != nil {
			log(fmt.Sprintf("[v3.135-voice-private] chat=%s peer=%s local_id=%d listen_failed=yes error=%s wechat_asr=no", name, peer, ev.LocalID, errName(err)))
			if err := saveMessage(pw.contextName, "dbwxid:"+pw.peerWxid, "[语音]"); err != nil {
				return err
			}
			return pw.sendNotice("这条语音我暂时没听清，你再发一次试试。")
		}
		transcript := pystr.Strip(voice.Transcript)
		if !voice.SpeechDetected || transcript == "" {
			if err := saveMessage(pw.contextName, "dbwxid:"+pw.peerWxid, "[语音：未识别到可懂语音]"); err != nil {
				return err
			}
			return pw.sendNotice("这条语音里我没听到清楚可辨的说话内容。")
		}
		currentText, providerPrompt, contextText = transcript, transcript, "[语音] "+transcript
		log(fmt.Sprintf("[v3.135-voice-private] chat=%s peer=%s local_id=%d transcript_chars=%d route=private-formal wechat_asr=no",
			name, peer, ev.LocalID, pystr.Len(transcript)))
	case directEmoticon:
		kind = "emoticon"
		contextText = "[表情]"
		providerPrompt = "对方刚刚发来一个微信表情。" +
			"请结合表情图片内容和当前私聊语境自然回复；" +
			"重点理解它表达的情绪、态度或梗，不要机械描述画面。"
		p, err := pw.emoticonPipeline.DecodeEvent(ev)
		if err != nil {
			log(fmt.Sprintf("[v3.12-emoticon] chat=%s local_id=%d direct_vision=failed error=%s: %s fallback=text-only",
				name, ev.LocalID, errName(err), pystr.Head(err.Error(), 180)))
			providerPrompt = "对方刚刚发来一个微信表情，但图像资源暂时无法解析。" +
				"不要猜测具体图像内容；请根据当前私聊语境简短自然回应。"
		} else {
			imagePath = p
		}
	case directImage:
		kind = "image"
		contextText = orStr(currentText, "[图片]")
		if providerPrompt == "" || providerPrompt == "[图片]" || providerPrompt == "图片" {
			providerPrompt = "对方刚刚发来一张图片。请结合图片内容自然回复。"
		}
		p, err := pw.imagePipeline.DecodeEvent(ev, false)
		if err != nil {
			log(fmt.Sprintf("[v3.10-private] chat=%s local_id=%d image_decode=failed error=%s: %s reply_suppressed=yes", name, ev.LocalID, errName(err), err.Error()))
			return nil
		}
		imagePath = p
	case quoteMeta != nil:
		kind = "quote"
		target := pw.resolveQuoteTarget(quoteMeta)
		providerPrompt = pw.quotePrompt(currentText, quoteMeta, target)
		contextText = orStr(currentText, "[引用消息]")
		if target != nil && privateIsImage(target) {
			kind = "quote-image"
			p, err := pw.imagePipeline.DecodeEvent(target, false)
			if err != nil {
				log(fmt.Sprintf("[v3.10-private] chat=%s local_id=%d quoted_image_vision=failed error=%s: %s fallback=text-only", name, ev.LocalID, errName(err), err.Error()))
			} else {
				imagePath = p
				log(fmt.Sprintf("[v3.10-private] chat=%s local_id=%d quote_target_local_id=%d quoted_image_vision=yes", name, ev.LocalID, target.LocalID))
			}
		} else if target != nil && isEmoticonEvent(target) {
			kind = "quote-emoticon"
			p, err := pw.emoticonPipeline.DecodeEvent(target)
			if err != nil {
				log(fmt.Sprintf("[v3.12-emoticon] chat=%s local_id=%d quoted_emoticon_vision=failed error=%s: %s fallback=text-only",
					name, ev.LocalID, errName(err), pystr.Head(err.Error(), 180)))
			} else {
				imagePath = p
				log(fmt.Sprintf("[v3.12-emoticon] chat=%s local_id=%d quote_target_local_id=%d quoted_emoticon_vision=yes", name, ev.LocalID, target.LocalID))
			}
		}
	case adjacentEdit != nil:
		kind = "adjacent-image-edit"
		p, err := pw.imagePipeline.DecodeEvent(adjacentEdit, false)
		if err != nil {
			log(fmt.Sprintf("[v3.23-image-edit-private] chat=%s local_id=%d adjacent_reference_decode=failed error=%s: %s", name, ev.LocalID, errName(err), err.Error()))
			return pw.sendNotice("刚才那张参考图暂时解析失败，没法用它生成新图。")
		}
		imagePath = p
	default:
		if providerPrompt == "" {
			return nil
		}
	}

	if referenceExpected && imagePath == "" {
		return pw.sendNotice("这张引用图暂时解析失败，没法按“生成图片：”直接改图。你可以重新引用图片再试一次。")
	}
	if explicitImagegen && quoteMeta != nil && !referenceExpected && kind != "quote-image" && kind != "quote-emoticon" {
		if !imageGenEnabled() {
			return pw.sendNotice(imagegenOffNotice)
		}
		if err := saveMessage(pw.contextName, "dbwxid:"+pw.peerWxid, contextText); err != nil {
			return err
		}
		log(fmt.Sprintf("[v3.153-explicit-imagegen-private] chat=%s local_id=%d route=text-to-image quoted_nonvisual=yes llm_gate=no", name, ev.LocalID))
		pw.mediaRouteShadowObserve(ev, "imagegen", false, "none", true)
		_, err := pw.startImagegen(ev, currentText, "", &explicitPrompt)
		return err
	}
	if err := saveMessage(pw.contextName, "dbwxid:"+pw.peerWxid, contextText); err != nil {
		return err
	}

	editKind := kind == "quote-image" || kind == "adjacent-image-edit" || (explicitImagegen && kind == "quote-emoticon")
	if imagePath != "" && editKind && (explicitImagegen || imageEditIntent(currentText)) {
		source := "adjacent"
		switch kind {
		case "quote-image":
			source = "quoted"
		case "quote-emoticon":
			source = "quoted-emoticon"
		}
		if !imageGenEnabled() {
			pw.cleanup(imagePath)
			return pw.sendNotice(imagegenOffNotice)
		}
		owned := imagePath
		pw.mediaRouteShadowObserve(ev, "image_edit", true, source, explicitImagegen)
		instruction := currentText
		if explicitImagegen {
			instruction = explicitPrompt
		}
		if err := pw.startImageEdit(ev, instruction, owned, source); err != nil {
			pw.cleanup(owned)
			return err
		}
		return nil
	}

	visualSource := "none"
	if imagePath != "" {
		switch kind {
		case "image", "emoticon":
			visualSource = "current"
		case "quote-image":
			visualSource = "quoted"
		case "quote-emoticon":
			visualSource = "quoted-emoticon"
		case "adjacent-image-edit":
			visualSource = "adjacent"
		default:
			visualSource = "resolved"
		}
	}
	mediaRoute := pw.mediaRouteActiveDecide(ev, imagePath != "", visualSource, explicitImagegen)
	switch {
	case mediaRoute == "imagegen":
		if !imageGenEnabled() {
			pw.cleanup(imagePath)
			return pw.sendNotice(imagegenOffNotice)
		}
		started, err := pw.startImagegen(ev, currentText, "", &currentText)
		if err != nil {
			return err
		}
		if started {
			if imagePath != "" {
				pw.cleanup(imagePath)
				imagePath = ""
			}
			log(fmt.Sprintf("[v3.167-decision-media-active] chat=%s local_id=%d route=imagegen private=yes fallback=no", name, ev.LocalID))
			return nil
		}
		mediaRoute = "host_fallback"
	case mediaRoute == "image_edit":
		if imagePath != "" {
			if !imageGenEnabled() {
				pw.cleanup(imagePath)
				return pw.sendNotice(imagegenOffNotice)
			}
			owned := imagePath
			if err := pw.startImageEdit(ev, currentText, owned, visualSource); err != nil {
				pw.cleanup(owned)
				return err
			}
			log(fmt.Sprintf("[v3.167-decision-media-active] chat=%s local_id=%d route=image_edit private=yes fallback=no", name, ev.LocalID))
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
		log(fmt.Sprintf("[v3.167-decision-media-active] chat=%s local_id=%d route=%s private=yes fallback=no", name, ev.LocalID, mediaRoute))
	} else {
		mediaRoute = "host_fallback"
	}

	dbAge := 0.0
	if ev.Timestamp != 0 {
		dbAge = maxF(0, now()-float64(ev.Timestamp))
	}
	pw.mu.Lock()
	formalCfg := copyMap(pw.privateCfg)
	pw.mu.Unlock()
	if pw.Stopped() {
		return nil
	}
	snap := freezeLLMContextBounded(formalCfg, pw.peerWxid, currentText, nil)
	if pw.Stopped() {
		return nil
	}
	quoteYes := yesNo(quoteMeta != nil)
	log(fmt.Sprintf("[v3.10-private] chat=%s peer=%s local_id=%d kind=%s image=%s quote=%s db_age=%.2fs calling native backend=gateway",
		name, peer, ev.LocalID, kind, yesNo(imagePath != ""), quoteYes, dbAge))

	started := monotonic()
	providerStarted := monotonic()
	var reply string
	ownerRouted := false
	err := func() error {
		defer pw.cleanup(imagePath)
		ownerRoute, ownerContext := false, []OwnerContextItem(nil)
		if imagePath == "" && pystr.Strip(currentText) != "" {
			ownerRoute, ownerContext = ownerTaskRoute(ev, currentText, pw.contextName, true)
		}
		if ownerRoute {
			ownerRouted = true
			ack, ok, err := ownerJobsSubmit(ev, currentText, pw.ChatName(), true, ownerContext)
			if err != nil {
				e, isLLM := asLLMError(err)
				if !isLLM {
					return err
				}
				log("[wechat-owner-async] private_submission_failed=" + e.Kind)
				ack, ok = "管理员任务没有成功提交；请稍后重试。", true
			}
			if ok && ack != "" && !pw.Stopped() {
				if _, err := pw.send(BOT_PREFIX + ack); err != nil {
					return err
				}
				return saveMessage(pw.contextName, "bot", BOT_PREFIX+ack)
			}
			return nil
		}
		var ack *SlowAck
		if imagePath != "" {
			ack = NewSlowAck(slowAckVisionDelay(), pw.sendVisionAck,
				fmt.Sprintf("chat=%s local_id=%d lane=private-vision", name, ev.LocalID)).Start()
		}
		question := currentText
		r, err := callFormalReply(formalCfg, providerPrompt, pw.peerWxid, imagePath, &question, snap, true, "private", mediaRoute == "host_fallback")
		if ack != nil {
			ack.Finish()
		}
		reply = r
		return err
	}()
	if err != nil || ownerRouted {
		return err
	}
	providerSeconds := monotonic() - providerStarted
	if pw.Stopped() {
		log("[v3.131-llm-private] stale_after_provider=yes send=no")
		return nil
	}
	reply = pystr.Strip(reply)
	if reply == "" {
		log("[v3.10-private] chat=" + name + " reply_suppressed=empty")
		return nil
	}
	if isImageGenMarker(reply) && mediaRoute == "host_fallback" {
		if imageGenEnabled() {
			ok, err := pw.startImagegen(ev, currentText, reply, nil)
			if err != nil {
				return err
			}
			if ok {
				pw.mediaRouteShadowObserve(ev, "imagegen", imagePath != "", visualSource, explicitImagegen)
				return nil
			}
			reply = "我识别到你想生图，但这条消息里没有拿到可用的图片描述。请补充一下想生成什么。"
		} else {
			reply = imagegenOffNotice
			log(fmt.Sprintf("[v3.22-imagegen-private] chat=%s local_id=%d marker_suppressed=yes reason=runtime-disabled", name, ev.LocalID))
		}
	}
	if isInternalImageGenMarkerLike(reply) {
		log(fmt.Sprintf("[v3.74-imagegen-marker-guard-private] chat=%s local_id=%d invalid_marker_suppressed=yes route=imagegen-no", name, ev.LocalID))
		return pw.sendNotice("刚才生图路由没拿到有效描述。你再说一次想画什么，我继续。")
	}
	route := "text"
	if imagePath != "" {
		route = "vision"
	}
	pw.mediaRouteShadowObserve(ev, route, imagePath != "", visualSource, explicitImagegen)

	reachRouted := false
	reachPrompt, reachMode := "", ""
	visionCtx, hasVisionCtx := visionAgentReachContext(reply)
	switch {
	case hasVisionCtx:
		p, err := buildVisionAgentReachPrompt(providerPrompt, visionCtx)
		if err != nil {
			return err
		}
		reachPrompt, reachMode = p, "vision-handoff"
	case isVisionAgentReachMarker(reply):
		log(fmt.Sprintf("[v3.37-vision-reach-private] chat=%s local_id=%d gate=invalid handoff_suppressed=yes", name, ev.LocalID))
		return pw.sendNotice("我看出来这张图需要先识别再查，但这次没拿到足够可检索的线索。" + "可以补充店名、地点，或者换张更清楚的图再试。")
	case isAgentReachMarker(reply):
		reachPrompt, reachMode = providerPrompt, "text-gate"
	}
	if reachMode != "" {
		reachRouted = true
		ackSeconds, ok, err := privateFocusAndSendMany(pw.ChatName(), []string{BOT_PREFIX + AGENT_REACH_ACK}, pw.isCurrent)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		extra := ""
		if hasVisionCtx {
			extra = fmt.Sprintf("visual_context_chars=%d ", pystr.Len(visionCtx))
		}
		log(fmt.Sprintf("[v3.11-reach-private] chat=%s peer=%s local_id=%d gate=yes mode=%s %sack_sent=yes send=%.2fs",
			name, peer, ev.LocalID, reachMode, extra, ackSeconds))
		reachStarted := monotonic()
		r, err := callAgentReach(formalCfg, reachPrompt, pw.peerWxid, snap)
		if err != nil {
			if _, _, serr := privateFocusAndSendMany(pw.ChatName(), []string{BOT_PREFIX + "刚才调查链路出了点问题，没能查完。你可以再试一次。"}, pw.isCurrent); serr != nil {
				return serr
			}
			log(fmt.Sprintf("[v3.11-reach-private] chat=%s local_id=%d failed=%s: %s", name, ev.LocalID, errName(err), err.Error()))
			return nil
		}
		reply = r
		reachSeconds := monotonic() - reachStarted
		providerSeconds += reachSeconds
		log(fmt.Sprintf("[v3.11-reach-private] chat=%s local_id=%d completed=yes reach=%.2fs", name, ev.LocalID, reachSeconds))
	}
	if reachRouted {
		chunks := splitAgentReachReply(reply, 0)
		if len(chunks) == 0 {
			return newErr("RuntimeError", "Agent Reach reply became empty before private send")
		}
		finals := make([]string, len(chunks))
		for i, c := range chunks {
			finals[i] = BOT_PREFIX + c
		}
		sendSeconds, ok, err := privateFocusAndSendMany(pw.ChatName(), finals, pw.isCurrent)
		if err != nil || !ok {
			return err
		}
		if err := saveMessage(pw.contextName, "bot", BOT_PREFIX+reply); err != nil {
			return err
		}
		log(fmt.Sprintf("[v3.11.1-reach-private] chat=%s peer=%s local_id=%d reply_sent=yes chunks=%d chars=%d provider=%.2fs send=%.2fs total=%.2fs",
			name, peer, ev.LocalID, len(chunks), pystr.Len(reply), providerSeconds, sendSeconds, monotonic()-started))
		return nil
	}
	chunks := splitFormalReply(reply)
	if len(chunks) == 0 {
		return newErr("RuntimeError", "private formal reply became empty before send")
	}
	finals := make([]string, len(chunks))
	for i, c := range chunks {
		finals[i] = BOT_PREFIX + c
	}
	sendSeconds, ok, err := privateFocusAndSendMany(pw.ChatName(), finals, pw.isCurrent)
	if err != nil {
		return err
	}
	if !ok {
		log("[v3.131-llm-private] stale_before_send=yes save=no")
		return nil
	}
	if err := saveMessage(pw.contextName, "bot", BOT_PREFIX+reply); err != nil {
		return err
	}
	log(fmt.Sprintf("[v3.10-private] chat=%s peer=%s kind=%s reply_sent=yes chunks=%d chars=%d provider=%.2fs send=%.2fs total=%.2fs",
		name, peer, kind, len(chunks), pystr.Len(reply), providerSeconds, sendSeconds, monotonic()-started))
	return nil
}
