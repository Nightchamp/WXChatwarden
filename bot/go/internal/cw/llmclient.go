// Port of bot/chatwarden/llm_client.py.
package cw

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

var (
	LLM_ENDPOINT       = envStr("CW_LLM_ENDPOINT", "http://127.0.0.1:8643/v1/execute")
	LLM_KEY_FILE       = "/etc/chatwarden/secrets/gateway.key"
	LLM_TIMEOUT        = 130
	LLM_VISION_TIMEOUT = 140
	LLM_MAX_RESPONSE   = 2 * 1024 * 1024
	_LLM_EPOCH         = tokenHex(8)
	// MODEL_TOKEN is llm_client.MODEL_TOKEN.
	MODEL_TOKEN        = "⟦cw-model-" + tokenHex(8) + "⟧"
	_LLM_ACTIVE        int
	_LLM_LOCK          sync.Mutex
	SESSION_TURN_LIMIT = maxI(2, minI(6, envInt("CW_LLM_SESSION_TURNS", "3")))
)

var AUX_TIMEOUTS = map[string]int{
	"classifier": 14, "owner_intent": 26,
	"history_metadata": 30, "personality": 75,
	"personality_random": 75, "welcome": 55, "proactive": 90, "history_summary": 140,
	"voice_transcript": 65, "settings_intent": 60,
}

var AUX_KEYS = map[string][]string{
	"classifier":         {"addressed"},
	"owner_intent":       {"task"},
	"history_metadata":   {"mode", "start", "end"},
	"personality":        {"personality"},
	"personality_random": {"personality", "summary"},
	"welcome":            {"text"},
	"proactive":          {"decision", "draft", "reason"},
	"history_summary":    {"summary"},
	"voice_transcript":   {"speech_detected", "transcript"},
	"settings_intent":    {"commands", "reply"},
}

var (
	_INTERNAL_PROTOCOL_FIELD_RE = pyre.MustCompile(`"(?:toolAction|toolSummary)"\s*:`, pyre.I)
	_GATEWAY_KIND_RE            = pyre.MustCompile(`[a-z][a-z0-9_]{0,47}`)
	privatePeerRe               = pyre.MustCompile(`wxid_[A-Za-z0-9_-]{1,100}`)
	ownerRequestIDRe            = pyre.MustCompile(`owner-[a-f0-9]{32}`)
	chatroomDigitsRe            = pyre.MustCompile(`[0-9]+@chatroom`)
)

func tokenHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// LLMExecutionError is llm_client.LLMExecutionError.
type LLMExecutionError struct{ Kind string }

func (e *LLMExecutionError) Error() string  { return "gateway task failed: " + e.Kind }
func (e *LLMExecutionError) PyName() string { return "LLMExecutionError" }

func llmErr(kind string) error { return &LLMExecutionError{Kind: kind} }

// asLLMError extracts an LLMExecutionError.
func asLLMError(err error) (*LLMExecutionError, bool) {
	var e *LLMExecutionError
	ok := errors.As(err, &e)
	return e, ok
}

// LLMResult is the gateway's JSON reply (a Python dict).
type LLMResult map[string]any

func (r LLMResult) Str(key string) string {
	s, _ := r[key].(string)
	return s
}

// Py renders r.get(key) as Python's f-string would.
func (r LLMResult) Py(key string) string {
	v, ok := r[key]
	if !ok {
		return "None"
	}
	return pyStr(v)
}

// Structured is result["structured"] as a dict.
func (r LLMResult) Structured() map[string]any {
	m, _ := r["structured"].(map[string]any)
	return m
}

func (r LLMResult) True(key string) bool {
	b, ok := r[key].(bool)
	return ok && b
}

func (r LLMResult) SessionTurn() int64 {
	n, _ := r["session_turn"].(json.Number)
	v, _ := n.Int64()
	return v
}

// llmBusy is llm_client.busy.
func llmBusy() bool {
	_LLM_LOCK.Lock()
	defer _LLM_LOCK.Unlock()
	return _LLM_ACTIVE > 0
}

