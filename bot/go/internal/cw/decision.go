// Port of bot/chatwarden/decision_client.py.
package cw

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"wxchatwarden/bot/internal/pybridge"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

var (
	DECISION_ENDPOINT        = pyrt.EnvStr("CW_DECISION_ENDPOINT", "http://127.0.0.1:8645/v1/decide")
	DECISION_HEALTH_ENDPOINT = pyrt.EnvStr("CW_DECISION_HEALTH_ENDPOINT", "http://127.0.0.1:8645/healthz")
	DECISION_KEY_FILE        = secretFile("CW_DECISION_KEY_FILE", "decision_gateway.key")
	// DECISION_ALLOWED_HOSTS are the hosts the decision endpoints may name:
	// 127.0.0.1, plus the private IPv4 literals listed in
	// CW_DECISION_ALLOWED_HOSTS (anything else is ignored).
	DECISION_ALLOWED_HOSTS = func() map[string]bool {
		out := map[string]bool{"127.0.0.1": true}
		for _, h := range strings.Split(pyrt.EnvStr("CW_DECISION_ALLOWED_HOSTS", ""), ",") {
			if h = pystr.Strip(h); privateIPv4(h) {
				out[h] = true
			}
		}
		return out
	}()
	CURRENT_DECISIONS = []string{"followup_v2", "history_intent_v1", "media_route_v3"}
)

// FollowupSnapshot is decision_client.FollowupSnapshot.
type FollowupSnapshot struct {
	CurrentMessage string
	LegacyContext  string
	LegacySender   string
	RecentContext  [][2]string
	Aliases        [][2]string
	ChatIdentity   string
	SenderIdentity string
	CreatedAt      float64
}

// HistoryIntentSnapshot is decision_client.HistoryIntentSnapshot.
type HistoryIntentSnapshot struct {
	CurrentMessage string
	RecentContext  [][2]string
	Aliases        [][2]string
	ChatIdentity   string
	SenderIdentity string
	CreatedAt      float64
}

// MediaRouteSnapshot is decision_client.MediaRouteSnapshot.
type MediaRouteSnapshot struct {
	CurrentMessage         string
	RecentContext          [][2]string
	Aliases                [][2]string
	ChatIdentity           string
	SenderIdentity         string
	CreatedAt              float64
	VisualAvailable        bool
	VisualSource           string
	ExplicitImagegenPrefix bool
	ExplicitAddress        bool
}

type decisionSnap interface {
	base() (current string, recent [][2]string, aliases [][2]string, chat, sender string, created float64)
}

func (s *FollowupSnapshot) base() (string, [][2]string, [][2]string, string, string, float64) {
	return s.CurrentMessage, s.RecentContext, s.Aliases, s.ChatIdentity, s.SenderIdentity, s.CreatedAt
}
func (s *HistoryIntentSnapshot) base() (string, [][2]string, [][2]string, string, string, float64) {
	return s.CurrentMessage, s.RecentContext, s.Aliases, s.ChatIdentity, s.SenderIdentity, s.CreatedAt
}
func (s *MediaRouteSnapshot) base() (string, [][2]string, [][2]string, string, string, float64) {
	return s.CurrentMessage, s.RecentContext, s.Aliases, s.ChatIdentity, s.SenderIdentity, s.CreatedAt
}

// DecisionClientError is decision_client.DecisionClientError.
type DecisionClientError struct{ Kind string }

func (e *DecisionClientError) Error() string  { return e.Kind }
func (e *DecisionClientError) PyName() string { return "DecisionClientError" }

func decErr(kind string) error { return &DecisionClientError{Kind: kind} }

