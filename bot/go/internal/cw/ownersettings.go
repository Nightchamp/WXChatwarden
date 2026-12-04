// Port of bot/chatwarden/owner_settings.py: owner-only private /设置
// commands. Parsing is deterministic; natural-language requests are
// translated by the settings_intent task into the same commands.
package cw

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

const (
	OS_COMMAND            = "/设置"
	OS_CONFIRM_TTL        = 120.0
	OS_SELECTION_TTL      = 300.0
	OS_SEARCH_LIMIT       = 10
	osSpaces              = " \t\r\n    　"
	osSpaceClass          = "[ \\t\\r\\n    　]"
	OS_PRIVATE_LIST_LIMIT = 10
	OS_MODEL_LIST_TTL     = 600.0
	OS_MODEL_LIST_LIMIT   = 40
	OS_NL_MAX_COMMANDS    = 5
	OS_NL_MAX_TEXT        = 1000
	OS_NL_CONTEXT_TTL     = 300.0
	OS_FUZZY_MIN_SCORE    = 0.5
	OS_FUZZY_MARGIN       = 0.1
	osDefaultCooldown     = 2400.0
)

var (
	osOn             = strSet("开", "开启", "打开", "on", "1", "是")
	osOff            = strSet("关", "关闭", "off", "0", "否")
	osUnitSeconds    = map[string]int{"": 1, "秒": 1, "s": 1, "分": 60, "分钟": 60, "min": 60, "m": 60, "小时": 3600, "时": 3600, "h": 3600}
	osDurationRe     = pyre.MustCompile(`^(\d{1,6})(秒|s|分钟|分|min|m|小时|时|h)?$`, pyre.I)
	osCooldownKeys   = map[string]string{"主动冷却": "proactive_any_bot_cooldown_sec", "主动间隔": "proactive_send_cooldown_sec"}
	osWS             = osSpaceClass + "+"
	osPersonalityRe  = pyre.MustCompile(`^/设置`+osWS+`\d{1,3}`+osWS+`人格`+osWS+`(.+)$`, pyre.S)
	osProfileAddRe   = pyre.MustCompile(`^/设置`+osWS+`\d{1,3}`+osWS+`成员`+osWS+`#\d{1,2}`+osWS+`画像`+osWS+`加`+osWS+`(.+)$`, pyre.S)
	osGroupMemAddRe  = pyre.MustCompile(`^/设置`+osWS+`\d{1,3}`+osWS+`群记忆`+osWS+`加`+osWS+`(.+)$`, pyre.S)
	osMemberRefRe    = pyre.MustCompile(`^#(\d{1,2})$`)
	osPrivateNameRe  = pyre.MustCompile(`^/设置`+osWS+`私聊`+osSpaceClass+`*【([^】]{1,40})】`+osSpaceClass+`*(\S+)$`, pyre.S)
	osPrivateActions = strSet("开", "开启", "打开", "on", "1", "是", "关", "关闭", "off", "0", "否", "默认", "忘记")
	osValueErrors    = map[string]string{
		"sensitive": "这条内容疑似敏感信息，没有保存",
		"full":      "已达上限，先删除再添加",
		"duplicate": "已经有这条了",
		"empty":     "内容不能为空",
		"index":     "编号无效，先重新查看列表",
		"missing":   "这条已经不存在了，先重新查看列表",
	}
	MODEL_FUNCTIONS = []string{"聊天", "搜索", "研究", "主动", "识图", "语音", "判定", "记忆", "人设"}
	osModelIdentity = osIdentity{"全局模型", ""}
	osNLIdentity    = osIdentity{"自然语言设置", ""}
	osNLManualKinds = strSet("personality_set", "personality_default")
	osSwitchItems   = strSet("总开关", "主动发言", "欢迎", "保密")
	osFreeItems     = strSet("人格", "成员", "群记忆")
	osNLMemberRe    = pyre.MustCompile(`^(/设置`+osSpaceClass+`+(\d{1,3})`+osSpaceClass+`+成员`+osSpaceClass+`*)【([^】]{1,40})】(.*)$`, pyre.S)
	osModelReasons  = map[string]string{
		"unknown_model":             "目录里没有这个模型",
		"capability_check_failed":   "功能测试没通过（例如没有联网搜索或没有真正看图）",
		"too_slow":                  "太慢",
		"timeout":                   "超时",
		"queue_timeout":             "排队超时",
		"upstream_failed":           "上游调用失败",
		"tool_policy_violation":     "调用了不允许的工具",
		"tool_budget":               "工具调用次数超限",
		"invalid_structured_output": "结构化输出格式不对",
		"internal_output":           "输出里带了内部内容",
		"image_not_viewed":          "没有真正读取图片",
		"audio_not_viewed":          "没有真正读取音频",
		"quota_exhausted":           "额度用尽或被限流",
		"auth_required":             "需要重新登录",
		"busy":                      "网关繁忙",
	}
	osEffortOrder   = map[string]int{"": 0, "none": 1, "minimal": 2, "low": 3, "medium": 4, "high": 5, "xhigh": 6, "max": 7}
	osFunctionSepRe = pyre.MustCompile(`[、，,/／+＋;；]|和|及`)
	osGroupTokenRe  = pyre.MustCompile(`\d{1,3}`)
	osPrivateJoinRe = pyre.MustCompile(`【[^】]{1,40}】 ?(\S+)`)
	osHashDigitRe   = pyre.MustCompile(`#\d`)
	osNLRefSubRe    = pyre.MustCompile(`(成员` + osSpaceClass + `+)#\d{1,2}`)
	osNLDisplayRe   = pyre.MustCompile(`(成员` + osSpaceClass + `*)(【[^】]*】|#\d+)`)
	osModelNameRe   = pyre.MustCompile(`[A-Za-z0-9][A-Za-z0-9._@/-]{0,127}`)
	osFoldRe        = pyre.MustCompile(`[\s\W_]+`)
)

func modelBaseID(modelID string) string {
	base, _, _ := strings.Cut(modelID, "@")
	return base
}

// modelChannel is owner_settings.model_channel: (rank, channel label).
func modelChannel(modelID string) (int, string) {
	base := modelBaseID(modelID)
	if !strings.Contains(base, "/") {
		return 0, "默认渠道"
	}
	ch, _, _ := strings.Cut(base, "/")
	return 10, ch
}

func modelWithChannel(modelID string) string {
	_, ch := modelChannel(modelID)
	return modelID + "（" + ch + "）"
}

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
	"/设置 <自然语言> —— 直接描述，如“/设置 把小卫士群的主动发言关掉”“/设置 看看小明同学里graceless的画像”；" +
	"群名、成员名有错别字也能认；查看类直接执行，修改类列出后回复“确认”执行\n" +
	"确认 / 取消 —— 处理待确认操作（2分钟内有效）\n" +
	"时长示例：2400、40分钟、1小时"

func osStrip(s string) string { return pystr.StripChars(s, osSpaces) }

func ownerSettingsIsCommand(text string) bool {
	value := osStrip(text)
	if value == OS_COMMAND {
		return true
	}
	for _, ch := range osSpaces {
		if strings.HasPrefix(value, OS_COMMAND+string(ch)) {
			return true
		}
	}
	return false
}

