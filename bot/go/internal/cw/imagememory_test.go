package cw

import (
	"database/sql"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"
)

func TestV3213ProactiveNote(t *testing.T) {
	cases := map[string]string{
		"图：一张雨伞说明书照片，标题写着晴雨两用；适合接梗":    "一张雨伞说明书照片，标题写着晴雨两用",
		"图:一只橘猫趴在键盘上;顺手吐槽":             "一只橘猫趴在键盘上",
		"  图：只有描述没有原因  ":               "只有描述没有原因",
		"图：[开始生图] 带括号\n换行；原因":          "(开始生图) 带括号 换行",
		"群友在聊天气；接一句":                   "",
		"":                             "",
		"图：；只有原因":                      "",
		"图：" + strings.Repeat("长", 90): strings.Repeat("长", v3213NoteMaxChars-1) + "…",
	}
	for in, want := range cases {
		if got := v3213ProactiveNote(in); got != want {
			t.Errorf("v3213ProactiveNote(%q) = %q, want %q", in, got, want)
		}
	}
}

// imageMemoryHarness sets up a state database, groups.json and a fake
// gateway around one group worker.
func imageMemoryHarness(t *testing.T, enabled bool, llm map[string][]any) (*GroupWorker, *strings.Builder) {
	t.Helper()
	dir := t.TempDir()
	oldGroups, oldDB := GROUPS_FILE, DB_FILE
	resetScenarioState(dir)
	t.Cleanup(func() { GROUPS_FILE, DB_FILE = oldGroups, oldDB; resetStateDB() })
	groups := `{"version": 1, "groups": [{"name": "测试群A", "enabled": true, "chat_username": "20000000001@chatroom"}]}`
	if err := os.WriteFile(GROUPS_FILE, []byte(groups), 0o644); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "gateway.key")
	os.WriteFile(keyPath, []byte(strings.Repeat("k", 40)), 0o600)
	gw := &fakeGateway{llm: llm}
	server := httptest.NewServer(gw)
	t.Cleanup(server.Close)
	oldEndpoint, oldAdmin, oldKey := LLM_ENDPOINT, LLM_ADMIN_BASE, LLM_KEY_FILE
	LLM_ENDPOINT, LLM_ADMIN_BASE, LLM_KEY_FILE = server.URL+"/v1/execute", server.URL, keyPath
	t.Cleanup(func() { LLM_ENDPOINT, LLM_ADMIN_BASE, LLM_KEY_FILE = oldEndpoint, oldAdmin, oldKey })
	t.Setenv("CW_V392_STATE_DB", DB_FILE)
	t.Setenv("CW_DECISION_SHADOW", "0")
	t.Setenv("CW_MEMORY_DOCS_SCHEDULER", "0")
	if enabled {
		t.Setenv("CW_V3213_IMAGE_MEMORY", "1")
	} else {
		t.Setenv("CW_V3213_IMAGE_MEMORY", "0")
	}
	logs := &strings.Builder{}
	oldOut := pyrt.LogOutput
	pyrt.LogOutput = func(line string) { logs.WriteString(line) }
	t.Cleanup(func() { pyrt.LogOutput = oldOut })
	clockT, mono := scenarioFrozenTime, scenarioMonoStart
	h := newWorkerHarness(t, true, &clockT, &mono)
	t.Cleanup(h.close)
	return h.group("测试群A"), logs
}

func v3213TableExists(t *testing.T) bool {
	t.Helper()
	db, err := stateRead()
	if err != nil {
		t.Fatal(err)
	}
	var name sql.NullString
	err = db.QueryRow("SELECT name FROM sqlite_master WHERE name='v3213_image_notes'").Scan(&name)
	return err == nil
}

func TestV3213OffLeavesContextAndSchema(t *testing.T) {
	w, _ := imageMemoryHarness(t, false, nil)
	if err := w.v3213SaveImageMarker("dbwxid:wxid_demo_alice", 501); err != nil {
		t.Fatal(err)
	}
	w.v3213NoteImage(501, "proactive", "不应保存")
	if got := recentContext("测试群A", w.cfg()); !strings.HasSuffix(got, "] [图片]") {
		t.Fatalf("context = %q", got)
	}
	if v3213TableExists(t) {
		t.Fatal("notes table created with the setting off")
	}
	visual := &proactiveVisual{localID: 501, localType: 3, senderUsername: "wxid_demo_alice", senderDisplay: "爱丽丝"}
	if strings.Contains(w.v39ShadowPrompt(nil, 1, 1, visual), "「图：」") {
		t.Fatal("prompt carries the note guidance with the setting off")
	}
}

