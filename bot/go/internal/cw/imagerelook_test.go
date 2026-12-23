package cw

import (
	"bytes"
	"errors"
	"image"
	"image/jpeg"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wxchatwarden/bot/internal/pyrt"
	"wxchatwarden/bot/internal/store"
)

type relookHarness struct {
	t      *testing.T
	w      *GroupWorker
	logs   *strings.Builder
	gw     *fakeGateway
	opened []int64
	path   string
	rooms  []string // chatroom each open was pinned to
	onOpen func()
}

func newRelookHarness(t *testing.T, on bool, llm map[string][]any) *relookHarness {
	t.Helper()
	w, logs := imageMemoryHarness(t, true, nil)
	h := &relookHarness{t: t, w: w, logs: logs, gw: &fakeGateway{llm: llm}}
	server := httptest.NewServer(h.gw)
	t.Cleanup(server.Close)
	LLM_ENDPOINT, LLM_ADMIN_BASE = server.URL+"/v1/execute", server.URL
	t.Setenv("CW_V3222_IMAGE_RELOOK", map[bool]string{true: "1", false: "0"}[on])
	w.imagePipeline = &ImagePipeline{}
	old := v3222OpenImage
	v3222OpenImage = func(_ *GroupWorker, cfg pyrt.GroupCfg, localID int64) (string, error) {
		h.opened = append(h.opened, localID)
		h.rooms = append(h.rooms, pyrt.CfgString(cfg, "chat_username"))
		if h.onOpen != nil {
			h.onOpen()
		}
		h.path = filepath.Join(t.TempDir(), "relook.jpg")
		return h.path, os.WriteFile(h.path, relookTestJPEG(t), 0o600)
	}
	t.Cleanup(func() { v3222OpenImage = old })
	return h
}

// relookTestJPEG is a real, very small image.
func relookTestJPEG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, 64, 64)), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func (h *relookHarness) image(sender string, localID int64) {
	h.t.Helper()
	if err := h.w.v3213SaveImageMarker("dbwxid:"+sender, localID); err != nil {
		h.t.Fatal(err)
	}
}

func (h *relookHarness) ask(localID int64, text string) {
	h.t.Helper()
	ev := &store.Event{ChatName: "测试群A", ChatUsername: "20000000001@chatroom", LocalID: localID, LocalType: 1, MsgType: "文本",
		SenderUsername: "wxid_demo_alice", SenderDisplay: "爱丽丝", Text: text, RawContent: text}
	ev.Set("_v36_trigger_kind", "followup")
	ev.Set("_v324_followup_gate_passed", true)
	if err := saveMessage("测试群A", "dbwxid:wxid_demo_alice", text); err != nil {
		h.t.Fatal(err)
	}
	if err := h.w.answer(ev, nil); err != nil {
		h.t.Fatal(err)
	}
}

// prompts returns the prompts sent for one task kind.
func (h *relookHarness) prompts(kind string) []string {
	var out []string
	for _, r := range h.gw.requests {
		if body, ok := r["body"].(map[string]any); ok && body["task_kind"] == kind {
			out = append(out, pyrt.PyStr(body["prompt"]))
		}
	}
	return out
}

func (h *relookHarness) context() string { return recentContext("测试群A", h.w.cfg()) }

func visionReply(text string) any {
	return map[string]any{"text": text, "extra": map[string]any{"image_viewed": true}}
}