var (
	_PRIVATE = pyre.MustCompile(`wxid_[\w-]+|\d{5,}@chatroom|apikey_[\w-]+|sk-[\w-]{12,}`+
		`|Bearer\s+\S+|\b[0-9a-f]{32,}\b`+
		`|(?:/home/|/opt/|/etc/|/tmp/|/mnt/|[A-Za-z]:[\\/])[^\s，。；]*`+
		`|\beyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`, pyre.I)
	_SECRET_ASSIGN = pyre.MustCompile(`(?i)\b(?:api[_-]?key|access[_-]?token|refresh[_-]?token|password|secret)\s*[=:]\s*[^\s,，;；]+`)
	atOtherRe      = pyre.MustCompile(`@(?!(?:BOT|CURRENT_SENDER|OTHER_[1-8])\b)[^\s，。:：]+`)
)

func sanitizedState(s decisionSnap) *pyjson.Object {
	current, recent, aliasList, _, _, _ := s.base()
	aliases := map[string]string{}
	for _, a := range aliasList {
		alias, role := a[0], a[1]
		switch alias {
		case "", "bot", "me", "unknown", "other", "group":
			continue
		}
		if old, ok := aliases[alias]; !ok || old == role {
			aliases[alias] = role
		} else {
			aliases[alias] = "MEMBER"
		}
	}
	var pattern *pyre.Regexp
	if len(aliases) > 0 {
		keys := make([]string, 0, len(aliases))
		for k := range aliases {
			keys = append(keys, k)
		}
		sort.SliceStable(keys, func(i, j int) bool { return pystr.Len(keys[i]) > pystr.Len(keys[j]) })
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = pyre.Escape(k)
		}
		pattern = pyre.MustCompile(strings.Join(parts, "|"))
	}
	clean := func(v string, limit int) string {
		if pattern != nil {
			v = pattern.SubFunc(func(m *pyre.Match) string { return aliases[m.String()] }, v)
		}
		v = _SECRET_ASSIGN.Sub("[REDACTED]", v)
		v = _PRIVATE.Sub("[REDACTED]", v)
		v = atOtherRe.Sub("@OTHER", v)
		return pystr.Head(v, limit)
	}
	rc := []any{}
	for _, r := range recent {
		rc = append(rc, pyjson.NewObject().Set("role", r[0]).Set("text", clean(r[1], 600)))
	}
	return pyjson.NewObject().
		Set("current_message", clean(current, 4000)).
		Set("current_sender_role", "CURRENT_SENDER").
		Set("recent_context", rc)
}

func sanitizedMediaState(s *MediaRouteSnapshot) *pyjson.Object {
	st := sanitizedState(s)
	st.Set("media_context", pyjson.NewObject().
		Set("visual_available", s.VisualAvailable).
		Set("visual_source", s.VisualSource).
		Set("explicit_imagegen_prefix", s.ExplicitImagegenPrefix).
		Set("explicit_address", s.ExplicitAddress))
	return st
}

func decisionReference(key, value string) string {
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte(value))
	return hex.EncodeToString(m.Sum(nil))[:24]
}

// DecisionMeta is the metadata dict passed with a decision request.
type DecisionMeta struct {
	LocalID    *int64
	Stale      bool
	Generation int64
}

func baseTelemetry(s decisionSnap, meta DecisionMeta, key string) *pyjson.Object {
	_, _, _, chat, sender, created := s.base()
	t := pyjson.NewObject().
		Set("chat_ref", decisionReference(key, chat)).
		Set("sender_ref", decisionReference(key, chat+":"+sender)).
		Set("snapshot_created_at", pyjson.Float(created))
	if meta.LocalID != nil {
		t.Set("message_ref", fmt.Sprint(maxI64(0, *meta.LocalID)))
	}
	return t
}

func maxI64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func ridPrefix(mode string) string {
	if mode == "probe" {
		return "probe-"
	}
	return "bot-"
}

func payloadFollowupV2(s *FollowupSnapshot, legacy *bool, meta DecisionMeta, key, mode string) *pyjson.Object {
	t := baseTelemetry(s, meta, key)
	if legacy != nil {
		t.Set("legacy_result", *legacy)
	}
	t.Set("stale", meta.Stale).Set("generation", maxI64(0, meta.Generation))
	return pyjson.NewObject().Set("request_id", ridPrefix(mode)+tokenHex(16)).
		Set("decision_kind", "followup_v2").Set("mode", mode).Set("state", sanitizedState(s)).Set("telemetry", t)
}