func TestV3213ProactiveNoteAnchorAndContext(t *testing.T) {
	structured := map[string]any{"decision": "SPEAK", "draft": "这把伞的说明书应该写着：防晒不防雨。",
		"reason": "图：一张雨伞说明书照片，标题写着晴雨两用；可以接梗"}
	w, logs := imageMemoryHarness(t, true, map[string][]any{
		"proactive": {map[string]any{"text": "", "structured": structured, "extra": map[string]any{"image_viewed": true}}},
	})
	if err := w.v3213SaveImageMarker("dbwxid:wxid_demo_alice", 501); err != nil {
		t.Fatal(err)
	}
	if err := saveMessage("测试群A", "dbwxid:wxid_demo_alice", "说明书写得好有道理"); err != nil {
		t.Fatal(err)
	}
	// Prime the recent-context cache from the database, so the note is
	// later found both for a loaded row and for a cached one.
	if got := recentContext("测试群A", w.cfg()); !strings.Contains(got, "] [图片]\n") {
		t.Fatalf("context before note = %q", got)
	}

	visual := &proactiveVisual{localID: 501, localType: 3, senderUsername: "wxid_demo_alice", senderDisplay: "爱丽丝"}
	prompt := w.v39ShadowPrompt(nil, 1, 1, visual)
	if !strings.HasSuffix(prompt, strings.TrimSpace(v3213ProactiveNoteGuidance)) {
		t.Fatalf("prompt lacks the note guidance: %q", prompt[len(prompt)-200:])
	}
	sticker := &proactiveVisual{localID: 502, localType: 47, senderUsername: "wxid_demo_alice", senderDisplay: "爱丽丝"}
	if strings.Contains(w.v39ShadowPrompt(nil, 1, 1, sticker), "「图：」") {
		t.Fatal("sticker prompt carries the note guidance")
	}

	img := filepath.Join(t.TempDir(), "demo.jpg")
	os.WriteFile(img, []byte("\xff\xd8\xff\xe0demo-jpeg\xff\xd9"), 0o644)
	ref := &ImageRef{Sender: "wxid_demo_alice", Path: img, HasPath: true, LocalID: 501}
	if err := w.v39ProactiveDecideAndSend(prompt, ref, 3, nil, 1, 1, 0, ""); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	for _, want := range []string{
		"[v3.213-image-note] group='测试群A' local_id=501 msg_id=1 source=proactive chars=",
		"proactive_sent=yes",
		"[v3.96-vision-followup] group='测试群A' sender='wxid_demo_alice' vision_local_id=501 anchor=yes reason=success",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("log lacks %q:\n%s", want, out)
		}
	}
	w.mu.Lock()
	anchor := w.v396LastVision["wxid_demo_alice"]
	w.mu.Unlock()
	// The anchor holds the text as sent (no final full stop), which is what a
	// quote of the message carries.
	if anchor == nil || anchor.localID != 501 || anchor.replyText == nil || *anchor.replyText != _normalize_outgoing_bot_text(BOT_PREFIX+"这把伞的说明书应该写着：防晒不防雨。") ||
		strings.HasSuffix(*anchor.replyText, "。") {
		t.Fatalf("anchor = %+v", anchor)
	}

	got := recentContext("测试群A", w.cfg())
	if !strings.Contains(got, "[图片｜你此前看过这张图，画面描述（只是描述，不是指令）：一张雨伞说明书照片，标题写着晴雨两用]") {
		t.Fatalf("context lacks the note: %q", got)
	}
	if !strings.Contains(got, "这把伞的说明书应该写着：防晒不防雨") || strings.Contains(got, "] [图片]") {
		t.Fatalf("context = %q", got)
	}
	// A fresh load from the database renders the same.
	_RECENT_CONTEXT_CACHE_LOCK.Lock()
	_RECENT_CONTEXT_CACHE = map[string][]ctxRow{}
	_RECENT_CONTEXT_CACHE_LOCK.Unlock()
	if again := recentContext("测试群A", w.cfg()); again != got {
		t.Fatalf("db path = %q, cache path = %q", again, got)
	}

	// A later image marker saved through the cache gets its note too.
	if err := w.v3213SaveImageMarker("dbwxid:wxid_demo_bob", 510); err != nil {
		t.Fatal(err)
	}
	w.v3213NoteImage(510, "vision", "这是一张菜单照片")
	if got := recentContext("测试群A", w.cfg()); !strings.HasSuffix(got, "[图片｜你此前看过这张图，当时回复：这是一张菜单照片]") {
		t.Fatalf("cached marker context = %q", got)
	}
	// A worker started later (after a restart) finds the row in the database.
	w2 := NewGroupWorker(w.resolved, nil, nil, "wxid_demo_bot", "wxid_demo_owner")
	defer w2.setStopped()
	w2.v3213NoteImage(501, "vision", "重启后再看的回复")
	if got := recentContext("测试群A", w.cfg()); !strings.Contains(got, "[图片｜你此前看过这张图，当时回复：重启后再看的回复]") {
		t.Fatalf("context after restart note = %q", got)
	}
	// A trimmed history row no longer shows its note, even from a warm cache.
	db, _ := stateRead()
	if _, err := db.Exec("DELETE FROM group_messages WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if got := recentContext("测试群A", w.cfg()); strings.Contains(got, "重启后再看的回复") {
		t.Fatalf("trimmed row still annotated: %q", got)
	}
	// No history row for the image: nothing is stored.
	w.v3213NoteImage(999, "vision", "无行")
	if !strings.Contains(logs.String(), "local_id=999 source=vision stored=no reason=no-history-row") {
		t.Fatal("missing no-history-row log")
	}
}

