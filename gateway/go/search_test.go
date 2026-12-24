package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// searchStub is a made-up search service and a scripted model.
type searchStub struct {
	*testing.T
	handler  http.Handler
	m        *manager
	state    string
	requests []*http.Request
	bodies   []string
	models   []map[string]any
	status   int
	answer   string
	delay    time.Duration
	model    func(turn int, request map[string]any) string
}

const demoAnswer = `{"data": {"items": [
 {"title": "示例页", "link": {"href": "https://example.com/a"}, "text": "示例摘要"},
 {"title": 5, "text": "只有摘要"}, {}, "bad"]}}`

const demoFields = `"results": "data.items", "fields": {"url": "link.href", "snippet": "text"}`

func toolCall(arguments string) string {
	call, _ := json.Marshal(arguments)
	return `{"content": null, "signature": "kept", "tool_calls": [{"id": "c1", "type": "function",
		"function": {"name": "web_search", "arguments": ` + string(call) + `}}]}`
}

func searchOnce(turn int, _ map[string]any) string {
	if turn == 1 {
		return toolCall(`{"query": " 示例  问题 "}`)
	}
	return `{"content": "示例答案"}`
}

func newSearchStub(t *testing.T, config, initial string) *searchStub {
	t.Helper()
	s := &searchStub{T: t, status: 200, answer: demoAnswer, model: searchOnce}
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.requests, s.bodies = append(s.requests, r), append(s.bodies, string(body))
		select {
		case <-time.After(s.delay):
		case <-r.Context().Done():
			return
		}
		if s.status == 302 {
			w.Header().Set("Location", "/elsewhere")
		}
		w.WriteHeader(s.status)
		io.WriteString(w, s.answer)
	}))
	t.Cleanup(service.Close)
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		json.NewDecoder(r.Body).Decode(&request)
		s.models = append(s.models, request)
		fmt.Fprintf(w, `{"choices": [{"message": %s}]}`, s.model(len(s.models), request))
	}))
	t.Cleanup(llm.Close)
	t.Setenv("DEMO_SEARCH_KEY", "synthetic-search-key")
	dir := t.TempDir()
	path := filepath.Join(dir, "search.json")
	s.state = filepath.Join(dir, "search-provider")
	config = strings.ReplaceAll(config, "SERVICE", service.URL)
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	found, err := newSearcher(path, s.state, initial)
	if err != nil {
		t.Fatal(err)
	}
	s.m = newManager(&chatBackend{url: llm.URL, models: map[string]string{"default": "demo"}, client: llm.Client()}, 3)
	s.m.search = found
	s.handler = nativeHandler(s.m, "key")
	return s
}

func (s *searchStub) call(method, path, body string) (int, map[string]any) {
	s.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer key")
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, r)
	var result map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		s.Fatal(err)
	}
	return w.Code, result
}

func (s *searchStub) ask(kind, id string) map[string]any {
	s.Helper()
	status, result := s.call("POST", "/v1/execute",
		`{"task_kind": "`+kind+`", "request_id": "`+id+`", "session_key": "demo", "prompt": "示例问题"}`)
	if status != 200 {
		s.Fatalf("%s: %d %v", id, status, result)
	}
	return result
}

const postConfig = `{"providers": {"demo": {"label": "示例搜索", "url": "SERVICE/search",
 "headers": {"X-Key": "${DEMO_SEARCH_KEY}"},
 "body": {"q": "{query}", "nested": [{"text": "find {query}"}, 3], "key": "${DEMO_SEARCH_KEY}"}, ` + demoFields + `}}}`