func payloadHistoryIntent(s *HistoryIntentSnapshot, outcome *pyjson.Object, meta DecisionMeta, key, mode string) *pyjson.Object {
	t := baseTelemetry(s, meta, key)
	if outcome != nil {
		t.Set("actual_outcome", outcome)
	}
	return pyjson.NewObject().Set("request_id", ridPrefix(mode)+tokenHex(16)).
		Set("decision_kind", "history_intent_v1").Set("mode", mode).Set("state", sanitizedState(s)).Set("telemetry", t)
}

func payloadMediaRouteV3(s *MediaRouteSnapshot, outcome *pyjson.Object, meta DecisionMeta, key, mode string) *pyjson.Object {
	t := baseTelemetry(s, meta, key)
	if outcome != nil {
		t.Set("actual_outcome", outcome)
	}
	return pyjson.NewObject().Set("request_id", ridPrefix(mode)+tokenHex(16)).
		Set("decision_kind", "media_route_v3").Set("mode", mode).Set("state", sanitizedMediaState(s)).Set("telemetry", t)
}

var decisionContracts = map[string]struct {
	version int64
	answers []string
}{
	"followup_v1":       {1, []string{"addressed"}},
	"followup_v2":       {2, []string{"addressed_to_bot", "needs_reply"}},
	"history_intent_v1": {1, []string{"needs_persisted_history", "wants_summary", "wants_targeted_lookup", "wants_count", "wants_previous_window"}},
	"media_route_v1":    {1, []string{"wants_generate_new_image", "wants_edit_existing_image", "wants_visual_understanding", "wants_text_only"}},
	"media_route_v2":    {2, []string{"wants_generate_new_image", "wants_edit_existing_image", "wants_visual_understanding", "wants_text_only"}},
	"media_route_v3":    {3, []string{"wants_generate_new_image", "wants_edit_existing_image", "wants_visual_understanding", "wants_text_only"}},
}

var decisionKnownErrors = pyrt.StrSet("auth_failed", "invalid_request", "unknown_decision_kind", "upstream_timeout",
	"upstream_auth", "upstream_rate_limit", "upstream_error", "model_unavailable",
	"response_invalid", "busy", "shutdown")

func validateDecisionResponse(data map[string]any, req *pyjson.Object) (map[string]any, error) {
	if data == nil || data["ok"] != true {
		kind, _ := data["error_kind"].(string)
		if decisionKnownErrors[kind] {
			return nil, decErr(kind)
		}
		return nil, decErr("response_invalid")
	}
	kindV, _ := req.Get("decision_kind")
	kind, _ := kindV.(string)
	contract, ok := decisionContracts[kind]
	if !ok {
		return nil, decErr("response_invalid")
	}
	rid, _ := req.Get("request_id")
	mode, _ := req.Get("mode")
	ver, _ := data["decision_version"].(json.Number)
	v, verr := ver.Int64()
	model, _ := data["model"].(string)
	if data["request_id"] != rid || data["decision_kind"] != kind || verr != nil || !pyjson.IsInt(ver) || v != contract.version || data["mode"] != mode || model == "" {
		return nil, decErr("response_invalid")
	}
	answers, ok := data["answers"].(map[string]any)
	if !ok || len(answers) != len(contract.answers) {
		return nil, decErr("response_invalid")
	}
	for _, k := range contract.answers {
		ans, ok := answers[k].(map[string]any)
		if !ok || len(ans) != 2 || ans["type"] != "noul" {
			return nil, decErr("response_invalid")
		}
		pn, ok := ans["probability"].(json.Number)
		if !ok {
			return nil, decErr("response_invalid")
		}
		p, err := pn.Float64()
		if err != nil || math.IsNaN(p) || math.IsInf(p, 0) || p < 0 || p > 1 {
			return nil, decErr("response_invalid")
		}
	}
	if mode == "active" {
		judged, ok := data["judged_outcome"].(map[string]any)
		if !ok || len(judged) != 1 {
			return nil, decErr("response_invalid")
		}
		switch kind {
		case "followup_v2":
			if a, _ := judged["action"].(string); !pyrt.StrSet("reply", "silent", "host_fallback")[a] {
				return nil, decErr("response_invalid")
			}
		case "history_intent_v1":
			if a, _ := judged["route"].(string); !pyrt.StrSet("none", "summary", "targeted_lookup", "count_lookup", "previous_window", "host_fallback")[a] {
				return nil, decErr("response_invalid")
			}
		case "media_route_v3":
			if a, _ := judged["route"].(string); !pyrt.StrSet("imagegen", "image_edit", "vision", "text", "host_fallback")[a] {
				return nil, decErr("response_invalid")
			}
		default:
			return nil, decErr("response_invalid")
		}
	}
	return data, nil
}