func TestV3222FollowupReopensImage(t *testing.T) {
	h := newRelookHarness(t, true, map[string][]any{
		"formal": {map[string]any{"text": "[重看图片:2]"}},
		"vision": {visionReply("第二行写着晴天也要带伞")},
	})
	h.image("wxid_demo_bob", 500)
	h.image("wxid_demo_alice", 501)
	h.w.v3213NoteImage(501, "vision", "这张说明书一本正经地胡说")
	h.ask(503, "第二行写的啥")

	if len(h.opened) != 1 || h.opened[0] != 501 {
		t.Fatalf("opened = %v\n%s", h.opened, h.logs.String())
	}
	formal, vision := h.prompts("formal"), h.prompts("vision")
	if len(formal) != 1 || len(vision) != 1 {
		t.Fatalf("formal=%d vision=%d\n%s", len(formal), len(vision), h.logs.String())
	}
	for _, want := range []string{"[图片#1]", "[图片#2｜你此前看过这张图，当时回复：这张说明书一本正经地胡说]", "[重看图片规则]"} {
		if !strings.Contains(formal[0], want) {
			t.Errorf("formal prompt lacks %q", want)
		}
	}
	if strings.Contains(vision[0], "图片#") || strings.Contains(vision[0], "重看图片") || !strings.Contains(vision[0], strings.TrimSpace(v3222VisionNote)) {
		t.Errorf("vision prompt = %q", vision[0])
	}
	got := h.context()
	if !strings.Contains(got, "第二行写着晴天也要带伞") || strings.Contains(got, "重看图片") {
		t.Fatalf("context = %q", got)
	}
	// The note now holds the newer answer, and the job removed its file.
	if !strings.Contains(got, "当时回复：第二行写着晴天也要带伞]") {
		t.Errorf("note not refreshed: %q", got)
	}
	if _, err := os.Stat(h.path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("decoded image left behind: %v", err)
	}
}

func TestV3222OrdinaryReplyIsUntouched(t *testing.T) {
	h := newRelookHarness(t, true, map[string][]any{"formal": {map[string]any{"text": "哈哈确实"}}})
	h.image("wxid_demo_alice", 501)
	h.ask(503, "今天好热")
	if len(h.opened) != 0 || len(h.prompts("vision")) != 0 || !strings.Contains(h.context(), "哈哈确实") {
		t.Fatalf("opened=%v context=%q", h.opened, h.context())
	}
}

func TestV3222OffIsUnchanged(t *testing.T) {
	h := newRelookHarness(t, false, map[string][]any{"formal": {map[string]any{"text": "好的"}}})
	h.image("wxid_demo_alice", 501)
	h.w.v3222NoteLook("wxid_demo_alice", 501, "看过")
	h.ask(503, "图里写了啥")
	p := h.prompts("formal")
	if len(p) != 1 || strings.Contains(p[0], "图片#") || strings.Contains(p[0], "重看图片") || !strings.Contains(p[0], "] [图片]") {
		t.Fatalf("prompts = %q", p)
	}
	if len(h.w.v3222LastLooks) != 0 {
		t.Fatal("last look recorded while off")
	}
}

// A quoted old image is not in the recent context; the member's last look
// still makes it available, for the same room and a limited time only.
func TestV3222LastLookOutsideContext(t *testing.T) {
	h := newRelookHarness(t, true, map[string][]any{
		"formal": {map[string]any{"text": "[重看图片:1]"}, map[string]any{"text": "嗯"}, map[string]any{"text": "嗯嗯"}},
		"vision": {visionReply("右下角写着三号出口")},
	})
	h.w.v3222NoteLook("wxid_demo_alice", 77, "这是个地铁站")
	h.ask(503, "右下角的字是啥")
	if len(h.opened) != 1 || h.opened[0] != 77 {
		t.Fatalf("opened = %v\n%s", h.opened, h.logs.String())
	}
	if p := h.prompts("formal"); !strings.Contains(p[0], "图片#1 不在上面的上下文里") || !strings.Contains(p[0], "这是个地铁站") {
		t.Fatalf("prompt = %q", p[0])
	}
	h.w.v3222LastLooks["wxid_demo_alice"].room = "20000000002@chatroom"
	h.ask(504, "还有呢")
	h.w.v3222LastLooks["wxid_demo_alice"].room = "20000000001@chatroom"
	h.w.v3222LastLooks["wxid_demo_alice"].at = pyrt.Monotonic() - v3222LastLookTTL - 1
	h.ask(505, "然后呢")
	for _, p := range h.prompts("formal")[1:] {
		if strings.Contains(p, "[重看图片规则]") {
			t.Fatalf("expired or foreign image offered: %q", p)
		}
	}
}

