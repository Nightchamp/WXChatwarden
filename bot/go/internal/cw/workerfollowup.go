// Port of bot/chatwarden/worker_followup.py (FollowupMixin).
package cw

import (
	"fmt"
	"strings"
	"time"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

type followupLease struct{ lastSuccess float64 }

func (w *GroupWorker) v3144NoteSenderActivity(sender string) int64 {
	w.gateStateMu.Lock()
	defer w.gateStateMu.Unlock()
	w.followupGateGen[sender]++
	return w.followupGateGen[sender]
}

func (w *GroupWorker) v3144SubmitFollowupGate(ev *store.Event) bool {
	sender := pystr.Strip(ev.SenderUsername)
	name := pyrt.Repr(w.chatName)
	if sender == "" {
		w.v39NoteOrdinaryHuman(ev)
		return false
	}
	select {
	case w.followupGateSlot <- struct{}{}:
	default:
		pyrt.Log(fmt.Sprintf("[v3.144-followup-async-gate] group=%s sender=%s local_id=%d queued=no reason=gate-busy fail_closed=yes send=no",
			name, pyrt.Repr(sender), ev.LocalID))
		w.v39NoteOrdinaryHuman(ev)
		return false
	}
	w.gateStateMu.Lock()
	generation := w.followupGateGen[sender]
	w.gateStateMu.Unlock()
	item := ev.Copy()
	item.Set("_gate_sender_key", sender)
	item.Set("_gate_generation", generation)
	select {
	case w.followupGateQueue <- item:
	default:
		<-w.followupGateSlot
		pyrt.Log(fmt.Sprintf("[v3.144-followup-async-gate] group=%s sender=%s local_id=%d queued=no reason=queue-full fail_closed=yes send=no",
			name, pyrt.Repr(sender), ev.LocalID))
		w.v39NoteOrdinaryHuman(ev)
		return false
	}
	pyrt.Log(fmt.Sprintf("[v3.144-followup-async-gate] group=%s sender=%s local_id=%d queued=yes group_worker_blocked=no deadline=4s fail_closed=yes",
		name, pyrt.Repr(sender), ev.LocalID))
	return true
}

func (w *GroupWorker) gateStale(sender string, generation int64) bool {
	w.gateStateMu.Lock()
	defer w.gateStateMu.Unlock()
	g, ok := w.followupGateGen[sender]
	return !ok || g != generation
}

func (w *GroupWorker) v3144FollowupGateRun() {
	for !w.Stopped() {
		var item *store.Event
		select {
		case item = <-w.followupGateQueue:
		case <-time.After(250 * time.Millisecond):
			continue
		}
		if item == nil {
			break
		}
		w.followupGateOne(item)
	}
}

func (w *GroupWorker) followupGateOne(item *store.Event) {
	name := pyrt.Repr(w.chatName)
	sender := item.GetString("_gate_sender_key")
	generation, _ := item.Get("_gate_generation").(int64)
	ev := item.Copy()
	ev.Del("_gate_sender_key")
	ev.Del("_gate_generation")
	addressed, stale := false, true
	var capture *FollowupShadowCapture
	decisionMode := decisionModeOf("followup_v2")
	localID := ev.LocalID
	func() {
		defer func() { <-w.followupGateSlot }()
		stale = w.gateStale(sender, generation)
		rule := ""
		pmode := prefilterMode()
		if pmode != "off" {
			func() {
				defer func() {
					if recover() != nil {
						rule = ""
					}
				}()
				rule = prefilterFollowupRule(ev, w.botWxid)
			}()
		}
		cfg := w.cfg()
		text := ev.Text
		switch {
		case !stale && !w.Stopped() && rule != "" && pmode == "active":
			addressed = false
			pyrt.Log(fmt.Sprintf("[v3.205-prefilter] kind=followup group=%s local_id=%d rule=no reason=%s model_call=skipped", name, ev.LocalID, rule))
			stale = w.gateStale(sender, generation)
		case !stale && !w.Stopped():
			if decisionMode == "active" {
				action := ""
				func() {
					defer func() {
						if r := recover(); r != nil {
							action = "host_fallback"
							pyrt.Log("[v3.167-decision-active] kind=followup_v2 error=RuntimeError fallback=legacy")
						}
					}()
					snap := freezeFollowupSnapshot(cfg, text, sender, w.botWxid, ev.BotDisplayName)
					a, err := decisionDecideFollowup(snap, DecisionMeta{LocalID: &localID, Generation: generation})
					if err != nil {
						action = "host_fallback"
						pyrt.Log("[v3.167-decision-active] kind=followup_v2 error=" + pyrt.ErrName(err) + " fallback=legacy")
						return
					}
					action = a
				}()
				if action == "reply" || action == "silent" {
					addressed = action == "reply"
				} else {
					addressed = callFollowupGate(cfg, text, sender, "", nil)
				}
			} else {
				if decisionMode == "shadow" {
					capture = &FollowupShadowCapture{BotIdentity: w.botWxid, BotDisplayName: ev.BotDisplayName}
				}
				addressed = callFollowupGate(cfg, text, sender, "", capture)
			}
			stale = w.gateStale(sender, generation)
			if rule != "" {
				pyrt.Log(fmt.Sprintf("[v3.205-prefilter] kind=followup group=%s local_id=%d rule=no reason=%s model=%s agree=%s mode=shadow",
					name, ev.LocalID, rule, pyrt.YesNo(addressed), pyrt.YesNo(!addressed)))
			}
		}
		if !stale && !w.Stopped() {
			ctl := &store.Event{}
			ctl.Set("_v3144_control", "followup_gate_result")
			ctl.Set("event", ev)
			ctl.Set("sender_key", sender)
			ctl.Set("generation", generation)
			ctl.Set("addressed", addressed)
			w.q.Put(ctl)
		}
	}()
	if decisionMode == "shadow" && capture != nil && capture.Snapshot != nil && !w.Stopped() {
		func() {
			defer func() {
				if recover() != nil {
					pyrt.Log("[v3.162-decision-shadow] enqueue_failed=yes behavior=legacy")
				}
			}()
			decisionSubmitFollowup(capture.Snapshot, addressed, DecisionMeta{LocalID: &localID, Generation: generation, Stale: stale})
		}()
	}
}

func (w *GroupWorker) v3144ResumeFollowupGate(control *store.Event) error {
	ev, _ := control.Get("event").(*store.Event)
	sender := control.GetString("sender_key")
	generation, _ := control.Get("generation").(int64)
	if ev == nil || sender == "" {
		return nil
	}
	name := pyrt.Repr(w.chatName)
	w.gateStateMu.Lock()
	if g, ok := w.followupGateGen[sender]; !ok || g != generation {
		w.gateStateMu.Unlock()
		pyrt.Log(fmt.Sprintf("[v3.144-followup-async-gate] group=%s sender=%s local_id=%d result_dropped=yes reason=stale", name, pyrt.Repr(sender), ev.LocalID))
		return nil
	}
	delete(w.followupGateGen, sender)
	w.gateStateMu.Unlock()
	if control.Get("addressed") != true {
		pyrt.Log(fmt.Sprintf("[v3.24-followup-gate] group=%s sender=%s local_id=%d addressed_to_bot=no send=no full_reply_skipped=yes lease_anchor=unchanged async=yes",
			name, pyrt.Repr(sender), ev.LocalID))
		w.v39NoteOrdinaryHuman(ev)
		return nil
	}
	ev.Set("_v324_followup_gate_passed", true)
	pyrt.Log(fmt.Sprintf("[v3.24-followup-gate] group=%s sender=%s local_id=%d addressed_to_bot=yes full_reply=yes async=yes", name, pyrt.Repr(sender), ev.LocalID))
	if prev := w.v396PreviousVisionImageRef(ev); prev != nil {
		return w.answer(ev, prev)
	}
	return w.answer(ev, nil)
}

// followupDrop and followupPrune expect w.mu held.
func (w *GroupWorker) followupDropLocked(sender, reason string) {
	if _, ok := w.followups[sender]; ok {
		delete(w.followups, sender)
		pyrt.Log(fmt.Sprintf("[v3.6-followup] group=%s sender=%s lease closed reason=%s", pyrt.Repr(w.chatName), pyrt.Repr(sender), reason))
	}
}

func (w *GroupWorker) followupPrune(t float64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.followupPruneLocked(t)
}

func (w *GroupWorker) followupPruneLocked(t float64) {
	for _, sender := range w.orderedKeys("f:", pyrt.SortedKeys(w.followups)) {
		st := w.followups[sender]
		if t-st.lastSuccess <= w.followupTTL {
			continue
		}
		w.followupDropLocked(sender, "ttl")
	}
}

func (w *GroupWorker) followupState(sender string) *followupLease {
	if sender == "" {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.followupPruneLocked(pyrt.Monotonic())
	return w.followups[sender]
}

func (w *GroupWorker) followupNoteIntervening(string) { w.followupPrune(pyrt.Monotonic()) }

func (w *GroupWorker) v315FollowupPrompt(ev *store.Event, base string) string {
	if ev.GetString("_v36_trigger_kind") != "followup" || ev.Get("_v324_followup_gate_passed") == true {
		return base
	}
	return pystr.RStrip(base) + "\n\n" +
		"【未@机器人的续聊识别】\n" +
		"当前消息来自机器人上次成功回复后3分钟识别窗口内的同一位发言人，" +
		"但这不代表消息一定是在对机器人说。请先根据当前消息、最近群聊上下文、" +
		"发言对象和上下文衔接判断：发言人此刻是否明显在继续和机器人对话。\n" +
		"以下情况视为继续：追问或回答机器人、补充/纠正上一轮、要求机器人继续、" +
		"对机器人上一句作出自然回应，或语义上明显承接机器人。\n" +
		"以下情况不视为继续：明显在对其他群友说、群内广播、自言自语、与机器人无关" +
		"的新话题，或无法可靠判断发言对象。中途出现无关消息不会自动结束3分钟窗口；" +
		"只判断当前这条消息是否在和机器人说。\n" +
		"若明显在继续和机器人对话，正常回答当前消息。否则不要回答、不要解释判定，" +
		"只输出这一行精确标记：" + _V315_NO_REPLY_MARKER
}

func (w *GroupWorker) v315IsNoReply(reply string) bool {
	v := pystr.Strip(reply)
	return v == _V315_NO_REPLY_MARKER || v == "`"+_V315_NO_REPLY_MARKER+"`"
}

func (w *GroupWorker) followupAfterSuccess(ev *store.Event) {
	sender := ev.SenderUsername
	if sender == "" {
		return
	}
	kind := ev.GetString("_v36_trigger_kind")
	t := pyrt.Monotonic()
	name := pyrt.Repr(w.chatName)
	if kind == "explicit" || kind == "quote" {
		w.mu.Lock()
		_, exists := w.followups[sender]
		w.noteInsertLocked("f:", sender, exists)
		w.followups[sender] = &followupLease{lastSuccess: t}
		w.mu.Unlock()
		pyrt.Log(fmt.Sprintf("[v3.15-semantic-followup] group=%s sender=%s lease opened reason=%s ttl=%.0fs turn_limit=none", name, pyrt.Repr(sender), kind, w.followupTTL))
		return
	}
	if kind != "followup" {
		return
	}
	w.mu.Lock()
	st := w.followups[sender]
	if st != nil {
		st.lastSuccess = t
	}
	w.mu.Unlock()
	if st == nil {
		return
	}
	pyrt.Log(fmt.Sprintf("[v3.15-semantic-followup] group=%s sender=%s lease refreshed ttl=%.0fs turn_limit=none", name, pyrt.Repr(sender), w.followupTTL))
}

var _ = strings.TrimSpace
