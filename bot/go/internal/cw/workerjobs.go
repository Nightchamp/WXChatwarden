// Port of bot/chatwarden/worker_jobs.py (JobsMixin).
package cw

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

type reachJob struct {
	generation     int64
	snapshot       *store.Event
	providerPrompt string
	senderIdentity string
}

// imagegenStart carries _v322_start_imagegen's keyword arguments.
type imagegenStart struct {
	replyGeneration *int64
	routedReply     string
	promptOverride  *string
}

func (w *GroupWorker) v3192ImagegenPromptWithQuotedText(ev *store.Event, prompt string) string {
	value := pystr.Strip(prompt)
	if value == "" {
		return value
	}
	quote := v37ParseQuotePayload(ev.RawContent)
	if quote == nil || quote.ReferType != 1 {
		return value
	}
	quoted := pystr.Strip(strings.ReplaceAll(quote.Content, "\x00", ""))
	if quoted == "" || strings.Contains(value, quoted) {
		return value
	}
	if pystr.Len(quoted) > 800 {
		quoted = pystr.RStrip(pystr.Head(quoted, 800))
	}
	pyrt.Log(fmt.Sprintf("[v3.192-imagegen-quoted-text] group=%s local_id=%d quoted_chars=%d", pyrt.Repr(w.chatName), ev.LocalID, pystr.Len(quoted)))
	return value + "\n\n被引用的文字内容：\n" + quoted
}

func (w *GroupWorker) v322ImagegenJob(ev *store.Event, prompt, aspect, referencePath, referenceSource string) {
	name := pyrt.Repr(w.chatName)
	started := pyrt.Monotonic()
	var generated *ImageGenResult
	imageSent := false
	localID := ev.LocalID
	defer func() {
		if generated != nil && generated.Path != "" {
			if err := os.Remove(generated.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
				pyrt.Log(fmt.Sprintf("[v3.22-imagegen] group=%s local_id=%d cleanup_error=%s: %s", name, localID, pyrt.ErrName(err), err.Error()))
			}
		}
		if referencePath != "" {
			w.imagePipeline.Cleanup(referencePath)
		}
	}()
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = pyrt.PanicErr(r)
			}
		}()
		generated, err = callImageGen(prompt, aspect, w.chatName, referencePath)
		if err != nil {
			return err
		}
		if w.Stopped() || !imageGenEnabled() {
			pyrt.Log(fmt.Sprintf("[v3.22-imagegen] group=%s local_id=%d send_suppressed=yes reason=worker-stopping-or-runtime-disabled", name, localID))
			return nil
		}
		w.sendMu.Lock()
		sendSeconds, err := focusAndSendImage(w.chatName, generated.Path)
		if err == nil {
			imageSent = true
			w.v39NoteBotSent()
		}
		w.sendMu.Unlock()
		if err != nil {
			return err
		}
		w.followupAfterSuccess(ev)
		saved, label, tag := prompt, "[已生成图片] 原始请求：", "[v3.22-imagegen] "
		if referencePath != "" {
			saved, label, tag = imageGenPrompt(ev.Text), "[已编辑图片] 原始请求：", "[v3.23-image-edit] "
		}
		if err := saveMessage(w.chatName, "bot", BOT_PREFIX+label+pystr.Head(saved, 500)); err != nil {
			return err
		}
		pyrt.Log(fmt.Sprintf("%sgroup=%s local_id=%d completed=yes image_sent=yes aspect=%s reference_source=%s provider=%s model=%s generate=%.2fs send=%.2fs total=%.2fs",
			tag, name, localID, aspect, pyrt.OrStr(referenceSource, "none"), pyrt.OrStr(generated.Provider, "unknown"),
			pyrt.OrStr(generated.Model, "unknown"), generated.Elapsed, sendSeconds, pyrt.Monotonic()-started))
		return nil
	}()
	if err == nil {
		return
	}
	if imageSent {
		pyrt.Log(fmt.Sprintf("[v3.22-imagegen] group=%s local_id=%d post_send_error=%s: %s", name, localID, pyrt.ErrName(err), err.Error()))
		return
	}
	var unconfirmed *ImageSendUnconfirmedError
	var rejected *ImageGenerationRejectedError
	var quota *ImageGenerationQuotaError
	message := "这张图刚才没画成功，或者发送链路出了问题。你可以再试一次。"
	switch {
	case errors.As(err, &unconfirmed):
		message = "图片已经触发发送，但微信没有返回明确确认。" +
			"我先不自动重发，避免重复，你看一下群里有没有出现图片。"
	case errors.As(err, &rejected):
		message = "这次图片请求被上游拒绝了。可以换个描述或减少敏感/冲突要求后再试一次。"
	case errors.As(err, &quota):
		message = "当前生图额度暂时不可用，稍后再试一次。"
	}
	w.sendMu.Lock()
	_, serr := focusAndSend(w.chatName, BOT_PREFIX+message)
	if serr == nil {
		w.v39NoteBotSent()
	}
	w.sendMu.Unlock()
	if serr != nil {
		pyrt.Log(fmt.Sprintf("[v3.22-imagegen] group=%s local_id=%d failure_notice_send_error=%s: %s", name, localID, pyrt.ErrName(serr), serr.Error()))
	}
	pyrt.Log(fmt.Sprintf("[v3.22-imagegen] group=%s local_id=%d failed=%s: %s", name, localID, pyrt.ErrName(err), err.Error()))
}

