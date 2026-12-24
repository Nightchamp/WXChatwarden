// v3.224: choose the web search service with "/设置 搜索 …". The gateway owns
// the list of services, tests a candidate with a real search and keeps the
// choice; the bot knows no service by name (see PORTING.md).
package cw

import (
	"fmt"
	"strings"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pyrt"
	"wxchatwarden/bot/internal/pystr"
)

const (
	v3224Command    = "搜索"
	v3224Default    = "default"
	v3224HelpAnchor = "/设置 <自然语言> —— "
	v3224HelpLines  = "/设置 搜索 —— 查看联网搜索用的服务和可选项\n" +
		"/设置 搜索 <名称>|默认 —— 切换搜索服务；先实测，通过后需确认（名称以“/设置 搜索”列出的为准）\n"
	v3224Unavailable = "网关暂时不可用，或不支持选择搜索服务。没有改动"
	v3224MaxLabel    = 40
	v3224MaxNote     = 200
	v3224MaxListed   = 20
)

var (
	osSearchIdentity = osIdentity{"联网搜索", ""}
	v3224IDRe        = pyre.MustCompile(`[A-Za-z0-9][A-Za-z0-9._-]{0,31}`)
)

func v3224SearchProviderEnabled() bool { return pyrt.EnvOn("CW_V3224_SEARCH_PROVIDER", "0") }

type searchService struct{ id, label string }

// searchState is what the gateway reports about web search.
type searchState struct {
	current  string
	services []searchService
	note     string
}

func (s searchState) find(name string) (searchService, bool) {
	want := pystr.Casefold(name)
	if name == "默认" {
		want = v3224Default
	}
	for _, service := range s.services {
		if pystr.Casefold(service.id) == want {
			return service, true
		}
	}
	return searchService{}, false
}

// v3224Structured tells the exact command from a sentence such as
// "/设置 搜索 一下…", which goes to the natural-language path.
func v3224Structured(args []string) bool {
	return v3224SearchProviderEnabled() &&
		(len(args) == 0 || (len(args) == 1 && (args[0] == "默认" || v3224IDRe.FullMatch(args[0]) != nil)))
}

func v3224Help(help string) string {
	if !v3224SearchProviderEnabled() {
		return help
	}
	return strings.Replace(help, v3224HelpAnchor, v3224HelpLines+v3224HelpAnchor, 1)
}

func parseSearchState(r map[string]any) (searchState, error) {
	var s searchState
	items, ok := r["providers"].([]any)
	s.current, _ = r["provider"].(string)
	if !ok || s.current == "" {
		return s, llmErr("invalid_response")
	}
	for _, it := range items {
		m, _ := it.(map[string]any)
		id, _ := m["id"].(string)
		label, _ := m["label"].(string)
		if v3224IDRe.FullMatch(id) == nil {
			continue
		}
		s.services = append(s.services, searchService{id, pyrt.OrStr(pystr.Head(pystr.JoinSplit(label), v3224MaxLabel), id)})
	}
	note, _ := r["note"].(string)
	s.note = pystr.Head(pystr.JoinSplit(note), v3224MaxNote)
	return s, nil
}

func adminSearchState() (searchState, error) {
	r, err := llmAdmin("/v1/admin/search-policy", nil, 20)
	if err != nil {
		return searchState{}, err
	}
	return parseSearchState(r)
}

func adminSetSearch(id string, dryRun bool) (map[string]any, error) {
	return llmAdmin("/v1/admin/search-policy",
		pyjson.NewObject().Set("provider", id).Set("dry_run", dryRun), MODEL_PROBE_TIMEOUT)
}