func osTokens(text string) []string {
	value := pystr.From(osStrip(text), pystr.Len(OS_COMMAND))
	var out []string
	for _, t := range strings.FieldsFunc(value, func(r rune) bool { return strings.ContainsRune(osSpaces, r) }) {
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

// osSwitch returns (value, ok) like _switch's True/False/None.
func osSwitch(value string) (bool, bool) {
	lowered := strings.ToLower(pystr.Strip(value))
	if osOn[lowered] {
		return true, true
	}
	if osOff[lowered] {
		return false, true
	}
	return false, false
}

func parseDuration(value string) (float64, bool) {
	m := osDurationRe.Match(pystr.Strip(value))
	if m == nil {
		return 0, false
	}
	n, _ := pystr.Atoi(m.Group(1))
	seconds := n * osUnitSeconds[strings.ToLower(m.Group(2))]
	if seconds < 0 || seconds > 86400 {
		return 0, false
	}
	return float64(seconds), true
}

func fmtDuration(seconds float64) string {
	s := int(math.RoundToEven(seconds))
	if s != 0 && s%3600 == 0 {
		return fmt.Sprintf("%d小时", s/3600)
	}
	if s != 0 && s%60 == 0 {
		return fmt.Sprintf("%d分钟", s/60)
	}
	return fmt.Sprintf("%d秒", s)
}

func osYN(v bool) string {
	if v {
		return "开"
	}
	return "关"
}

// osFlag is owner_settings._flag.
func osFlag(cfg GroupCfg, key string) bool {
	v, ok := cfg[key]
	if !ok {
		return true
	}
	if b, ok := v.(bool); ok {
		return b
	}
	switch strings.ToLower(pystr.Strip(pyStr(v))) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

func osIsGroupToken(token string) bool { return osGroupTokenRe.FullMatch(token) != nil }

// osModelFunctions parses function tokens; nil means "not functions".
func osModelFunctions(tokens []string) []string {
	var pieces []string
	for _, t := range tokens {
		for _, p := range osFunctionSepRe.Split(t) {
			if p != "" {
				pieces = append(pieces, p)
			}
		}
	}
	if len(pieces) == 0 {
		return nil
	}
	for _, p := range pieces {
		if !containsStr(MODEL_FUNCTIONS, p) && p != "全部" {
			return nil
		}
	}
	if containsStr(pieces, "全部") {
		return append([]string(nil), MODEL_FUNCTIONS...)
	}
	var out []string
	for _, f := range MODEL_FUNCTIONS {
		if containsStr(pieces, f) {
			out = append(out, f)
		}
	}
	return out
}

func osFunctionsLabel(functions []string) string {
	if strings.Join(functions, "\x00") == strings.Join(MODEL_FUNCTIONS, "\x00") {
		return "所有功能"
	}
	return strings.Join(functions, "、")
}

func osIsStructured(tokens []string) bool {
	if len(tokens) == 0 {
		return true
	}
	head, args := tokens[0], tokens[1:]
	switch head {
	case "帮助", "help", "?", "确认", "取消", "状态":
		return true
	case "私聊":
		if len(args) == 0 {
			return true
		}
		if args[0] == "保密" {
			if len(args) == 1 {
				return true
			}
			_, ok := osSwitch(args[1])
			return len(args) == 2 && ok
		}
		if len(args) == 1 {
			_, ok := osSwitch(args[0])
			return ok || osMemberRefRe.Match(args[0]) != nil
		}
		if args[0] == "搜" || args[0] == "搜索" {
			return len(args) == 2
		}
		if osMemberRefRe.Match(args[0]) != nil {
			return len(args) == 2 && osPrivateActions[args[1]]
		}
		m := osPrivateJoinRe.FullMatch(strings.Join(args, " "))
		return m != nil && osPrivateActions[m.Group(1)]
	case "模型":
		return len(args) == 0 || (args[0] == "列表" && len(args) <= 2) ||
			(len(args) >= 2 && osModelFunctions(args[:len(args)-1]) != nil)
	}
	if !osIsGroupToken(head) {
		return false
	}
	if len(args) == 0 {
		return true
	}
	item := args[0]
	if osSwitchItems[item] {
		_, ok := false, false
		if len(args) == 2 {
			_, ok = osSwitch(args[1])
		}
		return ok
	}
	if _, ok := osCooldownKeys[item]; ok {
		if len(args) != 2 {
			return false
		}
		_, ok := parseDuration(args[1])
		return args[1] == "默认" || ok
	}
	return osFreeItems[item]
}

func osIsReadOnly(tokens []string) bool {
	if len(tokens) == 0 {
		return true
	}
	head, args := tokens[0], tokens[1:]
	switch head {
	case "帮助", "help", "?", "状态":
		return true
	case "私聊":
		if len(args) == 0 {
			return true
		}
		if len(args) == 1 {
			if _, ok := osSwitch(args[0]); !ok {
				return true
			}
		}
		return args[0] == "搜" || args[0] == "搜索"
	case "模型":
		return len(args) == 0 || args[0] == "列表"
	}
	if osIsGroupToken(head) {
		if len(args) == 0 || (len(args) == 1 && (args[0] == "人格" || args[0] == "群记忆")) {
			return true
		}
		if args[0] == "成员" && len(args) >= 2 {
			return len(args) == 2 || (len(args) == 3 && args[2] == "画像")
		}
	}
	return false
}

func osFold(text string) string { return osFoldRe.Sub("", pystr.Casefold(text)) }

// osNameScore is 1.0 exact, 0.9 containment, else the best fuzzy ratio.
func osNameScore(query, name string) float64 {
	q, n := []rune(osFold(query)), []rune(osFold(name))
	if len(q) == 0 || len(n) == 0 {
		return 0
	}
	qs, ns := string(q), string(n)
	if qs == ns {
		return 1.0
	}
	if strings.Contains(ns, qs) || strings.Contains(qs, ns) {
		return 0.9
	}
	best := seqRatio(q, n)
	for _, width := range []int{len(q) - 1, len(q), len(q) + 1} {
		if width > 0 && width <= len(n) {
			for i := 0; i+width <= len(n); i++ {
				best = math.Max(best, seqRatio(q, n[i:i+width]))
			}
		}
	}
	return best
}

// osFuzzyHit is one fuzzy_members result.
type osFuzzyHit struct {
	Score    float64
	Messages int64
	Wxid     string
	Names    [3]string // label, nickname, contact
}

// fuzzyMembers ranks candidates (wxid -> label/nickname/contact/messages).
// Python iterates a set, so ties are unordered there; Go breaks them by wxid.
func fuzzyMembers(cands map[string]osFuzzyHit, query string) []osFuzzyHit {
	var out []osFuzzyHit
	for wxid, info := range cands {
		score := 0.0
		for _, n := range info.Names {
			if n != "" {
				score = math.Max(score, osNameScore(query, n))
			}
		}
		if score >= OS_FUZZY_MIN_SCORE {
			info.Score = score
			info.Wxid = wxid
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if out[i].Messages != out[j].Messages {
			return out[i].Messages > out[j].Messages
		}
		return out[i].Wxid < out[j].Wxid
	})
	return out
}

func memberFuzzyCands(c map[string]MemberCandidate) map[string]osFuzzyHit {
	out := map[string]osFuzzyHit{}
	for w, i := range c {
		out[w] = osFuzzyHit{Messages: i.Messages, Names: [3]string{i.Label, i.Nickname, i.Contact}}
	}
	return out
}

func privateFuzzyCands(c map[string]PrivateCandidate) map[string]osFuzzyHit {
	out := map[string]osFuzzyHit{}
	for w, i := range c {
		out[w] = osFuzzyHit{Names: [3]string{i.Label, i.Nickname, i.Contact}}
	}
	return out
}

type osMemberRef struct {
	kind, value string // kind "name" or "ref"; "" means none
}

type osShape struct {
	line, parse, group string
	member             osMemberRef
	readOnly           bool
}

func osNLShape(line string) (string, string, osMemberRef) {
	if m := osNLMemberRe.Match(line); m != nil {
		return m.Group(1) + "#1" + m.Group(4), m.Group(2), osMemberRef{"name", pystr.Strip(m.Group(3))}
	}
	var tokens []string
	if ownerSettingsIsCommand(line) {
		tokens = osTokens(line)
	}
	if len(tokens) >= 3 && tokens[1] == "成员" && osMemberRefRe.Match(tokens[2]) != nil {
		parse := osNLRefSubRe.SubN(`\g<1>#1`, line, 1)
		return parse, tokens[0], osMemberRef{"ref", tokens[2]}
	}
	group := ""
	if len(tokens) > 0 {
		group = tokens[0]
	}
	return line, group, osMemberRef{}
}

func osNLValidate(lines []string) ([]osShape, string) {
	if len(lines) > OS_NL_MAX_COMMANDS {
		return nil, fmt.Sprintf("一次最多 %d 条设置", OS_NL_MAX_COMMANDS)
	}
	var shapes []osShape
	for _, line := range lines {
		line = osStrip(line)
		parse, group, member := osNLShape(line)
		var tokens []string
		if ownerSettingsIsCommand(parse) {
			tokens = osTokens(parse)
		}
		if len(tokens) == 0 || tokens[0] == "确认" || tokens[0] == "取消" || !osIsStructured(tokens) ||
			pystr.Len(line) > 600 || (member.kind == "" && tokens[0] != "私聊" && osHashDigitRe.Has(line)) {
			return nil, "翻译出的命令不符合格式，没有执行"
		}
		shapes = append(shapes, osShape{line, parse, group, member, osIsReadOnly(tokens)})
	}
	return shapes, ""
}

// osIdentity is the {name, chat_username} pair a pending action is bound to.
type osIdentity struct{ Name, ChatUsername string }

func osIdentityOf(cfg GroupCfg) osIdentity {
	return osIdentity{cfgString(cfg, "name"), pyStrOr(cfg["chat_username"])}
}

// pyStrOr is str(value or "").
func pyStrOr(v any) string {
	if !truthy(v) {
		return ""
	}
	return pyStr(v)
}

type osPending struct {
	identity osIdentity
	kind     string
	summary  string
	value    any
	wxid     string
	memoryID string
	created  float64
}

type osSelection struct {
	identity osIdentity
	wxids    []string
	created  float64
}

type osNLItem struct {
	line, display string
	wxid          string
	identity      osIdentity
	readOnly      bool
	privateWxid   string
}

// OwnerSettingsWorker is what /设置 needs from a running group worker.
type OwnerSettingsWorker interface {
	RandomPersonality() (personality, summary string, err error)
	OptimizePersonality(raw string) (string, error)
}

// OwnerSettings is the per-owner-private-chat handler with one pending
// confirmation.
type OwnerSettings struct {
	send       func(string)
	lookup     func(name string) OwnerSettingsWorker
	clock      func() float64
	mu         sync.Mutex
	pending    *osPending
	selection  *osSelection
	privateSel *osSelection
	modelList  *osSelection // wxids hold model ids
	nlLast     *struct {
		request string
		created float64
	}
	nlAuto atomic.Bool
	nlStop atomic.Bool
	// async runs background work; tests make it synchronous.
	async func(func())
}

func NewOwnerSettings(send func(string), lookup func(string) OwnerSettingsWorker, clock func() float64) *OwnerSettings {
	if clock == nil {
		clock = monotonic
	}
	return &OwnerSettings{send: send, lookup: lookup, clock: clock, async: goRecover("owner-settings")}
}

// Handle returns true when text was consumed as an owner settings turn.
func (o *OwnerSettings) Handle(text string) bool {
	value := osStrip(text)
	if !ownerSettingsIsCommand(value) {
		if (value == "确认" || value == "取消") && o.livePending() != nil {
			return o.resolvePending(value == "确认")
		}
		return false
	}
	tokens := osTokens(value)
	err := osCatch(func() error {
		if osIsStructured(tokens) {
			return o.dispatch(tokens, value)
		}
		return o.naturalLanguage(value)
	})
	if err != nil {
		cmd := strings.Join(tokens[:minI(2, len(tokens))], "/")
		log("[v3.170-owner-settings] " + "command=" + orStr(cmd, "help") + " " +
			"failed=yes error=" + errName(err) + " changed=no")
		o.reply("设置失败，配置没有改动")
	}
	return true
}

// osCatch turns panics into errors like Python's `except Exception`.
func osCatch(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(error); ok {
				err = e
			} else {
				err = newErr("RuntimeError", "%v", r)
			}
		}
	}()
	return fn()
}

func (o *OwnerSettings) reply(text string) { o.send(text) }

func (o *OwnerSettings) groups() []GroupCfg {
	groups, err := loadGroupsConfig()
	if err != nil {
		panic(err)
	}
	return groups
}

func (o *OwnerSettings) groupAt(token string) GroupCfg {
	if !osIsGroupToken(token) {
		return nil
	}
	groups := o.groups()
	index, _ := pystr.Atoi(token)
	if index < 1 || index > len(groups) {
		return nil
	}
	return groups[index-1]
}

func (o *OwnerSettings) dispatch(tokens []string, raw string) error {
	if len(tokens) == 0 || tokens[0] == "帮助" || tokens[0] == "help" || tokens[0] == "?" {
		o.reply(OWNER_SETTINGS_HELP)
		return nil
	}
	head := tokens[0]
	switch head {
	case "确认", "取消":
		if o.livePending() == nil {
			o.reply("当前没有待确认的操作")
			return nil
		}
		o.resolvePending(head == "确认")
		return nil
	case "状态":
		o.reply(o.statusText())
		return nil
	case "私聊":
		return o.private(tokens[1:], raw)
	case "模型":
		return o.model(tokens[1:])
	}
	cfg := o.groupAt(head)
	if cfg == nil {
		o.reply("没有这个群号，先发 /设置 状态 查看编号")
		return nil
	}
	if len(tokens) == 1 {
		o.reply(osGroupText(head, cfg))
		return nil
	}
	item, args := tokens[1], tokens[2:]
	switch item {
	case "总开关":
		return o.muteSwitch(cfg, args)
	case "主动发言":
		return o.boolSetting(cfg, args, "proactive_enabled", item, "主动发言")
	case "欢迎":
		return o.boolSetting(cfg, args, "welcome_enabled", item, "入群欢迎")
	case "保密":
		return o.boolSetting(cfg, args, "runtime_privacy_enabled", item, "后台配置保密")
	case "人格":
		return o.personality(cfg, args, raw)
	case "成员":
		return o.member(cfg, args, raw)
	case "群记忆":
		return o.groupMemory(cfg, args, raw)
	}
	if _, ok := osCooldownKeys[item]; ok {
		return o.cooldownSetting(cfg, args, item)
	}
	o.reply("不认识这个设置项，发 /设置 帮助 查看用法")
	return nil
}

func (o *OwnerSettings) statusText() string {
	overrides := privateContactOverrides()
	on := 0
	for _, v := range overrides {
		if v.Enabled {
			on++
		}
	}
	privateLine := "私聊（除主人外）：" + osYN(privateNonownerEnabled())
	if len(overrides) > 0 {
		privateLine += fmt.Sprintf("（默认），另有 %d 人单独设置", len(overrides)) +
			fmt.Sprintf("（开 %d / 关 %d），详见 /设置 私聊", on, len(overrides)-on)
	}
	lines := []string{privateLine, "私聊后台配置保密：" + osYN(privateRuntimePrivacyEnabled()), "群列表："}
	for i, cfg := range o.groups() {
		state := "正常"
		if cfg["muted"] == true {
			state = "关闭"
		}
		lines = append(lines, fmt.Sprintf("%d. %s —— %s / 主动%s / 欢迎%s / 保密%s", i+1, cfgString(cfg, "name"), state,
			osYN(osFlag(cfg, "proactive_enabled")), osYN(osFlag(cfg, "welcome_enabled")), osYN(cfg["runtime_privacy_enabled"] != false)))
	}
	if p := o.livePending(); p != nil {
		lines = append(lines, "待确认："+p.summary)
	}
	return strings.Join(lines, "\n")
}

func osGroupText(index string, cfg GroupCfg) string {
	personality := pystr.Strip(pyStrOr(cfg["personality"]))
	def := pystr.Strip(orStr(pyStrOr(cfg["default_personality"]), personality))
	custom := personality != def
	cooldown := func(key string) string {
		if v, ok := cfg[key]; ok {
			f, _ := pyFloatOf(v)
			return fmtDuration(f)
		}
		return fmtDuration(osDefaultCooldown) + "（默认）"
	}
	preview := pystr.Head(personality, 80)
	if pystr.Len(personality) > 80 {
		preview += "…"
	}
	mute := "开"
	if cfg["muted"] == true {
		mute = "关（不处理）"
	}
	kind := "默认"
	if custom {
		kind = "自定义"
	}
	return strings.Join([]string{
		index + ". " + cfgString(cfg, "name"),
		"总开关：" + mute,
		"主动发言：" + osYN(osFlag(cfg, "proactive_enabled")),
		"主动冷却：" + cooldown("proactive_any_bot_cooldown_sec"),
		"主动间隔：" + cooldown("proactive_send_cooldown_sec"),
		"入群欢迎：" + osYN(osFlag(cfg, "welcome_enabled")),
		"后台配置保密：" + osYN(cfg["runtime_privacy_enabled"] != false),
		fmt.Sprintf("人格：%s，%d字", kind, pystr.Len(personality)),
		"人格开头：" + orStr(preview, "（空）"),
	}, "\n")
}

func (o *OwnerSettings) write(id osIdentity, setValues map[string]any, setOrder []string, unset []string) error {
	return updateGroupSettings(id.Name, id.ChatUsername, setValues, setOrder, unset)
}

func (o *OwnerSettings) privateSwitch(args []string) error {
	value, ok := false, false
	if len(args) == 1 {
		value, ok = osSwitch(args[0])
	}
	if !ok {
		o.reply("用法：/设置 私聊 开|关")
		return nil
	}
	if err := updateRuntimeSetting("private_nonowner_enabled", value); err != nil {
		return err
	}
	log("[v3.170-owner-settings] action=private_nonowner value=" + osYN(value) + " changed=yes")
	overrides := privateContactOverrides()
	suffix := ""
	if len(overrides) > 0 {
		suffix = fmt.Sprintf("（另有 %d 人单独设置，不受影响；发 /设置 私聊 查看）", len(overrides))
	}
	state := "关闭"
	if value {
		state = "开启"
	}
	o.reply("除主人以外的私聊回复默认已" + state + suffix)
	return nil
}

func (o *OwnerSettings) privatePrivacy(args []string) error {
	if len(args) == 0 {
		o.reply("私聊后台配置保密：" + osYN(privateRuntimePrivacyEnabled()) + "\n用 /设置 私聊 保密 开|关 修改")
		return nil
	}
	value, ok := false, false
	if len(args) == 1 {
		value, ok = osSwitch(args[0])
	}
	if !ok {
		o.reply("用法：/设置 私聊 保密 开|关")
		return nil
	}
	if err := updateRuntimeSetting("private_runtime_privacy_enabled", value); err != nil {
		return err
	}
	log("[v3.170-owner-settings] action=private_runtime_privacy value=" + osYN(value) + " changed=yes")
	if value {
		o.reply("私聊后台配置保密已开启")
	} else {
		o.reply("私聊后台配置保密已关闭：被问到时会如实说出实际回答的模型名，提示词、路径、密钥等仍保密")
	}
	return nil
}

func osMemberTag(wxid string) string { return "id…" + sha256hex(wxid)[:6] }

func osPrivateName(wxid string, info PrivateCandidate) string {
	return orStr(info.Label, orStr(info.Contact, "未命名联系人（"+osMemberTag(wxid)+"）"))
}

func osPrivateState(info PrivateCandidate) string {
	if info.Override == nil {
		return osYN(privateNonownerEnabled()) + "（跟随默认）"
	}
	return osYN(*info.Override) + "（单独设置）"
}

func osPrivateLine(wxid string, info PrivateCandidate) string {
	return osPrivateName(wxid, info) + " —— " + osPrivateState(info)
}

func (o *OwnerSettings) privateSelect(wxids []string) {
	o.mu.Lock()
	o.privateSel = &osSelection{wxids: append([]string(nil), wxids...), created: o.clock()}
	o.mu.Unlock()
}

func (o *OwnerSettings) privateSelected(token string) (string, PrivateCandidate, bool) {
	m := osMemberRefRe.Match(token)
	o.mu.Lock()
	sel := o.privateSel
	o.mu.Unlock()
	if m == nil || sel == nil || o.clock()-sel.created > OS_SELECTION_TTL {
		return "", PrivateCandidate{}, false
	}
	n, _ := pystr.Atoi(m.Group(1))
	index := n - 1
	if index < 0 || index >= len(sel.wxids) {
		return "", PrivateCandidate{}, false
	}
	wxid := sel.wxids[index]
	info, ok := privateContactCandidates(true)[wxid]
	return wxid, info, ok
}

func (o *OwnerSettings) private(args []string, raw string) error {
	if len(args) == 0 {
		o.reply(o.privateOverview())
		return nil
	}
	if args[0] == "保密" {
		return o.privatePrivacy(args[1:])
	}
	if len(args) == 1 {
		if _, ok := osSwitch(args[0]); ok {
			return o.privateSwitch(args)
		}
	}
	if named := osPrivateNameRe.Match(osStrip(raw)); named != nil {
		action := named.Group(2)
		if !osPrivateActions[action] {
			o.reply("用法：/设置 私聊 【名字】 开|关|默认")
			return nil
		}
		query := pystr.Strip(named.Group(1))
		hits := fuzzyMembers(privateFuzzyCands(privateContactCandidates(true)), query)
		if len(hits) == 0 {
			o.reply("没找到像“" + query + "”的联系人")
			return nil
		}
		if len(hits) > 1 && hits[0].Score-hits[1].Score < OS_FUZZY_MARGIN {
			o.privateShowCandidates(query, hits, action)
			return nil
		}
		info := privateContactCandidates(true)[hits[0].Wxid]
		return o.privateApply(hits[0].Wxid, info, action)
	}
	if osMemberRefRe.Match(args[0]) != nil {
		wxid, info, ok := o.privateSelected(args[0])
		if !ok {
			o.reply("编号无效或已过期（5分钟），先发 /设置 私聊 或搜索联系人")
			return nil
		}
		if len(args) == 1 {
			o.reply(osPrivateLine(wxid, info) + "\n用 /设置 私聊 " + args[0] + " 开|关|默认 修改")
			return nil
		}
		if len(args) == 2 && osPrivateActions[args[1]] {
			return o.privateApply(wxid, info, args[1])
		}
		o.reply("用法：/设置 私聊 #编号 开|关|默认")
		return nil
	}
	if len(args) == 2 && (args[0] == "搜" || args[0] == "搜索") {
		o.privateSearch(args[1])
		return nil
	}
	o.reply("用法：/设置 私聊 [开|关|搜 <关键词>|#编号 开|关|默认|【名字】 开|关|默认]")
	return nil
}

type osPrivEntry struct {
	wxid string
	info PrivateCandidate
}

func (o *OwnerSettings) privateOverview() string {
	cands := privateContactCandidates(false)
	lines := []string{
		"私聊开关（主人自己的私聊始终正常，不受影响）",
		"默认：" + osYN(privateNonownerEnabled()) + "（没单独设置的人按这个）",
		"后台配置保密：" + osYN(privateRuntimePrivacyEnabled()) + "（对所有私聊生效，含主人；/设置 私聊 保密 开|关）",
	}
	var overridden, recent []osPrivEntry
	for w, i := range cands {
		if i.Override != nil {
			overridden = append(overridden, osPrivEntry{w, i})
		}
		if i.Session {
			recent = append(recent, osPrivEntry{w, i})
		}
	}
	sort.Slice(overridden, func(a, b int) bool {
		x, y := overridden[a], overridden[b]
		if *x.info.Override != *y.info.Override {
			return *x.info.Override
		}
		nx, ny := osPrivateName(x.wxid, x.info), osPrivateName(y.wxid, y.info)
		if nx != ny {
			return nx < ny
		}
		return x.wxid < y.wxid
	})
	sort.Slice(recent, func(a, b int) bool {
		if recent[a].info.Last != recent[b].info.Last {
			return recent[a].info.Last > recent[b].info.Last
		}
		return recent[a].wxid < recent[b].wxid
	})
	if len(recent) > OS_PRIVATE_LIST_LIMIT {
		recent = recent[:OS_PRIVATE_LIST_LIMIT]
	}
	var shown []string
	for _, e := range append(append([]osPrivEntry(nil), overridden...), recent...) {
		if !containsStr(shown, e.wxid) {
			shown = append(shown, e.wxid)
		}
	}
	o.privateSelect(shown)
	index := map[string]int{}
	for n, w := range shown {
		index[w] = n + 1
	}
	if len(overridden) > 0 {
		lines = append(lines, "单独设置：")
		for _, e := range overridden {
			lines = append(lines, fmt.Sprintf("#%d %s", index[e.wxid], osPrivateLine(e.wxid, e.info)))
		}
	} else {
		lines = append(lines, "单独设置：无")
	}
	var rest []osPrivEntry
	for _, e := range recent {
		if e.info.Override == nil {
			rest = append(rest, e)
		}
	}
	if len(rest) > 0 {
		lines = append(lines, "最近私聊过的人：")
		for _, e := range rest {
			lines = append(lines, fmt.Sprintf("#%d %s", index[e.wxid], osPrivateLine(e.wxid, e.info)))
		}
	}
	lines = append(lines, "用 /设置 私聊 #编号 开|关|默认 单独设置（5分钟内有效）；找别人用 /设置 私聊 搜 <关键词>")
	return strings.Join(lines, "\n")
}

func (o *OwnerSettings) privateSearch(keyword string) {
	keyword = pystr.Strip(keyword)
	needle := pystr.Casefold(keyword)
	type hit struct {
		exact, session int
		last           int64
		name, wxid     string
		info           PrivateCandidate
	}
	var hits []hit
	for wxid, info := range privateContactCandidates(true) {
		var names []string
		for _, n := range []string{info.Label, info.Contact} {
			if n != "" {
				names = append(names, n)
			}
		}
		matched, exact := false, false
		for _, n := range names {
			f := pystr.Casefold(n)
			matched = matched || strings.Contains(f, needle)
			exact = exact || f == needle
		}
		if !matched {
			continue
		}
		h := hit{1, 1, -info.Last, osPrivateName(wxid, info), wxid, info}
		if exact {
			h.exact = 0
		}
		if info.Session {
			h.session = 0
		}
		hits = append(hits, h)
	}
	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		if a.exact != b.exact {
			return a.exact < b.exact
		}
		if a.session != b.session {
			return a.session < b.session
		}
		if a.last != b.last {
			return a.last < b.last
		}
		if a.name != b.name {
			return a.name < b.name
		}
		return a.wxid < b.wxid
	})
	if len(hits) == 0 {
		o.reply("联系人里没找到“" + keyword + "”。用法：/设置 私聊 搜 <关键词>，或 /设置 私聊 【名字】 开|关|默认")
		return
	}
	shown := hits[:minI(OS_SEARCH_LIMIT, len(hits))]
	var wx []string
	for _, h := range shown {
		wx = append(wx, h.wxid)
	}
	o.privateSelect(wx)
	head := "联系人搜索“" + keyword + "”："
	if len(hits) > OS_SEARCH_LIMIT {
		head += fmt.Sprintf("（共%d人，只列前%d个，可换更精确的关键词）", len(hits), OS_SEARCH_LIMIT)
	}
	lines := []string{head}
	for n, h := range shown {
		lines = append(lines, fmt.Sprintf("#%d %s", n+1, osPrivateLine(h.wxid, h.info)))
	}
	lines = append(lines, "用 /设置 私聊 #编号 开|关|默认 继续（5分钟内有效）")
	o.reply(strings.Join(lines, "\n"))
}

