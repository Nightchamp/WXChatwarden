// Port of bot/chatwarden/llm_client.py.
package cw

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

var (
	LLM_ENDPOINT = pyrt.EnvStr("CW_LLM_ENDPOINT", "http://127.0.0.1:8643/v1/execute")
	LLM_KEY_FILE = secretFile("CW_LLM_KEY_FILE", "gateway.key")
	// GATEWAY_DIR is the gateway's install directory; a reply naming it
	// leaked internals.
	GATEWAY_DIR        = pyrt.OrStr(pystr.Strip(pyrt.EnvStr("CW_GATEWAY_DIR", "")), "/opt/chatwarden/gateway")
	LLM_TIMEOUT        = 130
	LLM_VISION_TIMEOUT = 140
	LLM_MAX_RESPONSE   = 2 * 1024 * 1024
	_LLM_EPOCH         = tokenHex(8)
	// MODEL_TOKEN is llm_client.MODEL_TOKEN.
	MODEL_TOKEN        = "⟦cw-model-" + tokenHex(8) + "⟧"
	_LLM_ACTIVE        int
	_LLM_LOCK          sync.Mutex
	SESSION_TURN_LIMIT = pyrt.MaxI(2, pyrt.MinI(6, pyrt.EnvInt("CW_LLM_SESSION_TURNS", "3")))
)

var AUX_TIMEOUTS = map[string]int{
	"classifier": 14, "owner_intent": 26,
	"history_metadata": 30, "personality": 75,
	"personality_random": 75, "welcome": 55, "proactive": 90, "history_summary": 140,
	"voice_transcript": 65, "settings_intent": 60, "memory_extract": 140,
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
	"memory_extract":     {"items", "summary"},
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
	return pyrt.PyStr(v)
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

// REFERENCE_URLS is the optional link reading (CW_LLM_REFERENCE_URLS=1; the
// gateway must accept "urls"): formal, private and research requests name
// up to two links of the current message and its quote, and the gateway
// reads them and appends the text as untrusted reference data.
var REFERENCE_URLS = pyrt.StrSet("1", "true", "yes", "on")[strings.ToLower(pystr.Strip(pyrt.EnvStr("CW_LLM_REFERENCE_URLS", "")))]

const LINK_LIMIT = 2

// linkRe and linkTrailing are llm_client._LINK_RE and _LINK_TRAILING, a
// strict subset of such a gateway's request check.
var linkRe = pyre.MustCompile(`https?://[^\s\x00-\x1f\x7f<>"'` + "`" + `，。！？；：、（）【】《》「」『』“”‘’…]+`)

const linkTrailing = ".,;:!?)]}'\"*_~"

// referenceURLs is llm_client.reference_urls.
func referenceURLs(text string) []string {
	if !REFERENCE_URLS {
		return nil
	}
	var urls []string
	for _, url := range linkRe.FindAll(text) {
		url = strings.TrimRight(url, linkTrailing)
		parts := strings.SplitN(url, "/", 4)
		if pystr.Len(url) <= 2000 && len(parts) > 2 && strings.Contains(parts[2], ".") && !slices.Contains(urls, url) {
			urls = append(urls, url)
			if len(urls) >= LINK_LIMIT {
				break
			}
		}
	}
	return urls
}

// linksLogField is llm_client.links_log_field.
func linksLogField(result LLMResult) string {
	if !REFERENCE_URLS {
		return ""
	}
	links := orPy(result, "links")
	if links == "" {
		links = "-"
	}
	return " links=" + links
}

func withURLs(payload *pyjson.Object, urls []string) *pyjson.Object {
	if len(urls) > 0 && REFERENCE_URLS {
		payload.Set("urls", urls[:pyrt.MinI(LINK_LIMIT, len(urls))])
	}
	return payload
}

// executeFormal is llm_client.execute_formal.
func executeFormal(cfg pyrt.GroupCfg, prompt string, explicit bool, urls []string) (LLMResult, error) {
	chat := pystr.Strip(pyrt.CfgString(cfg, "chat_username"))
	if !strings.HasSuffix(chat, "@chatroom") || !pystr.IsDigit(chat[:len(chat)-9]) {
		return nil, llmErr("unpinned_group")
	}
	return executeText("formal", chat, prompt, explicit, urls)
}

// executePrivate is llm_client.execute_private.
func executePrivate(cfg pyrt.GroupCfg, prompt string, explicit bool, urls []string) (LLMResult, error) {
	peer := pyrt.CfgString(cfg, "chat_username")
	if privatePeerRe.FullMatch(peer) == nil || cfg["name"] != "private:"+peer {
		return nil, llmErr("invalid_private_identity")
	}
	scope := "private:" + peer
	// v3.217: a contact with its own persona gets its own gateway session
	// per persona text, so earlier turns under another persona are not replayed.
	if tag := pyrt.CfgString(cfg, "v3217_session_tag"); tag != "" {
		scope += ":persona-" + tag
	}
	return executeText("private", scope, prompt, explicit, urls)
}

func executeText(kind, scope, prompt string, explicit bool, urls []string) (LLMResult, error) {
	payload := pyjson.NewObject().
		Set("task_kind", kind).
		Set("request_id", "bot-"+tokenHex(16)).
		Set("session_key", "chatwarden:"+_LLM_EPOCH+":"+scope).
		Set("prompt", prompt).
		Set("explicit", explicit)
	return llmExecute(withURLs(payload, urls), LLM_TIMEOUT, false)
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
		if pystr.Len(transcript) > 20000 || strings.Contains(strings.ToLower(transcript), "<think>") || strings.Contains(transcript, GATEWAY_DIR) {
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
		return strings.Contains(strings.ToLower(v), "<think>") || strings.Contains(v, GATEWAY_DIR)
	}
	if kind == "memory_extract" {
		// v3.214: both fields may be empty (nothing new to remember).
		return pystr.Len(values["items"]) <= 12000 && pystr.Len(values["summary"]) <= 300 &&
			!bad(values["items"]) && !bad(values["summary"])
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
func executeResearch(prompt string, urls []string) (LLMResult, error) {
	payload := pyjson.NewObject().
		Set("task_kind", "research").
		Set("request_id", "bot-"+tokenHex(16)).
		Set("prompt", prompt).
		Set("explicit", true)
	return llmExecute(withURLs(payload, urls), 320, false)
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
