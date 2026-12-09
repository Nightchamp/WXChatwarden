package cw

import (
	"errors"
	"fmt"
	"regexp"
	"testing"
	"time"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"
)

// The worker harness drives GroupWorker/PrivateWorker synchronously, as
// the retired gen_scenarios.py did with its thread shim: no worker loops,
// reply jobs run inline on submit, job goroutines run inline, and proactive
// timers fire only on a "fire" step.

var requestIDRe = regexp.MustCompile(`request_id=bot-[0-9a-f]{32}`)

type fakeTimer struct {
	f         func()
	cancelled bool
}

func (t *fakeTimer) Stop() bool { t.cancelled = true; return true }

// syncDispatcher mirrors SyncDispatcher in the retired gen_scenarios.py.
type syncDispatcher struct {
	name  string
	clock *float64
}

func (d *syncDispatcher) Submit(job *ReplyJob) (bool, error) {
	if job.QueuedAt == 0 {
		job.QueuedAt = pyrt.Monotonic()
	}
	pyrt.Log(fmt.Sprintf("[v3.35-reply-dispatch] name=%s local_id=%d lane=%s job_wait=%.2fs started=yes",
		pyrt.Repr(d.name), job.LocalID, job.Lane, pyrt.MaxF(0, *d.clock-job.QueuedAt)))
	func() {
		defer func() {
			if r := recover(); r != nil {
				err := pyrt.PanicErr(r)
				pyrt.Log(fmt.Sprintf("[v3.35-reply-dispatch] name=%s local_id=%d lane=%s uncaught=%s: %s",
					pyrt.Repr(d.name), job.LocalID, job.Lane, pyrt.ErrName(err), err.Error()))
			}
		}()
		job.Run(func() bool { return true })
	}()
	if job.Cleanup != nil {
		func() {
			defer func() {
				if r := recover(); r != nil {
					err := pyrt.PanicErr(r)
					pyrt.Log(fmt.Sprintf("[v3.35-reply-dispatch] name=%s local_id=%d cleanup_error=%s: %s",
						pyrt.Repr(d.name), job.LocalID, pyrt.ErrName(err), err.Error()))
				}
			}()
			job.Cleanup()
		}()
	}
	return true, nil
}

func (d *syncDispatcher) Stop() {}

type workerHarness struct {
	t        *testing.T
	enabled  bool
	clockT   *float64
	mono     *float64
	timers   []*fakeTimer
	groups   map[string]*GroupWorker
	privates map[string]*PrivateWorker
	restore  []func()
}

func newWorkerHarness(t *testing.T, enabled bool, clockT, mono *float64) *workerHarness {
	h := &workerHarness{t: t, enabled: enabled, clockT: clockT, mono: mono,
		groups: map[string]*GroupWorker{}, privates: map[string]*PrivateWorker{}}
	if !enabled {
		return h
	}
	oldLoops, oldAsync, oldAfter, oldHook, oldRand := startWorkerLoops, goAsync, afterFunc, newReplyDispatcherHook, randomBytes
	randomBytes = func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = 0x11
		}
		return b
	}
	startWorkerLoops = false
	goAsync = func(f func()) { f() }
	afterFunc = func(_ time.Duration, f func()) interface{ Stop() bool } {
		ft := &fakeTimer{f: f}
		h.timers = append(h.timers, ft)
		return ft
	}
	newReplyDispatcherHook = func(name string, _ int, _, _ map[string]int, _ func(string)) (replySubmitter, error) {
		return &syncDispatcher{name: name, clock: mono}, nil
	}
	h.restore = append(h.restore, func() {
		startWorkerLoops, goAsync, afterFunc, newReplyDispatcherHook, randomBytes = oldLoops, oldAsync, oldAfter, oldHook, oldRand
	})
	return h
}

func (h *workerHarness) close() {
	for _, w := range h.groups {
		w.setStopped()
	}
	for _, pw := range h.privates {
		pw.stopOnce.Do(func() { close(pw.stopped) })
	}
	for _, f := range h.restore {
		f()
	}
}

func (h *workerHarness) group(name string) *GroupWorker {
	if w := h.groups[name]; w != nil {
		return w
	}
	groups, err := loadGroupsConfig()
	if err != nil {
		h.t.Fatal(err)
	}
	var cfg pyrt.GroupCfg
	for _, c := range groups {
		if pyrt.CfgString(c, "name") == name {
			cfg = c
		}
	}
	if cfg == nil {
		h.t.Fatalf("no group %s", name)
	}
	w := NewGroupWorker(&store.ResolvedGroup{ChatName: name, ChatUsername: pyrt.CfgString(cfg, "chat_username"),
		TableName: "Msg_demo", GroupCfg: cfg}, nil, nil, "wxid_demo_bot", "wxid_demo_owner")
	h.groups[name] = w
	return w
}

