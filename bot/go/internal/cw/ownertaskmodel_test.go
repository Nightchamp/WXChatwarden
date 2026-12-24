package cw

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type v3223Call struct {
	Function string `json:"function"`
	Model    string `json:"model"`
	DryRun   bool   `json:"dry_run"`
	Key      string `json:"-"`
}

// v3223Harness is owner settings in front of a gateway that knows "任务".
func v3223Harness(t *testing.T, enabled bool, probe string) (*OwnerSettings, *[]string, *[]v3223Call) {
	t.Helper()
	o, replies := v3217Harness(t, false)
	value := "0"
	if enabled {
		value = "1"
	}
	t.Setenv("CW_V3223_OWNER_TASK_MODEL", value)
	var calls []v3223Call
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/admin/models" {
			w.Write([]byte(`{"ok": true, "items": []}`))
			return
		}
		if r.Method == "GET" {
			w.Write([]byte(`{"ok": true, "models": {"聊天": "default", "任务": "demo/model-x@high"}}`))
			return
		}
		var c v3223Call
		json.NewDecoder(r.Body).Decode(&c)
		c.Key = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		calls = append(calls, c)
		if c.Function == "任务" && probe == "" { // a gateway without the function
			w.WriteHeader(v3223Refusal)
			return
		}
		result := probe
		if result == "" {
			result = v3223Passed
		}
		committed := "false"
		if !c.DryRun {
			committed = "true"
		}
		w.Write([]byte(`{"ok": true, "committed": ` + committed + `, "probe": ` + result + `}`))
	}))
	t.Cleanup(server.Close)
	keyPath := filepath.Join(t.TempDir(), "gateway.key")
	os.WriteFile(keyPath, []byte(strings.Repeat("k", 40)), 0o600)
	ownerKeyPath := filepath.Join(t.TempDir(), "owner-agent.key")
	os.WriteFile(ownerKeyPath, []byte(v3223OwnerKey), 0o600)
	oldAdmin, oldKey, oldOwnerKey := LLM_ADMIN_BASE, LLM_KEY_FILE, OWNER_KEY_FILE
	LLM_ADMIN_BASE, LLM_KEY_FILE, OWNER_KEY_FILE = server.URL, keyPath, ownerKeyPath
	t.Cleanup(func() { LLM_ADMIN_BASE, LLM_KEY_FILE, OWNER_KEY_FILE = oldAdmin, oldKey, oldOwnerKey })
	return o, replies, &calls
}

var v3223OwnerKey = strings.Repeat("o", 44)

// v3223Refusal is what a gateway without "任务" answers: it does not know the
// owner key on this route.
const v3223Refusal = 401

const v3223Passed = `{"ok": true, "seconds": 8.5}`

func TestV3223ChooseTaskModel(t *testing.T) {
	for _, name := range []string{"任务", "管理员任务"} {
		o, r, calls := v3223Harness(t, true, v3223Passed)
		o.Handle("/设置 模型 " + name + " demo/model-x@high")
		if got := v3217Last(r); !strings.Contains(got, "待确认：「任务」改用 demo/model-x@high") {
			t.Fatalf("%s: %q", name, got)
		}
		o.Handle("确认")
		if got := v3217Last(r); !strings.Contains(got, "「任务」已改用 demo/model-x@high") ||
			!strings.HasSuffix(got, "下一个管理员任务起生效") {
			t.Fatalf("%s: %q", name, got)
		}
		want := []v3223Call{{"任务", "demo/model-x@high", true, v3223OwnerKey}, {"任务", "demo/model-x@high", false, v3223OwnerKey}}
		if len(*calls) != 2 || (*calls)[0] != want[0] || (*calls)[1] != want[1] {
			t.Fatalf("%s: calls %+v", name, *calls)
		}
	}
}

func TestV3223FailedProbeChangesNothing(t *testing.T) {
	o, r, calls := v3223Harness(t, true, `{"ok": false, "reason": "command_not_run", "seconds": 3}`)
	o.Handle("/设置 模型 任务 demo/model-x")
	if got := v3217Last(r); !strings.Contains(got, "没有按要求执行命令。没有改动") {
		t.Fatalf("reply %q", got)
	}
	if len(*calls) != 1 || o.livePending() != nil {
		t.Fatalf("calls %+v", *calls)
	}
}