func (o *OwnerSettings) search(args []string) error {
	state, err := adminSearchState()
	if err != nil {
		if e, ok := asLLMError(err); ok {
			pyrt.Log("[v3.224-search] failed=yes error=" + e.Kind + " changed=no")
			o.reply(v3224Unavailable)
			return nil
		}
		return err
	}
	if len(args) == 0 {
		o.reply(state.text())
		return nil
	}
	service, ok := state.find(args[0])
	switch {
	case !ok:
		o.reply("没有这个搜索服务。" + state.text())
	case service.id == state.current:
		o.reply("现在用的就是 " + service.label + "，没有改动")
	case service.id == v3224Default:
		o.setPending(osSearchIdentity, "search_set", "联网搜索恢复默认（"+service.label+"）", nil, service, "", "")
	default:
		o.probeSearchAsync(service)
	}
	return nil
}

func (s searchState) text() string {
	current := s.current
	if service, ok := s.find(s.current); ok {
		current = service.label
	}
	lines := []string{"联网搜索（全局）：" + current, "可选："}
	for n, service := range s.services {
		if n == v3224MaxListed {
			lines = append(lines, fmt.Sprintf("……共 %d 个，其余的直接写名称", len(s.services)))
			break
		}
		name := service.id
		if name == v3224Default {
			name = "默认"
		}
		if name != service.label {
			name += "（" + service.label + "）"
		}
		lines = append(lines, "- "+name)
	}
	if s.note != "" {
		lines = append(lines, s.note)
	}
	return strings.Join(append(lines, "切换：/设置 搜索 <名称>|默认"), "\n")
}

func (o *OwnerSettings) probeSearchAsync(service searchService) {
	o.reply("正在用 " + service.label + " 实测一次真实搜索，通常需要 10–60 秒……")
	o.async(func() {
		result, err := adminSetSearch(service.id, true)
		if err != nil {
			pyrt.Log("[v3.224-search] provider=" + service.id + " probe_failed=yes error=" + pyrt.ErrName(err))
			o.reply(v3224Unavailable)
			return
		}
		probe := osProbeOf(result)
		osProbeLog("v3.224-search", v3224Command, service.id, probe)
		if !pyrt.Truthy(probe["ok"]) {
			o.reply(service.label + " 没通过实测：" + v3224Reason(probe) + "。没有改动")
			return
		}
		summary := "联网搜索改用 " + service.label + "（实测通过，用时 " + pyStrAny(probe["seconds"]) + " 秒）"
		p := &osPending{identity: osSearchIdentity, kind: "search_set", summary: summary, value: service, created: o.clock()}
		if !o.askPending(p, nil, false) {
			pyrt.Log("[v3.224-search] waiting=other changed=no")
			o.reply(summary + "，但你还有别的操作待确认，这次没有改动。先回复“确认”或“取消”处理那一个，再重发刚才的搜索命令")
		}
	})
}

func v3224Reason(probe map[string]any) string {
	reason := osReason(probe)
	switch probe["reason"] {
	case "capability_check_failed":
		reason = "没有用它搜到结果"
	case "no_results":
		reason = "搜索服务有回应，但没有可用的结果（检查结果字段的配置）"
	case "search_failed":
		reason = "搜索服务调用失败（检查地址、密钥和额度）"
	}
	if model := pyStrOr(probe["model"]); model != "" {
		reason += "（模型 " + model + "）"
	}
	return reason
}

// setSearch commits a confirmed choice and says what is known to be true.
func (o *OwnerSettings) setSearch(service searchService) (text string, changed bool) {
	done := "联网搜索已改用 " + service.label + "，新对话立即生效"
	result, err := adminSetSearch(service.id, false)
	if err == nil && result["committed"] != true {
		return service.label + " 复核没通过（" + v3224Reason(osProbeOf(result)) + "）。没有改动", false
	}
	if err == nil && result["provider"] == service.id {
		return done, true
	}
	// The gateway may have saved the choice although its answer was lost.
	pyrt.Log("[v3.224-search] provider=" + service.id + " commit_unclear=yes error=" + pyrt.ErrName(err))
	state, stateErr := adminSearchState()
	if stateErr != nil {
		return "没有收到网关的确认，不确定有没有切换。稍后发 /设置 搜索 核对", false
	}
	if state.current == service.id {
		return done, true
	}
	return "没有收到网关的确认，目前还没有切换。稍后发 /设置 搜索 再核对一次", false
}
