// Group worker: voice messages and async transcription (worker_media.py).
package cw

import (
	"fmt"
	"os"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

// ---------------------------------------------------------------- voice

func (w *GroupWorker) handleVoice(ev *store.Event) error {
	sender := pystr.Strip(ev.SenderUsername)
	w.mu.Lock()
	old := w.recent[sender]
	delete(w.recent, sender)
	delete(w.pending, sender)
	delete(w.recentText, sender)
	delete(w.recentApp, sender)
	w.mu.Unlock()
	w.cleanupImageRef(old)
	if w.v3205StartVoiceAsync(ev) {
		return nil
	}
	result, err := w.v3205TranscribeVoice(ev)
	return w.v3205VoiceTranscribed(ev, result, err)
}

func (w *GroupWorker) v3205TranscribeVoice(ev *store.Event) (res *VoiceTranscript, err error) {
	audio := ""
	defer func() {
		if r := recover(); r != nil {
			res, err = nil, pyrt.NewErr("RuntimeError", "%v", r)
		}
		if audio != "" && w.voicePipeline != nil {
			w.voicePipeline.Cleanup(audio)
		}
	}()
	if w.voicePipeline == nil {
		return nil, pyrt.NewErr("RuntimeError", "voice pipeline unavailable")
	}
	audio, err = w.voicePipeline.DecodeEvent(ev)
	if err != nil {
		return nil, err
	}
	return callVoiceTranscript(audio)
}

func (w *GroupWorker) v3205StartVoiceAsync(ev *store.Event) bool {
	if pystr.Strip(pyrt.EnvStr("CW_VOICE_ASYNC", "1")) == "0" {
		return false
	}
	name := pyrt.Repr(w.chatName)
	select {
	case w.voiceSlots <- struct{}{}:
	default:
		pyrt.Log(fmt.Sprintf("[v3.205-voice-async] group=%s local_id=%d async=no reason=slots-busy", name, ev.LocalID))
		return false
	}
	key := w.v335ReplySenderKey(ev)
	w.v335ReserveSender(key)
	owned := ev.Copy()
	goAsync(func() {
		result, err := func() (*VoiceTranscript, error) {
			defer func() { <-w.voiceSlots }()
			return w.v3205TranscribeVoice(owned)
		}()
		if w.Stopped() {
			return
		}
		ctl := &store.Event{}
		ctl.Set("_v3205_control", "voice_result")
		ctl.Set("event", owned)
		ctl.Set("result", result)
		ctl.Set("error", err)
		ctl.Set("sender_key", key)
		w.q.Put(ctl)
	})
	pyrt.Log(fmt.Sprintf("[v3.205-voice-async] group=%s local_id=%d async=yes group_worker_blocked=no", name, ev.LocalID))
	return true
}

func (w *GroupWorker) v3205ResumeVoice(control *store.Event) error {
	key := control.GetString("sender_key")
	defer func() {
		if key != "" {
			w.v335ReplyJobFinished(key)
		}
	}()
	ev, _ := control.Get("event").(*store.Event)
	if ev == nil || w.Stopped() {
		return nil
	}
	result, _ := control.Get("result").(*VoiceTranscript)
	err, _ := control.Get("error").(error)
	return w.v3205VoiceTranscribed(ev, result, err)
}

func (w *GroupWorker) v3205VoiceTranscribed(ev *store.Event, result *VoiceTranscript, exc error) error {
	sender := pystr.Strip(ev.SenderUsername)
	key := senderKeyOf(sender)
	name := pyrt.Repr(w.chatName)
	if exc != nil || result == nil {
		if err := saveMessage(w.chatName, key, "[语音]"); err != nil {
			return err
		}
		errType := "NoneType"
		if exc != nil {
			errType = pyrt.ErrName(exc)
		}
		pyrt.Log(fmt.Sprintf("[v3.135-voice-group] group=%s local_id=%d listen_failed=yes error=%s wechat_asr=no send=no", name, ev.LocalID, errType))
		w.v39NoteOrdinaryHuman(ev)
		return nil
	}
	transcript := pystr.Strip(result.Transcript)
	if !result.SpeechDetected || transcript == "" {
		if err := saveMessage(w.chatName, key, "[语音：未识别到可懂语音]"); err != nil {
			return err
		}
		pyrt.Log(fmt.Sprintf("[v3.135-voice-group] group=%s local_id=%d speech_detected=no route=no send=no", name, ev.LocalID))
		w.v39NoteOrdinaryHuman(ev)
		return nil
	}
	voiceEv := ev.Copy()
	voiceEv.Text = transcript
	voiceEv.Set("_v3135_voice_transcript", true)
	if err := saveMessage(w.chatName, key, "[语音] "+transcript); err != nil {
		return err
	}
	pyrt.Log(fmt.Sprintf("[v3.135-voice-group] group=%s local_id=%d transcript_chars=%d route=normal-text-policy wechat_asr=no",
		name, ev.LocalID, pystr.Len(transcript)))
	return w.handleText(voiceEv)
}

var _ = os.Getenv
