// Group worker: text triggers - mentions, follow-ups and commands (worker.py).
package cw

import (
	"fmt"
	"strings"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

func (w *GroupWorker) v313TrueMention(ev *store.Event) bool {
	bot := pystr.Strip(w.botWxid)
	if bot == "" || ev.MentionedWxids == nil {
		return false
	}
	for _, item := range ev.MentionedWxids {
		if pystr.Strip(item) == bot {
			pyrt.Log(fmt.Sprintf("[v3.13-true-mention] group=%s local_id=%d explicit=yes source=msgsource-atuserlist legacy_name_trigger=no", pyrt.Repr(w.chatName), ev.LocalID))
			return true
		}
	}
	display := pystr.Strip(ev.BotDisplayName)
	body := w.v343CurrentInstructionText(ev)
	if display != "" && display != bot && strings.Contains(body, display) {
		pyrt.Log(fmt.Sprintf("[v3.84-bot-nickname-trigger] group=%s local_id=%d explicit=yes source=current-body-group-nickname structured_mention=no", pyrt.Repr(w.chatName), ev.LocalID))
		return true
	}
	return false
}

var emoticonWordRe = pyre.MustCompile(`(?:表情|贴纸|sticker|emoji)`, pyre.I)

func quotedIsEmoticon(qm *QuoteMeta) bool {
	return isEmoticonEvent(&store.Event{LocalType: 49, RawContent: qm.Content})
}

// textTurn is the state of one group text message as it moves through the
// stages of handleText.
type textTurn struct {
	ev         *store.Event
	name       string // repr of the chat name
	sender     string
	explicit   bool
	burst      *burstEntry
	intentText string
	mediaText  string
}

// handleText is GroupWorker._handle_text. Python runs it as one long
// method; here each stage returns done=true where Python returned.
func (w *GroupWorker) handleText(ev *store.Event) error {
	t := w.newTextTurn(ev)
	stages := []func(*textTurn) (bool, error){
		w.textExplicitImagegen,
		w.textCommands,
		w.textPendingEdits,
		w.textCancelWaiting,
		w.textClassifyTrigger,
		w.textOwnerQuoteCommand,
		w.textAdjacentMedia,
		w.textWaitForMedia,
	}
	for _, stage := range stages {
		if done, err := stage(t); done || err != nil {
			return err
		}
	}
	return w.textDispatch(t)
}

// newTextTurn notes the sender's activity and reads the mention. An
// explicit mention supersedes the sender's pending trigger and takes their
// recent image burst.
func (w *GroupWorker) newTextTurn(ev *store.Event) *textTurn {
	t := &textTurn{ev: ev, name: pyrt.Repr(w.chatName), sender: ev.SenderUsername}
	w.v3144NoteSenderActivity(t.sender)
	t.explicit = w.v313TrueMention(ev)
	if t.explicit {
		w.mu.Lock()
		superseded := w.pending[t.sender]
		delete(w.pending, t.sender)
		w.mu.Unlock()
		if superseded != nil {
			pyrt.Log(fmt.Sprintf("[v3.206-pending-superseded] group=%s old_local_id=%d local_id=%d", t.name, superseded.Event.LocalID, ev.LocalID))
		}
		t.burst = w.v3211TakeBurst(t.sender)
	}
	t.intentText = w.v343CurrentInstructionText(ev)
	t.mediaText = _v3161_structured_own_mention_body(ev, w.botWxid, t.intentText)
	return t
}

// textExplicitImagegen handles "生成图片：…". A quoted image or sticker
// becomes the edit reference (and wakes the bot without a mention);
// anything else starts text-to-image generation.
func (w *GroupWorker) textExplicitImagegen(t *textTurn) (bool, error) {
	ev, name := t.ev, t.name
	explicitPrompt, isExplicitImagegen := imageGenExplicitPrompt(t.intentText, ev.BotDisplayName, w.botWxid)
	if !isExplicitImagegen {
		return false, nil
	}
	ev.Set("_v3153_explicit_imagegen_prompt", explicitPrompt)
	if explicitPrompt == "" {
		return true, w.sendFixed("请在“生成图片：”后面写上你想生成或修改的内容。")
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
		if !t.explicit {
			pyrt.Log(fmt.Sprintf("[v3.153-explicit-imagegen] group=%s local_id=%d wake=yes quoted_reference=yes mention_required=no", name, ev.LocalID))
		}
		t.explicit = true
		ev.Set("_v3153_explicit_imagegen_reference_expected", true)
		return false, nil
	}
	if !imageGenEnabled() {
		return true, w.sendFixed("生图功能现在暂时关闭，其他功能正常。")
	}
	pyrt.Log(fmt.Sprintf("[v3.153-explicit-imagegen] group=%s local_id=%d route=text-to-image mention_required=no llm_gate=no", name, ev.LocalID))
	w.v3163MediaRouteShadowObserve(ev, "imagegen", false, "none", true)
	w.v322StartImagegen(ev, imagegenStart{promptOverride: &explicitPrompt})
	return true, nil
}

// textCommands runs the personality command and member-profile requests.
func (w *GroupWorker) textCommands(t *textTurn) (bool, error) {
	if handled, err := w.v3109HandlePersonalityCommand(t.ev, t.explicit, t.intentText); handled || err != nil {
		return true, err
	}
	if handled, err := w.v3214HandleMemoryCommand(t.ev, t.explicit, t.mediaText); handled || err != nil {
		return true, err
	}
	if handled, err := w.v3172HandleProfileRequest(t.ev, t.explicit, t.mediaText); handled || err != nil {
		return true, err
	}
	return false, nil
}

// textPendingEdits parks an unmentioned quoted edit request, and lets an
// explicit mention pick a recent one up.
func (w *GroupWorker) textPendingEdits(t *textTurn) (bool, error) {
	ev, name, sender := t.ev, t.name, t.sender
	if !t.explicit {
		qm, _ := w.v37QuoteMetadata(ev)
		if qm != nil && imageEditIntent(t.intentText) {
			w.mu.Lock()
			w.pendingImageEdit[sender] = &pendingEdit{event: ev.Copy(), created: pyrt.Monotonic()}
			w.mu.Unlock()
			pyrt.Log(fmt.Sprintf("[v3.23.1-image-edit] group=%s local_id=%d candidate=yes waiting_for_explicit_mention=yes ttl=15s", name, ev.LocalID))
		}
		return false, nil
	}
	w.mu.Lock()
	cand := w.pendingImageEdit[sender]
	delete(w.pendingImageEdit, sender)
	w.mu.Unlock()
	if cand != nil && pyrt.Monotonic()-cand.created <= 15.0 && cand.event != nil {
		ev.Set("_v323_pending_edit_event", cand.event)
		pyrt.Log(fmt.Sprintf("[v3.23.1-image-edit] group=%s local_id=%d candidate_consumed=yes", name, ev.LocalID))
	}
	return false, nil
}

// textCancelWaiting: an unmentioned message from a sender whose trigger is
// waiting for media cancels that wait.
func (w *GroupWorker) textCancelWaiting(t *textTurn) (bool, error) {
	sender := t.sender
	w.mu.Lock()
	_, waiting := w.pending[sender]
	w.mu.Unlock()
	if !t.explicit && waiting {
		w.mu.Lock()
		old := w.recent[sender]
		delete(w.recent, sender)
		delete(w.pending, sender)
		delete(w.recentText, sender)
		w.mu.Unlock()
		w.cleanupImageRef(old)
		return true, nil
	}
	if !t.explicit {
		w.rememberAdjacentText(t.ev)
	}
	return false, nil
}

// textClassifyTrigger decides why the bot should answer: an explicit
// mention, a quote of the bot, or a follow-up inside an open lease.
// Ordinary chatter stops here.
func (w *GroupWorker) textClassifyTrigger(t *textTurn) (bool, error) {
	ev, name, sender := t.ev, t.name, t.sender
	switch {
	case t.explicit:
		ev.Set("_v36_trigger_kind", "explicit")
		qm, _ := w.v37QuoteMetadata(ev)
		if qm == nil {
			if w.v3118MatchAdjacentHistoryRequest(ev) {
				return true, w.answer(ev, nil)
			}
			if ctx := w.matchAdjacentAppContext(ev); ctx != "" {
				ev.Set("_v321_adjacent_app_context", ctx)
			}
			if img := w.matchAdjacentQuotedImage(ev); img != nil {
				return true, w.answer(ev, img)
			}
			if img := w.consumeQueuedForwardImage(ev); img != nil {
				return true, w.answer(ev, img)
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
		pyrt.Log(fmt.Sprintf("[v3.50-quoted-bot-gate] group=%s sender=%s local_id=%d quote/reply candidate=yes reply_policy=quoted-bot-default", name, pyrt.Repr(sender), ev.LocalID))
		if !v3220QuoteCommand(ev, false) && !w.v350GateQuotedBotReply(ev) {
			return true, nil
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
			return true, nil
		}
		ev.Set("_v36_trigger_kind", "followup")
		pyrt.Log(fmt.Sprintf("[v3.15-semantic-followup] group=%s sender=%s follow-up trigger semantic_gate=light-pending", name, pyrt.Repr(sender)))
	}
	return false, nil
}

// textAdjacentMedia answers with the sender's previous image, an image
// from their recent burst, or the image of an ongoing vision exchange.
func (w *GroupWorker) textAdjacentMedia(t *textTurn) (bool, error) {
	ev, name, sender := t.ev, t.name, t.sender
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
		pyrt.Log(fmt.Sprintf("[v3.90-quoted-media-precedence] group=%s local_id=%d recent_local_id=%d recent_suppressed=yes reason=exact-quoted-media",
			name, ev.LocalID, recent.LocalID))
		w.cleanupImageRef(recent)
		recent = nil
	}
	if recent != nil {
		if pyrt.Monotonic()-recent.Created <= w.imageMaxAge {
			if _adjacent_media_reference_intent(t.mediaText) {
				w.v3211TakeBurst(sender)
				pyrt.Log(fmt.Sprintf("group=%s matched PREVIOUS adjacent image local_id=%d", name, recent.LocalID))
				return true, w.answer(ev, recent)
			}
			pyrt.Log(fmt.Sprintf("[v3.123-adjacent-vision-gate] group=%s local_id=%d recent_local_id=%d recent_suppressed=yes reason=current-text-not-visual",
				name, ev.LocalID, recent.LocalID))
			w.cleanupImageRef(recent)
			recent = nil
		}
		if recent != nil {
			w.cleanupImageRef(recent)
		}
	}
	if img := w.v3211MatchBurstImage(ev, t.burst, t.mediaText, quotePayload); img != nil {
		return true, w.answer(ev, img)
	}
	trigger := ev.GetString("_v36_trigger_kind")
	if trigger == "explicit" || trigger == "quote" {
		if prev := w.v396PreviousVisionImageRef(ev); prev != nil {
			pyrt.Log(fmt.Sprintf("[v3.158-vision-continuation-priority] group=%s local_id=%d vision_local_id=%d bypass_next_image_wait=yes",
				name, ev.LocalID, prev.LocalID))
			return true, w.answer(ev, prev)
		}
	}
	return false, nil
}

// textWaitForMedia parks a trigger that asks about the next sticker or the
// next image, unless the media it means is already quoted.
func (w *GroupWorker) textWaitForMedia(t *textTurn) (bool, error) {
	ev, name, sender, mediaText := t.ev, t.name, t.sender, t.mediaText
	trigger := ev.GetString("_v36_trigger_kind")
	stickerTarget := _v3192_sticker_make_target(mediaText)
	if stickerTarget {
		pyrt.Log(fmt.Sprintf("[v3.192-sticker-make-target] group=%s local_id=%d bypass_next_emoticon_wait=yes", name, ev.LocalID))
	}
	if !stickerTarget && emoticonWordRe.Has(mediaText) {
		if t.explicit {
			if qm, _ := w.v37QuoteMetadata(ev); qm != nil && (qm.ReferType == 47 || (qm.ReferType == 49 && quotedIsEmoticon(qm))) {
				pyrt.Log(fmt.Sprintf("[v3.12-emoticon-group] group=%s local_id=%d quoted_target=emoticon-media bypass_next_emoticon_wait=yes", name, ev.LocalID))
				return true, w.answer(ev, nil)
			}
		}
		w.mu.Lock()
		w.setPendingLocked(sender, &PendingTrigger{Event: ev, Created: pyrt.Monotonic()})
		w.mu.Unlock()
		pyrt.Log(fmt.Sprintf("[v3.12-emoticon-group] group=%s local_id=%d waiting_for_next_emoticon=yes from=%s up_to=%.1fs",
			name, ev.LocalID, pyrt.Repr(pyrt.OrStr(ev.SenderDisplay, sender)), w.pendingWait))
		return true, nil
	}
	imageIntent := _wants_next_image(mediaText)
	if !imageIntent && t.explicit && _v3168_explicit_deictic_image_question(mediaText) {
		imageIntent = true
		pyrt.Log(fmt.Sprintf("[v3.168-deictic-next-image] group=%s local_id=%d explicit=yes wait_for_next_image=yes", name, ev.LocalID))
	}
	createIntent := _TEXT_TO_IMAGE_CREATE_INTENT.Has(mediaText)
	if imageIntent && createIntent {
		pyrt.Log(fmt.Sprintf("[v3.22.1-imagegen-route] group=%s local_id=%d bypass_next_image_wait=yes reason=text-to-image-create-intent", name, ev.LocalID))
		return false, nil
	}
	if !imageIntent {
		return false, nil
	}
	var qm *QuoteMeta
	if t.explicit {
		qm, _ = w.v37QuoteMetadata(ev)
	} else if trigger == "quote" && ev.Get("_v350_quote_gate_passed") == true {
		qm, _ = ev.Get("_v350_quoted_bot_meta").(*QuoteMeta)
	}
	if qm != nil && (qm.ReferType == 3 || qm.ReferType == 47) {
		pyrt.Log(fmt.Sprintf("[v3.8-quote-image] group=%s local_id=%d bypass_next_image_wait=yes", name, ev.LocalID))
		return true, w.answer(ev, nil)
	}
	if quoted := v37ParseQuotePayload(ev.RawContent); quoted != nil && (quoted.ReferType == 3 || quoted.ReferType == 47) {
		ev.Set("_v3206_quoted_image", true)
	}
	w.mu.Lock()
	w.setPendingLocked(sender, &PendingTrigger{Event: ev, Created: pyrt.Monotonic()})
	w.mu.Unlock()
	pyrt.Log(fmt.Sprintf("group=%s waiting for NEXT DB image from=%s up_to=%.1fs", name, pyrt.Repr(pyrt.OrStr(ev.SenderDisplay, sender)), w.pendingWait))
	return true, nil
}

// textDispatch sends a follow-up through the async gate and answers
// everything else, continuing an ongoing vision exchange when there is one.
func (w *GroupWorker) textDispatch(t *textTurn) error {
	ev := t.ev
	if ev.GetString("_v36_trigger_kind") == "followup" {
		w.v3144SubmitFollowupGate(ev)
		return nil
	}
	if prev := w.v396PreviousVisionImageRef(ev); prev != nil {
		return w.answer(ev, prev)
	}
	return w.answer(ev, nil)
}
