package cw

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type v3224Call struct {
	Provider string `json:"provider"`
	DryRun   bool   `json:"dry_run"`
}

type v3224Gateway struct {
	current string
	probe   string
	status  int
	lose    bool // save the choice, then answer 502
	down    bool // after a POST, answer nothing more
	calls   []v3224Call
}

// v3224Harness is owner settings in front of a gateway with one made-up
// search service.
func v3224Harness(t *testing.T, value string) (*OwnerSettings, *[]string, *v3224Gateway) {
	t.Helper()
	o, replies := v3217Harness(t, false)
	t.Setenv("CW_V3224_SEARCH_PROVIDER", value)
	g := &v3224Gateway{current: "default", probe: `{"ok": true, "seconds": 9.5}`, status: 200}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/admin/search-policy" || g.status != 200 {
			w.WriteHeader(max(g.status, 404))
			return
		}
		committed := false
		if r.Method == "POST" {
			var c v3224Call
			json.NewDecoder(r.Body).Decode(&c)
			g.calls = append(g.calls, c)
			if committed = !c.DryRun && (c.Provider == "default" || strings.Contains(g.probe, "true")); committed {
				g.current = c.Provider
			}
		}
		if r.Method == "POST" && !g.calls[len(g.calls)-1].DryRun && (g.lose || g.down) {
			if g.down {
				g.status = 502
			}
			w.WriteHeader(502)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"ok": true, "provider": g.current, "committed": committed, "probe": json.RawMessage(g.probe),
			"note": "作用于\n聊天",
			"providers": []any{map[string]any{"id": "default", "label": "自带搜索"},
				map[string]any{"id": "demo-search", "label": "示例搜索"}, map[string]any{"id": "坏 id"}, 5},
		})
	}))
	t.Cleanup(server.Close)
	keyPath := filepath.Join(t.TempDir(), "gateway.key")
	os.WriteFile(keyPath, []byte(strings.Repeat("k", 40)), 0o600)
	oldAdmin, oldKey := LLM_ADMIN_BASE, LLM_KEY_FILE
	LLM_ADMIN_BASE, LLM_KEY_FILE = server.URL, keyPath
	t.Cleanup(func() { LLM_ADMIN_BASE, LLM_KEY_FILE = oldAdmin, oldKey })
	return o, replies, g
}

func TestV3224ShowChooseAndReset(t *testing.T) {
	o, r, g := v3224Harness(t, "1")
	o.Handle("/设置 搜索")
	if got, want := v3217Last(r), "联网搜索（全局）：自带搜索\n可选：\n- 默认（自带搜索）\n- demo-search（示例搜索）\n"+
		"作用于 聊天\n切换：/设置 搜索 <名称>|默认"; got != want {
		t.Fatalf("state %q", got)
	}
	o.Handle("/设置 搜索 Demo-Search")
	if got := v3217Last(r); !strings.Contains(got, "待确认：联网搜索改用 示例搜索（实测通过，用时 9.5 秒）") {
		t.Fatalf("probe %q", got)
	}
	if g.current != "default" {
		t.Fatal("changed before the confirmation")
	}
	o.Handle("确认")
	if got := v3217Last(r); got != "联网搜索已改用 示例搜索，新对话立即生效" || g.current != "demo-search" {
		t.Fatalf("commit %q", got)
	}
	o.Handle("/设置 搜索 demo-search")
	if got := v3217Last(r); !strings.Contains(got, "现在用的就是 示例搜索") {
		t.Fatalf("same %q", got)
	}
	o.Handle("/设置 搜索 默认")
	o.Handle("确认")
	if got := v3217Last(r); !strings.Contains(got, "已改用 自带搜索") || g.current != "default" {
		t.Fatalf("reset %q", got)
	}
	want := []v3224Call{{"demo-search", true}, {"demo-search", false}, {"default", false}}
	if len(g.calls) != 3 || g.calls[0] != want[0] || g.calls[1] != want[1] || g.calls[2] != want[2] {
		t.Fatalf("calls %+v", g.calls)
	}
}

