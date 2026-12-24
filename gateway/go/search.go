package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Web search through any HTTP API that answers with JSON. A config file
// describes the request and where the results are; nothing here knows a
// particular service. Without CW_SEARCH_CONFIG the gateway has no web access.

const (
	noSearch          = "default" // the id that turns search off
	searchTimeout     = 15 * time.Second
	maxSearchBody     = 4 << 20
	maxSearchResults  = 8
	maxSnippetRunes   = 1000
	maxResultRunes    = 12000
	maxQueryRunes     = 400
	searchPolicyRoute = "/v1/admin/search-policy"
	searchProbePrompt = "请用网络搜索确认今天的日期，一句话回答。"
)

var (
	providerID = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)
	envInValue = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
)

type searchProvider struct {
	Label  string `json:"label"`
	URL    string `json:"url"`
	Method string `json:"method"` // GET or POST (default)
	// In headers, params and body, "${NAME}" is read from the environment once
	// at start; in params and body, "{query}" is the search text.
	Headers map[string]string `json:"headers"`
	Params  map[string]string `json:"params"`  // URL query
	Body    any               `json:"body"`    // JSON body
	Error   string            `json:"error"`   // dotted path that is set when the service reports an error
	Results string            `json:"results"` // dotted path to the list, "" for the whole answer
	Fields  struct {
		Title   string `json:"title"`
		URL     string `json:"url"`
		Snippet string `json:"snippet"`
	} `json:"fields"` // dotted paths inside one result
}

type searcher struct {
	client    *http.Client
	providers map[string]*searchProvider
	order     []string
	state     string // file that keeps the choice across restarts

	mu     sync.Mutex
	chosen string
}

// webUse counts the searches of one request: all calls, those the service
// answered, and those that gave the model at least one result.
type webUse struct{ calls, succeeded, found int }