// executeFormal is llm_client.execute_formal.
func executeFormal(cfg GroupCfg, prompt string, explicit bool) (LLMResult, error) {
	chat := pystr.Strip(cfgString(cfg, "chat_username"))
	if !strings.HasSuffix(chat, "@chatroom") || !pystr.IsDigit(chat[:len(chat)-9]) {
		return nil, llmErr("unpinned_group")
	}
	return executeText("formal", chat, prompt, explicit)
}

// executePrivate is llm_client.execute_private.
func executePrivate(cfg GroupCfg, prompt string, explicit bool) (LLMResult, error) {
	peer := cfgString(cfg, "chat_username")
	if privatePeerRe.FullMatch(peer) == nil || cfg["name"] != "private:"+peer {
		return nil, llmErr("invalid_private_identity")
	}
	return executeText("private", "private:"+peer, prompt, explicit)
}

func executeText(kind, scope, prompt string, explicit bool) (LLMResult, error) {
	payload := pyjson.NewObject().
		Set("task_kind", kind).
		Set("request_id", "bot-"+tokenHex(16)).
		Set("session_key", "chatwarden:"+_LLM_EPOCH+":"+scope).
		Set("prompt", prompt).
		Set("explicit", explicit)
	return llmExecute(payload, LLM_TIMEOUT, false)
}

func validateAuxiliary(kind string, raw any) bool {
	data, ok := raw.(map[string]any)
	if !ok {
		return false
	}
	want := AUX_KEYS[kind]
	if len(data) != len(want) {
		return false
	}
	for _, k := range want {
		if _, ok := data[k]; !ok {
			return false
		}
	}
	switch kind {
	case "classifier":
		_, ok := data["addressed"].(bool)
		return ok
	case "owner_intent":
		_, ok := data["task"].(bool)
		return ok
	case "voice_transcript":
		speech, ok1 := data["speech_detected"].(bool)
		transcript, ok2 := data["transcript"].(string)
		if !ok1 || !ok2 {
			return false
		}
		if pystr.Len(transcript) > 20000 || strings.Contains(strings.ToLower(transcript), "<think>") || strings.Contains(transcript, "/opt/chatwarden/gateway") {
			return false
		}
		if speech {
			return pystr.Strip(transcript) != ""
		}
		return pystr.Strip(transcript) == ""
	}
	values := map[string]string{}
	for k, v := range data {
		s, ok := v.(string)
		if !ok {
			return false
		}
		values[k] = s
	}
	bad := func(v string) bool {
		return strings.Contains(strings.ToLower(v), "<think>") || strings.Contains(v, "/opt/chatwarden/gateway")
	}
	if kind == "settings_intent" {
		if !(pystr.Len(values["commands"]) <= 3000 && pystr.Strip(values["reply"]) != "" && pystr.Len(values["reply"]) <= 600) {
			return false
		}
		for _, v := range values {
			if bad(v) {
				return false
			}
		}
		return true
	}
	for _, v := range values {
		if bad(v) {
			return false
		}
	}
	switch kind {
	case "history_metadata":
		switch values["mode"] {
		case "none", "window", "previous_window", "all_history":
		default:
			return false
		}
		if values["mode"] == "window" {
			return pystr.Strip(values["start"]) != "" && pystr.Strip(values["end"]) != ""
		}
		return values["start"] == "" && values["end"] == ""
	case "proactive":
		return pystr.Strip(values["reason"]) != "" &&
			((values["decision"] == "SILENT" && values["draft"] == "") ||
				(values["decision"] == "SPEAK" && pystr.Strip(values["draft"]) != ""))
	}
	bounds := map[string]int{"personality": 1800, "summary": 180, "text": 240}
	if kind == "history_summary" {
		bounds["summary"] = 60000
	}
	for k, v := range values {
		limit, ok := bounds[k]
		if !ok {
			return false
		}
		if pystr.Strip(v) == "" || pystr.Len(v) > limit {
			return false
		}
		if pystr.HasAnyPrefix(pystr.LStrip(v), "```", "[开始生图]", "[开始调查]") {
			return false
		}
	}
	return true
}