func TestSearchPostProvider(t *testing.T) {
	s := newSearchStub(t, postConfig, "demo")
	result := s.ask("formal", "a")
	if result["text"] != "示例答案" || result["web_used"] != true || result["tool_count"] != 1.0 {
		t.Fatalf("result %v", result)
	}
	if s.requests[0].Method != "POST" || s.requests[0].Header.Get("X-Key") != "synthetic-search-key" {
		t.Fatalf("request %v", s.requests[0].Header)
	}
	if want := `{"key":"synthetic-search-key","nested":[{"text":"find 示例 问题"},3],"q":"示例 问题"}`; s.bodies[0] != want {
		t.Fatalf("body %s", s.bodies[0])
	}
	first, second := s.models[0], s.models[1]
	system := first["messages"].([]any)[0].(map[string]any)["content"].(string)
	if strings.Contains(system, "no web access") || !strings.Contains(system, "web_search") || first["tools"] == nil {
		t.Fatalf("first request %v", first)
	}
	history := second["messages"].([]any)
	assistant, tool := history[2].(map[string]any), history[3].(map[string]any)
	if assistant["signature"] != "kept" || assistant["role"] != "assistant" {
		t.Fatalf("assistant %v", assistant)
	}
	want := "Title: 示例页\nURL: https://example.com/a\n示例摘要\n\n只有摘要\n\nbad"
	if tool["tool_call_id"] != "c1" || tool["content"] != want {
		t.Fatalf("tool %q", tool["content"])
	}
	// The session keeps the question and the answer, not the search.
	s.model = func(int, map[string]any) string { return `{"content": "好"}` }
	if s.ask("formal", "b"); len(s.models[2]["messages"].([]any)) != 4 {
		t.Fatalf("history %v", s.models[2]["messages"])
	}
}

func TestSearchGetProvider(t *testing.T) {
	s := newSearchStub(t, `{"providers": {"demo": {"url": "SERVICE/s?lang=zh", "method": "get",
		"params": {"q": "{query}", "key": "${DEMO_SEARCH_KEY}"}, `+demoFields+`}}}`, "demo")
	s.ask("search", "a")
	query := s.requests[0].URL.Query()
	if s.requests[0].Method != "GET" || query.Get("q") != "示例 问题" || query.Get("lang") != "zh" ||
		query.Get("key") != "synthetic-search-key" || s.bodies[0] != "" {
		t.Fatalf("request %v body %q", s.requests[0].URL, s.bodies[0])
	}
}

// A stateless MCP server is one more JSON API.
func TestSearchMCPServerAsProvider(t *testing.T) {
	s := newSearchStub(t, `{"providers": {"demo": {"url": "SERVICE/mcp",
		"headers": {"Accept": "application/json, text/event-stream"},
		"body": {"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": {"name": "search", "arguments": {"query": "{query}"}}},
		"error": "result.isError", "results": "result.content", "fields": {"snippet": "text"}}}}`, "demo")
	s.answer = `{"result": {"isError": true, "content": [{"type": "text", "text": "synthetic quota message"}]}}`
	if s.ask("search", "error"); strings.Contains(fmt.Sprint(s.models[1]), "quota message") {
		t.Fatal("an error message was given to the model as a result")
	}
	s.models = nil
	if probe := s.m.probeSearch(t.Context(), "demo"); probe["reason"] != "search_failed" {
		t.Fatalf("probe %v", probe)
	}
	s.models = nil
	s.answer = `{"result": {"content": [{"type": "text", "text": "示例结果"}]}}`
	s.ask("search", "a")
	if got := s.models[1]["messages"].([]any)[3].(map[string]any)["content"]; got != "示例结果" {
		t.Fatalf("tool %q", got)
	}
}