func TestV3224Refusals(t *testing.T) {
	o, r, g := v3224Harness(t, "1")
	o.Handle("/设置 搜索 other")
	if got := v3217Last(r); !strings.HasPrefix(got, "没有这个搜索服务。") || len(g.calls) != 0 {
		t.Fatalf("unknown %q", got)
	}
	for reason, text := range map[string]string{
		"search_failed": "搜索服务调用失败", "capability_check_failed": "没有用它搜到结果", "timeout": "超时（模型 demo/x）",
		"no_results": "没有可用的结果",
	} {
		g.probe = `{"ok": false, "reason": "` + reason + `", "model": "demo/x"}`
		o.Handle("/设置 搜索 demo-search")
		if got := v3217Last(r); !strings.Contains(got, text) || !strings.HasSuffix(got, "。没有改动") || o.livePending() != nil {
			t.Fatalf("%s: %q", reason, got)
		}
	}
	// The test before the commit can fail as well.
	g.probe = `{"ok": true, "seconds": 1}`
	o.Handle("/设置 搜索 demo-search")
	g.probe = `{"ok": false, "reason": "search_failed"}`
	o.Handle("确认")
	if got := v3217Last(r); !strings.Contains(got, "复核没通过") || g.current != "default" {
		t.Fatalf("recheck %q", got)
	}
	g.status = 404 // a gateway without the route
	o.Handle("/设置 搜索 demo-search")
	if got := v3217Last(r); got != v3224Unavailable {
		t.Fatalf("old gateway %q", got)
	}
}

// The reply after a lost answer says only what the gateway reports.
func TestV3224UnclearCommit(t *testing.T) {
	o, r, g := v3224Harness(t, "1")
	g.lose = true
	o.Handle("/设置 搜索 demo-search")
	o.Handle("确认")
	if got := v3217Last(r); !strings.HasPrefix(got, "联网搜索已改用 示例搜索") {
		t.Fatalf("saved, answer lost: %q", got)
	}
	o, r, g = v3224Harness(t, "1")
	o.Handle("/设置 搜索 demo-search")
	g.lose, g.probe = true, `{"ok": false}`
	o.Handle("确认")
	if got := v3217Last(r); !strings.Contains(got, "目前还没有切换") {
		t.Fatalf("not saved: %q", got)
	}
	o, r, g = v3224Harness(t, "1")
	g.down = true
	o.Handle("/设置 搜索 demo-search")
	o.Handle("确认")
	if got := v3217Last(r); !strings.Contains(got, "不确定有没有切换") {
		t.Fatalf("gateway gone: %q", got)
	}
}

func TestV3224ManyServices(t *testing.T) {
	var items []any
	for n := range 30 {
		items = append(items, map[string]any{"id": fmt.Sprintf("demo-%d", n)})
	}
	s, err := parseSearchState(map[string]any{"provider": "demo-0", "providers": items})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.find("demo-29"); !ok || !strings.Contains(s.text(), "……共 30 个") || strings.Contains(s.text(), "demo-20") {
		t.Fatalf("text %q", s.text())
	}
}

func TestV3224BackgroundTestKeepsAWaitingOperation(t *testing.T) {
	o, r, g := v3224Harness(t, "1")
	var finish func()
	o.async = func(f func()) { finish = f }
	o.Handle("/设置 搜索 demo-search")
	o.Handle("/设置 1 总开关 关")
	waiting := o.livePending()
	if waiting == nil {
		t.Fatal("nothing waits")
	}
	finish()
	if o.livePending() != waiting || !strings.Contains(v3217Last(r), "还有别的操作待确认，这次没有改动") || g.current != "default" {
		t.Fatalf("waiting operation replaced: %q", v3217Last(r))
	}
}

func TestV3224Parsing(t *testing.T) {
	v3224Harness(t, "1")
	for text, structured := range map[string]bool{
		"/设置 搜索": true, "/设置 搜索 默认": true, "/设置 搜索 demo": true,
		"/设置 搜索 改成 demo": false, "/设置 搜索 换一个": false,
	} {
		if osIsStructured(osTokens(text)) != structured {
			t.Fatalf("%s", text)
		}
	}
	shapes, problem := osNLValidate([]string{"/设置 搜索", "/设置 搜索 demo"})
	if problem != "" || !shapes[0].readOnly || shapes[1].readOnly {
		t.Fatalf("shapes %+v %q", shapes, problem)
	}
	if help := v3224Help(OWNER_SETTINGS_HELP); !strings.Contains(help, v3224HelpLines+v3224HelpAnchor) {
		t.Fatal("help lines missing")
	}
}

func TestV3224OffIsUnchanged(t *testing.T) {
	o, r, g := v3224Harness(t, "0")
	if osIsStructured(osTokens("/设置 搜索")) || osIsStructured(osTokens("/设置 搜索 默认")) {
		t.Fatal("parsed with the setting off")
	}
	if v3224Help(OWNER_SETTINGS_HELP) != OWNER_SETTINGS_HELP {
		t.Fatal("help changed with the setting off")
	}
	if err := o.dispatch([]string{"搜索"}, "/设置 搜索"); err != nil || !strings.HasPrefix(v3217Last(r), "没有这个群号") || len(g.calls) != 0 {
		t.Fatalf("dispatch %v %q", err, v3217Last(r))
	}
}