func (o *OwnerSettings) privateShowCandidates(query string, hits []osFuzzyHit, action string) {
	shown := hits[:minI(5, len(hits))]
	var wx []string
	for _, h := range shown {
		wx = append(wx, h.Wxid)
	}
	o.privateSelect(wx)
	cands := privateContactCandidates(true)
	lines := []string{"有几位像“" + query + "”，你指的是哪位？"}
	for n, h := range shown {
		lines = append(lines, fmt.Sprintf("#%d %s", n+1, osPrivateLine(h.Wxid, cands[h.Wxid])))
	}
	lines = append(lines, "回复如“/设置 私聊 #1 "+action+"”即可（5分钟内有效）")
	o.reply(strings.Join(lines, "\n"))
}

func (o *OwnerSettings) privateApply(wxid string, info PrivateCandidate, action string) error {
	name := osPrivateName(wxid, info)
	var state string
	switch action {
	case "忘记":
		removed, err := privateThreadForget(wxid)
		if err != nil {
			return err
		}
		state = fmt.Sprintf("私聊记忆已清除（%d 条存档和摘要），开关不变", removed)
	case "默认":
		if err := updatePrivateContact(wxid, nil, ""); err != nil {
			return err
		}
		state = "已取消单独设置，跟随默认（当前" + osYN(privateNonownerEnabled()) + "）"
	default:
		value, _ := osSwitch(action)
		label := orStr(info.Label, info.Contact)
		if err := updatePrivateContact(wxid, &value, label); err != nil {
			return err
		}
		if value {
			state = "私聊回复已单独开启"
		} else {
			state = "私聊回复已单独关闭"
		}
	}
	log("[v3.193-owner-settings] action=private_contact member=" + osMemberTag(wxid) + " value=" + action + " changed=yes")
	o.reply(name + "：" + state)
	return nil
}

