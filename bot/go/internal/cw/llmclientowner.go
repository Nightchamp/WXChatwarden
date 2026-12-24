// Gateway client: admin model endpoints and owner background jobs (llm_client.py).
package cw

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pystr"
)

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
	return llmAdminKey(path, body, timeoutSec, key)
}

func llmAdminKey(path string, body *pyjson.Object, timeoutSec int, key string) (map[string]any, error) {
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
	body := pyjson.NewObject().Set("function", function).Set("model", model).Set("dry_run", dryRun)
	if function == v3223TaskFunction {
		// Owner tasks run as root, so their model takes the owner key.
		key, err := readKey(OWNER_KEY_FILE, 40, "owner_key_unavailable")
		if err != nil {
			return nil, err
		}
		return llmAdminKey("/v1/admin/model-policy", body, MODEL_PROBE_TIMEOUT, key)
	}
	return llmAdmin("/v1/admin/model-policy", body, MODEL_PROBE_TIMEOUT)
}

var (
	OWNER_KEY_FILE = secretFile("CW_OWNER_KEY_FILE", "owner-agent.key")
	// SERVER_NAME is the owner's server name for one owner-intent example;
	// empty keeps the generic wording.
	SERVER_NAME    = pystr.Strip(pyrt.EnvStr("CW_SERVER_NAME", ""))
	OWNER_ENDPOINT = LLM_ADMIN_BASE + "/v1/owner-agent"
)

// verifiedOwnerEvent is llm_client.verified_owner_event.
func verifiedOwnerEvent(ev *store.Event, owner string, privateChat bool) bool {
	if ev == nil || owner == "" {
		return false
	}
	if ev.DBSenderWxid != owner || ev.SenderUsername != owner {
		return false
	}
	if !oqOwnerMessageType(ev) || ev.LocalID <= 0 || ev.ServerID <= 0 {
		return false
	}
	diff := pyrt.Now() - float64(ev.Timestamp)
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
		"'查一下" + func() string {
		if SERVER_NAME != "" {
			return " " + SERVER_NAME + " "
		}
		return "服务器"
	}() + "的服务状态' => true; " +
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

var ownerStates = pyrt.StrSet("queued", "running", "succeeded", "failed", "interrupted")

// submitOwner is llm_client.submit_owner.
func submitOwner(ev *store.Event, instruction, owner string, privateChat bool, context []OwnerContextItem) (map[string]any, error) {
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

func itoa64(n int64) string { return pyrt.PyStr(n) }
