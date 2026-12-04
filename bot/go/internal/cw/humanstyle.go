// Port of bot/chatwarden/human_style.py.
package cw

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

// pyRound is Python's round() for floats: half to even.
func pyRound(x float64) int {
	return int(math.RoundToEven(x))
}

// medianInts is statistics.median.
func medianInts(values []int) float64 {
	s := append([]int(nil), values...)
	sort.Ints(s)
	n := len(s)
	if n%2 == 1 {
		return float64(s[n/2])
	}
	return float64(s[n/2-1]+s[n/2]) / 2
}

func beforeQuoteReply(text string) string {
	return pystr.Strip(strings.SplitN(text, "↳ 回复", 2)[0])
}

func _wechat_human_feel_context(context string, recentBotTexts []string, haveRecent bool) string {
	messages := _wechat_context_messages(context)
	var humanLengths []int
	var botTexts []string
	for _, m := range messages {
		current := beforeQuoteReply(m.text)
		if current == "" {
			continue
		}
		if m.label == "机器人" {
			botTexts = append(botTexts, current)
			continue
		}
		humanLengths = append(humanLengths, pystr.Len(current))
	}
	var voice string
	if len(humanLengths) > 0 {
		medianChars := pyrt.MaxI(1, pyRound(medianInts(humanLengths)))
		short := 0
		for _, l := range humanLengths {
			if l <= 20 {
				short++
			}
		}
		shortRatio := pyRound(100 * float64(short) / float64(len(humanLengths)))
		voice = "[群聊语体指纹]\n" +
			fmt.Sprintf("最近真人消息样本 %d 条，中位长度约 %d 字，", len(humanLengths), medianChars) +
			fmt.Sprintf("其中约 %d%% 不超过 20 字。", shortRatio) +
			"普通接梗、情绪回应、轻问答优先贴近这种短而不完整的群聊节奏；" +
			"这不是硬字数上限，事实、技术、搜索、调查或安全问题仍以必要信息优先。"
	} else {
		voice = "[群聊语体指纹]\n" +
			"当前没有足够真人样本可量化；普通接梗、情绪回应、轻问答仍优先一两句短回复，" +
			"信息型任务按需要展开。"
	}
	var recent []string
	if !haveRecent {
		recent = lastN(botTexts, 6)
	} else {
		var cleaned []string
		for _, t := range recentBotTexts {
			current := beforeQuoteReply(t)
			if current != "" && !strings.HasPrefix(current, "[") {
				cleaned = append(cleaned, current)
			}
		}
		recent = lastN(cleaned, 6)
	}
	recentBot := strings.Join(recent, "\n")
	var cooled []string
	for _, p := range _CW_HUMAN_FEEL_COOLDOWN_PATTERNS {
		if p.Re.Has(recentBot) {
			cooled = append(cooled, p.Name)
		}
	}
	cooldown := ""
	if len(cooled) > 0 {
		cooldown = "[近期表达冷却]\n" +
			"最近机器人已经用过：" + strings.Join(cooled, "、") +
			"。本轮优先换一种更普通的自然说法；这是短期去重复，不是永久禁词。"
	}
	var structureCooled []string
	for _, p := range _CW_HUMAN_FEEL_STRUCTURE_PATTERNS {
		hits := 0
		for _, t := range recent {
			if p.Re.Has(t) {
				hits++
			}
		}
		if hits >= 2 {
			structureCooled = append(structureCooled, p.Name)
		}
	}
	structureCooldown := ""
	if len(structureCooled) > 0 {
		structureCooldown = "[近期句式冷却]\n" +
			"最近机器人连续回复里已经重复了这些表达骨架：" + strings.Join(structureCooled, "、") +
			"。本轮不要换名词继续套同一骨架，也不要为了维持人格强行再造一个同类比喻或反问收尾；" +
			"普通聊天优先改成直白陈述、短应答、自然省略或一句普通话就停。" +
			"如果当前是事实、技术、搜索、调查或安全任务，只换表达骨架，不减少必要信息、证据或结构。" +
			"这里冷却的是近期句式，不是永久禁词。"
	}
	return joinNonEmpty("\n\n", voice, cooldown, structureCooldown, _CW_HUMAN_FEEL_EXAMPLES)
}

func lastN(items []string, n int) []string {
	if len(items) > n {
		return items[len(items)-n:]
	}
	return items
}

func joinNonEmpty(sep string, parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}

func _wechat_human_feel_turn_block(question string) string {
	current := beforeQuoteReply(question)
	if current == "" || pystr.Len(current) > 18 {
		return ""
	}
	if _CW_HUMAN_FEEL_INFO_REQUEST_RE.Has(current) {
		return ""
	}
	if !_CW_HUMAN_FEEL_MICRO_TURN_RE.Has(current) {
		return ""
	}
	return "[本轮短接话]\n" +
		"当前更像群友间的短接话/情绪回应，不是信息任务。优先用 5-15 字顺着接一句就结束；" +
		"不要新开比喻、段子、建议或反问，也不用主动展示完整人格。只有上下文真的需要时才多说。"
}

var paragraphSplitRe = pyre.MustCompile(`\n\s*\n+`)

func _log_wechat_human_style(chatName, content string) {
	text := pystr.Strip(content)
	if text == "" || pystr.HasAnyPrefix(text, AGENT_REACH_MARKER, VISION_AGENT_REACH_MARKER, IMAGE_GEN_MARKER) {
		return
	}
	paragraphs := 0
	for _, part := range paragraphSplitRe.Split(text) {
		if pystr.Strip(part) != "" {
			paragraphs++
		}
	}
	var cooled []string
	for _, p := range _CW_HUMAN_FEEL_COOLDOWN_PATTERNS {
		if p.Re.Has(text) {
			cooled = append(cooled, p.Name)
		}
	}
	catch := "none"
	if len(cooled) > 0 {
		catch = strings.Join(cooled, ",")
	}
	pyrt.Log("[v3.65-human-style] " +
		"group=" + pyrt.Repr(chatName) + fmt.Sprintf(" chars=%d ", pystr.Len(text)) +
		fmt.Sprintf("paragraphs=%d newlines=%d ", paragraphs, strings.Count(text, "\n")) +
		"catchphrases=" + catch)
}

type contextMessage struct {
	label string
	text  string
}

var contextLineRe = pyre.MustCompile(`^\[([^\]]+)\]\s*(.*)$`)

// _wechat_context_messages is core._wechat_context_messages.
func _wechat_context_messages(context string) []contextMessage {
	var messages []contextMessage
	label := ""
	haveLabel := false
	var parts []string
	flush := func() {
		if !haveLabel {
			return
		}
		text := pystr.Strip(strings.Join(parts, "\n"))
		if text != "" {
			messages = append(messages, contextMessage{label, text})
		}
	}
	for _, raw := range pystr.SplitLines(context) {
		if m := contextLineRe.Match(raw); m != nil {
			flush()
			label = pystr.Strip(m.Group(1))
			haveLabel = true
			parts = []string{pystr.Strip(m.Group(2))}
			continue
		}
		if haveLabel {
			parts = append(parts, pystr.Strip(raw))
		}
	}
	flush()
	return messages
}