func (o *OwnerSettings) boolSetting(cfg GroupCfg, args []string, key, item, label string) error {
	value, ok := false, false
	if len(args) == 1 {
		value, ok = osSwitch(args[0])
	}
	if !ok {
		o.reply("用法：/设置 <群号> " + item + " 开|关")
		return nil
	}
	if err := o.write(osIdentityOf(cfg), map[string]any{key: value}, []string{key}, nil); err != nil {
		return err
	}
	name := cfgString(cfg, "name")
	log("[v3.170-owner-settings] group=" + repr(name) + " action=" + key + " value=" + osYN(value) + " changed=yes")
	state := "关闭"
	if value {
		state = "开启"
	}
	o.reply(name + "：" + label + "已" + state)
	return nil
}

func (o *OwnerSettings) cooldownSetting(cfg GroupCfg, args []string, item string) error {
	key := osCooldownKeys[item]
	if len(args) != 1 {
		o.reply("用法：/设置 <群号> " + item + " <时长>|默认")
		return nil
	}
	id := osIdentityOf(cfg)
	var shown string
	if args[0] == "默认" {
		if err := o.write(id, nil, nil, []string{key}); err != nil {
			return err
		}
		shown = fmtDuration(osDefaultCooldown) + "（默认）"
	} else {
		seconds, ok := parseDuration(args[0])
		if !ok {
			o.reply("时长无效：支持 0 到 24小时，例如 2400、40分钟、1小时")
			return nil
		}
		if err := o.write(id, map[string]any{key: seconds}, []string{key}, nil); err != nil {
			return err
		}
		shown = fmtDuration(seconds)
	}
	name := cfgString(cfg, "name")
	log("[v3.170-owner-settings] group=" + repr(name) + " action=" + key + " value=" + shown + " changed=yes")
	suffix := ""
	if !osFlag(cfg, "proactive_enabled") {
		suffix = "（当前主动发言是关闭的）"
	}
	o.reply(name + "：" + item + "已设为 " + shown + suffix)
	return nil
}

func (o *OwnerSettings) muteSwitch(cfg GroupCfg, args []string) error {
	value, ok := false, false
	if len(args) == 1 {
		value, ok = osSwitch(args[0])
	}
	if !ok {
		o.reply("用法：/设置 <群号> 总开关 开|关")
		return nil
	}
	id := osIdentityOf(cfg)
	name := cfgString(cfg, "name")
	if value {
		if err := o.write(id, nil, nil, []string{"muted"}); err != nil {
			return err
		}
		log("[v3.170-owner-settings] group=" + repr(name) + " action=muted value=关 changed=yes")
		o.reply(name + "：总开关已打开，从现在起正常处理（关闭期间的消息不会补）")
		return nil
	}
	o.setPending(id, "mute", "关闭 "+name+" 的总开关（完全不处理：不记录、不回复）", nil, nil, "", "")
	return nil
}