func TestV3222MarkerNeverReachesChat(t *testing.T) {
	for name, tc := range map[string]struct {
		formal, vision string
		openErr        error
		want           string
	}{
		"unknown number": {formal: "[重看图片:9]", want: v3222GoneText},
		"no number":      {formal: "我想 [重看图片] 一下", want: v3222GoneText},
		"file gone":      {formal: "[重看图片:1]", openErr: errValue("missing"), want: v3222GoneText},
		"thumbnail only": {formal: "[重看图片:1]", openErr: &ImageResourceIncompleteError{"tiny"}, want: v3222PendingText},
		"asks again":     {formal: "[重看图片:1]", vision: "[重看图片:1]", want: v3222GoneText},
		"full width":     {formal: "［重看图片：9］", want: v3222GoneText},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRelookHarness(t, true, map[string][]any{
				"formal": {map[string]any{"text": tc.formal}}, "vision": {visionReply(tc.vision)}})
			if tc.openErr != nil {
				v3222OpenImage = func(*GroupWorker, pyrt.GroupCfg, int64) (string, error) { return "", tc.openErr }
			}
			h.image("wxid_demo_alice", 501)
			h.ask(503, "图里写了啥")
			got := h.context()
			if !strings.Contains(got, strings.TrimSuffix(tc.want, "。")) || strings.Contains(got, "[重看图片") {
				t.Fatalf("context = %q\n%s", got, h.logs.String())
			}
			if strings.Contains(got, "你此前看过") {
				t.Fatalf("notice stored as an image note: %q", got)
			}
		})
	}
}