// privateIPv4 is decision_client._private_ipv4: a loopback or RFC 1918
// IPv4 literal.
func privateIPv4(host string) bool {
	parts := strings.Split(host, ".")
	if len(parts) != 4 {
		return false
	}
	nums := make([]int, 4)
	for i, p := range parts {
		// Plain decimal parts only: "010" would be octal to the C resolver.
		if p == "" || len(p) > 3 || strings.Trim(p, "0123456789") != "" || len(p) > 1 && p[0] == '0' {
			return false
		}
		n, _ := strconv.Atoi(p)
		if n > 255 {
			return false
		}
		nums[i] = n
	}
	a, b := nums[0], nums[1]
	return a == 10 || a == 127 || (a == 172 && b >= 16 && b <= 31) || (a == 192 && b == 168)
}

func localEndpointOK(endpoint, path string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && u.Scheme == "http" && DECISION_ALLOWED_HOSTS[u.Hostname()] && u.Path == path &&
		u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

func decisionExecute(payload *pyjson.Object, key string) (map[string]any, error) {
	if !localEndpointOK(DECISION_ENDPOINT, "/v1/decide") {
		return nil, decErr("invalid_endpoint")
	}
	body := pyjson.MustDumps(payload, pyjson.Options{EnsureASCII: true})
	req, err := http.NewRequest("POST", DECISION_ENDPOINT, strings.NewReader(body))
	if err != nil {
		return nil, decErr("transport_error")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := noRedirectClient(9 * time.Second).Do(req)
	if err != nil {
		return nil, decErr("transport_error")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16385))
	if err != nil {
		return nil, decErr("transport_error")
	}
	if len(raw) > 16384 {
		return nil, decErr("response_invalid")
	}
	// As in Python: unparseable JSON is a transport error (json.loads
	// raises), while valid JSON that is not an object fails validation.
	v, perr := pyjson.Loads(raw)
	if perr != nil {
		return nil, decErr("transport_error")
	}
	data, ok := pyjson.ToPlain(v).(map[string]any)
	if !ok {
		return nil, decErr("response_invalid")
	}
	return validateDecisionResponse(data, payload)
}

func discoverModes() (map[string]string, error) {
	if !localEndpointOK(DECISION_HEALTH_ENDPOINT, "/healthz") {
		return nil, decErr("invalid_endpoint")
	}
	resp, err := noRedirectClient(2 * time.Second).Get(DECISION_HEALTH_ENDPOINT)
	if err != nil {
		return nil, decErr("transport_error")
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, decErr("transport_error")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16385))
	if err != nil {
		return nil, decErr("transport_error")
	}
	if len(raw) > 16384 {
		return nil, decErr("response_invalid")
	}
	data, ok := decodeResult(raw)
	if !ok {
		return nil, decErr("transport_error")
	}
	modes, ok := data["decision_modes"].(map[string]any)
	if data["ok"] != true || !ok {
		return nil, decErr("response_invalid")
	}
	out := map[string]string{}
	for _, k := range CURRENT_DECISIONS {
		v, _ := modes[k].(string)
		if !pyrt.StrSet("off", "shadow", "active")[v] {
			return nil, decErr("response_invalid")
		}
		out[k] = v
	}
	return out, nil
}

