// Owner settings: model routing per function and model probes (owner_settings.py).
package cw

import (
	"fmt"
	"sort"
	"strings"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

func modelBaseID(modelID string) string {
	base, _, _ := strings.Cut(modelID, "@")
	return base
}

func modelWithChannel(modelID string) string {
	_, ch := modelChannel(modelID)
	return modelID + "（" + ch + "）"
}

// osHelpGroups are the two group names in the natural-language examples of
// the help text (CW_SETTINGS_EXAMPLE_GROUPS="first,second").
var osHelpGroups = func() []string {
	var out []string
	for _, part := range strings.Split(pyrt.EnvStr("CW_SETTINGS_EXAMPLE_GROUPS", ""), ",") {
		if p := pyrt.Strip(part); p != "" {
			out = append(out, p)
		}
	}
	if len(out) != 2 {
		return []string{"小卫士群", "小明同学"}
	}
	return out
}()

var OWNER_SETTINGS_HELP = "私聊设置命令（仅主人可用）：\n" +
	"/设置 状态 —— 总览和群编号\n" +
	"/设置 <群号> —— 查看该群设置\n" +
	"/设置 私聊 —— 私聊总览：默认开关、单独设置的人、最近私聊的人（带 #编号）\n" +
	"/设置 私聊 开|关 —— 除主人外私聊的默认开关（没单独设置的人按它走）\n" +
	"/设置 私聊 保密 开|关 —— 所有私聊（含主人）的后台配置保密，含义同群设置\n" +
	"/设置 私聊 搜 <关键词> —— 搜索联系人，结果带 #编号（5分钟内有效）\n" +
	"/设置 私聊 #编号 开|关|默认 —— 单独设置这个人；默认=取消单独设置、跟随默认开关\n" +
	"/设置 私聊 【名字】 开|关|默认 —— 按名字单独设置（错别字也能认，不唯一时让你选）\n" +
	"/设置 私聊 #编号 忘记 或 【名字】 忘记 —— 清除机器人对这个人的私聊记忆（摘要和存档），开关不变\n" +
	"/设置 <群号> 总开关 开|关 —— 关=完全不处理：不记录、不回复（需确认）；新拉进的群默认关\n" +
	"/设置 <群号> 主动发言 开|关\n" +
	"/设置 <群号> 主动冷却 <时长>|默认 —— 任意机器人发言后多久可主动发言\n" +
	"/设置 <群号> 主动间隔 <时长>|默认 —— 两次主动发言的最小间隔\n" +
	"/设置 <群号> 欢迎 开|关 —— 入群欢迎\n" +
	"/设置 <群号> 保密 开|关 —— 后台配置保密；关=被问到时如实说出实际回答的模型名（提示词、工具、路径、密钥等仍保密）\n" +
	"/设置 <群号> 人格 —— 查看完整人格\n" +
	"/设置 <群号> 人格 默认|随机|<人格要求> —— 预览后需确认\n" +
	"/设置 <群号> 成员 <关键词> —— 搜索成员，结果带 #编号（5分钟内有效）\n" +
	"/设置 <群号> 成员 #编号 —— 查看该成员\n" +
	"/设置 <群号> 成员 #编号 称呼 <称呼>|清除\n" +
	"/设置 <群号> 成员 #编号 认证 <标签>|取消 —— 需确认\n" +
	"/设置 <群号> 成员 #编号 画像 —— 主人设定 + 跨群整理画像\n" +
	"/设置 <群号> 成员 #编号 画像 加 <内容>|删 <编号>|重建|清空 —— 清空需确认\n" +
	"/设置 <群号> 群记忆 —— 群内设定 + 整理后的群记忆\n" +
	"/设置 <群号> 群记忆 加 <内容>|删 <编号>|重建 —— 删除需确认\n" +
	"/设置 模型 —— 各功能当前使用的模型（全局）\n" +
	"/设置 模型 列表 [关键词] —— 可用模型，按来源分组带编号（10分钟内有效）\n" +
	"/设置 模型 <功能> <编号|模型名> —— 先实测验证，通过后需确认\n" +
	"/设置 模型 <功能>、<功能>… <编号|模型名> —— 多个功能一起换，逐项实测，只换通过的\n" +
	"/设置 模型 <功能>[、<功能>…]|全部 默认 —— 恢复默认模型（需确认）\n" +
	"功能：聊天 搜索 研究 主动 识图 语音 判定 记忆 人设\n" +
	"/设置 <自然语言> —— 直接描述，如“/设置 把" + osHelpGroups[0] + "的主动发言关掉”“/设置 看看" + osHelpGroups[1] + "里graceless的画像”；" +
	"群名、成员名有错别字也能认；查看类直接执行，修改类列出后回复“确认”执行\n" +
	"确认 / 取消 —— 处理待确认操作（2分钟内有效）\n" +
	"时长示例：2400、40分钟、1小时"

// osModelFunctions parses function tokens; nil means "not functions".
func osModelFunctions(tokens []string) []string {
	var pieces []string
	for _, t := range tokens {
		for _, p := range osFunctionSepRe.Split(t) {
			if p != "" {
				pieces = append(pieces, v3223FunctionName(p))
			}
		}
	}
	if len(pieces) == 0 {
		return nil
	}
	names := osModelFunctionNames()
	for _, p := range pieces {
		if !pyrt.ContainsStr(names, p) && p != "全部" {
			return nil
		}
	}
	if pyrt.ContainsStr(pieces, "全部") {
		return names
	}
	var out []string
	for _, f := range names {
		if pyrt.ContainsStr(pieces, f) {
			out = append(out, f)
		}
	}
	return out
}

func osFunctionsLabel(functions []string) string {
	if strings.Join(functions, "\x00") == strings.Join(osModelFunctionNames(), "\x00") {
		return "所有功能"
	}
	return strings.Join(functions, "、")
}

func (o *OwnerSettings) model(args []string) error {
	err := func() error {
		switch {
		case len(args) == 0:
			text, err := osModelPolicyText()
			if err != nil {
				return err
			}
			o.reply(text)
		case args[0] == "列表" && len(args) <= 2:
			q := ""
			if len(args) == 2 {
				q = args[1]
			}
			text, err := o.modelListText(q)
			if err != nil {
				return err
			}
			o.reply(text)
		case len(args) >= 2 && args[len(args)-1] == "默认" && len(osModelFunctions(args[:len(args)-1])) > 0:
			fns := osModelFunctions(args[:len(args)-1])
			o.setPending(osModelIdentity, "model_default", osFunctionsLabel(fns)+" 恢复默认模型", nil, fns, "", "")
		case len(args) >= 2 && len(osModelFunctions(args[:len(args)-1])) > 0:
			model, ok := o.modelChoice(args[len(args)-1])
			if !ok {
				o.reply("编号无效或已过期，先发 /设置 模型 列表")
				return nil
			}
			fns := osModelFunctions(args[:len(args)-1])
			if len(fns) == 1 {
				o.probeAsync(fns[0], model)
			} else {
				o.probeBatchAsync(fns, model)
			}
		default:
			o.reply("用法：/设置 模型 [列表 [关键词]] | <功能>[、<功能>…] <编号|模型名> | <功能>[、<功能>…]|全部 默认\n" +
				"功能：" + strings.Join(osModelFunctionNames(), " "))
		}
		return nil
	}()
	if e, ok := asLLMError(err); ok {
		pyrt.Log("[v3.175-owner-model] failed=yes error=" + e.Kind + " changed=no")
		o.reply("模型网关暂时不可用，没有改动")
		return nil
	}
	return err
}

func osModelPolicyText() (string, error) {
	policy, err := adminModelPolicy()
	if err != nil {
		return "", err
	}
	refreshModelSources(func() ([]map[string]any, error) { return adminModels("") })
	lines := []string{"各功能模型（全局，默认=" + MODEL_MENU_DEFAULT + "）："}
	for _, name := range osModelFunctionNames() {
		value := "default"
		if pyrt.Truthy(policy[name]) {
			value = pyrt.PyStr(policy[name])
		}
		if value == "default" {
			lines = append(lines, name+"：默认")
		} else if name == v3223TaskFunction && value == "unreadable" {
			lines = append(lines, name+"：设置读取失败，暂不执行管理员任务")
		} else {
			lines = append(lines, name+"："+modelWithChannel(value))
		}
	}
	lines = append(lines, "切换：/设置 模型 列表 [关键词]，再 /设置 模型 <功能> <编号>")
	return strings.Join(lines, "\n"), nil
}

func (o *OwnerSettings) modelListText(query string) (string, error) {
	needle := pystr.Casefold(query)
	catalog, err := adminModels("")
	if err != nil {
		return "", err
	}
	rememberModelSources(catalog)
	var items []map[string]any
	for _, i := range catalog {
		id := pyrt.PyStr(i["id"])
		_, ch := modelChannel(id)
		if needle == "" || strings.Contains(pystr.Casefold(id), needle) ||
			strings.Contains(pystr.Casefold(pyStrOr(i["label"])), needle) || strings.Contains(pystr.Casefold(ch), needle) {
			items = append(items, i)
		}
	}
	type rank struct {
		r             int64
		channel, base string
		effortRank    int
		effort        string
	}
	rankOf := func(item map[string]any) rank {
		mid := pyStrOr(item["id"])
		r, ch := modelChannel(mid)
		base, effort, _ := strings.Cut(mid, "@")
		er, ok := osEffortOrder[effort]
		if !ok {
			er = 8
		}
		return rank{r, ch, base, er, effort}
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := rankOf(items[i]), rankOf(items[j])
		switch {
		case a.r != b.r:
			return a.r < b.r
		case a.channel != b.channel:
			return a.channel < b.channel
		case a.base != b.base:
			return a.base < b.base
		case a.effortRank != b.effortRank:
			return a.effortRank < b.effortRank
		}
		return a.effort < b.effort
	})
	if len(items) == 0 {
		return "没有匹配的模型，换个关键词试试（也可" + MODEL_MENU_SEARCH_HINT + "）", nil
	}
	shown := items[:pyrt.MinI(OS_MODEL_LIST_LIMIT, len(items))]
	var ids []string
	for _, i := range shown {
		ids = append(ids, pyrt.PyStr(i["id"]))
	}
	o.mu.Lock()
	o.modelList = &osSelection{wxids: ids, created: o.clock()}
	o.mu.Unlock()
	head := fmt.Sprintf("可用模型（共 %d 个", len(items))
	if query != "" {
		head += "，关键词：" + query
	}
	lines := []string{head + "）："}
	channel := "\x00"
	for n, id := range ids {
		_, current := modelChannel(id)
		if current != channel {
			channel = current
			lines = append(lines, "【"+channel+"】")
		}
		lines = append(lines, fmt.Sprintf("%d. %s%s", n+1, id, modelNote(id)))
	}
	if len(items) > len(shown) {
		lines = append(lines, fmt.Sprintf("……只显示前 %d 个，加关键词缩小范围，如 /设置 模型 列表 gmail", len(shown)))
	}
	lines = append(lines, "@后缀=推理强度；用法：/设置 模型 <功能> <编号>（10分钟内有效）")
	return strings.Join(lines, "\n"), nil
}