func (o *OwnerSettings) personality(cfg GroupCfg, args []string, raw string) error {
	id := osIdentityOf(cfg)
	name := cfgString(cfg, "name")
	if len(args) == 0 {
		o.reply(name + " 当前人格：\n" + orStr(pystr.Strip(pyStrOr(cfg["personality"])), "（空）"))
		return nil
	}
	if len(args) == 1 && args[0] == "默认" {
		def := pystr.Strip(pyStrOr(orAny(cfg["default_personality"], orAny(cfg["personality"], ""))))
		o.setPending(id, "personality_default", "把 "+name+" 恢复为默认人格", &def, nil, "", "")
		return nil
	}
	var worker OwnerSettingsWorker
	if o.lookup != nil {
		worker = o.lookup(name)
	}
	if worker == nil {
		o.reply("这个群当前没有在运行，暂时不能生成人格")
		return nil
	}
	if len(args) == 1 && args[0] == "随机" {
		o.reply("正在随机生成人格，稍等")
		personality, summary, err := worker.RandomPersonality()
		if err != nil {
			log("[v3.170-owner-settings] group=" + repr(name) + " action=personality_random " +
				"generator_failed=yes error=" + errName(err) + " changed=no")
			o.reply("随机人格生成失败，原人格没有改动")
			return nil
		}
		o.setPending(id, "personality_set", "把 "+name+" 换成随机人格："+summary, &personality, personality, "", "")
		return nil
	}
	request := ""
	if m := osPersonalityRe.Match(raw); m != nil {
		request = pystr.Strip(m.Group(1))
	}
	if request == "" {
		o.reply("用法：/设置 <群号> 人格 默认|随机|<人格要求>")
		return nil
	}
	o.reply("正在整理人格，稍等")
	optimized, err := worker.OptimizePersonality(request)
	if err != nil {
		log("[v3.170-owner-settings] group=" + repr(name) + " action=personality_custom " +
			"optimizer_failed=yes error=" + errName(err) + " changed=no")
		o.reply("人格整理失败，原人格没有改动")
		return nil
	}
	o.setPending(id, "personality_set", fmt.Sprintf("把 %s 换成新人格（%d字）", name, pystr.Len(optimized)), &optimized, optimized, "", "")
	return nil
}

func osMemberName(info MemberCandidate) string {
	return orStr(info.Label, orStr(info.Nickname, orStr(info.Contact, "未命名成员")))
}

func osMemberLine(wxid string, info MemberCandidate) string {
	name := osMemberName(info)
	var extra []string
	for _, kv := range [][2]string{{"群昵称", info.Nickname}, {"好友名", info.Contact}} {
		if kv[1] != "" && kv[1] != name {
			extra = append(extra, kv[0]+":"+kv[1])
		}
	}
	if info.Label != "" {
		extra = append(extra, "称呼:"+info.Label)
	}
	if info.Verified != "" {
		extra = append(extra, "认证:"+info.Verified)
	}
	if info.Messages != 0 {
		extra = append(extra, fmt.Sprintf("发言%d", info.Messages))
	}
	if !info.IsMember {
		extra = append(extra, "不在当前成员名单")
	}
	return name + "（" + orStr(strings.Join(extra, "；"), "无更多信息") + "）" + osMemberTag(wxid)
}

func (o *OwnerSettings) member(cfg GroupCfg, args []string, raw string) error {
	if len(args) == 0 {
		o.reply("用法：/设置 <群号> 成员 <关键词>，或 /设置 <群号> 成员 #编号 …")
		return nil
	}
	if osMemberRefRe.Match(args[0]) == nil {
		o.memberSearch(cfg, strings.Join(args, " "))
		return nil
	}
	wxid, info, ok := o.selectedMember(cfg, args[0])
	if !ok {
		o.reply("编号无效或已过期（5分钟），先重新搜索成员")
		return nil
	}
	action, rest := "", []string(nil)
	if len(args) > 1 {
		action, rest = args[1], args[2:]
	}
	switch action {
	case "":
		text, err := o.memberDetail(cfg, wxid, info)
		if err != nil {
			return err
		}
		o.reply(text)
	case "称呼":
		return o.memberLabel(cfg, wxid, info, rest)
	case "认证":
		o.memberVerify(cfg, wxid, info, rest)
	case "画像":
		return o.memberProfile(cfg, wxid, info, rest, raw)
	default:
		o.reply("不认识这个成员操作，发 /设置 帮助 查看用法")
	}
	return nil
}

func (o *OwnerSettings) memberSearch(cfg GroupCfg, keyword string) {
	keyword = pystr.Strip(keyword)
	needle := pystr.Casefold(keyword)
	name := cfgString(cfg, "name")
	type hit struct {
		exact    int
		messages int64
		name     string
		wxid     string
		info     MemberCandidate
	}
	var hits []hit
	for wxid, info := range groupMemberCandidates(name, cfg) {
		matched, exact := false, false
		for _, n := range []string{info.Label, info.Nickname, info.Contact} {
			if n == "" {
				continue
			}
			f := pystr.Casefold(n)
			matched = matched || strings.Contains(f, needle)
			exact = exact || f == needle
		}
		if !matched {
			continue
		}
		h := hit{1, -info.Messages, osMemberName(info), wxid, info}
		if exact {
			h.exact = 0
		}
		hits = append(hits, h)
	}
	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		if a.exact != b.exact {
			return a.exact < b.exact
		}
		if a.messages != b.messages {
			return a.messages < b.messages
		}
		if a.name != b.name {
			return a.name < b.name
		}
		return a.wxid < b.wxid
	})
	if len(hits) == 0 {
		o.reply(name + " 里没找到“" + keyword + "”")
		return
	}
	shown := hits[:minI(OS_SEARCH_LIMIT, len(hits))]
	var wx []string
	for _, h := range shown {
		wx = append(wx, h.wxid)
	}
	o.mu.Lock()
	o.selection = &osSelection{identity: osIdentityOf(cfg), wxids: wx, created: o.clock()}
	o.mu.Unlock()
	head := name + " 成员搜索“" + keyword + "”："
	if len(hits) > OS_SEARCH_LIMIT {
		head += fmt.Sprintf("（共%d人，只列前%d个，可换更精确的关键词）", len(hits), OS_SEARCH_LIMIT)
	}
	lines := []string{head}
	for i, h := range shown {
		lines = append(lines, fmt.Sprintf("#%d %s", i+1, osMemberLine(h.wxid, h.info)))
	}
	lines = append(lines, "用 /设置 <群号> 成员 #编号 … 继续操作（5分钟内有效）")
	o.reply(strings.Join(lines, "\n"))
}

func (o *OwnerSettings) selectedMember(cfg GroupCfg, token string) (string, MemberCandidate, bool) {
	m := osMemberRefRe.Match(token)
	o.mu.Lock()
	sel := o.selection
	o.mu.Unlock()
	if m == nil || sel == nil || o.clock()-sel.created > OS_SELECTION_TTL || sel.identity != osIdentityOf(cfg) {
		return "", MemberCandidate{}, false
	}
	n, _ := pystr.Atoi(m.Group(1))
	if n-1 < 0 || n-1 >= len(sel.wxids) {
		return "", MemberCandidate{}, false
	}
	wxid := sel.wxids[n-1]
	info, ok := groupMemberCandidates(cfgString(cfg, "name"), cfg)[wxid]
	return wxid, info, ok
}

func (o *OwnerSettings) memberDetail(cfg GroupCfg, wxid string, info MemberCandidate) (string, error) {
	name := cfgString(cfg, "name")
	mem, err := memberMemorySnapshot(name, wxid)
	if err != nil {
		return "", err
	}
	state, err := osDocState("member", wxid)
	if err != nil {
		return "", err
	}
	return strings.Join([]string{
		name + " · " + osMemberLine(wxid, info),
		"称呼：" + orStr(info.Label, "无"),
		"认证：" + orStr(info.Verified, "否"),
		fmt.Sprintf("画像：主人设定 %d 条；整理画像", len(mem.Pinned)) + state + fmt.Sprintf("（本群累计发言 %d 条）", mem.MessageCount),
	}, "\n"), nil
}

func (o *OwnerSettings) memberLabel(cfg GroupCfg, wxid string, info MemberCandidate, rest []string) error {
	if len(rest) == 0 {
		o.reply("用法：/设置 <群号> 成员 #编号 称呼 <称呼>|清除")
		return nil
	}
	var value *string
	if !(len(rest) == 1 && rest[0] == "清除") {
		v := strings.Join(rest, " ")
		value = &v
	}
	name := cfgString(cfg, "name")
	if err := updateGroupMemberMap(name, osIdentityOf(cfg).ChatUsername, "member_labels", wxid, value); err != nil {
		return err
	}
	vs := "set"
	if value == nil {
		vs = "clear"
	}
	log("[v3.171-owner-settings] group=" + repr(name) + " action=member_label member=" + osMemberTag(wxid) + " value=" + vs + " changed=yes")
	if value == nil {
		o.reply(name + "：" + osMemberName(info) + " 的称呼已清除")
	} else {
		o.reply(name + "：" + osMemberName(info) + " 的称呼已设为“" + *value + "”")
	}
	return nil
}

func (o *OwnerSettings) memberVerify(cfg GroupCfg, wxid string, info MemberCandidate, rest []string) {
	if len(rest) == 0 {
		o.reply("用法：/设置 <群号> 成员 #编号 认证 <标签>|取消")
		return
	}
	name := osMemberName(info)
	group := cfgString(cfg, "name")
	if len(rest) == 1 && rest[0] == "取消" {
		if info.Verified == "" {
			o.reply(name + " 目前不是认证成员")
			return
		}
		o.setPending(osIdentityOf(cfg), "verify_clear", "取消 "+group+" 中 "+name+"（"+osMemberTag(wxid)+"）的认证成员身份", nil, nil, wxid, "")
		return
	}
	value := strings.Join(rest, " ")
	if pystr.Len(value) > 40 {
		o.reply("认证标签最多 40 个字")
		return
	}
	o.setPending(osIdentityOf(cfg), "verify_set",
		"把 "+group+" 中 "+name+"（"+osMemberTag(wxid)+"）设为认证成员，"+
			"标签“"+value+"”（人格里依赖 verified-member 的规则会对此人生效）", nil, value, wxid, "")
}

