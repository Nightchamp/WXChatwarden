// Port of bot/chatwarden/owner_settings.py: owner-only private /设置
// commands. Parsing is deterministic; natural-language requests are
// translated by the settings_intent task into the same commands.
package cw

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"wxchatwarden/bot/internal/pyrt"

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
	osOn             = pyrt.StrSet("开", "开启", "打开", "on", "1", "是")
	osOff            = pyrt.StrSet("关", "关闭", "off", "0", "否")
	osUnitSeconds    = map[string]int{"": 1, "秒": 1, "s": 1, "分": 60, "分钟": 60, "min": 60, "m": 60, "小时": 3600, "时": 3600, "h": 3600}
	osDurationRe     = pyre.MustCompile(`^(\d{1,6})(秒|s|分钟|分|min|m|小时|时|h)?$`, pyre.I)
	osCooldownKeys   = map[string]string{"主动冷却": "proactive_any_bot_cooldown_sec", "主动间隔": "proactive_send_cooldown_sec"}
	osWS             = osSpaceClass + "+"
	osPersonalityRe  = pyre.MustCompile(`^/设置`+osWS+`\d{1,3}`+osWS+`人格`+osWS+`(.+)$`, pyre.S)
	osProfileAddRe   = pyre.MustCompile(`^/设置`+osWS+`\d{1,3}`+osWS+`成员`+osWS+`#\d{1,2}`+osWS+`画像`+osWS+`加`+osWS+`(.+)$`, pyre.S)
	osGroupMemAddRe  = pyre.MustCompile(`^/设置`+osWS+`\d{1,3}`+osWS+`群记忆`+osWS+`加`+osWS+`(.+)$`, pyre.S)
	osMemberRefRe    = pyre.MustCompile(`^#(\d{1,2})$`)
	osPrivateNameRe  = pyre.MustCompile(`^/设置`+osWS+`私聊`+osSpaceClass+`*【([^】]{1,40})】`+osSpaceClass+`*(\S+)$`, pyre.S)
	osPrivateActions = pyrt.StrSet("开", "开启", "打开", "on", "1", "是", "关", "关闭", "off", "0", "否", "默认", "忘记")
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
	osNLManualKinds = pyrt.StrSet("personality_set", "personality_default")
	osSwitchItems   = pyrt.StrSet("总开关", "主动发言", "欢迎", "保密")
	osFreeItems     = pyrt.StrSet("人格", "成员", "群记忆")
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
		"command_not_run":           "没有按要求执行命令",
		"image_not_viewed":          "没有真正读取图片",
		"audio_not_viewed":          "没有真正读取音频",
		"quota_exhausted":           "额度用尽或被限流",
		"auth_required":             "需要重新登录",
		"busy":                      "网关繁忙",
		"settings_changed":          "实测期间模型或搜索设置又变了，请重发一次命令",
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
	// askMu keeps storing an operation and sending its prompt together, so the
	// last prompt the owner sees belongs to the operation that waits.
	askMu  sync.Mutex
	nlAuto atomic.Bool
	nlStop atomic.Bool
	// async runs background work; tests make it synchronous.
	async func(func())
}

func NewOwnerSettings(send func(string), lookup func(string) OwnerSettingsWorker, clock func() float64) *OwnerSettings {
	if clock == nil {
		clock = pyrt.Monotonic
	}
	return &OwnerSettings{send: send, lookup: lookup, clock: clock, async: pyrt.GoRecover("owner-settings")}
}

// Handle returns true when text was consumed as an owner settings turn.
func (o *OwnerSettings) Handle(text string) bool {
	value := osStrip(text)
	if !ownerSettingsIsCommand(value) {
		return (value == "确认" || value == "取消") && o.resolvePending(value == "确认")
	}
	tokens := osTokens(value)
	err := osCatch(func() error {
		if osIsStructured(tokens) {
			return o.dispatch(tokens, value)
		}
		return o.naturalLanguage(value)
	})
	if err != nil {
		cmd := strings.Join(tokens[:pyrt.MinI(2, len(tokens))], "/")
		pyrt.Log("[v3.170-owner-settings] " + "command=" + pyrt.OrStr(cmd, "help") + " " +
			"failed=yes error=" + pyrt.ErrName(err) + " changed=no")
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
				err = pyrt.NewErr("RuntimeError", "%v", r)
			}
		}
	}()
	return fn()
}

func (o *OwnerSettings) reply(text string) { o.send(text) }

func (o *OwnerSettings) groups() []pyrt.GroupCfg {
	groups, err := loadGroupsConfig()
	if err != nil {
		panic(err)
	}
	return groups
}

func (o *OwnerSettings) groupAt(token string) pyrt.GroupCfg {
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
		help := v3224Help(ownerSettingsHelp())
		if v3217PrivatePersonaEnabled() {
			help += v3217HelpLines
		}
		o.reply(help)
		return nil
	}
	head := tokens[0]
	switch head {
	case "确认", "取消":
		if !o.resolvePending(head == "确认") {
			o.reply("当前没有待确认的操作")
		}
		return nil
	case "状态":
		o.reply(o.statusText())
		return nil
	case "私聊":
		return o.private(tokens[1:], raw)
	case "模型":
		return o.model(tokens[1:])
	case v3224Command:
		if v3224SearchProviderEnabled() {
			return o.search(tokens[1:])
		}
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
		lines = append(lines, fmt.Sprintf("%d. %s —— %s / 主动%s / 欢迎%s / 保密%s", i+1, pyrt.CfgString(cfg, "name"), state,
			osYN(osFlag(cfg, "proactive_enabled")), osYN(osFlag(cfg, "welcome_enabled")), osYN(cfg["runtime_privacy_enabled"] != false)))
	}
	if p := o.livePending(); p != nil {
		lines = append(lines, "待确认："+p.summary)
	}
	return strings.Join(lines, "\n")
}

func (o *OwnerSettings) write(id osIdentity, setValues map[string]any, setOrder []string, unset []string) error {
	return updateGroupSettings(id.Name, id.ChatUsername, setValues, setOrder, unset)
}

func (o *OwnerSettings) checkIdentity(id osIdentity) error {
	for _, cfg := range o.groups() {
		if pyrt.CfgString(cfg, "name") == id.Name {
			if pyStrOr(cfg["chat_username"]) != id.ChatUsername {
				return pyrt.NewErr("RuntimeError", "group identity changed")
			}
			return nil
		}
	}
	return pyrt.NewErr("RuntimeError", "group not found")
}

func privateRuntimePrivacyEnabled() bool { return runtimePrivacyEnabled("", true) }
