// Port of bot/chatwarden/config.py.
package cw

import (
	"fmt"
	"os"
	"strings"
	"time"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

var _ = time.Second
var _ = pystr.Strip

var BUS_FILE = `/run/wechat-dbus-address`

var UI_MAIN_MARKER_FILE = pyrt.EnvStr(`CW_UI_MAIN_MARKER`, `/home/wechat/.cache/wechat-atspi/ui-main.ready`)

// pyPath is str(pathlib.PurePosixPath(s)): repeated slashes and "."
// segments go, ".." stays (the file system resolves it), and a leading
// "//" is kept as POSIX allows.
func pyPath(s string) string {
	root := ""
	switch {
	case strings.HasPrefix(s, "//") && !strings.HasPrefix(s, "///"):
		root = "//"
	case strings.HasPrefix(s, "/"):
		root = "/"
	}
	var parts []string
	for _, p := range strings.Split(s, "/") {
		if p != "" && p != "." {
			parts = append(parts, p)
		}
	}
	if root == "" && len(parts) == 0 {
		return "."
	}
	return root + strings.Join(parts, "/")
}

// pyJoin is str(Path(dir) / name) for a plain file name.
func pyJoin(dir, name string) string {
	switch {
	case dir == ".":
		return name
	case strings.HasSuffix(dir, "/"):
		return dir + name
	}
	return dir + "/" + name
}

// envDir is paths._env_dir: a leading "//" becomes "/", and a ".." stops
// the bot (past a symlink, joining names under it and the file system's
// own lookup would reach different directories).
func envDir(name, def string) string {
	value := pystr.Strip(pyrt.EnvStr(name, ""))
	if value == "" {
		value = def
	}
	path := value
	if strings.HasPrefix(path, "//") {
		path = "/" + strings.TrimLeft(path, "/")
	}
	path = pyPath(path)
	for _, part := range strings.Split(path, "/") {
		if part == ".." {
			fmt.Fprintln(os.Stderr, name+` must not contain "..": `+value)
			os.Exit(1)
		}
	}
	return path
}

// DATA_DIR holds state, caches and runtime files; SECRETS_DIR holds the
// gateway key files (paths.py).
var DATA_DIR = envDir("CW_DATA_DIR", "/var/lib/chatwarden")

var SECRETS_DIR = envDir("CW_SECRETS_DIR", "/etc/chatwarden/secrets")

// secretFile is paths.secret_file: its own variable if set, else name in
// SECRETS_DIR.
func secretFile(envName, name string) string {
	if v := pystr.Strip(pyrt.EnvStr(envName, "")); v != "" {
		return pyPath(v)
	}
	return pyJoin(SECRETS_DIR, name)
}

var GROUPS_FILE = pyJoin(DATA_DIR, "groups.json")

var PAUSE_FILE = pyJoin(DATA_DIR, "bot.pause")

var DB_FILE = pyJoin(DATA_DIR, "bot.sqlite3")

// ownerDisplay is config.owner_display: the owner's display name, read on
// every call like the legacy sender check always did.
func ownerDisplay() string { return pyrt.EnvStr("CW_OWNER_DISPLAY", "Owner") }

// MODEL_BRAND is an optional model family name for prompts that mention
// the model; empty keeps the generic wording. Read at start.
var MODEL_BRAND = pystr.Strip(pyrt.EnvStr("CW_MODEL_BRAND", ""))

var FOLLOWUP_GATE_CONTEXT_MESSAGES = pyrt.MaxI(1, pyrt.MinI(6, pyrt.EnvInt(`CW_V315_GATE_CONTEXT_MESSAGES`, `4`)))

var FOLLOWUP_GATE_CONTEXT_CHARS = pyrt.MaxI(80, pyrt.MinI(500, pyrt.EnvInt(`CW_V315_GATE_CONTEXT_CHARS`, `240`)))

var AGENT_REACH_MARKER = `[开始调查]`

var VISION_AGENT_REACH_MARKER = `[开始调查:图像]`

var VISION_AGENT_REACH_CONTEXT_MAX_CHARS = 1600

var AGENT_REACH_ACK = `等等，我先查一下看看～`

var IMAGE_GEN_MARKER = `[开始生图]`

var _EXPLICIT_AGENT_REACH_INTENT_RE = pyre.MustCompile(`(?:调查(?:一下|下)|深入调查|深度调查|深挖(?:一下|下)?|多方(?:核实|查证|验证)|多来源(?:核实|查证|验证)|交叉(?:核实|查证|验证))`, pyre.I)

var _EXTERNAL_FEEDBACK_TARGET_RE = pyre.MustCompile(`(?:评论区|评论内容|评论|弹幕|网友(?:评价|评论|反馈|看法)|用户(?:评价|评论|反馈|看法)|大家(?:怎么说|怎么评价|怎么看|都在说什么))`, pyre.I)

var _EXTERNAL_FEEDBACK_ACTION_RE = pyre.MustCompile(`(?:总结|概括|归纳|梳理|整理|分析|提炼|看看|看下|看一下|查看|了解|说了啥|都说什么|什么情况|怎么样)`, pyre.I)

var _CURRENT_EXTERNAL_URL_RE = pyre.MustCompile(`(?:https?://|b23\.tv/|v\.douyin\.com/)`, pyre.I)

var _PROVIDED_FEEDBACK_INLINE_RE = pyre.MustCompile(`(?:评论|弹幕|反馈)(?:内容)?(?:如下|\s*[:：])\s*.{12,}`, pyre.I, pyre.S)

var _EXTERNAL_FEEDBACK_CARD_MARKERS = []string{
	`【被引用分享卡片完整内容】`,
	`【DB-native 相邻分享卡片上下文】`,
}

var _GROUP_HISTORY_TZ = pyrt.MustZone(`Asia/Shanghai`)

var _GROUP_HISTORY_SUMMARY_ACTION_RE = pyre.MustCompile(`(?:总结(?:一下|下)?|概括(?:一下|下)?|回顾(?:一下|下)?|梳理(?:一下|下)?|归纳(?:一下|下)?|整理(?:一下|下)?|复盘(?:一下|下)?)`, pyre.I)

var _GROUP_HISTORY_SUMMARY_CHAT_RE = pyre.MustCompile(`(?:群里|群聊|聊天(?:内容|记录)?|消息(?:内容|记录)?|都聊(?:了)?什么|聊了(?:些)?什么|聊了啥|说了什么)`, pyre.I)

var _GROUP_HISTORY_FROM_TO_NOW_RE = pyre.MustCompile(`(?:从|自)?\s*(?:(今天|今日|昨天|昨日)\s*)?(凌晨|早上|上午|中午|下午|傍晚|晚上|晚间)?\s*(\d{1,2})\s*(?:(?:[:：]\s*(\d{1,2}))|(?:点\s*(半|\d{1,2}\s*分?)?))?\s*(?:开始)?\s*(?:到|至)\s*(?:现在|目前|当前|刚刚)`, pyre.I)

var _GROUP_HISTORY_FROM_TO_CLOCK_RE = pyre.MustCompile(`(?:从|自)\s*(?:(今天|今日|昨天|昨日)\s*)?(凌晨|早上|上午|中午|下午|傍晚|晚上|晚间)?\s*(\d{1,2})\s*(?:(?:[:：]\s*(\d{1,2}))|(?:点\s*(半|\d{1,2}\s*分?)?))?\s*(?:到|至)\s*(凌晨|早上|上午|中午|下午|傍晚|晚上|晚间)?\s*(\d{1,2})\s*(?:(?:[:：]\s*(\d{1,2}))|(?:点\s*(半|\d{1,2}\s*分?)?))?`, pyre.I)

var _GROUP_HISTORY_RECENT_HOURS_RE = pyre.MustCompile(`(?:最近|过去)\s*(\d{1,2}(?:\.\d+)?)\s*个?小时`, pyre.I)

var _GROUP_HISTORY_DAYPART_RE = pyre.MustCompile(`(?:(今天|今日|昨天|昨日)\s*)?(今晚|今早|今晨|昨晚|凌晨|早上|上午|中午|下午|傍晚|晚上|晚间)(?:的)?\s*(?=(?:群里|群聊|聊天|消息|记录|内容|大家|都聊|聊了|说了))`, pyre.I)

var _GROUP_HISTORY_SEMANTIC_HINT_RE = pyre.MustCompile(`(?:回顾|复盘|总结|概括|梳理|归纳|整理).{0,16}(?:群里|群聊|聊天|消息|记录|历史|之前|以前|此前|前面|过去|最近|今晚|昨晚|今早|今天|昨天|旧账)|(?:之前|以前|此前|前面|前边|历史|旧账|往前|向前|更早|上文|前文|刚才|最近|过去|这段时间|这些天|今晚|昨晚|今早).{0,16}(?:群里|群聊|聊天|消息|记录|大家|大伙|都|说了|聊了|发生|翻|看|旧账)|(?:大家|大伙|群里|群聊).{0,16}(?:之前|以前|此前|前面|过去|最近|今晚|昨晚|都聊|都说|发生)|(?:再|继续)?\s*(?:往前|向前|更早).{0,8}(?:翻|看|回顾|总结|梳理)`, pyre.I)

var _GROUP_HISTORY_SEMANTIC_TIME_SCOPE_RE = pyre.MustCompile(`(?:从|自).{0,32}(?:到|至).{0,16}(?:现在|目前|当前|刚刚)|(?:从|自).{0,32}(?:以来)|(?:刚才|之前|以前|此前|前面|前边|历史|旧账|最近|过去|这段时间|这些天|今晚|昨晚|今早|今晨|今天|今日|昨天|昨日|凌晨|早上|上午|中午|下午|傍晚|晚上|晚间)`, pyre.I)

var _GROUP_HISTORY_UNREAD_COUNT_RE = pyre.MustCompile(`(?:我\s*)?(?:有|还有)?\s*(\d{1,5})\s*条(?:消息|聊天记录|未读消息)?\s*(?:没看|未看|未读|没读|没来得及看)`, pyre.I)

var _GROUP_HISTORY_UNREAD_COUNT_MAX = 3000

var _GROUP_HISTORY_ABSENCE_SELF_RE = pyre.MustCompile(`(?:我\s*(?:不在|没在|离开|不在线|没看(?:群|群聊|消息))|我\s*(?:这段时间|这阵子|这会儿|那会儿)\s*(?:不在|没在|离开|不在线))`, pyre.I)

var _GROUP_HISTORY_ABSENCE_HISTORY_RE = pyre.MustCompile(`(?:群里|群聊|大家|大伙).{0,20}(?:聊|说|发生|干|整|消息|记录)|(?:聊|说|发生|干|整).{0,10}(?:什么|啥)`, pyre.I)

var _GROUP_HISTORY_ABSENCE_MIN_GAP_SEC = (float64(30) * 60.0)

var _GROUP_HISTORY_MEDIA_QUOTE_GARBAGE_RE = pyre.MustCompile(`eyJwaGFzaCI6[A-Za-z0-9+/=_-]{16,}|&#x0A;[^\n]{0,400}wxf\d{3,}`, pyre.I)

var _GROUP_HISTORY_MAX_ROWS = pyrt.MaxI(50, pyrt.MinI(3000, pyrt.EnvInt(`CW_V352_HISTORY_MAX_ROWS`, `1600`)))

var _GROUP_HISTORY_MAX_CHARS = pyrt.MaxI(12000, pyrt.MinI(160000, pyrt.EnvInt(`CW_V352_HISTORY_MAX_CHARS`, `90000`)))

var _GROUP_HISTORY_MESSAGE_MAX_CHARS = pyrt.MaxI(100, pyrt.MinI(600, pyrt.EnvInt(`CW_V352_HISTORY_MESSAGE_MAX_CHARS`, `180`)))

var _GROUP_HISTORY_CLASSIFIER_MAX_WINDOW = time.Duration(7 * 24 * time.Hour)

var _GROUP_HISTORY_CURSOR_TTL_SEC = pyrt.MaxF(300.0, pyrt.MinF(7200.0, pyrt.EnvFloat(`CW_V380_HISTORY_CURSOR_TTL_SEC`, `1800`)))

var IMAGE_GEN_ACK = `我画一下～`

var IMAGE_EDIT_ACK = `我改一下～`

var IMAGE_GEN_DISABLE_FILE = pyJoin(DATA_DIR, "imagegen.disabled")

var IMAGE_GEN_KEY_FILE = pyrt.EnvStr(`CW_IMAGEGEN_AUTH_KEY_FILE`, pyJoin(SECRETS_DIR, "imagegen_gateway.key"))

var IMAGE_GEN_ENDPOINT = pystr.Strip(pyrt.EnvStr(`CW_IMAGEGEN_ENDPOINT`, `http://127.0.0.1:8652/v1/generate`))

var IMAGE_GEN_HTTP_TIMEOUT = pyrt.MaxI(30, pyrt.EnvInt(`CW_IMAGEGEN_HTTP_TIMEOUT`, `240`))

var IMAGE_GEN_MAX_BYTES = ((25 * 1024) * 1024)

var IMAGE_GEN_REFERENCE_MAX_BYTES = ((25 * 1024) * 1024)

var AGENT_REACH_SEND_CHUNK_CHARS = pyrt.MaxI(800, pyrt.EnvInt(`CW_V311_REACH_SEND_CHUNK_CHARS`, `1800`))

// namedPattern is a (name, compiled regex) pair from the Python tuples.
type namedPattern struct {
	Name string
	Re   *pyre.Regexp
}

var _CW_HUMAN_FEEL_COOLDOWN_PATTERNS = []namedPattern{
	{`主打一个`, pyre.MustCompile(`主打一个`)},
	{`本质上`, pyre.MustCompile(`本质上`)},
	{`纯/纯纯`, pyre.MustCompile(`纯纯|纯(?=[\u4e00-\u9fff])`)},
	{`修仙`, pyre.MustCompile(`修仙`)},
	{`受刑`, pyre.MustCompile(`受刑`)},
	{`懂得都懂`, pyre.MustCompile(`懂得都懂`)},
	{`看你是想…还是…`, pyre.MustCompile(`看你是想.{0,36}还是`, pyre.S)},
}

var _CW_HUMAN_FEEL_STRUCTURE_PATTERNS = []namedPattern{
	{`反问「是吧」骨架`, pyre.MustCompile(`是吧(?:[，,。.!！?？~～]|$)`)},
	{`「不然呢/难不成」反问`, pyre.MustCompile(`(?:^|[。！？!?])\s*不然呢|难不成`)},
	{`「把X当Y」挤兑`, pyre.MustCompile(`(?:真)?(?:把|拿).{0,16}当.{1,22}(?:是吧|了|呢|啊|呀|[。！？!?]|$)`, pyre.S)},
	{`赛博/工具人类比`, pyre.MustCompile(`赛博|电子宠物|工具人|低保|木鱼|防冷场`)},
	{`收费/投币类比`, pyre.MustCompile(`收费|按次|价钱|投币|白嫖|五块`)},
}

var _CW_HUMAN_FEEL_MICRO_TURN_RE = pyre.MustCompile(`(?:笑死|哈哈+|确实|是啊|对啊|绷不住|离谱|绝了|牛(?:啊)?|有点累|累(?:死|了)?|困(?:死|了)?|烦(?:死|了)?|饿(?:死|了)?|无聊|不想上班|算了|行吧|好吧|懂了|收到|服了)`, pyre.I)

var _CW_HUMAN_FEEL_INFO_REQUEST_RE = pyre.MustCompile(`(?:什么|怎么|为什么|为何|如何|哪(?:个|些|里)?|多少|几(?:个|点|块)?|推荐|分析|调查|查(?:一下|下)?|搜|搜索|帮我|告诉我|有没有|是否|好喝吗|能买吗|走势|行情|天气|价格|汇率|新品|评价|介绍|解释|说说|讲讲|列(?:一下|下)?|写(?:一下|下)?|画(?:一下|下)?|改(?:一下|下)?|生成|播放|报(?:一下|下)?)`, pyre.I)

var TRIGGER = pyrt.EnvStr(`BOT_TRIGGER`, `AI:`)

var FORMAL_REPLY_SEND_CHUNK_CHARS = pyrt.MaxI(800, pyrt.EnvInt(`BOT_REPLY_SEND_CHUNK_CHARS`, `1600`))

var BOT_PREFIX = ``

var _RECENT_OUTGOING_TEXT_TTL_SEC = 30.0

var ME_LABEL = pyrt.OrStr(pystr.Strip(pyrt.EnvStr(`BOT_ME_LABEL`, `用户本人`)), `用户本人`)

var OTHER_LABEL = pyrt.OrStr(pystr.Strip(pyrt.EnvStr(`BOT_OTHER_LABEL`, `另一位真人`)), `另一位真人`)

var _DB_PRIMARY_BOT_WXID = pyrt.EnvStr(`CW_BOT_WXID`, `wxid_example0082`)

var _DB_PRIMARY_OWNER_WXID = pyrt.EnvStr(`CW_OWNER_WXID`, `wxid_example0284`)

var _V317_RECENT_MAX = 12

var _V317_FACT_MAX = 8

var _V317_INJECT_RECENT_MAX = 3

var _V317_INJECT_FACT_MAX = 4

var _V317_RECENT_MAX_CHARS = 180

var _V317_FACT_MAX_CHARS = 140

var _V317_FACT_MARKERS = []string{
	`我叫`,
	`叫我`,
	`你可以叫我`,
	`大家叫我`,
	`我的名字是`,
	`我喜欢`,
	`我最喜欢`,
	`我更喜欢`,
	`我不喜欢`,
	`我讨厌`,
	`我偏好`,
	`我爱吃`,
	`我爱喝`,
	`我爱看`,
	`我爱玩`,
	`我从事`,
	`我的工作是`,
	`我的职业是`,
}

var _V317_SENSITIVE_MARKERS = []string{
	`身份证`,
	`护照`,
	`银行卡`,
	`信用卡`,
	`手机号`,
	`电话号码`,
	`家庭住址`,
	`详细地址`,
	`密码`,
	`token`,
	`api key`,
	`apikey`,
	`性取向`,
	`同性恋`,
	`宗教`,
	`基督教`,
	`伊斯兰`,
	`穆斯林`,
	`佛教`,
	`党员`,
	`政治立场`,
	`确诊`,
	`抑郁症`,
	`焦虑症`,
}

var _V340_MEMORY_MAX = 20

var _V340_INJECT_MAX = 3

var _V340_EPISODE_MESSAGES = 3

var _V340_MESSAGE_MAX_CHARS = 160

var _V340_ANCHOR_MAX_CHARS = 240

var _V340_DIRECT_MARKERS = []string{
	`就这么定`,
	`那就定`,
	`就定这个`,
	`决定了`,
	`结论是`,
	`统一口径`,
	`统一叫`,
	`以后就叫`,
	`以后叫`,
	`以后默认`,
	`以后统一`,
	`公认`,
	`一致认为`,
	`达成共识`,
	`共识是`,
	`约定好`,
	`暗号是`,
	`外号是`,
	`简称是`,
	`本群的梗是`,
	`这个梗以后`,
	`群梗以后`,
}

var _V340_COLLECTIVE_MARKERS = []string{
	`我们`,
	`大家`,
	`咱们`,
	`群里`,
	`这个群`,
	`本群`,
	`全群`,
}

var _V340_DURABLE_MARKERS = []string{
	`决定`,
	`定了`,
	`约定`,
	`统一`,
	`默认`,
	`以后`,
	`今后`,
	`结论`,
	`共识`,
	`公认`,
	`负责`,
	`轮到`,
	`组织`,
	`集合`,
	`聚餐`,
	`约饭`,
	`活动`,
	`安排`,
	`暗号`,
	`外号`,
	`昵称`,
	`简称`,
	`梗`,
}

var _V35_CONTEXT_MESSAGES = pyrt.MaxI(20, pyrt.EnvInt(`CW_V35_CONTEXT_MESSAGES`, `20`))

var _V35_MESSAGE_MAX_CHARS = pyrt.MaxI(120, pyrt.EnvInt(`CW_V35_MESSAGE_MAX_CHARS`, `500`))

var _V3193_PRIVATE_NAME_MAX = 64

var _V3171_PINNED_MAX = 8

var _V3171_MANUAL_GROUP_MAX = 10

var _V3171_GROUP_SETTING_SENDER = `setting:group`

var _V3171_MEMBER_MAPS = pyrt.StrSet(`member_labels`, `verified_members`)

var GROUP_MESSAGES_KEEP = 10000

var GROUP_MESSAGES_PER_CHAT = pyrt.MaxI(0, pyrt.EnvIntLoose(`CW_GROUP_MESSAGES_PER_CHAT`, 50000))

var GROUP_MESSAGES_MAX_TOTAL = pyrt.MaxI(GROUP_MESSAGES_KEEP, pyrt.EnvIntLoose(`CW_GROUP_MESSAGES_MAX_TOTAL`, 300000))

var GROUP_MESSAGES_MAX_AGE_DAYS = pyrt.MaxI(0, pyrt.EnvIntLoose(`CW_GROUP_MESSAGES_MAX_AGE_DAYS`, 30))

var _OPEN_DB_SCHEMA_OBJECTS = []string{
	`group_messages`,
	`idx_group_messages_chat_id`,
	`v317_user_memory`,
	`v317_user_memory_meta`,
	`v340_group_memory`,
	`v340_group_memory_meta`,
	`v380_history_cursor`,
	`v395_history_backfill_seen`,
}

var RUNTIME_PRIVACY_REPLIES = []string{
	`这个就不扒底裤了 😏 底层模型和后台配置我不公开。`,
	`哈哈，这个属于后台机密。你就当我是群里的 AI 搭子就行。`,
	`模型和 Agent 这些幕后信息先保密哈，聊点别的 😎`,
	`这个不能剧透，底层配置不对外公开。有什么事直接使唤我就行。`,
	`后台是哪套就不报户口了 😂 我负责在群里干活。`,
	`这个问题我就卖个关子吧，模型和运行配置不公开。`,
	`想套我底细是吧 😂 底层模型、Agent 和部署信息保密。`,
	`具体哪套模型我不公布哈，反正现在在这个群里给你们打工。`,
}

var _CONTEXT_FREEZE_NORMAL_TIMEOUT_SEC = pyrt.MaxF(0.5, pyrt.MinF(8.0, pyrt.EnvFloat(`CW_V392_CONTEXT_FREEZE_TIMEOUT_SEC`, `3`)))

var _CONTEXT_FREEZE_HISTORY_TIMEOUT_SEC = pyrt.MaxF(22.0, pyrt.MinF(30.0, pyrt.EnvFloat(`CW_V392_HISTORY_FREEZE_TIMEOUT_SEC`, `22`)))

var _CW_HISTORY_SUMMARY_MAX_CHARS = 1000

var _CW_EXPLICIT_LITERAL_FORMAT_RE = pyre.MustCompile(`(?:markdown|\bmd\b|json|yaml|xml|代码块|代码格式|保留格式|原样输出)`, pyre.I)

var OWNER_CONTEXT_LIMIT = 6

var OWNER_CONTEXT_WINDOW = 600

// pyEscape is Python's re.escape: a backslash before each character that
// re treats as special, so the term matches itself.
func pyEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune("()[]{}?*+-|^$\\.&~# \t\n\r\v\f", r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// A deployment can add its own host or service names: literal words
// separated by "," or "|" (CW_OWNER_OPS_EXTRA_TERMS).
var _OWNER_OPS_TARGET_RE = pyre.MustCompile(`(?:服务器|服务|日志|配置|容器|进程|端口|代码|脚本|文件|部署|安装|`+
	`额度|账号|证书|VPS|docker|nginx|systemd`+func() string {
	var extra strings.Builder
	for _, term := range strings.FieldsFunc(pyrt.EnvStr("CW_OWNER_OPS_EXTRA_TERMS", ""), func(r rune) bool { return r == ',' || r == '|' }) {
		if term = pystr.Strip(term); term != "" {
			extra.WriteString("|" + pyEscape(term))
		}
	}
	return extra.String()
}()+`)`, pyre.I)

var _OWNER_EXPLICIT_TASK_RE = pyre.MustCompile(`^\s*(?:@\S+\s*)*(?:(?:执行|运行|开始)?管理员任务|(?:执行|运行)任务|タスクを?実行(?:して)?|/task)\s*[:：]\s*\S`, pyre.I)

var _IMAGE_GEN_INLINE_MARKER_RE = pyre.MustCompile(`^\[开始生图\s*[:：]\s*(?P<prompt>[^\]\r\n]{1,4000})\]$`, pyre.I)

var _IMAGE_GEN_MULTILINE_PREFIX_RE = pyre.MustCompile(`^\[开始生图\][ \t]*\r?\n`, pyre.I)

var _IMAGE_GEN_PREFIX_PROMPT_RE = pyre.MustCompile(`^\[开始生图\](?P<prompt>[\s\S]{1,4000})$`, pyre.I)

var _IMAGE_GEN_MARKER_LIKE_RE = pyre.MustCompile(`^\[开始生图[^\]\r\n]{0,4000}\]$`, pyre.I)

var _IMAGE_GEN_MARKER_TRAILING_TEXT_LIKE_RE = pyre.MustCompile(`^\[开始生图\][ \t]+[^\r\n]{1,4000}$`, pyre.I)

var _IMAGE_GEN_EXPLICIT_COMMAND_RE = pyre.MustCompile(`^生成图片[：:][\s\u2005\u2009\u202f]*(?P<prompt>[\s\S]*)$`)

var _IMAGE_GEN_MENTION_SPACES = " \t\r\n    "

var _IMAGE_EDIT_FOLLOWUP_ACTION_RE = pyre.MustCompile(`^(?:@\S+[\s\u2005\u2009\u202f]*)?(?:(?:请|麻烦|帮我|给我)\s*)?(?:(?:再|重新)\s*)?(?:(?:把|将).{0,30}|(?:裤子|长裤|短裤|外套|上衣|衣服|风衣|大衣|西装|夹克|衬衫|裙子|鞋子|鞋|帽子|口袋(?:盖)?|领子|衣领|袖子|袖口|纽扣|扣子|颜色|配色|材质|面料|图案|背景|头发|发型|脸|面部|主体|人物).{0,20})?(?:改成|改为|换成|换为|换上|穿上|戴上|加上|添加|去掉|去除|移除|删除|删掉|删去|擦掉|擦除|抹掉|抹除|抠掉|拿掉|裁掉|P掉|P走|P成|P上|p掉|p走|p成|p上|变成|还原成|还原为|恢复成|恢复为|恢复原样|还原原样|替换成|替换|做成|风格化|重绘|重画|重写|重新写|重做(?:一版)?|重新做|再来一版|再做一版)`, pyre.I)

var _IMAGE_EDIT_REFERENCE_REPEAT_RE = pyre.MustCompile(`^(?:(?:再\s*)?(?:给我\s*)?画\s*一个|(?:照|按|按照)\s*(?:这个|这张(?:图|图片|照片)?|这幅(?:图|图片)?)\s*(?:再\s*)?(?:画|做|来)\s*一个|(?:再\s*)?生成\s*(?:一\s*张\s*)?(?:类似|相似)(?:的)?(?:图|图片|照片)?|(?:照|按|按照)\s*(?:这个|这张(?:图|图片|照片)?|这幅(?:图|图片)?)\s*(?:再\s*)?生成\s*(?:一\s*张|一个)(?:\s*(?:类似|相似)(?:的)?(?:图|图片|照片)?)?|(?:以|基于|根据)\s*(?:该|这个|这件|这条|这张|此)[^，。！？!?\n]{0,20}(?:(?:为|作为)\s*)?(?:基础|参考)\s*[，,:： ]*(?:生成|绘制|制作|画)\s*(?:一\s*张|一\s*幅|一个)?(?:[^？?\n]{0,80}(?:图|图片|照片)|[^？?\n]{1,80}照)|来\s*(?:个|一个)\s*类似的|再\s*来\s*(?:一个|一版))\s*[。！!~～]*$`, pyre.I)

var _IMAGE_EDIT_CORRECTION_EXPLICIT_RE = pyre.MustCompile(`(?:^|[，,:：。；;\s])(?:应(?:该|当)?|正确(?:的)?|准确(?:的)?)(?:写|改|换)?(?:成|为|是)\s*[「『“\"]?[^，。！？!?\n]{1,80}`, pyre.I)

var _IMAGE_EDIT_CORRECTION_TARGET_FIRST_RE = pyre.MustCompile(`^(?P<target>[^，,:：。！？!?\n]{2,80})[，,:： ]*(?:这几个字|这些字|这个字|文字|标题|文案|名字|名称).{0,16}?(?:改错了|写错了|弄错了|搞错了|错了|不对)[。！! ]*$`, pyre.I)

var _IMAGE_EDIT_CORRECTION_TARGET_SUFFIX_RE = pyre.MustCompile(`^(?P<target>[^，,:：。！？!?\n]{2,80})(?:才对|才正确|才是对的)[。！! ]*$`, pyre.I)

var _IMAGE_EDIT_GENERIC_EXECUTION_RE = pyre.MustCompile(`(?:^|[，,:：。；;\s])(?:那(?:你)?|就|请|麻烦|帮我|给我)?\s*(?:修改|编辑|调整|改一下|修一下)\s*(?:一下\s*)?(?:这个|这张|这幅)?\s*(?:图|图片|照片)(?:吧|啊|呀|。|！|!|~|～|\s|@|＠|$)`, pyre.I)

var _AGENT_REACH_SOURCE_HEADING_RE = pyre.MustCompile(`(?im)^(?:来源|参考来源|资料来源|参考资料|sources?)\s*[:：]?\s*`)

var BOT_FILES_ROOT = `/home/wechat/.cache/bot-files`

var _SAFE_FILE_NAME = pyre.MustCompile(`[A-Za-z0-9][A-Za-z0-9._-]{0,99}`)

var _SAFE_FILE_BATCH = pyre.MustCompile(`[A-Za-z0-9_-]{1,40}`)

var MAX_SEND_FILE_BYTES = ((20 * 1024) * 1024)

var _V3170_GROUP_SETTING_KEYS = map[string]string{
	"muted":                          "bool",
	"proactive_enabled":              "bool",
	"welcome_enabled":                "bool",
	"runtime_privacy_enabled":        "bool",
	"proactive_any_bot_cooldown_sec": "float",
	"proactive_send_cooldown_sec":    "float",
}

var _V3170_RUNTIME_SETTING_KEYS = map[string]string{
	"private_nonowner_enabled":        "bool",
	"private_runtime_privacy_enabled": "bool",
}