func osDocState(scope, subject string) (string, error) {
	entry, err := memoryDocGet(scope, subject)
	if err != nil {
		return "", err
	}
	if entry == nil || entry.Doc == "" {
		return "尚未生成", nil
	}
	return "已生成（" + localStamp(entry.UpdatedAt, "01-02 15:04") + "）", nil
}

func (o *OwnerSettings) rebuildAsync(label string, fn func() (string, error)) {
	o.reply("已开始重建" + label + "，完成后告诉你（约1–2分钟）")
	o.async(func() {
		rendered, err := fn()
		if err != nil {
			kind := errName(err)
			if e, ok := err.(*MemoryDocError); ok {
				kind = e.Kind
			}
			log("[v3.172-owner-settings] rebuild_failed=yes error=" + kind)
			o.reply(label + "重建失败，原内容没有改动")
			return
		}
		o.reply(label + "已重建：\n" + orStr(rendered, "（空）"))
	})
}

func (o *OwnerSettings) memberProfile(cfg GroupCfg, wxid string, info MemberCandidate, rest []string, raw string) error {
	name := osMemberName(info)
	group := cfgString(cfg, "name")
	mem, err := memberMemorySnapshot(group, wxid)
	if err != nil {
		return err
	}
	pinned := mem.Pinned
	if len(rest) == 0 {
		lines := []string{group + " · " + name + " 的画像"}
		if len(pinned) > 0 {
			lines = append(lines, "主人设定（本群固定）：")
		} else {
			lines = append(lines, "主人设定：无")
		}
		for i, t := range pinned {
			lines = append(lines, fmt.Sprintf("%d. %s", i+1, t))
		}
		entry, err := memoryDocGet("member", wxid)
		if err != nil {
			return err
		}
		rendered := ""
		if entry != nil {
			rendered = memoryDocRenderMemberForOwner(entry.Doc)
		}
		if rendered != "" {
			state, err := osDocState("member", wxid)
			if err != nil {
				return err
			}
			lines = append(lines, "整理画像（跨群，"+state+"）：", rendered)
		} else {
			lines = append(lines, "整理画像：尚未生成（新增发言满30条后自动生成，或发 画像 重建）")
		}
		o.reply(strings.Join(lines, "\n"))
		return nil
	}
	action := rest[0]
	var done string
	var verr error
	switch {
	case action == "加":
		text := ""
		if m := osProfileAddRe.Match(osStrip(raw)); m != nil {
			text = pystr.Strip(m.Group(1))
		}
		verr = memberMemoryEdit(group, wxid, "pin_add", text, "", 0, false)
		done = "已为 " + name + " 添加主人设定"
	case action == "删" && len(rest) == 2 && pystr.IsDigit(rest[1]):
		n, ok := pystr.Atoi(rest[1])
		if !ok {
			verr = newErr("ValueError", "invalid literal for int()")
		} else if n-1 < 0 || n-1 >= len(pinned) {
			verr = errValue("index")
		} else {
			verr = memberMemoryEdit(group, wxid, "delete", "", "pinned", n-1, true)
		}
		done = "已删除 " + name + " 的主人设定第 " + rest[1] + " 条"
	case action == "重建" && len(rest) == 1:
		o.rebuildAsync(name+" 的画像", func() (string, error) {
			doc, _, err := memoryDocRebuildMember(wxid, "", "", false, true, "owner")
			if err != nil {
				return "", err
			}
			return memoryDocRenderMemberForOwner(doc), nil
		})
		return nil
	case action == "清空" && len(rest) == 1:
		o.setPending(osIdentityOf(cfg), "profile_clear",
			"清空 "+name+" 的画像："+group+" 里的主人设定和自动记录，以及跨群整理画像", nil, nil, wxid, "")
		return nil
	default:
		o.reply("用法：/设置 <群号> 成员 #编号 画像 [加 <内容>|删 <编号>|重建|清空]")
		return nil
	}
	if verr != nil {
		if pe, ok := verr.(*pyErr); ok && pe.name == "ValueError" {
			o.reply(orStr(osValueErrors[pe.msg], "内容无效，没有保存"))
			return nil
		}
		return verr
	}
	act := "delete"
	if action == "加" {
		act = "add"
	}
	log("[v3.171-owner-settings] group=" + repr(group) + " action=profile_" + act + " member=" + osMemberTag(wxid) + " changed=yes")
	o.reply(done)
	return nil
}

func (o *OwnerSettings) groupMemory(cfg GroupCfg, args []string, raw string) error {
	group := cfgString(cfg, "name")
	memories, err := groupMemorySnapshot(group)
	if err != nil {
		return err
	}
	var manual []GroupMemory
	for _, m := range memories {
		if m.HasManual && m.Manual {
			manual = append(manual, m)
		}
	}
	if len(args) == 0 {
		lines := []string{group + " 群记忆"}
		if len(manual) > 0 {
			lines = append(lines, "群内设定（固定）：")
		} else {
			lines = append(lines, "群内设定：无")
		}
		for i, m := range manual {
			lines = append(lines, fmt.Sprintf("%d. %s", i+1, m.Anchor))
		}
		entry, err := memoryDocGet("group", group)
		if err != nil {
			return err
		}
		rendered := ""
		if entry != nil {
			rendered = memoryDocRenderGroup(entry.Doc)
		}
		if rendered != "" {
			state, err := osDocState("group", group)
			if err != nil {
				return err
			}
			lines = append(lines, "整理群记忆（"+state+"）：", rendered)
		} else {
			lines = append(lines, "整理群记忆：尚未生成（每天自动整理一次，或发 群记忆 重建）")
		}
		o.reply(strings.Join(lines, "\n"))
		return nil
	}
	if len(args) == 1 && args[0] == "重建" {
		o.rebuildAsync(group+" 的群记忆", func() (string, error) {
			doc, err := memoryDocRebuildGroup(group, true, "owner")
			if err != nil {
				return "", err
			}
			return memoryDocRenderGroup(doc), nil
		})
		return nil
	}
	var verr error
	switch {
	case args[0] == "加":
		text := ""
		if m := osGroupMemAddRe.Match(osStrip(raw)); m != nil {
			text = pystr.Strip(m.Group(1))
		}
		if verr = groupMemoryEdit(group, "add", text, ""); verr == nil {
			log("[v3.171-owner-settings] group=" + repr(group) + " action=group_memory_add changed=yes")
			o.reply(group + "：已添加群内设定")
			return nil
		}
	case args[0] == "删" && len(args) == 2 && pystr.IsDigit(args[1]):
		n, ok := pystr.Atoi(args[1])
		if !ok {
			verr = newErr("ValueError", "invalid literal for int()")
		} else if n-1 < 0 || n-1 >= len(manual) {
			verr = errValue("index")
		} else {
			item := manual[n-1]
			anchor := item.Anchor
			o.setPending(osIdentityOf(cfg), "group_memory_delete", "删除 "+group+" 的群记忆第 "+args[1]+" 条", &anchor, nil, "", item.ID)
			return nil
		}
	default:
		o.reply("用法：/设置 <群号> 群记忆 [加 <内容>|删 <编号>|重建]")
		return nil
	}
	if pe, ok := verr.(*pyErr); ok && pe.name == "ValueError" {
		o.reply(orStr(osValueErrors[pe.msg], "内容无效，没有保存"))
		return nil
	}
	return verr
}

// ------------------------------------------------------------------ models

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
				"功能：" + strings.Join(MODEL_FUNCTIONS, " "))
		}
		return nil
	}()
	if e, ok := asLLMError(err); ok {
		log("[v3.175-owner-model] failed=yes error=" + e.Kind + " changed=no")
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
	lines := []string{"各功能模型（全局，默认=网关默认模型）："}
	for _, name := range MODEL_FUNCTIONS {
		value := "default"
		if truthy(policy[name]) {
			value = pyStr(policy[name])
		}
		if value == "default" {
			lines = append(lines, name+"：默认")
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
	var items []map[string]any
	for _, i := range catalog {
		id := pyStr(i["id"])
		_, ch := modelChannel(id)
		if needle == "" || strings.Contains(pystr.Casefold(id), needle) ||
			strings.Contains(pystr.Casefold(pyStrOr(i["label"])), needle) || strings.Contains(pystr.Casefold(ch), needle) {
			items = append(items, i)
		}
	}
	type rank struct {
		r             int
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
		return "没有匹配的模型，换个关键词试试（也可按渠道前缀搜）", nil
	}
	shown := items[:minI(OS_MODEL_LIST_LIMIT, len(items))]
	var ids []string
	for _, i := range shown {
		ids = append(ids, pyStr(i["id"]))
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
		lines = append(lines, fmt.Sprintf("%d. %s", n+1, id))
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
	return orStr(pyStrOr(probe["reason"]), "未知原因")
}

func osProbeLog(tag, function, model string, probe map[string]any) {
	ok := "no"
	if truthy(probe["ok"]) {
		ok = "yes"
	}
	reason := ""
	if v, has := probe["reason"]; has {
		reason = pyStrAny(v)
	}
	log("[" + tag + "] function=" + function + " model=" + repr(model) + " probe_ok=" + ok + " reason=" + reason)
}

func (o *OwnerSettings) probeAsync(function, model string) {
	o.reply("正在实测 " + model + " 能否胜任「" + function + "」，通常需要 10–60 秒（研究最长约3分钟）……")
	o.async(func() {
		result, err := adminSetModel(function, model, true)
		if err != nil {
			if e, ok := asLLMError(err); ok {
				log("[v3.175-owner-model] function=" + function + " probe_failed=yes error=" + e.Kind)
				o.reply("模型网关暂时不可用，没有改动")
				return
			}
			log("[v3.175-owner-model] function=" + function + " probe_failed=yes error=" + errName(err))
			o.reply("验证出错，没有改动")
			return
		}
		probe := osProbeOf(result)
		osProbeLog("v3.175-owner-model", function, model, probe)
		if !truthy(probe["ok"]) {
			reason := osReason(probe)
			if probe["reason"] == "too_slow" {
				reason += "（用时 " + pyStrAny(probe["seconds"]) + " 秒，上限 " + pyStrAny(probe["limit"]) + " 秒）"
			}
			o.reply(model + " 没通过「" + function + "」验证：" + reason + "。没有改动")
			return
		}
		o.setPending(osModelIdentity, "model_set",
			"「"+function+"」改用 "+modelWithChannel(model)+"（实测通过，用时 "+pyStrAny(probe["seconds"])+" 秒）",
			nil, osModelSet{[]string{function}, model, true}, "", "")
	})
}

// osModelSet is the pending value of model_set.
type osModelSet struct {
	functions []string
	model     string
	single    bool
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
					log("[v3.182-owner-model] function=" + function + " probe_failed=yes error=" + e.Kind)
					failed = append(failed, [2]string{function, "模型网关暂时不可用"})
				} else {
					log("[v3.182-owner-model] function=" + function + " probe_failed=yes error=" + errName(err))
					failed = append(failed, [2]string{function, "验证出错"})
				}
				continue
			}
			probe := osProbeOf(result)
			osProbeLog("v3.182-owner-model", function, model, probe)
			if truthy(probe["ok"]) {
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
		o.setPending(osModelIdentity, "model_set", summary, nil, osModelSet{ok, model, false}, "", "")
	})
}