func TestV3223ShowAndReset(t *testing.T) {
	o, r, calls := v3223Harness(t, true, v3223Passed)
	o.Handle("/设置 模型")
	if got := v3217Last(r); !strings.Contains(got, "\n任务：demo/model-x@high") {
		t.Fatalf("policy %q", got)
	}
	o.Handle("/设置 帮助")
	if got := v3217Last(r); !strings.Contains(got, "记忆 人设 任务（任务=管理员任务）\n") {
		t.Fatalf("help %q", got)
	}
	o.Handle("/设置 模型 任务 默认")
	o.Handle("确认")
	if len(*calls) != 1 || (*calls)[0] != (v3223Call{"任务", "default", false, v3223OwnerKey}) {
		t.Fatalf("calls %+v", *calls)
	}
	if got := osModelFunctions([]string{"全部"}); len(got) != len(MODEL_FUNCTIONS)+1 || osFunctionsLabel(got) != "所有功能" {
		t.Fatalf("all functions %v", got)
	}
}

func TestV3223OtherFunctionsKeepTheGatewayKey(t *testing.T) {
	o, _, calls := v3223Harness(t, true, v3223Passed)
	o.Handle("/设置 模型 聊天、任务 demo/model-x")
	if len(*calls) != 2 || (*calls)[0].Key == v3223OwnerKey || (*calls)[1].Key != v3223OwnerKey {
		t.Fatalf("calls %+v", *calls)
	}
}

func TestV3223OldGatewayPartialReset(t *testing.T) {
	o, r, calls := v3223Harness(t, true, "")
	o.Handle("/设置 模型 全部 默认")
	o.Handle("确认")
	if got := v3217Last(r); !strings.HasPrefix(got, "「聊天、搜索、") || !strings.Contains(got, "」已恢复默认模型；「任务」没有成功") {
		t.Fatalf("partial reset %q", got)
	}
	if len(*calls) != len(MODEL_FUNCTIONS)+1 {
		t.Fatalf("calls %+v", *calls)
	}
	o.Handle("/设置 模型 任务 默认")
	o.Handle("确认")
	if got := v3217Last(r); got != "执行失败，配置没有改动" {
		t.Fatalf("single reset %q", got)
	}
}

func TestV3223OldGatewayPartialSet(t *testing.T) {
	o, r, _ := v3223Harness(t, true, "")
	o.askModelSet("测试", osModelSet{[]string{"聊天", "任务"}, "demo/model-x", false})
	o.Handle("确认")
	if got := v3217Last(r); !strings.HasPrefix(got, "「聊天」已改用 demo/model-x") || !strings.Contains(got, "「任务」没有成功") {
		t.Fatalf("partial set %q", got)
	}
}

// A test result must not take the place of an operation that already waits:
// the owner's "确认" belongs to the operation they were shown.
func TestV3223BackgroundTestKeepsAWaitingOperation(t *testing.T) {
	o, r, calls := v3223Harness(t, true, v3223Passed)
	now := 100.0
	o.clock = func() float64 { return now }
	var finish func()
	o.async = func(f func()) { finish = f }
	o.Handle("/设置 模型 任务 demo/model-x")
	o.Handle("/设置 模型 聊天 默认")
	waiting := o.livePending()
	finish()
	if o.livePending() != waiting || !strings.Contains(v3217Last(r), "还有别的操作待确认，这次没有改动") {
		t.Fatalf("waiting operation replaced: %q", v3217Last(r))
	}
	o.Handle("确认")
	if last := (*calls)[len(*calls)-1]; last.Function != "聊天" || last.Model != "default" {
		t.Fatalf("confirmed %+v", last)
	}
	// An expired operation does not block the result.
	o.Handle("/设置 模型 任务 demo/model-x")
	o.Handle("/设置 模型 聊天 默认")
	now += OS_CONFIRM_TTL + 1
	finish()
	if p := o.livePending(); p == nil || p.kind != "model_set" {
		t.Fatalf("pending %+v", p)
	}
}