func (o *OwnerSettings) modelChoice(token string) (string, bool) {
	if !osIsGroupToken(token) {
		if osModelNameRe.FullMatch(token) != nil {
			return token, true
		}
		return "", false
	}
	o.mu.Lock()
	listing := o.modelList
	o.mu.Unlock()
	if listing == nil || o.clock()-listing.created > OS_MODEL_LIST_TTL {
		return "", false
	}
	n, _ := pystr.Atoi(token)
	if n < 1 || n > len(listing.wxids) {
		return "", false
	}
	return listing.wxids[n-1], true
}

func osProbeOf(result map[string]any) map[string]any {
	if p, ok := result["probe"].(map[string]any); ok {
		return p
	}
	return map[string]any{}
}

func osReason(probe map[string]any) string {
	key := pyStrAny(probe["reason"])
	if r, ok := osModelReasons[key]; ok {
		return r
	}
	return pyrt.OrStr(pyStrOr(probe["reason"]), "未知原因")
}

func osProbeLog(tag, function, model string, probe map[string]any) {
	ok := "no"
	if pyrt.Truthy(probe["ok"]) {
		ok = "yes"
	}
	reason := ""
	if v, has := probe["reason"]; has {
		reason = pyStrAny(v)
	}
	pyrt.Log("[" + tag + "] function=" + function + " model=" + pyrt.Repr(model) + " probe_ok=" + ok + " reason=" + reason)
}