// ------------------------------------------------------- natural language

func (o *OwnerSettings) nlContextText() string {
	var lines []string
	t := o.clock()
	o.mu.Lock()
	last, sel, psel := o.nlLast, o.selection, o.privateSel
	o.mu.Unlock()
	if last != nil && t-last.created <= OS_NL_CONTEXT_TTL {
		lines = append(lines, "主人上一条设置要求："+last.request)
	}
	if sel != nil && t-sel.created <= OS_SELECTION_TTL {
		index := 0
		for i, cfg := range o.groups() {
			if osIdentityOf(cfg) == sel.identity {
				index = i + 1
				break
			}
		}
		var cfg GroupCfg
		if index > 0 {
			cfg = o.groupAt(fmt.Sprint(index))
		}
		if cfg != nil {
			cands := groupMemberCandidates(cfgString(cfg, "name"), cfg)
			lines = append(lines, fmt.Sprintf("最近的成员候选（%d 群 %s，可用 #编号 指代）：", index, cfgString(cfg, "name")))
			for n, wxid := range sel.wxids {
				if info, ok := cands[wxid]; ok {
					lines = append(lines, fmt.Sprintf("#%d %s", n+1, osMemberName(info)))
				}
			}
		}
	}
	if psel != nil && t-psel.created <= OS_SELECTION_TTL {
		cands := privateContactCandidates(true)
		var rows []string
		for n, w := range psel.wxids {
			if info, ok := cands[w]; ok {
				rows = append(rows, fmt.Sprintf("#%d %s", n+1, osPrivateName(w, info)))
			}
		}
		if len(rows) > 0 {
			lines = append(lines, "最近列出的私聊联系人（可用“/设置 私聊 #编号 开|关|默认”指代）：")
			lines = append(lines, rows...)
		}
	}
	return strings.Join(lines, "\n")
}

func (o *OwnerSettings) naturalLanguage(raw string) error {
	request := osStrip(pystr.From(osStrip(raw), pystr.Len(OS_COMMAND)))
	if pystr.Len(request) > OS_NL_MAX_TEXT {
		o.reply(fmt.Sprintf("描述太长了（超过%d字），请拆开说", OS_NL_MAX_TEXT))
		return nil
	}
	o.reply("正在理解……")
	context := o.nlContextText()
	ctxText := ""
	if context != "" {
		ctxText = "\n\n" + context
	}
	prompt := "你是一个微信机器人的设置助手。把主人用自然语言提出的要求，翻译成下面“命令语法”里的 /设置 命令，" +
		"程序会直接执行，主人不需要再手动输入命令。\n" +
		"规则：\n" +
		fmt.Sprintf("1. commands 字段：每行一条完整的 /设置 命令，最多 %d 条，只能使用语法里存在的写法；", OS_NL_MAX_COMMANDS) +
		"群一律用“当前状态”里的群编号，群名有错别字或简称时按最接近的群理解。\n" +
		"2. 涉及具体成员时，用“【成员名】”代替编号，例如“/设置 2 成员 【张三】 画像”、" +
		"“/设置 2 成员 【张三】 称呼 老张”；成员名照主人说的写，有错别字也没关系，程序会模糊匹配。" +
		"如果下方“最近的成员候选”里已有对应的人（例如主人说“第2个”“刚才那个”），可以直接用 #编号。\n" +
		"3. 查看某成员的画像用“/设置 <群号> 成员 【名】 画像”；只看成员信息用“/设置 <群号> 成员 【名】”。\n" +
		"3b. 单独开关某个人的私聊回复用“/设置 私聊 【名字】 开|关|默认”（不需要群号，默认=跟随总的私聊默认开关）；" +
		"改所有人的默认用“/设置 私聊 开|关”。\n" +
		"4. 不要输出“确认”“取消”。切换模型只能用主人明确给出的完整模型名；不确定时输出“/设置 模型 列表 <关键词>”。\n" +
		"5. 要求含糊、做不到或语法里没有对应命令时，commands 留空，在 reply 里简短说明或追问。\n" +
		"6. reply：一句简短的中文，说明要做什么（会显示给主人）。\n\n" +
		"命令语法：\n" + OWNER_SETTINGS_HELP + "\n\n当前状态：\n" + o.statusText() +
		ctxText + "\n\n主人的要求：\n" + request
	o.mu.Lock()
	o.nlLast = &struct {
		request string
		created float64
	}{request, o.clock()}
	o.mu.Unlock()
	result, err := executeAuxiliary("settings_intent", prompt, true, "")
	if err != nil {
		if e, ok := asLLMError(err); ok {
			log("[v3.178-owner-nl] translated=no error=" + e.Kind + " changed=no")
			o.reply("暂时没能理解（模型不可用），请稍后再试或用标准命令（/设置 帮助）")
			return nil
		}
		return err
	}
	data := result.Structured()
	reply := pystr.Strip(pyStrOr(data["reply"]))
	var lines []string
	for _, x := range pystr.SplitLines(pyStrOr(data["commands"])) {
		if x = pystr.Strip(x); x != "" {
			lines = append(lines, x)
		}
	}
	shapes, problem := osNLValidate(lines)
	var items []osNLItem
	ambiguous := false
	if problem == "" {
		items, problem, ambiguous = o.nlResolve(shapes)
	}
	readOnly := len(items) > 0
	members := 0
	for _, it := range items {
		readOnly = readOnly && it.readOnly
		if it.wxid != "" {
			members++
		}
	}
	// Python logs `'no' if problem else 'yes'`; an ambiguity (None) logs yes.
	valid := "yes"
	if problem != "" {
		valid = "no"
	}
	log("[v3.179-owner-nl] " + fmt.Sprintf("translated=yes commands=%d valid=%s ", len(lines), valid) +
		fmt.Sprintf("members=%d read_only=%s", members, yesNo(readOnly)))
	if ambiguous {
		return nil
	}
	if problem != "" {
		prefix := ""
		if reply != "" {
			prefix = reply + "\n"
		}
		o.reply(prefix + problem + "。可以换个说法，或用标准命令（/设置 帮助）")
		return nil
	}
	if len(items) == 0 {
		o.reply(orStr(reply, "没理解要改什么，可以说得具体些，或发 /设置 帮助"))
		return nil
	}
	if readOnly {
		o.runBatch(items)
		return nil
	}
	var listing []string
	for n, it := range items {
		listing = append(listing, fmt.Sprintf("%d. %s", n+1, it.display))
	}
	summary := strings.Join(listing, "\n")
	if reply != "" {
		summary = reply + "\n" + summary
	}
	o.setPending(osNLIdentity, "nl_batch", summary, nil, items, "", "")
	return nil
}

// nlResolve binds member references; ambiguous=true means candidates were
// shown to the owner (Python returns problem=None).
func (o *OwnerSettings) nlResolve(shapes []osShape) ([]osNLItem, string, bool) {
	var items []osNLItem
	for _, shape := range shapes {
		item := osNLItem{line: shape.line, display: shape.line, readOnly: shape.readOnly}
		ptokens := osTokens(shape.parse)
		if len(ptokens) >= 3 && ptokens[0] == "私聊" {
			wxid, info, action, problem, ambiguous := o.nlPrivateTarget(shape.line, ptokens)
			if ambiguous {
				return nil, "", true
			}
			if problem != "" {
				return nil, problem, false
			}
			item.privateWxid = wxid
			item.line = "/设置 私聊 #1 " + action
			item.display = "/设置 私聊 【" + osPrivateName(wxid, info) + "】 " + action
			items = append(items, item)
			continue
		}
		if shape.member.kind != "" {
			cfg := o.groupAt(shape.group)
			if cfg == nil {
				return nil, "翻译出的群编号不存在", false
			}
			var wxid string
			var info MemberCandidate
			if shape.member.kind == "ref" {
				w, i, ok := o.selectedMember(cfg, shape.member.value)
				if !ok {
					return nil, "成员编号已失效，请直接说成员名字", false
				}
				wxid, info = w, i
			} else {
				cands := groupMemberCandidates(cfgString(cfg, "name"), cfg)
				hits := fuzzyMembers(memberFuzzyCands(cands), shape.member.value)
				if len(hits) == 0 {
					return nil, cfgString(cfg, "name") + " 里没找到像“" + shape.member.value + "”的成员", false
				}
				if !(len(hits) == 1 || hits[0].Score-hits[1].Score >= OS_FUZZY_MARGIN) {
					o.nlShowCandidates(cfg, shape.member.value, hits)
					return nil, "", true
				}
				wxid, info = hits[0].Wxid, cands[hits[0].Wxid]
			}
			item.wxid = wxid
			item.identity = osIdentityOf(cfg)
			item.line = shape.parse
			name := osMemberName(info)
			item.display = osNLDisplayRe.SubFuncN(func(m *pyre.Match) string { return m.Group(1) + "【" + name + "】" }, shape.line, 1)
		}
		items = append(items, item)
	}
	return items, "", false
}