// v322StartImagegen is _v322_start_imagegen. A send error of the ack is
// raised in Python; here it is logged as the worker error it would become.
func (w *GroupWorker) v322StartImagegen(ev *store.Event, opt imagegenStart) bool {
	name := pyrt.Repr(w.chatName)
	var prompt string
	if opt.promptOverride != nil {
		prompt = imageGenPrompt(*opt.promptOverride)
	} else {
		prompt = imageGenRoutedPrompt(opt.routedReply, ev.Text)
	}
	if prompt == "" {
		pyrt.Log(fmt.Sprintf("[v3.29-imagegen-marker-guard] group=%s local_id=%d marker_suppressed=yes reason=empty-prompt", name, ev.LocalID))
		return false
	}
	aspect := imageGenAspectRatio(prompt)
	ack := BOT_PREFIX + IMAGE_GEN_ACK
	var ackSeconds float64
	if opt.replyGeneration != nil {
		localID := ev.LocalID
		s, sent, err := w.replySendGuarded(*opt.replyGeneration, ack, &localID)
		if err != nil {
			panic(err)
		}
		if !sent {
			return false
		}
		ackSeconds = s
	} else {
		w.sendMu.Lock()
		s, err := focusAndSend(w.chatName, ack)
		if err == nil {
			w.v39NoteBotSent()
		}
		w.sendMu.Unlock()
		if err != nil {
			panic(err)
		}
		ackSeconds = s
	}
	snapshot := ev.Copy()
	goAsync(func() { w.v322ImagegenJob(snapshot, prompt, aspect, "", "") })
	pyrt.Log(fmt.Sprintf("[v3.22-imagegen] group=%s local_id=%d gate=yes ack_sent=yes aspect=%s prompt_chars=%d send=%.2fs async=yes vision=no",
		name, ev.LocalID, aspect, pystr.Len(prompt), ackSeconds))
	return true
}

func (w *GroupWorker) v323StartImageEdit(ev *store.Event, ref *ImageRef, referenceSource, instructionOverride string) error {
	if ref == nil || ref.Path == "" {
		return pyrt.NewErr("RuntimeError", "image edit reference is unavailable")
	}
	// Every caller passes instruction_override, so Python never falls back
	// to the current instruction text here.
	instruction := instructionOverride
	if bot := pystr.Strip(ev.BotDisplayName); bot != "" {
		instruction = strings.ReplaceAll(strings.ReplaceAll(instruction, "@"+bot, " "), "＠"+bot, " ")
	}
	prompt := imageEditPrompt(instruction)
	if prompt == "" {
		return pyrt.NewErr("RuntimeError", "image edit request has no prompt")
	}
	aspect := imageGenAspectRatio(prompt)
	w.sendMu.Lock()
	ackSeconds, err := focusAndSend(w.chatName, BOT_PREFIX+IMAGE_EDIT_ACK)
	if err == nil {
		w.v39NoteBotSent()
	}
	w.sendMu.Unlock()
	if err != nil {
		return err
	}
	owned := ev.Copy()
	goAsync(func() { w.v322ImagegenJob(owned, prompt, aspect, ref.Path, referenceSource) })
	pyrt.Log(fmt.Sprintf("[v3.23-image-edit] group=%s local_id=%d route=yes source=%s ack_sent=yes aspect=%s prompt_chars=%d send=%.2fs async=yes vision=no",
		pyrt.Repr(w.chatName), ev.LocalID, referenceSource, aspect, pystr.Len(prompt), ackSeconds))
	return nil
}

func (w *GroupWorker) reachJobCurrent(generation int64) bool {
	if w.Stopped() {
		return false
	}
	w.reachStateMu.Lock()
	defer w.reachStateMu.Unlock()
	return generation == w.reachGeneration
}