func TestSearchLimitsAndFailures(t *testing.T) {
	s := newSearchStub(t, postConfig, "demo")
	s.model = func(turn int, request map[string]any) string {
		if request["tool_choice"] == "none" {
			return `{"content": "够了"}`
		}
		return toolCall(`{"query": "x"}`)
	}
	if result := s.ask("search", "limit"); result["text"] != "够了" || len(s.requests) != profiles["search"].searches {
		t.Fatalf("%v after %d searches", result, len(s.requests))
	}
	for id, broken := range map[string]func(){
		"status":   func() { s.status = 500 },
		"redirect": func() { s.status = 302 },
		"json":     func() { s.status, s.answer = 200, "nope" },
		"path":     func() { s.answer = `{"data": {"items": {"a": 1}}}` },
		"args":     func() { s.answer = demoAnswer },
	} {
		broken()
		s.models, s.requests = nil, nil
		s.model = searchOnce
		if id == "args" {
			s.model = func(turn int, _ map[string]any) string {
				if turn == 1 {
					return toolCall("[]")
				}
				return `{"content": "示例答案"}`
			}
		}
		result := s.ask("search", id)
		if result["web_used"] != false || result["text"] != "示例答案" {
			t.Fatalf("%s: %v", id, result)
		}
		if id == "redirect" && len(s.requests) != 1 {
			t.Fatal("the key followed a redirect")
		}
	}
	s.status, s.answer = 200, `{"data": {"items": []}}`
	s.models, s.model = nil, searchOnce
	if s.ask("search", "empty"); s.models[1]["messages"].([]any)[3].(map[string]any)["content"] != "No results." {
		t.Fatalf("empty list %v", s.models[1])
	}
}

// Slow searches must not use up the time the model needs to answer.
func TestSearchLeavesTimeForTheAnswer(t *testing.T) {
	s := newSearchStub(t, postConfig, "demo")
	s.delay = 5 * time.Second
	s.model = func(turn int, request map[string]any) string {
		if request["tool_choice"] == "none" {
			return `{"content": "没有查到"}`
		}
		four := strings.Repeat(`{"id": "c", "function": {"name": "web_search", "arguments": "{\"query\": \"x\"}"}},`, 4)
		return `{"tool_calls": [` + strings.TrimSuffix(four, ",") + `]}`
	}
	p := profiles["search"]
	p.timeout = 900 * time.Millisecond
	var use webUse
	text, failure := s.m.answerWithSearch(t.Context(), p, s.m.search.providers["demo"], nil, "x", "default", &use)
	if failure != nil || text != "没有查到" || use.calls != 1 || use.succeeded != 0 {
		t.Fatalf("%q %v %+v", text, failure, use)
	}
}

func TestSearchPolicyRoute(t *testing.T) {
	s := newSearchStub(t, postConfig, "")
	_, got := s.call("GET", searchPolicyRoute, "")
	if got["provider"] != "default" || len(got["providers"].([]any)) != 2 {
		t.Fatalf("state %v", got)
	}
	s.model = func(int, map[string]any) string { return `{"content": "好"}` }
	if s.ask("search", "off"); s.models[0]["tools"] != nil {
		t.Fatal("tools offered without a provider")
	}
	for _, bad := range []string{`{}`, `{"provider": "other"}`, `{"provider": "demo", "x": 1}`, `[]`, `{"provider": 1}`,
		`{"provider": "default", "dry_run": null}`, `{"provider": "default", "dry_run": 0}`,
		`{"provider": "default"} {}`, `{"provider": "default"}` + strings.Repeat(" ", 4096)} {
		if status, _ := s.call("POST", searchPolicyRoute, bad); status != 400 {
			t.Fatalf("%s: %d", bad, status)
		}
	}
	if _, err := os.Stat(s.state); !os.IsNotExist(err) {
		t.Fatal("an invalid request saved a choice")
	}
	post := func(body string) (any, any, any) {
		s.models = nil
		status, r := s.call("POST", searchPolicyRoute, body)
		if status != 200 {
			t.Fatalf("%s: %d", body, status)
		}
		probe, _ := r["probe"].(map[string]any)
		return r["committed"], r["provider"], probe["reason"]
	}
	if c, p, reason := post(`{"provider": "demo"}`); c != false || p != "default" || reason != "capability_check_failed" {
		t.Fatal("a model that never searched passed", c, p, reason)
	}
	s.model, s.status = searchOnce, 500
	if c, p, reason := post(`{"provider": "demo"}`); c != false || p != "default" || reason != "search_failed" {
		t.Fatal("a broken service passed", c, p, reason)
	}
	s.status, s.answer = 200, `{"data": {"items": [{"name": "fields that do not match"}]}}`
	if c, p, reason := post(`{"provider": "demo"}`); c != false || p != "default" || reason != "no_results" {
		t.Fatal("a wrong mapping passed", c, p, reason)
	}
	s.answer = demoAnswer
	if c, p, reason := post(`{"provider": "demo", "dry_run": true}`); c != false || p != "default" || reason != nil {
		t.Fatal("dry run", c, p, reason)
	}
	if c, p, _ := post(`{"provider": "demo"}`); c != true || p != "demo" || s.m.health()["search_provider"] != "demo" {
		t.Fatal("commit", c, p)
	}
	if saved, _ := os.ReadFile(s.state); string(saved) != "demo\n" {
		t.Fatalf("saved %q", saved)
	}
	if c, p, _ := post(`{"provider": "default"}`); c != true || p != "default" || len(s.models) != 0 {
		t.Fatal("reset", c, p)
	}
	s.m.search.state = filepath.Join(t.TempDir(), "gone", "x")
	if status, _ := s.call("POST", searchPolicyRoute, `{"provider": "default"}`); status != 503 {
		t.Fatalf("unwritable state: %d", status)
	}
	r := httptest.NewRequest("GET", searchPolicyRoute, nil)
	w := httptest.NewRecorder()
	if s.handler.ServeHTTP(w, r); w.Code != 401 {
		t.Fatalf("no key: %d", w.Code)
	}
	s.m.search = nil
	if status, _ := s.call("GET", searchPolicyRoute, ""); status != 404 {
		t.Fatalf("without a config: %d", status)
	}
}