func (o *OwnerSettings) nlShowCandidates(cfg GroupCfg, query string, hits []osFuzzyHit) {
	shown := hits[:minI(5, len(hits))]
	var wx []string
	for _, h := range shown {
		wx = append(wx, h.Wxid)
	}
	o.mu.Lock()
	o.selection = &osSelection{identity: osIdentityOf(cfg), wxids: wx, created: o.clock()}
	o.mu.Unlock()
	cands := groupMemberCandidates(cfgString(cfg, "name"), cfg)
	lines := []string{cfgString(cfg, "name") + " 里有几位像“" + query + "”，你指的是哪位？"}
	for n, h := range shown {
		lines = append(lines, fmt.Sprintf("#%d %s", n+1, osMemberLine(h.Wxid, cands[h.Wxid])))
	}
	lines = append(lines, "直接回复如“/设置 第1个”即可")
	o.reply(strings.Join(lines, "\n"))
}

func (o *OwnerSettings) nlPrivateTarget(line string, tokens []string) (string, PrivateCandidate, string, string, bool) {
	action := tokens[len(tokens)-1]
	if !osPrivateActions[action] {
		return "", PrivateCandidate{}, "", "翻译出的命令不符合格式", false
	}
	if osMemberRefRe.Match(tokens[1]) != nil && len(tokens) == 3 {
		wxid, info, ok := o.privateSelected(tokens[1])
		if !ok {
			return "", PrivateCandidate{}, "", "联系人编号已失效，请直接说名字", false
		}
		return wxid, info, action, "", false
	}
	named := osPrivateNameRe.Match(osStrip(line))
	if named == nil {
		return "", PrivateCandidate{}, "", "翻译出的命令不符合格式", false
	}
	query := pystr.Strip(named.Group(1))
	cands := privateContactCandidates(true)
	hits := fuzzyMembers(privateFuzzyCands(cands), query)
	if len(hits) == 0 {
		return "", PrivateCandidate{}, "", "联系人里没找到像“" + query + "”的人", false
	}
	if len(hits) > 1 && hits[0].Score-hits[1].Score < OS_FUZZY_MARGIN {
		o.privateShowCandidates(query, hits, action)
		return "", PrivateCandidate{}, "", "", true
	}
	return hits[0].Wxid, cands[hits[0].Wxid], action, "", false
}

func (o *OwnerSettings) runBatch(items []osNLItem) {
	o.nlAuto.Store(true)
	defer func() { o.nlAuto.Store(false); o.nlStop.Store(false) }()
	for n, item := range items {
		o.nlStop.Store(false)
		if item.wxid != "" {
			o.mu.Lock()
			o.selection = &osSelection{identity: item.identity, wxids: []string{item.wxid}, created: o.clock()}
			o.mu.Unlock()
		}
		if item.privateWxid != "" {
			o.privateSelect([]string{item.privateWxid})
		}
		if err := osCatch(func() error { return o.dispatch(osTokens(item.line), item.line) }); err != nil {
			log(fmt.Sprintf("[v3.179-owner-nl] step=%d failed=yes error=%s", n+1, errName(err)))
			o.reply(fmt.Sprintf("第 %d 条执行失败：%s", n+1, item.display))
		}
		rest := items[n+1:]
		if o.nlStop.Load() && len(rest) > 0 {
			var ds []string
			for _, r := range rest {
				ds = append(ds, r.display)
			}
			o.reply("这一步需要你先看预览并确认，后面这些还没执行，确认后再说一次即可：\n" + strings.Join(ds, "\n"))
			break
		}
	}
}

// ------------------------------------------------------------------ pending

func (o *OwnerSettings) livePending() *osPending {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.pending == nil {
		return nil
	}
	if o.clock()-o.pending.created > OS_CONFIRM_TTL {
		o.pending = nil
		return nil
	}
	return o.pending
}

func (o *OwnerSettings) setPending(id osIdentity, kind, summary string, preview *string, value any, wxid, memoryID string) {
	o.mu.Lock()
	replaced := o.pending != nil
	o.pending = &osPending{identity: id, kind: kind, summary: summary, value: value, wxid: wxid, memoryID: memoryID, created: o.clock()}
	o.mu.Unlock()
	log("[v3.170-owner-settings] group=" + repr(id.Name) + " action=" + kind + " pending=yes")
	if o.nlAuto.Load() {
		if !osNLManualKinds[kind] {
			o.resolvePending(true)
			return
		}
		o.nlStop.Store(true)
	}
	var lines []string
	if replaced {
		lines = append(lines, "（之前的待确认操作已作废）")
	}
	lines = append(lines, "待确认："+summary)
	if preview != nil {
		lines = append(lines, "预览：\n"+orStr(pystr.Strip(*preview), "（空）"))
	}
	lines = append(lines, "2分钟内回复“确认”执行，回复“取消”放弃")
	o.reply(strings.Join(lines, "\n"))
}

func (o *OwnerSettings) resolvePending(confirmed bool) bool {
	o.mu.Lock()
	p := o.pending
	o.pending = nil
	o.mu.Unlock()
	if p == nil || o.clock()-p.created > OS_CONFIRM_TTL {
		o.reply("待确认操作已过期，请重新发起")
		return true
	}
	id := p.identity
	if !confirmed {
		log("[v3.170-owner-settings] group=" + repr(id.Name) + " action=" + p.kind + " cancelled=yes changed=no")
		o.reply("已取消，配置没有改动")
		return true
	}
	var done string
	stop := false
	err := osCatch(func() error {
		switch p.kind {
		case "mute":
			if err := o.write(id, map[string]any{"muted": true}, []string{"muted"}, nil); err != nil {
				return err
			}
			done = id.Name + "：总开关已关闭，该群消息不再处理"
		case "personality_default":
			if err := o.checkIdentity(id); err != nil {
				return err
			}
			if _, err := updateGroupPersonalityConfig(id.Name, nil, true); err != nil {
				return err
			}
			done = id.Name + "：已恢复默认人格"
		case "personality_set":
			if err := o.checkIdentity(id); err != nil {
				return err
			}
			v, _ := p.value.(string)
			if _, err := updateGroupPersonalityConfig(id.Name, &v, false); err != nil {
				return err
			}
			done = id.Name + "：人格已更新"
		case "verify_set", "verify_clear":
			var value *string
			if p.kind == "verify_set" {
				v, _ := p.value.(string)
				value = &v
			}
			if err := updateGroupMemberMap(id.Name, id.ChatUsername, "verified_members", p.wxid, value); err != nil {
				return err
			}
			if p.kind == "verify_set" {
				done = id.Name + "：认证成员已设置"
			} else {
				done = id.Name + "：认证成员已取消"
			}
		case "profile_clear":
			if err := o.checkIdentity(id); err != nil {
				return err
			}
			if err := memberMemoryEdit(id.Name, p.wxid, "clear", "", "", 0, false); err != nil {
				return err
			}
			if err := memoryDocDelete("member", p.wxid); err != nil {
				return err
			}
			done = id.Name + "：该成员画像已清空"
		case "nl_batch":
			items, _ := p.value.([]osNLItem)
			o.runBatch(items)
			stop = true
		case "model_set":
			ms, _ := p.value.(osModelSet)
			var committed, refused []string
			for _, function := range ms.functions {
				result, err := adminSetModel(function, ms.model, false)
				if err != nil {
					return err
				}
				if result["committed"] == true {
					committed = append(committed, function)
				} else {
					probe, _ := result["probe"].(map[string]any)
					if probe == nil {
						probe = map[string]any{}
					}
					refused = append(refused, function+"："+osReason(probe))
				}
			}
			if len(committed) == 0 {
				o.reply(ms.model + " 复核没通过（" + strings.Join(refused, "；") + "）。没有改动")
				stop = true
				return nil
			}
			done = "「" + osFunctionsLabel(committed) + "」已改用 " + modelWithChannel(ms.model) + "，新对话立即生效"
			if len(refused) > 0 {
				done += "；复核没通过、保持不变：" + strings.Join(refused, "；")
			}
		case "model_default":
			fns, _ := p.value.([]string)
			for _, name := range fns {
				if _, err := adminSetModel(name, "default", false); err != nil {
					return err
				}
			}
			label := osFunctionsLabel(fns)
			if label == "所有功能" {
				done = label + "已恢复默认模型"
			} else {
				done = "「" + label + "」已恢复默认模型"
			}
		case "group_memory_delete":
			if err := o.checkIdentity(id); err != nil {
				return err
			}
			if err := groupMemoryEdit(id.Name, "delete", "", p.memoryID); err != nil {
				return err
			}
			done = id.Name + "：群记忆已删除"
		default:
			return newErr("RuntimeError", "unknown pending kind")
		}
		return nil
	})
	if err != nil {
		log("[v3.170-owner-settings] group=" + repr(id.Name) + " action=" + p.kind + " confirm_failed=yes error=" + errName(err) + " changed=no")
		o.reply("执行失败，配置没有改动")
		return true
	}
	if stop {
		return true
	}
	log("[v3.170-owner-settings] group=" + repr(id.Name) + " action=" + p.kind + " confirmed=yes changed=yes")
	o.reply(done)
	return true
}

func (o *OwnerSettings) checkIdentity(id osIdentity) error {
	for _, cfg := range o.groups() {
		if cfgString(cfg, "name") == id.Name {
			if pyStrOr(cfg["chat_username"]) != id.ChatUsername {
				return newErr("RuntimeError", "group identity changed")
			}
			return nil
		}
	}
	return newErr("RuntimeError", "group not found")
}

func privateRuntimePrivacyEnabled() bool { return runtimePrivacyEnabled("", true) }