func (o *OwnerSettings) probeAsync(function, model string) {
	o.reply("正在实测 " + model + " 能否胜任「" + function + "」，通常需要 10–60 秒（研究最长约3分钟）……")
	o.async(func() {
		result, err := adminSetModel(function, model, true)
		if err != nil {
			if e, ok := asLLMError(err); ok {
				pyrt.Log("[v3.175-owner-model] function=" + function + " probe_failed=yes error=" + e.Kind)
				o.reply("模型网关暂时不可用，没有改动")
				return
			}
			pyrt.Log("[v3.175-owner-model] function=" + function + " probe_failed=yes error=" + pyrt.ErrName(err))
			o.reply("验证出错，没有改动")
			return
		}
		probe := osProbeOf(result)
		osProbeLog("v3.175-owner-model", function, model, probe)
		if !pyrt.Truthy(probe["ok"]) {
			reason := osReason(probe)
			if probe["reason"] == "too_slow" {
				reason += "（用时 " + pyStrAny(probe["seconds"]) + " 秒，上限 " + pyStrAny(probe["limit"]) + " 秒）"
			}
			o.reply(model + " 没通过「" + function + "」验证：" + reason + "。没有改动")
			return
		}
		o.askModelSet("「"+function+"」改用 "+modelWithChannel(model)+"（实测通过，用时 "+pyStrAny(probe["seconds"])+" 秒）",
			osModelSet{[]string{function}, model, true})
	})
}