// The last prompt sent must belong to the operation that waits, even when a
// background result and a command arrive together.
func TestV3223LastPromptMatchesWaitingOperation(t *testing.T) {
	o, _, _ := v3223Harness(t, true, v3223Passed)
	entered, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var sent []string
	o.send = func(s string) {
		if strings.Contains(s, "后台结果") {
			close(entered)
			<-release // the background prompt is slow to go out
		}
		mu.Lock()
		sent = append(sent, s)
		mu.Unlock()
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		o.askModelSet("后台结果", osModelSet{[]string{"任务"}, "demo/model-x", true})
	}()
	<-entered
	go func() {
		defer wg.Done()
		o.setPending(osModelIdentity, "model_default", "前台操作", nil, []string{"聊天"}, "", "")
	}()
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if p := o.livePending(); p == nil || !strings.Contains(sent[len(sent)-1], p.summary) {
		t.Fatalf("last prompt %q, waiting %+v", sent, p)
	}
}

// A model test that finishes while a natural-language batch runs still waits
// for the owner's own confirmation, and the batch step still applies.
func TestV3223BackgroundTestIsNotConfirmedByABatch(t *testing.T) {
	o, r, calls := v3223Harness(t, true, v3223Passed)
	var finish func()
	o.async = func(f func()) { finish = f }
	o.Handle("/设置 模型 任务 demo/model-x")
	o.nlAuto.Store(true)
	finish()
	if p := o.livePending(); p == nil || p.kind != "model_set" || len(*calls) != 1 {
		t.Fatalf("test result was confirmed by the batch: %+v", *calls)
	}
	if got := v3217Last(r); !strings.Contains(got, "待确认：「任务」") {
		t.Fatalf("reply %q", got)
	}
	o.setPending(osModelIdentity, "model_default", "「聊天」恢复默认模型", nil, []string{"聊天"}, "", "")
	o.nlAuto.Store(false)
	if last := (*calls)[len(*calls)-1]; len(*calls) != 2 || last.Function != "聊天" || last.Model != "default" {
		t.Fatalf("batch step %+v", *calls)
	}
	o.Handle("确认")
	if last := (*calls)[len(*calls)-1]; len(*calls) != 3 || last.Function != "任务" || last.DryRun {
		t.Fatalf("own confirmation %+v", *calls)
	}
}

func TestV3223NaturalLanguageShape(t *testing.T) {
	_, _, _ = v3223Harness(t, true, v3223Passed)
	shapes, problem := osNLValidate([]string{"/设置 模型 管理员任务 demo/model-x@high"})
	if problem != "" || len(shapes) != 1 || shapes[0].readOnly {
		t.Fatalf("shapes %+v problem %q", shapes, problem)
	}
}

func TestV3223OffIsUnchanged(t *testing.T) {
	o, r, _ := v3223Harness(t, false, v3223Passed)
	if osIsStructured(osTokens("/设置 模型 任务 demo/model-x")) || osModelFunctions([]string{"管理员任务"}) != nil {
		t.Fatal("task function parsed with the setting off")
	}
	if ownerSettingsHelp() != OWNER_SETTINGS_HELP {
		t.Fatal("help changed with the setting off")
	}
	o.Handle("/设置 模型")
	if got := v3217Last(r); strings.Contains(got, "任务") {
		t.Fatalf("policy %q", got)
	}
	if got := osModelFunctions([]string{"全部"}); len(got) != len(MODEL_FUNCTIONS) {
		t.Fatalf("all functions %v", got)
	}
}

func TestV3223UnavailableModelNotice(t *testing.T) {
	t.Setenv("CW_V3223_OWNER_TASK_MODEL", "1")
	got := ojFailureText("owner-abcdef123456", map[string]any{"error": "model_unavailable"})
	if !strings.Contains(got, "#123456 没有开始执行") || !strings.Contains(got, "/设置 模型 任务 默认") ||
		strings.Contains(got, "可能产生效果") {
		t.Fatalf("notice %q", got)
	}
	got = ojFailureText("owner-abcdef123456", map[string]any{"error": "model_policy_unreadable"})
	if !strings.Contains(got, "没有开始执行：网关读不到") || strings.Contains(got, "可能产生效果") {
		t.Fatalf("unreadable notice %q", got)
	}
	t.Setenv("CW_V3223_OWNER_TASK_MODEL", "0")
	got = ojFailureText("owner-abcdef123456", map[string]any{"error": "model_unavailable"})
	if !strings.Contains(got, "没有开始执行") || strings.Contains(got, "/设置") {
		t.Fatalf("notice with the setting off %q", got)
	}
}