type shadowJob struct {
	kind    string
	payload func(key string) (*pyjson.Object, string)
}

type shadowLane struct {
	key       string
	queue     chan shadowJob
	mu        sync.Mutex
	completed int
	errors    int
	dropped   int
}

func newShadowLane(key string) *shadowLane {
	l := &shadowLane{key: key, queue: make(chan shadowJob, 16)}
	for i := 0; i < 2; i++ {
		go l.run()
	}
	return l
}

func (l *shadowLane) submit(job shadowJob) bool {
	select {
	case l.queue <- job:
		return true
	default:
		l.mu.Lock()
		l.dropped++
		l.mu.Unlock()
		return false
	}
}

func (l *shadowLane) run() {
	for job := range l.queue {
		payload, behavior := job.payload(l.key)
		rid := "None"
		if v, ok := payload.Get("request_id"); ok {
			rid, _ = v.(string)
		}
		resp, err := decisionExecute(payload, l.key)
		if err == nil && resp["telemetry_recorded"] != true {
			err = decErr("telemetry_unavailable")
		}
		if err != nil {
			l.mu.Lock()
			l.errors++
			l.mu.Unlock()
			kind := pyrt.ErrName(err)
			var de *DecisionClientError
			if errors.As(err, &de) {
				kind = de.Kind
			}
			pyrt.PrintOut("[v3.163-decision-shadow] kind=%s request_id=%s error=%s behavior=unchanged\n", job.kind, rid, kind)
			continue
		}
		l.mu.Lock()
		l.completed++
		l.mu.Unlock()
		pyrt.PrintOut("[v3.163-decision-shadow] kind=%s request_id=%s recorded=yes mode=shadow behavior=%s\n", job.kind, rid, behavior)
	}
}

var (
	decLane     *shadowLane
	decKey      string
	decHaveKey  bool
	decModes    = map[string]string{}
	decInitOnce sync.Once
)

// decisionInitialize is decision_client.initialize.
func decisionInitialize() {
	decInitOnce.Do(func() {
		var enabled bool
		if override, ok := os.LookupEnv("CW_DECISION_SHADOW"); ok {
			enabled = override == "1"
		} else {
			raw, err := os.ReadFile(filepath.Join(pybridge.BotDir(), "decision-shadow.json"))
			if err != nil {
				pyrt.PrintOut("[v3.167-decision-decision] enabled=no reason=config-or-key-missing behavior=legacy\n")
				return
			}
			var cfg map[string]any
			if json.Unmarshal(raw, &cfg) != nil {
				pyrt.PrintOut("[v3.167-decision-decision] enabled=no error=JSONDecodeError behavior=legacy\n")
				return
			}
			enabled = cfg["enabled"] == true
		}
		if !enabled {
			return
		}
		raw, err := os.ReadFile(DECISION_KEY_FILE)
		if err != nil {
			pyrt.PrintOut("[v3.167-decision-decision] enabled=no reason=config-or-key-missing behavior=legacy\n")
			return
		}
		key := pystr.Strip(string(raw))
		if pystr.Len(key) < 32 {
			pyrt.PrintOut("[v3.167-decision-decision] enabled=no error=ValueError behavior=legacy\n")
			return
		}
		modes, err := discoverModes()
		if err != nil {
			pyrt.PrintOut("[v3.167-decision-decision] enabled=no error=%s behavior=legacy\n", pyrt.ErrName(err))
			return
		}
		decKey, decHaveKey, decModes = key, true, modes
		workers := 0
		for _, v := range modes {
			if v == "shadow" {
				decLane = newShadowLane(key)
				workers = 2
				break
			}
		}
		var parts []string
		for _, k := range CURRENT_DECISIONS {
			parts = append(parts, k+":"+modes[k])
		}
		pyrt.PrintOut("[v3.167-decision-decision] enabled=yes decisions=%s shadow_workers=%d fallback=legacy\n", strings.Join(parts, "+"), workers)
	})
}