func (w *GroupWorker) reachRun() {
	for job := range w.reachQueue {
		if job == nil {
			return
		}
		w.reachOne(job)
	}
}

func (w *GroupWorker) reachOne(job *reachJob) {
	name := pyrt.Repr(w.chatName)
	snap := job.snapshot
	generation := job.generation
	started := pyrt.Monotonic()
	defer func() {
		select {
		case <-w.reachSlots:
		default:
		}
	}()
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = pyrt.PanicErr(r)
			}
		}()
		if !w.reachJobCurrent(generation) {
			pyrt.Log(fmt.Sprintf("[v3.29-reach-hardening] group=%s local_id=%d dropped=yes reason=stale-before-run", name, snap.LocalID))
			return nil
		}
		cfg, ok := snap.Get("_research_group_cfg").(pyrt.GroupCfg)
		if !ok {
			cfg = w.cfg()
		}
		ctxSnap, _ := snap.Get("_research_context").(*ContextSnapshot)
		reply, err := callAgentReach(v3221WithCardURLs(cfg, snap, "group="+name), job.providerPrompt, job.senderIdentity, ctxSnap)
		if err != nil {
			return err
		}
		if !w.reachJobCurrent(generation) {
			pyrt.Log(fmt.Sprintf("[v3.29-reach-hardening] group=%s local_id=%d dropped=yes reason=stale-after-provider", name, snap.LocalID))
			return nil
		}
		chunks := splitAgentReachReply(reply, 0)
		if len(chunks) == 0 {
			return pyrt.NewErr("RuntimeError", "Agent Reach reply became empty")
		}
		sendSeconds := 0.0
		stale, err := func() (bool, error) {
			w.sendMu.Lock()
			defer w.sendMu.Unlock()
			w.reachStateMu.Lock()
			defer w.reachStateMu.Unlock()
			if w.Stopped() || generation != w.reachGeneration {
				return true, nil
			}
			for _, c := range chunks {
				s, err := focusAndSend(w.chatName, BOT_PREFIX+c)
				if err != nil {
					return false, err
				}
				sendSeconds += s
				w.v39NoteBotSent()
			}
			return false, nil
		}()
		if err != nil {
			return err
		}
		if stale {
			pyrt.Log(fmt.Sprintf("[v3.29-reach-hardening] group=%s local_id=%d dropped=yes reason=stale-before-send", name, snap.LocalID))
			return nil
		}
		w.followupAfterSuccess(snap)
		if err := saveMessage(w.chatName, "bot", BOT_PREFIX+reply); err != nil {
			return err
		}
		pyrt.Log(fmt.Sprintf("[v3.25-reach-async] group=%s local_id=%d reply_sent=yes reach=%.2fs send=%.2fs", name, snap.LocalID, pyrt.Monotonic()-started, sendSeconds))
		return nil
	}()
	if err == nil {
		return
	}
	pyrt.Log(fmt.Sprintf("[v3.25-reach-async] group=%s local_id=%d failed=%s: %s", name, snap.LocalID, pyrt.ErrName(err), err.Error()))
	if !w.reachJobCurrent(generation) {
		return
	}
	w.sendMu.Lock()
	defer w.sendMu.Unlock()
	w.reachStateMu.Lock()
	defer w.reachStateMu.Unlock()
	if !w.Stopped() && generation == w.reachGeneration {
		if _, err := focusAndSend(w.chatName, BOT_PREFIX+"刚才调查链路出了点问题，没能查完。你可以再试一次。"); err == nil {
			w.v39NoteBotSent()
		}
	}
}

func (w *GroupWorker) startAgentReachAsync(ev *store.Event, providerPrompt, senderIdentity string) bool {
	if w.Stopped() {
		return false
	}
	name := pyrt.Repr(w.chatName)
	select {
	case w.reachSlots <- struct{}{}:
	default:
		pyrt.Log(fmt.Sprintf("[v3.29-reach-hardening] group=%s local_id=%d queued=no reason=max-inflight", name, ev.LocalID))
		return false
	}
	w.reachStateMu.Lock()
	generation := w.reachGeneration
	w.reachStateMu.Unlock()
	select {
	case w.reachQueue <- &reachJob{generation, ev.Copy(), providerPrompt, senderIdentity}:
	default:
		<-w.reachSlots
		pyrt.Log(fmt.Sprintf("[v3.29-reach-hardening] group=%s local_id=%d queued=no reason=queue-full", name, ev.LocalID))
		return false
	}
	pyrt.Log(fmt.Sprintf("[v3.25-reach-async] group=%s local_id=%d queued=yes pending=%d max_inflight=%d", name, ev.LocalID, len(w.reachQueue), w.reachMaxInflight))
	return true
}
