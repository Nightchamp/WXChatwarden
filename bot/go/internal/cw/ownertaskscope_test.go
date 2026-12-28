package cw

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// v3226Harness is a gateway that answers owner_intent with task and records
// the prompts.
func v3226Harness(t *testing.T, enabled string, task bool) *[]string {
	t.Helper()
	oqSetup(t)
	oldDB := DB_FILE
	DB_FILE = filepath.Join(t.TempDir(), "bot.sqlite3")
	resetStateDB()
	t.Cleanup(func() { DB_FILE = oldDB; resetStateDB() })
	t.Setenv("CW_V3226_OWNER_TASK_OPS_ONLY", enabled)
	prompts := &[]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if body["task_kind"] != "owner_intent" {
			t.Errorf("unexpected task kind %v", body["task_kind"])
		}
		prompt, _ := body["prompt"].(string)
		*prompts = append(*prompts, prompt)
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "request_id": body["request_id"], "task_kind": "owner_intent",
			"session_turn": 1, "text": "", "structured": map[string]any{"task": task}})
	}))
	t.Cleanup(server.Close)
	key := filepath.Join(t.TempDir(), "gateway.key")
	os.WriteFile(key, []byte(strings.Repeat("k", 40)), 0o600)
	oldEndpoint, oldKey, oldServer := LLM_ENDPOINT, LLM_KEY_FILE, SERVER_NAME
	LLM_ENDPOINT, LLM_KEY_FILE, SERVER_NAME = server.URL, key, ""
	t.Cleanup(func() { LLM_ENDPOINT, LLM_KEY_FILE, SERVER_NAME = oldEndpoint, oldKey, oldServer })
	return prompts
}

func v3226Route(text string) bool {
	task, _ := ownerTaskRoute(oqOwnerEvent(text, 1), text, "测试群A", false)
	return task
}

func TestV3226OpsOnlyPrompt(t *testing.T) {
	prompts := v3226Harness(t, "1", false)
	if v3226Route("@机器人 讲一下示例事件的来龙去脉") {
		t.Fatal("a chat verdict started a task")
	}
	if len(*prompts) != 1 {
		t.Fatalf("%d judgements", len(*prompts))
	}
	prompt := (*prompts)[0]
	for _, want := range []string{
		"needs the owner's own machines, accounts or files",
		"Anything that public information can answer is ordinary chat (task=false)",
		"'讲一下这件事的来龙去脉' => false", "'北京天气' => false", "'画一张小狗的图' => false",
		"'查一下服务器的服务状态' => true", "when uncertain, task=false. Examples:",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if strings.Contains(prompt, "external research") {
		t.Error("research still counts as a task")
	}
	if !strings.HasSuffix(prompt, "\n[RECENT OWNER/BOT DATA]\n(none)\n[CURRENT MESSAGE]\n@机器人 讲一下示例事件的来龙去脉") {
		t.Errorf("message block: %q", prompt)
	}
}

// An earlier request stays in the context block; only the new message is judged.
func TestV3226RecentContext(t *testing.T) {
	prompts := v3226Harness(t, "1", false)
	for _, row := range [][2]string{
		{"dbwxid:wxid_demo_owner", "@机器人 执行任务：上网调查一下示例事件"},
		{"bot", "管理员任务 #000000 已完成：示例结果"},
		{"dbwxid:wxid_demo_owner", "@机器人 那后来呢"},
	} {
		if err := saveMessage("测试群A", row[0], row[1]); err != nil {
			t.Fatal(err)
		}
	}
	v3226Route("@机器人 那后来呢")
	if len(*prompts) != 1 {
		t.Fatalf("%d judgements", len(*prompts))
	}
	want := "\n[RECENT OWNER/BOT DATA]\n- owner: @机器人 执行任务：上网调查一下示例事件\n" +
		"- bot: 管理员任务 #000000 已完成：示例结果\n[CURRENT MESSAGE]\n@机器人 那后来呢"
	if !strings.HasSuffix((*prompts)[0], want) {
		t.Errorf("message block: %q", (*prompts)[0])
	}
}

func TestV3226TaskVerdictAndPrefix(t *testing.T) {
	prompts := v3226Harness(t, "1", true)
	if !v3226Route("@机器人 看一下服务器的磁盘") {
		t.Fatal("a task verdict was dropped")
	}
	// The explicit prefix needs no judgement, whatever the request is.
	if !v3226Route("@机器人 执行任务：上网调查一下示例事件") || len(*prompts) != 1 {
		t.Fatalf("explicit prefix was judged (%d judgements)", len(*prompts))
	}
}

func TestV3226OffIsUnchanged(t *testing.T) {
	prompts := v3226Harness(t, "0", false)
	SERVER_NAME = "DEMO"
	v3226Route("@机器人 示例")
	if len(*prompts) != 1 {
		t.Fatalf("%d judgements", len(*prompts))
	}
	// The rest of the wording is pinned by the worker_edges recording.
	prompt := (*prompts)[0]
	if !strings.Contains(prompt, "or doing requested external research. A short follow-up") ||
		!strings.Contains(prompt, "'总结一下今晚的消息' => false; '查一下 DEMO 的服务状态' => true; '做一个") ||
		strings.Contains(prompt, "public information") {
		t.Errorf("prompt changed: %q", prompt)
	}
}