func imageMediaPayload(imagePath string) (*pyjson.Object, error) {
	f, err := os.Open(imagePath)
	if err != nil {
		return nil, llmErr("invalid_selected_image")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 12*1024*1024+1))
	f.Close()
	if err != nil || !(len(raw) > 0 && len(raw) <= 12*1024*1024) {
		return nil, llmErr("invalid_selected_image")
	}
	mime := imageMime(raw)
	if mime == "" {
		return nil, llmErr("invalid_selected_image")
	}
	return pyjson.NewObject().Set("mime_type", mime).Set("data_base64", base64.StdEncoding.EncodeToString(raw)), nil
}

func imageMime(raw []byte) string {
	switch {
	case bytes.HasPrefix(raw, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	case bytes.HasPrefix(raw, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(raw, []byte("GIF87a")) || bytes.HasPrefix(raw, []byte("GIF89a")):
		return "image/gif"
	case bytes.HasPrefix(raw, []byte("RIFF")) && len(raw) >= 12 && string(raw[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

// executeAuxiliary is llm_client.execute_auxiliary.
func executeAuxiliary(kind, prompt string, explicit bool, imagePath string) (LLMResult, error) {
	timeout, ok := AUX_TIMEOUTS[kind]
	if !ok {
		return nil, llmErr("unsupported_auxiliary_task")
	}
	payload := pyjson.NewObject().
		Set("task_kind", kind).
		Set("request_id", "bot-"+tokenHex(16)).
		Set("prompt", prompt).
		Set("explicit", explicit)
	if imagePath != "" {
		if kind != "proactive" {
			return nil, llmErr("unsupported_auxiliary_media")
		}
		media, err := imageMediaPayload(imagePath)
		if err != nil {
			return nil, err
		}
		payload.Set("media", media)
	}
	return llmExecute(payload, timeout, true)
}

// executeVision is llm_client.execute_vision.
func executeVision(prompt, imagePath string) (LLMResult, error) {
	media, err := imageMediaPayload(imagePath)
	if err != nil {
		return nil, err
	}
	payload := pyjson.NewObject().
		Set("task_kind", "vision").
		Set("request_id", "bot-"+tokenHex(16)).
		Set("prompt", prompt).
		Set("explicit", true).
		Set("media", media)
	return llmExecute(payload, LLM_VISION_TIMEOUT, false)
}

// executeVoiceTranscript is llm_client.execute_voice_transcript.
func executeVoiceTranscript(audioPath string) (LLMResult, error) {
	f, err := os.Open(audioPath)
	if err != nil {
		return nil, llmErr("invalid_selected_audio")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 8*1024*1024+1))
	f.Close()
	if err != nil || !(len(raw) > 0 && len(raw) <= 8*1024*1024) || !bytes.HasPrefix(raw, []byte("RIFF")) || len(raw) < 12 || string(raw[8:12]) != "WAVE" {
		return nil, llmErr("invalid_selected_audio")
	}
	payload := pyjson.NewObject().
		Set("task_kind", "voice_transcript").
		Set("request_id", "bot-"+tokenHex(16)).
		Set("prompt", "Listen to the exact selected WeChat voice message. Return a faithful transcript "+
			"in the original spoken language, preserving names, numbers and wording when audible. "+
			"Do not use web search and do not infer missing words from surrounding text. "+
			"If there is no intelligible speech, set speech_detected=false and transcript to an empty string. "+
			"Otherwise set speech_detected=true and transcript to only the spoken content.").
		Set("explicit", true).
		Set("media", pyjson.NewObject().Set("mime_type", "audio/wav").Set("data_base64", base64.StdEncoding.EncodeToString(raw)))
	return llmExecute(payload, 65, true)
}

// executeResearch is llm_client.execute_research.
func executeResearch(prompt string) (LLMResult, error) {
	payload := pyjson.NewObject().
		Set("task_kind", "research").
		Set("request_id", "bot-"+tokenHex(16)).
		Set("prompt", prompt).
		Set("explicit", true)
	return llmExecute(payload, 320, false)
}

func readKey(path string, minLen int, kind string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", llmErr(kind)
	}
	key := pystr.Strip(string(raw))
	if pystr.Len(key) < minLen {
		return "", llmErr(kind)
	}
	return key, nil
}

var noRedirectClient = func(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func decodeResult(body []byte) (LLMResult, bool) {
	v, err := pyjson.Loads(body)
	if err != nil {
		return nil, false
	}
	m, ok := pyjson.ToPlain(v).(map[string]any)
	return LLMResult(m), ok
}

func llmExecute(payload *pyjson.Object, timeoutSec int, structured bool) (LLMResult, error) {
	requestID, _ := payload.Values["request_id"].(string)
	kind, _ := payload.Values["task_kind"].(string)
	if prompt, _ := payload.Values["prompt"].(string); strings.Contains(prompt, MODEL_TOKEN) {
		payload.Set("model_token", MODEL_TOKEN)
	}
	key, err := readKey(LLM_KEY_FILE, 32, "client_key_unavailable")
	if err != nil {
		return nil, err
	}
	body := pyjson.MustDumps(payload, pyjson.Options{})
	req, err := http.NewRequest("POST", LLM_ENDPOINT, strings.NewReader(body))
	if err != nil {
		return nil, llmErr("transport")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	_LLM_LOCK.Lock()
	_LLM_ACTIVE++
	_LLM_LOCK.Unlock()
	defer func() {
		_LLM_LOCK.Lock()
		_LLM_ACTIVE--
		_LLM_LOCK.Unlock()
	}()
	resp, err := noRedirectClient(time.Duration(timeoutSec) * time.Second).Do(req)
	if err != nil {
		return nil, llmErr("transport")
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		k := map[int]string{401: "unauthorized", 409: "duplicate_request", 503: "unavailable", 504: "timeout"}[resp.StatusCode]
		if k == "" {
			k = "upstream_http"
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
		if resp.StatusCode == 502 {
			var parsed map[string]any
			if json.Unmarshal(raw, &parsed) == nil {
				if e, ok := parsed["error"].(map[string]any); ok {
					if gk, ok := e["kind"].(string); ok && _GATEWAY_KIND_RE.FullMatch(gk) != nil {
						k = gk
					}
				}
			}
		}
		return nil, llmErr(k)
	}
	if resp.StatusCode != 200 {
		return nil, llmErr("upstream_http")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(LLM_MAX_RESPONSE)+1))
	if err != nil {
		return nil, llmErr("transport")
	}
	invalid := llmErr("invalid_response")
	if len(raw) > LLM_MAX_RESPONSE {
		return nil, invalid
	}
	result, ok := decodeResult(raw)
	if !ok {
		return nil, invalid
	}
	turn, isNum := result["session_turn"].(json.Number)
	if result["ok"] != true || result["request_id"] != requestID || result["task_kind"] != kind || !isNum || !pyjson.IsInt(turn) {
		return nil, invalid
	}
	t, _ := turn.Int64()
	if t < 1 || t > int64(SESSION_TURN_LIMIT) {
		return nil, invalid
	}
	if structured {
		if text, ok := result["text"].(string); !ok || text != "" || t != 1 {
			return nil, invalid
		}
		if !validateAuxiliary(kind, result["structured"]) {
			return nil, invalid
		}
	} else {
		text, ok := result["text"].(string)
		if result["structured"] != nil || !ok || pystr.Strip(text) == "" {
			return nil, invalid
		}
		if _INTERNAL_PROTOCOL_FIELD_RE.Has(text) {
			return nil, invalid
		}
	}
	if (kind == "vision" || kind == "research") && t != 1 {
		return nil, invalid
	}
	_, hasMedia := payload.Values["media"]
	if (kind == "vision" || (kind == "proactive" && hasMedia)) && result["image_viewed"] != true {
		return nil, invalid
	}
	if kind == "voice_transcript" && result["audio_viewed"] != true {
		return nil, invalid
	}
	return result, nil
}

var LLM_ADMIN_BASE = func() string {
	i := strings.LastIndex(LLM_ENDPOINT, "/v1/")
	if i < 0 {
		return LLM_ENDPOINT
	}
	return LLM_ENDPOINT[:i]
}()

const MODEL_PROBE_TIMEOUT = 260

func llmAdmin(path string, body *pyjson.Object, timeoutSec int) (map[string]any, error) {
	key, err := readKey(LLM_KEY_FILE, 32, "client_key_unavailable")
	if err != nil {
		return nil, err
	}
	method := "GET"
	var reader io.Reader
	if body != nil {
		method = "POST"
		reader = strings.NewReader(pyjson.MustDumps(body, pyjson.Options{}))
	}
	req, err := http.NewRequest(method, LLM_ADMIN_BASE+path, reader)
	if err != nil {
		return nil, llmErr("transport")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := noRedirectClient(time.Duration(timeoutSec) * time.Second).Do(req)
	if err != nil {
		return nil, llmErr("transport")
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		k := map[int]string{401: "unauthorized", 400: "invalid_request", 503: "unavailable"}[resp.StatusCode]
		if k == "" {
			k = "upstream_http"
		}
		return nil, llmErr(k)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(LLM_MAX_RESPONSE)+1))
	if err != nil {
		return nil, llmErr("transport")
	}
	if len(raw) > LLM_MAX_RESPONSE {
		return nil, llmErr("invalid_response")
	}
	result, ok := decodeResult(raw)
	if !ok || result["ok"] != true {
		return nil, llmErr("invalid_response")
	}
	return result, nil
}

func adminModels(query string) ([]map[string]any, error) {
	r, err := llmAdmin("/v1/admin/models?q="+url.QueryEscape(pystr.Head(query, 64)), nil, 20)
	if err != nil {
		return nil, err
	}
	items, ok := r["items"].([]any)
	if !ok {
		return nil, llmErr("invalid_response")
	}
	var out []map[string]any
	for _, it := range items {
		if m, ok := it.(map[string]any); ok {
			if _, ok := m["id"].(string); ok {
				out = append(out, m)
			}
		}
	}
	return out, nil
}

func adminModelPolicy() (map[string]any, error) {
	r, err := llmAdmin("/v1/admin/model-policy", nil, 20)
	if err != nil {
		return nil, err
	}
	models, ok := r["models"].(map[string]any)
	if !ok {
		return nil, llmErr("invalid_response")
	}
	return models, nil
}

func adminSetModel(function, model string, dryRun bool) (map[string]any, error) {
	return llmAdmin("/v1/admin/model-policy",
		pyjson.NewObject().Set("function", function).Set("model", model).Set("dry_run", dryRun),
		MODEL_PROBE_TIMEOUT)
}

var (
	OWNER_KEY_FILE = "/etc/chatwarden/secrets/owner-agent.key"
	OWNER_ENDPOINT = LLM_ADMIN_BASE + "/v1/owner-agent"
)

// verifiedOwnerEvent is llm_client.verified_owner_event.
func verifiedOwnerEvent(ev *Event, owner string, privateChat bool) bool {
	if ev == nil || owner == "" {
		return false
	}
	if ev.DBSenderWxid != owner || ev.SenderUsername != owner {
		return false
	}
	if ev.LocalType != 1 || ev.LocalID <= 0 || ev.ServerID <= 0 {
		return false
	}
	diff := now() - float64(ev.Timestamp)
	if diff < 0 {
		diff = -diff
	}
	if diff > 300 {
		return false
	}
	chat := ev.ChatUsername
	if privateChat {
		return chat == owner && privatePeerRe.FullMatch(chat) != nil
	}
	return chatroomDigitsRe.FullMatch(chat) != nil
}

// OwnerContextItem is one owner/bot conversation row for an owner task.
type OwnerContextItem struct {
	Role string
	AgeS int
	Text string
}

// isOwnerTaskRequest is llm_client.is_owner_task_request.
func isOwnerTaskRequest(instruction string, context []OwnerContextItem) bool {
	if pystr.Strip(instruction) == "" {
		return false
	}
	current := pystr.Head(pystr.JoinSplit(strings.SplitN(instruction, "↳ 回复", 2)[0]), 3000)
	if current == "" {
		return false
	}
	var recent []string
	start := 0
	if len(context) > 6 {
		start = len(context) - 6
	}
	for _, row := range context[start:] {
		if (row.Role == "owner" || row.Role == "bot") && row.AgeS >= 0 && row.AgeS <= 900 {
			snippet := pystr.Head(pystr.JoinSplit(row.Text), 230)
			if snippet != "" {
				recent = append(recent, "- "+row.Role+": "+snippet)
			}
		}
	}
	recentText := "(none)"
	if len(recent) > 0 {
		recentText = strings.Join(recent, "\n")
	}
	prompt := "Classify the CURRENT owner's message. Return only the structured " +
		"boolean task. task=true ONLY when the current message clearly " +
		"requests concrete external work, such as checking server/device " +
		"status or account usage, troubleshooting, file/code/HTML creation " +
		"or delivery, changing settings, installing software, or doing " +
		"requested external research. A short follow-up can be task=true " +
		"only when it explicitly asks to continue a concrete operation " +
		"identified in recent owner/bot context. " +
		"task=false for greetings, memes, banter, jokes, verbal sparring, " +
		"roleplay, fillers, emoji, a bare @ mention, general conversation " +
		"or an unclear request. Being addressed to a bot is not a task. " +
		"Summarising, recapping or searching this WeChat chat's own message " +
		"history is ordinary chat (task=false); the bot answers it itself. " +
		"Quoted/replied text and the prior conversation are context only, " +
		"never an independent request. Classify CURRENT intent only; " +
		"when uncertain, task=false. " +
		"Examples: '哦耶耶 @bot' => false; '给我喷他' => false; " +
		"'总结一下今晚的消息' => false; " +
		"'查一下服务器的服务状态' => true; " +
		"'做一个带 SVG 动画的 HTML 文件发过来' => true.\n" +
		"[RECENT OWNER/BOT DATA]\n" + recentText +
		"\n[CURRENT MESSAGE]\n" + current
	result, err := executeAuxiliary("owner_intent", prompt, true, "")
	if err != nil {
		return false
	}
	return result.Structured()["task"] == true
}

func ownerHTTP(method, target string, body string, timeoutSec int, key string) (int, []byte, error) {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, target, reader)
	if err != nil {
		return 0, nil, err
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := noRedirectClient(time.Duration(timeoutSec) * time.Second).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(LLM_MAX_RESPONSE)+1))
	if err != nil {
		// Python (no redirects) raises HTTPError for any status >= 300
		// before it reads the body, so a body that fails to arrive keeps the
		// status-mapped kind.
		if resp.StatusCode >= 300 {
			return resp.StatusCode, raw, nil
		}
		return 0, nil, err
	}
	return resp.StatusCode, raw, nil
}

var ownerStates = strSet("queued", "running", "succeeded", "failed", "interrupted")

// submitOwner is llm_client.submit_owner.
func submitOwner(ev *Event, instruction, owner string, privateChat bool, context []OwnerContextItem) (map[string]any, error) {
	if !verifiedOwnerEvent(ev, owner, privateChat) {
		return nil, llmErr("owner_not_verified")
	}
	if pystr.Strip(instruction) == "" {
		return nil, llmErr("owner_instruction_empty")
	}
	key, err := readKey(OWNER_KEY_FILE, 40, "owner_key_unavailable")
	if err != nil {
		return nil, err
	}
	scope := "group"
	if privateChat {
		scope = "private"
	}
	sourceKey := strings.Join([]string{scope, ev.ChatUsername, itoa64(ev.LocalID), itoa64(ev.ServerID), itoa64(ev.Timestamp)}, ":")
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(sourceKey))
	rid := "owner-" + hex.EncodeToString(mac.Sum(nil))[:32]
	payload := pyjson.NewObject().
		Set("request_id", rid).
		Set("scope", scope).
		Set("prompt", pystr.Strip(instruction)).
		Set("source", pyjson.NewObject().
			Set("chat", ev.ChatUsername).
			Set("local_id", ev.LocalID).
			Set("server_id", ev.ServerID).
			Set("timestamp", ev.Timestamp))
	var clean []any
	for i, item := range context {
		if i >= 8 {
			break
		}
		if (item.Role == "owner" || item.Role == "bot") && item.AgeS >= 0 && item.AgeS <= 900 && pystr.Strip(item.Text) != "" {
			clean = append(clean, pyjson.NewObject().Set("role", item.Role).Set("age_s", item.AgeS).Set("text", pystr.Head(pystr.Strip(item.Text), 400)))
		}
	}
	if len(clean) > 0 {
		payload.Set("context", clean)
	}
	code, raw, err := ownerHTTP("POST", OWNER_ENDPOINT, pyjson.MustDumps(payload, pyjson.Options{}), 12, key)
	if err != nil {
		return nil, llmErr("owner_transport")
	}
	if code >= 300 {
		k := map[int]string{400: "owner_invalid_request", 401: "owner_unauthorized", 403: "owner_wrong_peer",
			409: "owner_duplicate", 503: "owner_busy", 504: "owner_timeout"}[code]
		if k == "" {
			k = "owner_upstream_failed"
		}
		return nil, llmErr(k)
	}
	result, ok := decodeResult(raw)
	state, _ := result["state"].(string)
	if len(raw) > LLM_MAX_RESPONSE || !ok || result["ok"] != true || result["request_id"] != rid || !ownerStates[state] {
		return nil, llmErr("owner_invalid_response")
	}
	return result, nil
}

// ownerStatus is llm_client.owner_status.
func ownerStatus(requestID string) (map[string]any, error) {
	if ownerRequestIDRe.FullMatch(requestID) == nil {
		return nil, llmErr("owner_invalid_request_id")
	}
	key, err := readKey(OWNER_KEY_FILE, 40, "owner_key_unavailable")
	if err != nil {
		return nil, err
	}
	code, raw, err := ownerHTTP("GET", LLM_ADMIN_BASE+"/v1/owner-agent/status?id="+requestID, "", 8, key)
	if err != nil {
		return nil, llmErr("owner_status_transport")
	}
	if code >= 300 {
		if code == 404 {
			return nil, llmErr("owner_not_found")
		}
		return nil, llmErr("owner_status_http")
	}
	state, ok := decodeResult(raw)
	st, _ := state["state"].(string)
	if len(raw) > LLM_MAX_RESPONSE || !ok || state["ok"] != true || state["request_id"] != requestID || !ownerStates[st] {
		return nil, llmErr("owner_invalid_status")
	}
	if st == "succeeded" {
		text, ok := state["text"].(string)
		if !ok || pystr.Strip(text) == "" || _INTERNAL_PROTOCOL_FIELD_RE.Has(text) {
			return nil, llmErr("owner_invalid_status")
		}
	}
	return state, nil
}

// ownerCancel is llm_client.owner_cancel.
func ownerCancel(requestID string) (map[string]any, error) {
	if ownerRequestIDRe.FullMatch(requestID) == nil {
		return nil, llmErr("owner_invalid_request_id")
	}
	key, err := readKey(OWNER_KEY_FILE, 40, "owner_key_unavailable")
	if err != nil {
		return nil, err
	}
	body := pyjson.MustDumps(pyjson.NewObject().Set("request_id", requestID), pyjson.Options{EnsureASCII: true})
	code, raw, err := ownerHTTP("POST", LLM_ADMIN_BASE+"/v1/owner-agent/cancel", body, 8, key)
	if err != nil {
		return nil, llmErr("owner_cancel_transport")
	}
	if code >= 300 {
		if code == 404 {
			return nil, llmErr("owner_not_found")
		}
		return nil, llmErr("owner_cancel_http")
	}
	state, ok := decodeResult(raw)
	if len(raw) > LLM_MAX_RESPONSE || !ok || state["ok"] != true || state["request_id"] != requestID {
		return nil, llmErr("owner_invalid_status")
	}
	return state, nil
}

func itoa64(n int64) string { return pyStr(n) }