func decisionModeOf(kind string) string {
	if v, ok := decModes[kind]; ok {
		return v
	}
	return "off"
}

func decisionEnabled() bool {
	if !decHaveKey {
		return false
	}
	for _, v := range decModes {
		if v == "shadow" || v == "active" {
			return true
		}
	}
	return false
}

func decisionEnabledKind(kind string) bool {
	if !decHaveKey {
		return false
	}
	m := decisionModeOf(kind)
	return m == "shadow" || m == "active"
}

func activeDecide(kind string, payload func(key string) *pyjson.Object, field string) (string, error) {
	if !decHaveKey || decisionModeOf(kind) != "active" {
		return "", nil
	}
	p := payload(decKey)
	resp, err := decisionExecute(p, decKey)
	if err != nil {
		return "", err
	}
	if resp["telemetry_recorded"] != true {
		return "", decErr("telemetry_unavailable")
	}
	judged, _ := resp["judged_outcome"].(map[string]any)
	result, _ := judged[field].(string)
	rid, _ := p.Get("request_id")
	shown := result
	if _, ok := judged[field]; !ok {
		shown = "None"
	}
	pyrt.PrintOut("[v3.167-decision-active] kind=%s request_id=%v judged=%s fallback=no\n", kind, rid, shown)
	return result, nil
}

func decisionDecideFollowup(s *FollowupSnapshot, meta DecisionMeta) (string, error) {
	if s == nil {
		return "", nil
	}
	return activeDecide("followup_v2", func(key string) *pyjson.Object { return payloadFollowupV2(s, nil, meta, key, "active") }, "action")
}

func decisionDecideHistoryIntent(s *HistoryIntentSnapshot) (string, error) {
	if s == nil {
		return "", nil
	}
	return activeDecide("history_intent_v1", func(key string) *pyjson.Object { return payloadHistoryIntent(s, nil, DecisionMeta{}, key, "active") }, "route")
}

func decisionDecideMediaRoute(s *MediaRouteSnapshot, meta DecisionMeta) (string, error) {
	if s == nil {
		return "", nil
	}
	return activeDecide("media_route_v3", func(key string) *pyjson.Object { return payloadMediaRouteV3(s, nil, meta, key, "active") }, "route")
}

func decisionSubmitFollowup(s *FollowupSnapshot, legacy bool, meta DecisionMeta) bool {
	if decLane == nil || s == nil || decisionModeOf("followup_v2") != "shadow" {
		return false
	}
	return decLane.submit(shadowJob{kind: "followup_v2", payload: func(key string) (*pyjson.Object, string) {
		return payloadFollowupV2(s, &legacy, meta, key, "shadow"), "legacy"
	}})
}

func decisionSubmitHistoryIntent(s *HistoryIntentSnapshot, legacyRoute string) bool {
	if decLane == nil || s == nil || decisionModeOf("history_intent_v1") != "shadow" {
		return false
	}
	return decLane.submit(shadowJob{kind: "history_intent_v1", payload: func(key string) (*pyjson.Object, string) {
		return payloadHistoryIntent(s, pyjson.NewObject().Set("legacy_route", legacyRoute), DecisionMeta{}, key, "shadow"), "history-legacy"
	}})
}

func decisionSubmitMediaRoute(s *MediaRouteSnapshot, outcome *pyjson.Object, meta DecisionMeta) bool {
	if decLane == nil || s == nil || decisionModeOf("media_route_v3") != "shadow" {
		return false
	}
	return decLane.submit(shadowJob{kind: "media_route_v3", payload: func(key string) (*pyjson.Object, string) {
		return payloadMediaRouteV3(s, outcome, meta, key, "shadow"), "media-legacy"
	}})
}