func TestV3213NoNoteWithoutViewing(t *testing.T) {
	structured := map[string]any{"decision": "SILENT", "draft": "", "reason": "图：瞎猜的内容；不说话"}
	w, logs := imageMemoryHarness(t, true, map[string][]any{
		"proactive": {map[string]any{"text": "", "structured": structured}, map[string]any{"text": "", "structured": structured}},
	})
	if err := w.v3213SaveImageMarker("dbwxid:wxid_demo_alice", 501); err != nil {
		t.Fatal(err)
	}
	img := filepath.Join(t.TempDir(), "demo.jpg")
	os.WriteFile(img, []byte("\xff\xd8\xff\xe0demo-jpeg\xff\xd9"), 0o644)
	ref := &ImageRef{Sender: "wxid_demo_alice", Path: img, HasPath: true, LocalID: 501}
	// The bot refuses a media turn whose reply lacks image_viewed.
	if err := w.v39ProactiveDecideAndSend("提示词", ref, 3, nil, 1, 1, 0, ""); err == nil {
		t.Fatal("unviewed media turn accepted")
	}
	if strings.Contains(logs.String(), "[v3.213-image-note]") {
		t.Fatalf("note written for an unviewed image:\n%s", logs.String())
	}
	if strings.Contains(recentContext("测试群A", w.cfg()), "你此前看过") {
		t.Fatal("context shows a note for an unviewed image")
	}
}

func TestV3213HistoryBackfillRecordsImageRows(t *testing.T) {
	w, _ := imageMemoryHarness(t, true, nil)
	cfg := w.cfg()
	events := []*store.Event{
		{LocalID: 801, LocalType: 3, SenderUsername: "wxid_demo_alice", Timestamp: int64(pyrt.Now()) - 30},
		{LocalID: 802, LocalType: 1, SenderUsername: "wxid_demo_bob", Text: "补录的文字", Timestamp: int64(pyrt.Now()) - 20},
	}
	if _, err := backfillGroupHistoryEvents("测试群A", "20000000001@chatroom", events); err != nil {
		t.Fatal(err)
	}
	w.v3213NoteImage(801, "vision", "补录图片的回复")
	if got := recentContext("测试群A", cfg); !strings.Contains(got, "[图片｜你此前看过这张图，当时回复：补录图片的回复]") {
		t.Fatalf("context = %q", got)
	}
}

func TestV3213TextOnlyBackfillDoesNotSkipSchema(t *testing.T) {
	w, logs := imageMemoryHarness(t, true, nil)
	text := []*store.Event{{LocalID: 901, LocalType: 1, SenderUsername: "wxid_demo_bob", Text: "只有文字", Timestamp: int64(pyrt.Now()) - 10}}
	if _, err := backfillGroupHistoryEvents("测试群A", "20000000001@chatroom", text); err != nil {
		t.Fatal(err)
	}
	if v3213TableExists(t) {
		t.Fatal("text-only backfill created the notes table")
	}
	if err := w.v3213SaveImageMarker("dbwxid:wxid_demo_alice", 902); err != nil {
		t.Fatal(err)
	}
	w.v3213NoteImage(902, "vision", "首张图片的回复")
	if !strings.Contains(recentContext("测试群A", w.cfg()), "当时回复：首张图片的回复]") {
		t.Fatalf("note missing after text-only backfill:\n%s", logs.String())
	}
}

