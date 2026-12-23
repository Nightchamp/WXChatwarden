// Port of bot/chatwarden/worker_text.py: text patterns, small parsers and
// value types used by the group worker.
package cw

import (
	"strings"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

var (
	_NEXT_IMAGE_SEND_INTENT = pyre.MustCompile(`(?:`+
		`(?:接下来|等下|待会|随后|一会儿?|等会儿?).{0,16}`+
		`(?:我)?(?:会|要|准备|再)?(?:发|贴|传|上传|发送|丢|甩).{0,8}`+
		`(?:一|几)?(?:张|幅|个)?(?:图片|照片|截图|图)`+
		`|(?:我|给你).{0,12}(?:发|贴|传|上传|发送|丢|甩).{0,8}`+
		`(?:一|几)?(?:张|幅|个)?(?:图片|照片|截图|图)`+
		`)`, pyre.I)

	_DIRECT_IMAGE_REFERENCE_INTENT = pyre.MustCompile(`(?:`+
		`(?:下一张|下张|下一幅|下幅)(?:图片|照片|截图|图)?`+
		`|(?:这张|这幅)(?:图片|照片|截图|图)`+
		`|(?:图片|照片|截图|图)(?:里|中|上)`+
		`|(?:帮我|给我)?识图(?:一下|下|看看)?[。！!？?~～]*$`+
		`|(?:帮我|给我)?看(?:看|下|一下)?`+
		`(?:下图|(?:这张|这幅|下一张)(?:图片|照片|截图|图))`+
		`|(?:帮我|给我)?看(?:看|下|一下)?(?:图片|照片|截图|图)`+
		`[。！!？?~～]*$`+
		`|(?:帮我|给我|你)?看(?:看|下|一下)?(?:图片|照片|截图|图)\s*.{0,40}`+
		`(?:记一下|记住|记下来|说说|分析一下?|评价一下?|点评一下?|识别一下?|看懂|总结一下?)`+
		`)`, pyre.I)

	_V3168_EXPLICIT_DEICTIC_IMAGE_QUESTION = pyre.MustCompile(`(?:`+
		`(?:这个?|那个?)(?:图片|照片|截图|图)(?![书表标纸案层鉴谋腾形])`+
		`[^。！!\n]{0,12}(?:是什么|是啥|啥|什么|哪|谁|怎么|如何|吗|么|[？?])`+
		`|(?:帮我|给我|你)?(?:看看|看下|看一下|识别|分析|解释|说说)(?:一下|下)?`+
		`(?:这个?|那个?)(?:图片|照片|截图|图)(?![书表标纸案层鉴谋腾形])`+
		`)`, pyre.I)

	_TEXT_TO_IMAGE_CREATE_INTENT = pyre.MustCompile(`(?:生成|绘制|创作|制作|设计|画).{0,80}`+
		`(?:图片|照片|图像|插画|海报|头像|壁纸|封面|图)`+
		`|(?:做|出)(?:一|几)?(?:张|幅|个)?`+
		`(?:图片|图像|插画|海报|头像|壁纸|封面|图)`+
		`|来(?:一|几)?(?:张|幅)`+
		`(?:图片|图像|插画|海报|头像|壁纸|封面|图)?`, pyre.I)

	_V3192_STICKER_MAKE_TARGET = pyre.MustCompile(`(?:做成|转成|转换成|转为|变成|弄成|整成|搞成|画成|改成|生成|制作|做|画|设计|出)`+
		`(?:一|几|个|张|套|组|些|下|一下)*`+
		`[^。！!？?\n]{0,12}?(?:表情包|表情图|表情贴纸|贴纸)`, pyre.I)

	_V3109_PERSONALITY_COMMAND_RE = pyre.MustCompile(`^/人格(?:[\s\u2005\u00a0]+(?P<value>[\s\S]*))?$`)

	_V3172_PROFILE_UPDATE_RE = pyre.MustCompile(`^(?:请|麻烦|帮我|给我)?\s*(?:更新|刷新|重建|重新整理|重新生成)(?:一下|下)?\s*` +
		`(?:我的?|本人的?)?\s*(?:个人)?画像[。.！!～~]*$` +
		`|^(?:请|麻烦)?\s*重新认识(?:一下)?我[。.！!～~]*$`)
	_V3172_REMEMBER_RE   = pyre.MustCompile(`^(?:请|麻烦)?\s*记住[，,：:\s]*(?P<body>我(?!们).{1,120})$`, pyre.S)
	_V3172_LEAD_MENTIONS = pyre.MustCompile(`^(?:[@＠][^\s\u2005]+[\s\u2005]*)+`)

	_VISION_CORRECTION_FOLLOWUP_INTENT = pyre.MustCompile(`(?:`+
		`(?:你|刚才|上条|上面)?.{0,8}(?:看|识别|识图).{0,6}`+
		`(?:图|图片|截图).{0,8}(?:吗|没|没有|错|错了|不对|看清|看懂|看见|看到)`+
		`|(?:图|图片|截图).{0,8}(?:看|识别|识图).{0,6}`+
		`(?:错|错了|不对|没|没有|看清|看懂)`+
		`|(?:看错|识别错|识图错|没看图|没看图片|没识图|再看图|重新看图|重新识图)`+
		`)`, pyre.I)

	_VISION_CONTINUATION_FOLLOWUP_INTENT = pyre.MustCompile(`(?:`+
		`(?:他|她|它|这|那|这个|那个|这人|那人|这个人|那个人|这里|那里|这儿|那儿)`+
		`.{0,24}(?:在哪|哪里|哪儿|是?哪(?:里|儿)?|哪个(?:地铁)?站|哪一站|什么站|`+
		`是谁|谁|是什么|什么地方|什么位置|什么牌子|什么型号|穿(?:的)?什么|拿(?:的)?什么)`+
		`|(?:图|图片|照片|截图|画面|镜像|反转|站牌|路牌|招牌).{0,32}`+
		`(?:在哪|哪里|哪儿|哪个(?:地铁)?站|哪一站|什么站|谁|是什么|什么地方|什么位置)`+
		`|(?:在哪|哪里|哪儿|哪个(?:地铁)?站|哪一站|什么站)[？?]?$`+
		`)`, pyre.I)

	_ADJACENT_VISUAL_SHORT_INTENT = pyre.MustCompile(`^(?:@\S+[\s\u2005\u2009\u202f]*)?`+
		`(?:`+
		`(?:帮我|给我|你)?(?:看看|看下|看一下|瞅瞅)(?:这个|这张|这幅|它)?`+
		`|(?:这张|这幅|这个|这|那张|那幅|那个|那)(?:呢|怎么样|咋样|好看吗|好不好看)`+
		`|(?:怎么样|咋样|好看吗|好不好看|像谁|像什么|什么意思|在干嘛|干嘛呢)`+
		`)`+
		`[。！!？?~～]*$`, pyre.I)

	_ADJACENT_VISUAL_OBJECT_INTENT = pyre.MustCompile(`^(?:@\S+[\s\u2005\u2009\u202f]*)?`+
		`(?:`+
		`(?:请|帮我|给我|你)?(?:评价|点评|评评|分析|看看|看下|看一下|鉴定|辨认|识别)`+
		`(?:一下|下)?(?:这|那)(?:件|款|个|双|套|身|张|幅)?`+
		`(?:夹克|衣服|外套|上衣|裤子|鞋|包|东西|物品|设计|造型|穿搭|款式)?`+
		`|(?:这|那)(?:件|款|个|双|套|身)?`+
		`(?:夹克|衣服|外套|上衣|裤子|鞋|包|东西|物品|设计|造型|穿搭|款式)`+
		`.{0,8}(?:怎么样|咋样|如何|好看吗|好不好看|值不值|适合吗)`+
		`|(?:你)?(?:还|还是)?(?:看不到|看不见|没看到|没看见)`+
		`(?:这|那|图|图片|照片|它)?(?:吗|么)?`+
		`)`+
		`[。！!？?~～]*$`, pyre.I)

	_V3211_BURST_ASK = pyre.MustCompile(`^(?:请|帮我|给我|麻烦)?(?:你|大家)?(?:这个?|那个?|这张图?|这图)?` +
		`(?:` +
		`怎么说|咋说|怎么看|咋看|怎么理解|如何理解|如何评价|怎么评价|` +
		`(?:评价|点评|锐评|分析|解读|解释|鉴定)(?:一下|下|分析)?|` +
		`(?:讲讲|说说|聊聊)(?:看)?|` +
		`(?:你)?觉得(?:呢|怎么样|如何|咋样)?|` +
		`如何|怎样|咋样|怎么样|` +
		`靠谱吗|靠不靠谱|真的假的|真的吗|是真的吗|是真的吧|假的吧|可信吗|真的还是假的|` +
		`啥意思|什么意思|啥情况|什么情况|是啥|是什么|` +
		`看看|看下|看一下|瞅瞅` +
		`)` +
		`(?:呢|吗|啊|呀|吧|嘛|哈)?` +
		`[，,。！!？?~～\s]*$`)

	_V3100_QUOTED_NAME_RE  = pyre.MustCompile(`["“]([^"”\r\n]{1,80})["”]`)
	_V3100_INVITE_JOIN_RE  = pyre.MustCompile(`^(?:["“][^"”\r\n]{1,80}["”]|你)邀请(?P<invitees>.+?)加入了?群聊`)
	_V3100_DIRECT_JOIN_RE  = pyre.MustCompile(`^["“]([^"”\r\n]{1,80})["”](?:已)?加入了?群聊`)
	_V3100_THROUGH_JOIN_RE = pyre.MustCompile(`^["“]([^"”\r\n]{1,80})["”](?:已)?通过.{1,120}?加入了?群聊`)
)

const _V3109_MENTION_SPACES = " \t\r\n    "

func _wants_next_image(text string) bool {
	value := pystr.Strip(text)
	if _NEXT_IMAGE_SEND_INTENT.Has(value) {
		return true
	}
	if pystr.Len(value) > 600 {
		return false
	}
	return _DIRECT_IMAGE_REFERENCE_INTENT.Has(value)
}

func _v3168_explicit_deictic_image_question(text string) bool {
	value := pystr.Strip(text)
	if value == "" || pystr.Len(value) > 40 {
		return false
	}
	return _V3168_EXPLICIT_DEICTIC_IMAGE_QUESTION.Has(value)
}

func _v3192_sticker_make_target(text string) bool {
	value := pystr.Strip(text)
	if value == "" || pystr.Len(value) > 200 {
		return false
	}
	return _V3192_STICKER_MAKE_TARGET.Has(value)
}

// _v3172_profile_request: ok=false is None, "" a plain update, else the
// self-statement to remember.
func _v3172_profile_request(text string) (string, bool) {
	value := pystr.Strip(text)
	value = pystr.Strip(_V3172_LEAD_MENTIONS.SubN("", value, 1))
	if _V3172_PROFILE_UPDATE_RE.Match(value) != nil {
		return "", true
	}
	if m := _V3172_REMEMBER_RE.Match(value); m != nil {
		return pystr.Strip(m.Named("body")), true
	}
	return "", false
}

func lstripChars(s, chars string) string { return strings.TrimLeft(s, chars) }

func _v3161_structured_own_mention_body(ev *store.Event, botWxid, text string) string {
	value := text
	own := pystr.Strip(botWxid)
	found := false
	if own != "" && ev != nil && ev.MentionedWxids != nil {
		for _, item := range ev.MentionedWxids {
			if pystr.Strip(item) == own {
				found = true
				break
			}
		}
	}
	if !found {
		return value
	}
	display := pystr.Strip(ev.BotDisplayName)
	if display == "" {
		return value
	}
	leading := lstripChars(value, _V3109_MENTION_SPACES)
	for _, sigil := range []string{"@", "＠"} {
		prefix := sigil + display
		if !strings.HasPrefix(leading, prefix) {
			continue
		}
		remainder := leading[len(prefix):]
		if remainder != "" {
			r := []rune(remainder)[0]
			if !strings.ContainsRune(_V3109_MENTION_SPACES, r) {
				continue
			}
		}
		return lstripChars(remainder, _V3109_MENTION_SPACES)
	}
	return value
}

// _v3109_personality_command_arg: ok=false is None.
func _v3109_personality_command_arg(text, botDisplayName string) (string, bool) {
	value := pystr.Strip(text)
	display := pystr.Strip(botDisplayName)
	if display != "" {
		mention := "@" + display
		if strings.HasPrefix(value, mention) {
			remainder := value[len(mention):]
			if remainder != "" && !strings.ContainsRune(_V3109_MENTION_SPACES, []rune(remainder)[0]) {
				return "", false
			}
			value = lstripChars(remainder, _V3109_MENTION_SPACES)
		}
	}
	m := _V3109_PERSONALITY_COMMAND_RE.FullMatch(value)
	if m == nil {
		return "", false
	}
	return pystr.Strip(m.Named("value")), true
}

func _adjacent_media_reference_intent(text string) bool {
	value := pystr.Strip(strings.ReplaceAll(text, "\x00", ""))
	if value == "" || pystr.Len(value) > 240 {
		return false
	}
	if imageEditFollowupIntent(value) {
		return true
	}
	return _DIRECT_IMAGE_REFERENCE_INTENT.Has(value) ||
		_VISION_CORRECTION_FOLLOWUP_INTENT.Has(value) ||
		_VISION_CONTINUATION_FOLLOWUP_INTENT.Has(value) ||
		_ADJACENT_VISUAL_SHORT_INTENT.Has(value) ||
		_ADJACENT_VISUAL_OBJECT_INTENT.Has(value)
}

func _v3211_burst_image_ask(residue string) bool {
	value := pystr.Strip(strings.ReplaceAll(residue, "\x00", ""))
	if value == "" {
		return true
	}
	if pystr.StripChars(value, "，,。！!？?~～ ") == "" {
		return true
	}
	if pystr.Len(value) > 24 {
		return _adjacent_media_reference_intent(value)
	}
	return _V3211_BURST_ASK.Has(value) || _adjacent_media_reference_intent(value)
}

func _v3100_clean_newcomer_names(values []string) []string {
	out := []string{}
	seen := pyrt.Set{}
	for _, v := range values {
		name := pystr.Strip(v)
		if name == "" || name == "你" || name == "我" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
		if len(out) >= 8 {
			break
		}
	}
	return out
}

func _v3100_newcomers_from_system_text(text string) []string {
	value := pystr.Strip(text)
	if strings.HasPrefix(value, "[系统]") {
		value = pystr.Strip(value[len("[系统]"):])
	}
	if value == "" || !strings.Contains(value, "群聊") || !strings.Contains(value, "加入") {
		return []string{}
	}
	if strings.Contains(value, "邀请你加入了群聊") || strings.Contains(value, "邀请你加入群聊") {
		return []string{}
	}
	if m := _V3100_INVITE_JOIN_RE.Search(value); m != nil {
		invitees := pystr.Strip(m.Named("invitees"))
		if strings.HasPrefix(invitees, "你") {
			return []string{}
		}
		return _v3100_clean_newcomer_names(_V3100_QUOTED_NAME_RE.FindAll(invitees))
	}
	if m := _V3100_THROUGH_JOIN_RE.Search(value); m != nil {
		return _v3100_clean_newcomer_names([]string{m.Group(1)})
	}
	if m := _V3100_DIRECT_JOIN_RE.Search(value); m != nil {
		return _v3100_clean_newcomer_names([]string{m.Group(1)})
	}
	return []string{}
}

// ImageRef is one remembered image of a sender. Path "" with HasPath false
// is Python's None.
type ImageRef struct {
	Sender  string
	Path    string
	HasPath bool
	Error   string
	LocalID int64
	Created float64
	// Emoticon marks a sticker, which v3.222 cannot open again.
	Emoticon bool
}

// PendingTrigger is a text trigger waiting for the sender's next image.
type PendingTrigger struct {
	Event   *store.Event
	Created float64
}

// FormalReplyWork is one immutable formal reply job.
type FormalReplyWork struct {
	Generation        int64
	Event             *store.Event
	ImagePath         string
	ProviderPrompt    string
	Sender            string
	HasSender         bool
	Display           string
	LegacySender      string
	GroupCfg          pyrt.GroupCfg
	ContextSnapshot   *ContextSnapshot
	QueuedAt          float64
	ImageLocalID      int64
	HasImageLocalID   bool
	MediaVisualSource string
	MediaRoute        string
	ImageIsEmoticon   bool
	VisionNote        string // added to the Vision prompt of a reopened image (v3.222)
}