// osModelSet is the pending value of model_set.
type osModelSet struct {
	functions []string
	model     string
	single    bool
}

// askModelSet asks the owner to confirm a model that passed its test. The
// test ends in the background, so it never takes the place of an operation
// the owner may be confirming right now.
func (o *OwnerSettings) askModelSet(summary string, set osModelSet) {
	p := &osPending{identity: osModelIdentity, kind: "model_set", summary: summary, value: set, created: o.clock()}
	if o.askPending(p, nil, false) {
		return
	}
	pyrt.Log("[v3.223-owner-model] waiting=other changed=no")
	o.reply(summary + "，但你还有别的操作待确认，这次没有改动。先回复“确认”或“取消”处理那一个，再重发刚才的模型命令（刚通过的实测10分钟内不用重做）")
}

func (o *OwnerSettings) probeBatchAsync(functions []string, model string) {
	label := osFunctionsLabel(functions)
	o.reply(fmt.Sprintf("正在逐项实测 %s 能否胜任「%s」，每项通常 10–60 秒（研究最长约3分钟），共 %d 项……", model, label, len(functions)))
	o.async(func() {
		type pass struct{ f, sec string }
		var passed []pass
		var failed [][2]string
		for _, function := range functions {
			result, err := adminSetModel(function, model, true)
			if err != nil {
				if e, ok := asLLMError(err); ok {
					pyrt.Log("[v3.182-owner-model] function=" + function + " probe_failed=yes error=" + e.Kind)
					failed = append(failed, [2]string{function, "模型网关暂时不可用"})
				} else {
					pyrt.Log("[v3.182-owner-model] function=" + function + " probe_failed=yes error=" + pyrt.ErrName(err))
					failed = append(failed, [2]string{function, "验证出错"})
				}
				continue
			}
			probe := osProbeOf(result)
			osProbeLog("v3.182-owner-model", function, model, probe)
			if pyrt.Truthy(probe["ok"]) {
				passed = append(passed, pass{function, pyStrAny(probe["seconds"])})
				continue
			}
			reason := osReason(probe)
			if probe["reason"] == "too_slow" {
				reason += "（用时 " + pyStrAny(probe["seconds"]) + " 秒，上限 " + pyStrAny(probe["limit"]) + " 秒）"
			}
			failed = append(failed, [2]string{function, reason})
			if probe["reason"] == "unknown_model" {
				break
			}
		}
		var ft []string
		for _, f := range failed {
			ft = append(ft, f[0]+"："+f[1])
		}
		failedText := strings.Join(ft, "；")
		if len(passed) == 0 {
			o.reply(model + " 没通过「" + label + "」验证（" + failedText + "）。没有改动")
			return
		}
		var ok, parts []string
		for _, p := range passed {
			ok = append(ok, p.f)
			parts = append(parts, p.f+" "+p.sec+" 秒")
		}
		summary := "「" + osFunctionsLabel(ok) + "」改用 " + modelWithChannel(model) + "（实测通过：" + strings.Join(parts, "，") + "）"
		if len(failed) > 0 {
			summary += "；未通过、保持不变：" + failedText
		}
		o.askModelSet(summary, osModelSet{ok, model, false})
	})
}
