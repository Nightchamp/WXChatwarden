// Image generation how-to hint for replies that cannot make images.
package cw

import (
	"strings"

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

// _IMAGE_GEN_HOWTO_HINT is added to a text or Vision reply prompt when the
// turn cannot start image generation but the message looks like a request
// for one. The model decides whether the member really wants an image; if
// so it says how to ask, instead of describing internal routing.
var _IMAGE_GEN_HOWTO_HINT = `[生图用法提示规则]
本轮回复无法生成或修改图片。如果当前用户其实是想让你生成新图片、照某张图再做一张，或修改一张图片：不要假装已经生成或正在生成，也不要提“通道”“路由”“触发”“标记”等内部机制；用一两句自然的话直接告诉对方怎么发——发送「生成图片：想要的画面」来生成新图；要在某张图上修改或照着它再做，就引用那张图再发「生成图片：具体要求」。可以在提示之后简短接一句当前话题。
如果用户并不是要图片（只是在讨论、评价或询问图片内容），忽略本规则，正常回复。上文要求严格输出调查交接等内部格式时，以那条规则为准，不附加本提示。`

// imageGenRouteNoticeText replaces a generation marker that a text or
// Vision reply returned on a route that cannot start generation.
const imageGenRouteNoticeText = "想生图的话，直接发「生成图片：想要的画面」；要改某张图，就引用那张图再发「生成图片：具体要求」。"

func imageGenRouteNotice() string {
	if !imageGenEnabled() {
		return "生图功能现在暂时关闭，其他功能正常。"
	}
	return imageGenRouteNoticeText
}

var (
	// A WeChat mention ends with U+2005; a typed one may end with a space.
	imageRequestMentionsRe = pyre.MustCompile(`^(?:[@＠](?:[^ \n@＠]{1,40} |\S+)[\s   ]*)+`)
	imageRequestLeadRe     = pyre.MustCompile(`^(?:请|帮我|给我)?\s*(?:再\s*)?(?:生成|画|绘制)\s*[，,:：]`)
	imageRequestVerbRe     = pyre.MustCompile(`(?:生成|画|绘制|做|改|修)\s*(?:一\s*)?[张幅个份版]?[^。！？!?\n，,]{0,6}(?:图|图片|照片|头像|海报|壁纸|插画|表情包)`)
	imageRequestNounRe     = pyre.MustCompile(`(?:图|图片|照片|头像|海报|壁纸)[^。！？!?\n，,]{0,6}(?:改成|改为|改一下|[Pp][掉成走上]|重画|重做|换成|加上|去掉)`)
	imageRequestWordRe     = pyre.MustCompile(`(?:生图|出图|改图|[Pp]图|修图)`)
)

// imageRequestLike reports whether the current message may ask for a new or
// edited image. Only the member's own words count: leading mentions and a
// quoted preview are dropped. It only decides whether the how-to hint is
// offered; the model judges.
func imageRequestLike(text string) bool {
	value := strings.ReplaceAll(text, "\x00", "")
	if i := strings.Index(value, "↳ 回复"); i >= 0 {
		value = value[:i]
	}
	value = pystr.Strip(imageRequestMentionsRe.Sub("", pystr.Strip(value)))
	if value == "" {
		return false
	}
	return imageRequestLeadRe.Has(value) || imageRequestVerbRe.Has(value) ||
		imageRequestNounRe.Has(value) || imageRequestWordRe.Has(value)
}

// imageGenHowToHint returns the hint for a turn that cannot generate images,
// or "" when image generation is off or the text does not look like a
// request for an image.
func imageGenHowToHint(text string) string {
	if !imageGenEnabled() || !imageRequestLike(text) {
		return ""
	}
	return _IMAGE_GEN_HOWTO_HINT
}