func newSearcher(configPath, statePath, initial string) (*searcher, error) {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("read CW_SEARCH_CONFIG: %w", err)
	}
	var config struct {
		Providers map[string]*searchProvider `json:"providers"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return nil, fmt.Errorf("invalid CW_SEARCH_CONFIG: %w", err)
	}
	if len(config.Providers) == 0 {
		return nil, errors.New("CW_SEARCH_CONFIG names no providers")
	}
	s := &searcher{providers: config.Providers, state: statePath, client: &http.Client{
		// A redirect would carry the API key to another address.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	for id, p := range config.Providers {
		if !providerID.MatchString(id) || id == noSearch {
			return nil, fmt.Errorf("invalid search provider name %q", id)
		}
		if p == nil {
			return nil, fmt.Errorf("search provider %s is empty", id)
		}
		if err := p.prepare(); err != nil {
			return nil, fmt.Errorf("search provider %s: %w", id, err)
		}
		if p.Label == "" {
			p.Label = id
		}
		s.order = append(s.order, id)
	}
	slices.Sort(s.order)
	s.chosen = strings.TrimSpace(initial)
	if s.chosen == "" {
		s.chosen = noSearch
	}
	if !s.known(s.chosen) {
		return nil, errors.New("CW_SEARCH_PROVIDER is not in CW_SEARCH_CONFIG")
	}
	switch saved, err := os.ReadFile(statePath); {
	case err == nil:
		// A choice whose provider left the config means no search.
		if s.chosen = strings.TrimSpace(string(saved)); !s.known(s.chosen) {
			s.chosen = noSearch
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("read CW_SEARCH_STATE_FILE: %w", err)
	}
	return s, nil
}

func (p *searchProvider) prepare() error {
	endpoint, err := url.Parse(p.URL)
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.Fragment != "" ||
		(endpoint.Scheme != "http" && endpoint.Scheme != "https") {
		return errors.New("invalid url")
	}
	switch p.Method = strings.ToUpper(p.Method); p.Method {
	case "":
		p.Method = http.MethodPost
	case http.MethodGet, http.MethodPost:
	default:
		return errors.New("method must be GET or POST")
	}
	if p.Method == http.MethodGet && p.Body != nil {
		return errors.New("a GET request has no body")
	}
	template, _ := json.Marshal([]any{p.Params, p.Body})
	if !strings.Contains(string(template), "{query}") {
		return errors.New(`"{query}" is missing from params and body`)
	}
	missing := ""
	fromEnv := func(value string) string {
		return envInValue.ReplaceAllStringFunc(value, func(ref string) string {
			key := envInValue.FindStringSubmatch(ref)[1]
			found := strings.TrimSpace(os.Getenv(key))
			if found == "" {
				missing = key
			}
			return found
		})
	}
	for _, values := range []map[string]string{p.Headers, p.Params} {
		for name, value := range values {
			values[name] = fromEnv(value)
		}
	}
	p.Body = mapStrings(p.Body, fromEnv)
	if missing != "" {
		return fmt.Errorf("environment variable %s is not set", missing)
	}
	for _, field := range []struct {
		path     *string
		fallback string
	}{{&p.Fields.Title, "title"}, {&p.Fields.URL, "url"}, {&p.Fields.Snippet, "snippet"}} {
		if *field.path == "" {
			*field.path = field.fallback
		}
	}
	return nil
}

func (s *searcher) known(id string) bool { return id == noSearch || s.providers[id] != nil }

func (s *searcher) current() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chosen
}

func (s *searcher) choose(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tmp, err := os.CreateTemp(filepath.Dir(s.state), ".search-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.WriteString(id + "\n")
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), s.state); err != nil {
		return err
	}
	s.chosen = id
	return nil
}

// mapStrings copies a JSON value with every string (not key) changed.
func mapStrings(value any, change func(string) string) any {
	switch v := value.(type) {
	case string:
		return change(v)
	case []any:
		out := make([]any, len(v))
		for i := range v {
			out[i] = mapStrings(v[i], change)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for key := range v {
			out[key] = mapStrings(v[key], change)
		}
		return out
	}
	return value
}

// at follows a dotted path; a number selects a list element.
func at(value any, path string) any {
	if path == "" {
		return value
	}
	for _, key := range strings.Split(path, ".") {
		switch v := value.(type) {
		case map[string]any:
			value = v[key]
		case []any:
			index := -1
			if _, err := fmt.Sscanf(key, "%d", &index); err != nil || index < 0 || index >= len(v) {
				return nil
			}
			value = v[index]
		default:
			return nil
		}
	}
	return value
}

// isSet is false for a missing value, null, false, 0, "" and empty containers.
func isSet(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case float64:
		return v != 0
	case string:
		return v != ""
	case []any:
		return len(v) != 0
	case map[string]any:
		return len(v) != 0
	}
	return true
}

func headRunes(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit]) + "…"
}

// search returns the results as text, "" when there are none. Errors never
// carry the query, the answer or a header.
func (s *searcher) search(ctx context.Context, p *searchProvider, query string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()
	target, err := url.Parse(p.URL)
	if err != nil {
		return "", errors.New("url")
	}
	if len(p.Params) != 0 {
		values := target.Query()
		for name, value := range p.Params {
			values.Set(name, strings.ReplaceAll(value, "{query}", query))
		}
		target.RawQuery = values.Encode()
	}
	var body io.Reader
	if p.Body != nil {
		payload, err := json.Marshal(mapStrings(p.Body, func(s string) string { return strings.ReplaceAll(s, "{query}", query) }))
		if err != nil {
			return "", errors.New("body")
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, p.Method, target.String(), body)
	if err != nil {
		return "", errors.New("request")
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range p.Headers {
		req.Header.Set(name, value)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return "", errors.New(transportError(err).kind)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("http_%d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSearchBody+1))
	if err != nil {
		return "", errors.New(transportError(err).kind)
	}
	var answer any
	if len(data) > maxSearchBody || json.Unmarshal(data, &answer) != nil {
		return "", errors.New("bad_response")
	}
	if p.Error != "" && isSet(at(answer, p.Error)) {
		return "", errors.New("service_error")
	}
	list, ok := at(answer, p.Results).([]any)
	if !ok {
		return "", errors.New("no_result_list")
	}
	return p.render(list), nil
}

func (p *searchProvider) render(list []any) string {
	var out []string
	for _, item := range list {
		if len(out) == maxSearchResults {
			break
		}
		if text, ok := item.(string); ok {
			item = map[string]any{p.Fields.Snippet: text}
		}
		var lines []string
		for _, field := range []struct{ name, path string }{
			{"Title: ", p.Fields.Title}, {"URL: ", p.Fields.URL}, {"", p.Fields.Snippet},
		} {
			if text, ok := at(item, field.path).(string); ok && strings.TrimSpace(text) != "" {
				lines = append(lines, field.name+headRunes(strings.TrimSpace(text), maxSnippetRunes))
			}
		}
		if len(lines) != 0 {
			out = append(out, strings.Join(lines, "\n"))
		}
	}
	return headRunes(strings.Join(out, "\n\n"), maxResultRunes)
}

var searchTool = []any{map[string]any{"type": "function", "function": map[string]any{
	"name": "web_search",
	"description": "Search the public web. Returns titles, URLs and snippets. Never put names, " +
		"ids or private details of the chat into the query.",
	"parameters": map[string]any{
		"type": "object", "required": []string{"query"},
		"properties": map[string]any{"query": map[string]any{
			"type": "string", "description": "What to search for.",
		}},
	},
}}}

// answerWithSearch lets the model call web_search until it answers in text.
func (m *manager) answerWithSearch(ctx context.Context, p profile, provider *searchProvider, history []message, prompt, tier string, use *webUse) (string, *gatewayError) {
	messages := []any{message{"system", strings.Replace(p.system, noWebPrompt, webPrompt, 1)}}
	for _, old := range history {
		messages = append(messages, old)
	}
	messages = append(messages, message{"user", prompt})
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	// Searches end early enough to leave the model time for its answer.
	deadline, _ := ctx.Deadline()
	searchCtx, stop := context.WithDeadline(ctx, deadline.Add(-p.timeout/3))
	defer stop()
	for {
		// The tools stay declared: some servers refuse a history with tool
		// calls otherwise. "none" makes the model answer with what it has.
		choice := "auto"
		if use.calls >= p.searches || searchCtx.Err() != nil {
			choice = "none"
		}
		reply, failure := m.backend.post(ctx, map[string]any{
			"model": m.backend.model(tier), "messages": messages, "tools": searchTool, "tool_choice": choice,
		})
		if failure != nil {
			return "", failure
		}
		calls, _ := reply["tool_calls"].([]any)
		if len(calls) == 0 || choice == "none" {
			raw, failure := contentText(reply["content"])
			if failure != nil {
				return "", failure
			}
			text := strings.TrimSpace(thinkBlock.ReplaceAllString(raw, ""))
			if text == "" {
				return "", &gatewayError{502, "empty_response"}
			}
			return text, nil
		}
		reply["role"] = "assistant" // sent back whole; some models sign their calls
		messages = append(messages, reply)
		for _, call := range calls {
			id, _ := at(call, "id").(string)
			messages = append(messages, map[string]any{
				"role": "tool", "tool_call_id": id, "content": m.searchCall(searchCtx, p, provider, call, use),
			})
		}
	}
}

func (m *manager) searchCall(ctx context.Context, p profile, provider *searchProvider, call any, use *webUse) string {
	if use.calls >= p.searches || ctx.Err() != nil {
		return "No more searches in this reply. Answer with what you have."
	}
	use.calls++
	arguments, _ := at(call, "function.arguments").(string)
	var parsed struct {
		Query string `json:"query"`
	}
	if at(call, "function.name") != "web_search" || json.Unmarshal([]byte(arguments), &parsed) != nil ||
		strings.TrimSpace(parsed.Query) == "" {
		return "Invalid call: web_search takes {\"query\": \"...\"}."
	}
	query := []rune(strings.Join(strings.Fields(parsed.Query), " "))
	started := time.Now()
	text, err := m.search.search(ctx, provider, string(query[:min(len(query), maxQueryRunes)]))
	if err != nil {
		log.Printf("search failed error=%v ms=%d", err, time.Since(started).Milliseconds())
		return "The search failed. Answer without it and say that the facts could not be checked."
	}
	use.succeeded++
	if text == "" {
		return "No results."
	}
	use.found++
	return text
}

// probeSearch runs one real search turn, so both the service and the model's
// tool calls are known to work before the choice is saved.
func (m *manager) probeSearch(ctx context.Context, id string) map[string]any {
	started := time.Now()
	var use webUse
	_, failure := m.answerWithSearch(ctx, profiles["search"], m.search.providers[id], nil,
		searchProbePrompt, "default", &use)
	result := map[string]any{"ok": true, "seconds": float64(time.Since(started).Milliseconds()/100) / 10}
	reason := ""
	switch {
	case failure != nil:
		reason = failure.kind
	case use.calls == 0:
		reason = "capability_check_failed"
	case use.succeeded == 0:
		reason = "search_failed"
	case use.found == 0: // for example a wrong path in "fields"
		reason = "no_results"
	default:
		return result
	}
	result["ok"], result["reason"] = false, reason
	return result
}

// parseChoice accepts exactly {"provider": string, "dry_run": bool (optional)}.
func parseChoice(body io.Reader) (id string, dryRun, ok bool) {
	raw, err := io.ReadAll(io.LimitReader(body, 4097))
	var data map[string]any
	if err != nil || len(raw) > 4096 || json.Unmarshal(raw, &data) != nil {
		return "", false, false
	}
	id, ok = data["provider"].(string)
	known := 1
	if value, exists := data["dry_run"]; exists {
		var isBool bool
		dryRun, isBool = value.(bool)
		ok = ok && isBool
		known++
	}
	return id, dryRun, ok && len(data) == known
}

func (m *manager) searchPolicy(w http.ResponseWriter, r *http.Request) {
	result := map[string]any{"ok": true}
	if r.Method == http.MethodPost {
		id, dryRun, ok := parseChoice(r.Body)
		if !ok || !m.search.known(id) {
			fail(w, 400, "invalid_request")
			return
		}
		commit := !dryRun
		if id != noSearch {
			probe := m.probeSearch(r.Context(), id)
			result["probe"] = probe
			commit = commit && probe["ok"] == true
		}
		if commit {
			if err := m.search.choose(id); err != nil {
				log.Printf("search provider not saved: %v", err)
				fail(w, 503, "policy_unwritable")
				return
			}
			log.Printf("search provider set to %s", id)
		}
		result["committed"] = commit
	}
	providers := []map[string]string{{"id": noSearch, "label": "不联网"}}
	for _, id := range m.search.order {
		providers = append(providers, map[string]string{"id": id, "label": m.search.providers[id].Label})
	}
	result["provider"], result["providers"] = m.search.current(), providers
	result["note"] = "作用于聊天、搜索和研究"
	reply(w, 200, result)
}