func (h *workerHarness) private(peer, display string) *PrivateWorker {
	if pw := h.privates[peer]; pw != nil {
		return pw
	}
	pw := NewPrivateWorker(&store.ResolvedPrivate{ChatName: display, ChatUsername: peer, TableName: "Msg_private", SendSafe: true},
		nil, nil, "wxid_demo_bot")
	h.privates[peer] = pw
	return pw
}

// event mirrors make_event in the retired gen_scenarios.py.
func (h *workerHarness) event(cfg pyrt.GroupCfg, m map[string]any) *store.Event {
	ev := &store.Event{
		ChatName: pyrt.CfgString(cfg, "name"), ChatUsername: pyrt.CfgString(cfg, "chat_username"),
		ChatDisplayName: pyrt.CfgString(cfg, "name"), TableName: "Msg_demo", SourceDB: "message/message_0.db",
		LocalType: 1, Timestamp: int64(*h.clockT), BotDisplayName: "机器人",
		MentionedWxids: []string{},
	}
	raw, hasRaw := m["raw_content"]
	for k, v := range m {
		switch k {
		case "local_id":
			ev.LocalID = int64(v.(float64))
		case "server_id":
			ev.ServerID = int64(v.(float64))
		case "local_type":
			ev.LocalType = int64(v.(float64))
		case "timestamp":
			ev.Timestamp = int64(v.(float64))
		case "msg_type":
			ev.MsgType = v.(string)
		case "sender_username":
			ev.SenderUsername = v.(string)
		case "_db_sender_wxid":
			ev.DBSenderWxid = v.(string)
		case "sender_display":
			ev.SenderDisplay = v.(string)
		case "bot_display_name":
			ev.BotDisplayName = v.(string)
		case "chat_display_name":
			ev.ChatDisplayName = v.(string)
		case "text":
			ev.Text = v.(string)
		case "raw_content":
		case "mentioned_wxids":
			ev.MentionedWxids = append([]string{}, toStrSlice(v)...)
		case "is_image":
			ev.IsImage, ev.HasIsImage = v == true, true
		default:
			ev.Set(k, v)
		}
	}
	if hasRaw && raw != nil {
		ev.RawContent = raw.(string)
	} else {
		ev.RawContent = ev.Text
	}
	if ev.ServerID == 0 {
		ev.ServerID = 7000000000 + ev.LocalID
	}
	return ev
}

// pump mirrors pump() in the retired gen_scenarios.py.
func (h *workerHarness) pump(w *GroupWorker) {
	for {
		busy := false
		for len(w.followupGateQueue) > 0 {
			busy = true
			if item := <-w.followupGateQueue; item != nil {
				w.followupGateOne(item)
			}
		}
		for len(w.reachQueue) > 0 {
			busy = true
			if job := <-w.reachQueue; job != nil {
				w.reachOne(job)
			}
		}
		for w.q.Len() > 0 {
			busy = true
			ev, _ := w.q.Get(0)
			if ev != nil {
				w.dispatchQueued(ev)
			}
		}
		if !busy {
			return
		}
	}
}

func (h *workerHarness) fire() {
	timers := h.timers
	h.timers = nil
	for _, ft := range timers {
		if !ft.cancelled {
			ft.f()
		}
	}
	for _, w := range h.groups {
		h.pump(w)
	}
}

func (h *workerHarness) privateDispatch(pw *PrivateWorker, ev *store.Event) {
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = pyrt.PanicErr(r)
			}
		}()
		return pw.handle(ev)
	}()
	if err == nil {
		return
	}
	var ve *VisionGenerationError
	if asErr(err, &ve) {
		pyrt.Log(fmt.Sprintf("[v3.14-vision-retry-private] chat=%s exhausted_notice=skipped", pyrt.Repr(pw.ChatName())))
		return
	}
	pyrt.Log(fmt.Sprintf("[v3.10-private] chat=%s worker_error=%s: %s", pyrt.Repr(pw.ChatName()), pyrt.ErrName(err), err.Error()))
}

func asErr[T error](err error, target *T) bool { return errors.As(err, target) }