func TestV3222Requested(t *testing.T) {
	images := []v3222Image{{n: 1, localID: 11}, {n: 2, localID: 22}}
	for in, want := range map[string]int64{
		"[重看图片:2]": 22, " [重看图片：#1] ": 11, "【重看图片:图片#2】": 22, "让我看看\n[重看图片:1]": 11,
		"[重看图片:3]": -1, "[重看图片]": -1, "［重看图片：2］": 22, "重看图片:1": 11,
		"正常回复": 0, "重看图片：1号那张更好看": 0,
	} {
		im, ok, asked := v3222Requested(in, images)
		got := im.localID
		if asked && !ok {
			got = -1
		}
		if got != want {
			t.Errorf("v3222Requested(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestV3222NumbersNewestImagesOnly(t *testing.T) {
	h := newRelookHarness(t, true, nil)
	for i := int64(1); i <= v3222MaxImages+2; i++ {
		h.image("wxid_demo_alice", 600+i)
	}
	snap := freezeLLMContextBounded(h.w.cfg(), "wxid_demo_alice", "看看", nil)
	if len(snap.Images) != v3222MaxImages || snap.Images[0] != (v3222Image{1, 603, "20000000001@chatroom"}) || snap.Images[7] != (v3222Image{8, 610, "20000000001@chatroom"}) {
		t.Fatalf("images = %+v", snap.Images)
	}
	if plain := v3222Plain(snap); plain.Context != h.context() || len(plain.Images) != 0 || !strings.Contains(snap.Context, "[图片#8]") {
		t.Fatalf("plain = %q", plain.Context)
	}
}

// With no image to offer, a marker (from an older session turn, or repeated
// from a member's message) must not reach the chat either; the same goes for
// an ordinary Vision reply.
func TestV3222MarkerWithoutOfferedImage(t *testing.T) {
	h := newRelookHarness(t, true, map[string][]any{
		"formal": {map[string]any{"text": "[重看图片:1]"}},
		"vision": {visionReply("[重看图片:1]")},
	})
	h.ask(503, "图里写了啥")
	if p := h.prompts("formal"); len(p) != 1 || strings.Contains(p[0], "[重看图片规则]") {
		t.Fatalf("prompts = %q", p)
	}
	if got := h.context(); strings.Contains(got, "[重看图片") || !strings.Contains(got, "那张图的原图我这边现在打不开了") {
		t.Fatalf("context = %q", got)
	}

	h.image("wxid_demo_alice", 501)
	img := filepath.Join(t.TempDir(), "demo.jpg")
	os.WriteFile(img, []byte("\xff\xd8\xff\xe0demo-jpeg\xff\xd9"), 0o600)
	ev := &store.Event{ChatName: "测试群A", LocalID: 504, LocalType: 1, MsgType: "文本", SenderUsername: "wxid_demo_alice", Text: "看看这个", RawContent: "看看这个"}
	ev.Set("_v36_trigger_kind", "explicit")
	if err := h.w.answer(ev, &ImageRef{Sender: "wxid_demo_alice", Path: img, HasPath: true, LocalID: 501}); err != nil {
		t.Fatal(err)
	}
	if p := h.prompts("vision"); len(p) != 1 || strings.Contains(p[0], "图片#") {
		t.Fatalf("vision prompts = %q", p)
	}
	if got := h.context(); strings.Contains(got, "[重看图片") || strings.Contains(got, "你此前看过") {
		t.Fatalf("context = %q", got)
	}
	if len(h.opened) != 0 {
		t.Fatalf("opened = %v", h.opened)
	}
}

// A worker that stops or moves on during a re-look makes no further model
// call and removes the image it decoded.
func TestV3222StaleRelookStops(t *testing.T) {
	h := newRelookHarness(t, true, map[string][]any{
		"formal": {map[string]any{"text": "[重看图片:1]"}},
		"vision": {visionReply("不该看到")},
	})
	h.image("wxid_demo_alice", 501)
	h.onOpen = func() { h.w.setStopped() }
	h.ask(503, "图里写了啥")
	if len(h.opened) != 1 || len(h.prompts("vision")) != 0 {
		t.Fatalf("opened=%v vision=%d", h.opened, len(h.prompts("vision")))
	}
	if _, err := os.Stat(h.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("decoded image left behind: %v", err)
	}
	if got := h.context(); strings.Contains(got, "不该看到") || strings.Contains(got, "打不开") {
		t.Fatalf("context = %q", got)
	}

	j := &replyJob{work: &FormalReplyWork{}, ev: &store.Event{}, generation: h.w.replyGeneration}
	h.w.v3222Settle(j, []v3222Image{{n: 1, localID: 501}}, "[重看图片:1]", false)
	if len(h.opened) != 1 {
		t.Fatal("stopped worker opened an image")
	}
}

// Message ids are per room: a group found by its title keeps opening images
// of the room the number was given in, and other rooms' messages are refused.
func TestV3222ImagePinnedToRoom(t *testing.T) {
	h := newRelookHarness(t, true, map[string][]any{"vision": {visionReply("看到了")}})
	h.image("wxid_demo_alice", 501)
	snap := freezeLLMContextBounded(h.w.cfg(), "wxid_demo_alice", "看看", nil)
	cfg := pyrt.GroupCfg{"name": "测试群A"}
	ev := &store.Event{ChatName: "测试群A", LocalID: 503, LocalType: 1, SenderUsername: "wxid_demo_alice", Text: "图里写了啥"}
	j := &replyJob{ev: ev, generation: h.w.replyGeneration, work: &FormalReplyWork{Event: ev, GroupCfg: cfg, ContextSnapshot: snap, Sender: "wxid_demo_alice"}}
	if _, _, queued := h.w.v3222Settle(j, snap.Images, "[重看图片:1]", false); !queued {
		t.Fatalf("not queued\n%s", h.logs.String())
	}
	if len(h.rooms) != 1 || h.rooms[0] != "20000000001@chatroom" || len(cfg) != 1 {
		t.Fatalf("rooms = %q, cfg = %v", h.rooms, cfg)
	}
	for name, tc := range map[string]struct {
		ev *store.Event
		ok bool
	}{
		"same room":  {&store.Event{LocalType: 3, ChatUsername: "20000000001@chatroom"}, true},
		"other room": {&store.Event{LocalType: 3, ChatUsername: "20000000002@chatroom"}, false},
		"not image":  {&store.Event{LocalType: 47, ChatUsername: "20000000001@chatroom"}, false},
	} {
		if err := v3222CheckTarget(tc.ev, "20000000001@chatroom"); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// The reopened image is answered on the vision lane, and the sender is free
// again once both jobs are done.
func TestV3222RelookUsesVisionLane(t *testing.T) {
	h := newRelookHarness(t, true, map[string][]any{
		"formal": {map[string]any{"text": "[重看图片:1]"}}, "vision": {visionReply("看到了")}})
	h.image("wxid_demo_alice", 501)
	h.ask(503, "图里写了啥")
	// The test image is far below the thumbnail size: it must not be looked
	// up and decoded a second time by the thumbnail upgrade.
	if len(h.opened) != 1 || strings.Contains(h.logs.String(), "tiny_cached_thumbnail") {
		t.Fatalf("opened = %v\n%s", h.opened, h.logs.String())
	}
	if !strings.Contains(h.logs.String(), "local_id=503 lane=vision") {
		t.Fatalf("logs:\n%s", h.logs.String())
	}
	if _, err := os.Stat(h.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("decoded image left behind: %v", err)
	}
	if len(h.w.replySenderJobs) != 0 {
		t.Fatalf("sender still reserved: %v", h.w.replySenderJobs)
	}
}

func TestV3222StickerIsNotOffered(t *testing.T) {
	h := newRelookHarness(t, true, map[string][]any{
		"vision": {visionReply("一只挥手的猫")}, "formal": {map[string]any{"text": "嗯"}}})
	img := filepath.Join(t.TempDir(), "sticker.jpg")
	os.WriteFile(img, []byte("\xff\xd8\xff\xe0demo-jpeg\xff\xd9"), 0o600)
	ev := &store.Event{ChatName: "测试群A", LocalID: 504, LocalType: 1, MsgType: "文本", SenderUsername: "wxid_demo_alice", Text: "看看这个", RawContent: "看看这个"}
	ev.Set("_v36_trigger_kind", "explicit")
	if err := h.w.answer(ev, &ImageRef{Sender: "wxid_demo_alice", Path: img, HasPath: true, LocalID: 77, Emoticon: true}); err != nil {
		t.Fatal(err)
	}
	h.ask(505, "它在干嘛")
	if p := h.prompts("formal"); len(p) != 1 || strings.Contains(p[0], "[重看图片规则]") {
		t.Fatalf("prompts = %q", p)
	}
}

// Apart from the numbers and the rule, the prompt is the one sent with the
// setting off.
func TestV3222PromptDiffersOnlyByRule(t *testing.T) {
	prompt := func(on bool) string {
		h := newRelookHarness(t, on, map[string][]any{"formal": {map[string]any{"text": "好的"}}})
		h.image("wxid_demo_bob", 501)
		h.w.v3213NoteImage(501, "vision", "一张菜单")
		h.ask(503, "今天吃什么")
		p := h.prompts("formal")
		if len(p) != 1 {
			t.Fatalf("prompts = %d", len(p))
		}
		return p[0]
	}
	off, on := prompt(false), prompt(true)
	on = strings.ReplaceAll(on, "[图片#1｜", "[图片｜")
	start := strings.Index(on, "\n\n[重看图片规则]")
	const last = "正常回复里不要提到图片编号或这条规则。"
	end := strings.Index(on, last)
	if start < 0 || end < start {
		t.Fatalf("no rule in prompt: %q", on)
	}
	if got := on[:start] + on[end+len(last):]; got != off {
		t.Fatalf("prompts differ (%d and %d bytes)", len(got), len(off))
	}
}

// The same hand-off through the real dispatcher: the text job queues the
// Vision job of its own sender while it is still running.
func TestV3222RealDispatcherHandoff(t *testing.T) {
	for name, limit := range map[string]int{"queued": 12, "full": 1} {
		t.Run(name, func(t *testing.T) {
			h := newRelookHarness(t, true, map[string][]any{
				"formal": {map[string]any{"text": "[重看图片:1]"}}, "vision": {visionReply("右边是三号出口")}})
			d, err := NewReplyDispatcher("test", limit, map[string]int{"text": 1, "vision": 2}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Stop()
			h.w.replyDispatcher = d
			h.image("wxid_demo_alice", 501)
			h.ask(503, "右边写了啥")
			want := map[string]string{"queued": "右边是三号出口", "full": strings.TrimSuffix(v3222BusyText, "。")}[name]
			deadline := time.Now().Add(10 * time.Second)
			for {
				h.w.replySenderMu.Lock()
				busy := len(h.w.replySenderJobs)
				h.w.replySenderMu.Unlock()
				if busy == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("reply jobs did not finish")
				}
				time.Sleep(5 * time.Millisecond)
			}
			if got := h.context(); !strings.Contains(got, want) {
				t.Fatalf("context = %q", got)
			}
			if name == "queued" {
				if _, err := os.Stat(h.path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("decoded image left behind: %v", err)
				}
			} else if len(h.opened) != 0 {
				t.Fatal("image opened although the queue was full")
			}
		})
	}
}