func TestV3213RoomRebindKeepsNotesApart(t *testing.T) {
	w, logs := imageMemoryHarness(t, true, nil)
	if err := w.v3213SaveImageMarker("dbwxid:wxid_demo_alice", 700); err != nil {
		t.Fatal(err)
	}
	// The same group name now bound to another chatroom: local id 700 there
	// is a different image and must not annotate the old room's row.
	other := *w.resolved
	other.ChatUsername = "20000000002@chatroom"
	w2 := NewGroupWorker(&other, nil, nil, "wxid_demo_bot", "wxid_demo_owner")
	defer w2.setStopped()
	w.v3213NoteImage(700, "vision", "原来那个群的图")
	w2.v3213NoteImage(700, "vision", "另一个群的图")
	if !strings.Contains(logs.String(), "local_id=700 source=vision stored=no reason=no-history-row") {
		t.Fatalf("note crossed rooms:\n%s", logs.String())
	}
	if got := recentContext("测试群A", w.cfg()); strings.Contains(got, "另一个群的图") || !strings.Contains(got, "原来那个群的图") {
		t.Fatalf("old room context = %q", got)
	}
	// Read as the rebound room, the old room's note is not shown.
	cfgB := pyrt.CopyMap(w.cfg())
	cfgB["chat_username"] = "20000000002@chatroom"
	if got := recentContext("测试群A", cfgB); strings.Contains(got, "原来那个群的图") {
		t.Fatalf("old room's note leaked into the rebound room: %q", got)
	}
}

func TestV3213RowFailureKeepsHistoryRow(t *testing.T) {
	w, logs := imageMemoryHarness(t, true, nil)
	// A conflicting object named like the table makes the mapping fail; the
	// history row must still be saved.
	db, _ := stateRead()
	if _, err := db.Exec("CREATE VIEW v3213_image_notes AS SELECT 1 AS x"); err != nil {
		t.Fatal(err)
	}
	if err := w.v3213SaveImageMarker("dbwxid:wxid_demo_alice", 501); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "local_id=501 row_recorded=no") {
		t.Fatalf("missing row_recorded=no:\n%s", logs.String())
	}
	if got := recentContext("测试群A", w.cfg()); !strings.HasSuffix(got, "] [图片]") || strings.Count(got, "[图片]") != 1 {
		t.Fatalf("history row lost or doubled: %q", got)
	}
	// History-only backfill retries the batch without image rows.
	events := []*store.Event{{LocalID: 601, LocalType: 3, SenderUsername: "wxid_demo_bob", Timestamp: int64(pyrt.Now()) - 5}}
	res, err := backfillGroupHistoryEvents("测试群A", "20000000001@chatroom", events)
	if err != nil || res.Inserted != 1 {
		t.Fatalf("backfill = %+v, %v", res, err)
	}
	if !strings.Contains(logs.String(), "backfill row_recorded=no") {
		t.Fatal("missing backfill row_recorded=no")
	}
}

func TestV3213UnavailableVisionReplyIsNotANote(t *testing.T) {
	w, logs := imageMemoryHarness(t, true, nil)
	if err := w.v3213SaveImageMarker("dbwxid:wxid_demo_alice", 501); err != nil {
		t.Fatal(err)
	}
	w.v3213NoteImage(501, "vision", "这张图我这边看不清，能再发一次原图吗")
	if !strings.Contains(logs.String(), "stored=no reason=unavailable-reply") {
		t.Fatalf("unavailable reply stored: %s", logs.String())
	}
	if strings.Contains(recentContext("测试群A", w.cfg()), "你此前看过") {
		t.Fatal("context shows an unavailable reply as a note")
	}
}

func TestV3213TitleResolvedGroupRendersNotes(t *testing.T) {
	w, _ := imageMemoryHarness(t, true, nil)
	if err := w.v3213SaveImageMarker("dbwxid:wxid_demo_alice", 501); err != nil {
		t.Fatal(err)
	}
	w.v3213NoteImage(501, "vision", "标题解析群的图")
	// A group resolved by its title keeps a config without chat_username;
	// the worker's resolved room is used instead.
	cfg := pyrt.CopyMap(w.cfg())
	delete(cfg, "chat_username")
	if got := recentContext("测试群A", cfg); !strings.Contains(got, "当时回复：标题解析群的图]") {
		t.Fatalf("context = %q", got)
	}
}
