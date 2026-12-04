// Group worker: image bursts - a sender's recent images matched to a vague mention (worker_media.py).
package cw

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

// ---------------------------------------------------------------- v3.211

const (
	v3211MaxOwnTexts      = 3
	v3211MaxOtherMessages = 2
)

func v3211BurstMaxAge() float64 {
	value, err := strconv.ParseFloat(pystr.Strip(pyrt.EnvStr("CW_V3211_BURST_IMAGE_MAX_AGE", "180")), 64)
	if err != nil {
		value = 180
	}
	if value <= 0 || math.IsNaN(value) {
		return 0
	}
	return pyrt.MaxF(1.0, value)
}

func (w *GroupWorker) v3211NoteImage(ev *store.Event) {
	sender := pystr.Strip(ev.SenderUsername)
	if sender == "" || ev.LocalID <= 0 || v3211BurstMaxAge() == 0 {
		return
	}
	w.mu.Lock()
	w.burst[sender] = &burstEntry{localID: ev.LocalID, created: pyrt.Monotonic()}
	w.mu.Unlock()
}

func (w *GroupWorker) v3211NoteMessage(ev *store.Event) {
	sender := pystr.Strip(ev.SenderUsername)
	isImage := ev.LocalType == 3 || ev.MsgType == "图片"
	w.mu.Lock()
	defer w.mu.Unlock()
	for owner, e := range w.burst {
		if owner == sender {
			if isImage {
				continue
			}
			if ev.LocalType != 1 {
				delete(w.burst, owner)
				continue
			}
			e.ownTexts++
			if e.ownTexts > v3211MaxOwnTexts+1 {
				delete(w.burst, owner)
			}
		} else {
			e.others++
			if e.others > v3211MaxOtherMessages {
				delete(w.burst, owner)
			}
		}
	}
}

func (w *GroupWorker) v3211PruneBurst(t float64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.burst) == 0 {
		return
	}
	maxAge := v3211BurstMaxAge()
	for owner, e := range w.burst {
		if t-e.created > maxAge {
			delete(w.burst, owner)
		}
	}
}

func (w *GroupWorker) v3211TakeBurst(sender string) *burstEntry {
	key := pystr.Strip(sender)
	w.mu.Lock()
	defer w.mu.Unlock()
	e := w.burst[key]
	delete(w.burst, key)
	return e
}

func (w *GroupWorker) v3211MentionResidue(ev *store.Event, text string) string {
	residue := text
	for _, token := range []string{pystr.Strip(ev.BotDisplayName), pystr.Strip(w.botWxid)} {
		if token != "" {
			residue = strings.ReplaceAll(residue, token, " ")
		}
	}
	return bareMentionResidueRe.Sub("", residue)
}

func (w *GroupWorker) v3211MatchBurstImage(ev *store.Event, entry *burstEntry, text string, quotePayload *QuoteMeta) *ImageRef {
	if entry == nil || ev.GetString("_v36_trigger_kind") != "explicit" {
		return nil
	}
	localID := entry.localID
	age := pyrt.Monotonic() - entry.created
	ownTexts := pyrt.MaxI(0, entry.ownTexts-1)
	others := entry.others
	prefix := fmt.Sprintf("[v3.211-burst-image] group=%s local_id=%d image_local_id=%d age=%.1fs own_texts=%d others=%d ",
		pyrt.Repr(w.chatName), ev.LocalID, localID, age, ownTexts, others)
	reason := ""
	residue := w.v3211MentionResidue(ev, text)
	switch {
	case quotePayload != nil:
		reason = "quote"
	case ev.Get("_v3153_explicit_imagegen_prompt") != nil:
		reason = "imagegen-prefix"
	case age > v3211BurstMaxAge():
		reason = "expired"
	case ownTexts > v3211MaxOwnTexts:
		reason = "too-many-own-texts"
	case others > v3211MaxOtherMessages:
		reason = "too-many-others"
	case !_v3211_burst_image_ask(residue):
		reason = "not-vague-ask"
	}
	if reason != "" {
		pyrt.Log(prefix + "image=no reason=" + reason)
		return nil
	}
	sender := pystr.Strip(ev.SenderUsername)
	target, err := w.db().EventByLocalID(w.cfg(), localID, nil)
	if err != nil {
		pyrt.Log(prefix + "image=no reason=decode-failed error=" + pyrt.ErrName(err))
		return nil
	}
	if target == nil || target.LocalType != 3 || pystr.Strip(target.SenderUsername) != sender {
		pyrt.Log(prefix + "image=no reason=target-mismatch")
		return nil
	}
	path, err := w.imagePipeline.DecodeEvent(target, false)
	if err != nil {
		pyrt.Log(prefix + "image=no reason=decode-failed error=" + pyrt.ErrName(err))
		return nil
	}
	if path == "" {
		pyrt.Log(prefix + "image=no reason=decode-empty")
		return nil
	}
	ev.Set("_v3211_burst_image", map[string]any{"age": int64(pyRound(age)), "own_texts": int64(ownTexts), "bare": residue == ""})
	pyrt.Log(prefix + "image=yes")
	return &ImageRef{Sender: sender, Path: path, HasPath: true, LocalID: localID, Created: pyrt.Monotonic()}
}

func (w *GroupWorker) v3211BurstPromptNote(ev *store.Event) string {
	burst, ok := ev.Get("_v3211_burst_image").(map[string]any)
	if !ok {
		return ""
	}
	own, _ := burst["own_texts"].(int64)
	age, _ := burst["age"].(int64)
	note := fmt.Sprintf("【关联图片】本次附带的图片是当前发送者约 %d 秒前在群里发出的那张[图片]", age)
	if own != 0 {
		note += fmt.Sprintf("，之后发送者又补充了 %d 条文字（见最近群聊上下文里这张图之后发送者本人的发言）", own)
	}
	extra, ctx := "", "上下文"
	if own != 0 {
		extra, ctx = "和发送者的补充", "这些补充"
	}
	return note + "。当前 @ 你的消息问的就是这张图" + extra + "：先看图，再结合" + ctx + "回答；不要把更早或别人的话题当成提问对象。"
}