func TestSearchConfig(t *testing.T) {
	dir := t.TempDir()
	path, state := filepath.Join(dir, "c"), filepath.Join(dir, "s")
	load := func(config, initial string) (*searcher, error) {
		os.WriteFile(path, []byte(config), 0o600)
		return newSearcher(path, state, initial)
	}
	t.Setenv("DEMO_EMPTY", "")
	good := `{"providers": {"demo": {"url": "https://example.com/", "body": {"q": "{query}"}}}}`
	for _, bad := range []string{
		``, `{}`, `{"providers": {"default": {"url": "https://example.com/", "body": "{query}"}}}`,
		`{"providers": {"Demo": {"url": "https://example.com/", "body": "{query}"}}}`,
		`{"providers": {"demo": null}}`, `{"providers": {"demo": {"url": "file:///x", "body": "{query}"}}}`,
		`{"providers": {"demo": {"url": "https://example.com/", "body": "q"}}}`,
		`{"providers": {"demo": {"url": "https://example.com/", "method": "PUT", "body": "{query}"}}}`,
		`{"providers": {"demo": {"url": "https://example.com/", "method": "GET", "body": "{query}"}}}`,
		`{"providers": {"demo": {"url": "https://example.com/", "bodyy": "{query}"}}}`,
		`{"providers": {"demo": {"url": "https://example.com/", "body": "{query}", "headers": {"K": "${DEMO_EMPTY}"}}}}`,
	} {
		if _, err := load(bad, ""); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	if _, err := load(good, "other"); err == nil {
		t.Fatal("accepted an unknown first provider")
	}
	s, err := load(good, "demo")
	if err != nil || s.current() != "demo" {
		t.Fatalf("%v", err)
	}
	if err := s.choose(noSearch); err != nil {
		t.Fatal(err)
	}
	if s, _ = load(good, "demo"); s.current() != noSearch { // the saved choice wins
		t.Fatal("choice lost at restart")
	}
	os.WriteFile(state, []byte("removed\n"), 0o600)
	if s, _ = load(good, "demo"); s.current() != noSearch {
		t.Fatal("a removed provider is still chosen")
	}
}

func TestSearchPromptReplacesTheNoWebRule(t *testing.T) {
	for kind, p := range profiles {
		if (p.searches != 0) != strings.Contains(p.system, noWebPrompt) {
			t.Fatalf("%s: searches=%d", kind, p.searches)
		}
	}
	if searchTimeout >= profiles["search"].timeout || searchTimeout < time.Second {
		t.Fatal("search timeout")
	}
}
