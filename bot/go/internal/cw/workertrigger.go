// Group worker: text triggers - mentions, follow-ups and commands (worker.py).
package cw

import (
	"fmt"
	"strings"

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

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
