// Owner settings: command tokens, switches, durations and fuzzy name matching (owner_settings.py).
package cw

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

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
func osFlag(cfg pyrt.GroupCfg, key string) bool {
	v, ok := cfg[key]
	if !ok {
		return true
	}
	if b, ok := v.(bool); ok {
		return b
	}
	switch strings.ToLower(pystr.Strip(pyrt.PyStr(v))) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

func osIsGroupToken(token string) bool { return osGroupTokenRe.FullMatch(token) != nil }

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
		if v3217PersonaStructured(args) {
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
	case v3224Command:
		return v3224Structured(args)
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
		if v3217PersonaReadOnly(args) {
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
	case v3224Command:
		return len(args) == 0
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

// osIdentity is the {name, chat_username} pair a pending action is bound to.
type osIdentity struct{ Name, ChatUsername string }

func osIdentityOf(cfg pyrt.GroupCfg) osIdentity {
	return osIdentity{pyrt.CfgString(cfg, "name"), pyStrOr(cfg["chat_username"])}
}

// pyStrOr is str(value or "").
func pyStrOr(v any) string {
	if !pyrt.Truthy(v) {
		return ""
	}
	return pyrt.PyStr(v)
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
