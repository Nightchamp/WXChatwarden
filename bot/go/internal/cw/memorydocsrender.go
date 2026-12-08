// Memory docs: parsing, composing, rendering and validating documents (memory_docs.py).
package cw

import (
	"strings"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

// ---------------------------------------------------------------- parse/render

// mdParsed is the {section: [bullet]} dict of parse_doc.
type mdParsed map[string][]string

func memoryDocParse(text string, sections []string) mdParsed {
	out := mdParsed{}
	for _, name := range sections {
		out[name] = []string{}
	}
	current := ""
	hasCurrent := false
	var seen []string
	for _, raw := range strings.Split(strings.ReplaceAll(text, "\r", ""), "\n") {
		line := pystr.Strip(raw)
		if line == "" {
			continue
		}
		if m := mdHeadingRe.Match(line); m != nil {
			name := pystr.StripChars(pystr.Strip(m.Group(1)), "：:")
			if _, ok := out[name]; !ok || pyrt.ContainsStr(seen, name) {
				return nil
			}
			current, hasCurrent = name, true
			seen = append(seen, name)
			continue
		}
		if !hasCurrent || !(strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") || strings.HasPrefix(line, "• ")) {
			return nil
		}
		item := pystr.Strip(pystr.From(line, 2))
		if item != "" {
			out[current] = append(out[current], item)
		}
	}
	if strings.Join(seen, "\x00") != strings.Join(sections, "\x00") || len(seen) != len(sections) {
		return nil
	}
	return out
}

func memoryDocCompose(parsed mdParsed, sections []string) string {
	var lines []string
	for _, name := range sections {
		lines = append(lines, "## "+name)
		for _, item := range parsed[name] {
			lines = append(lines, "- "+item)
		}
	}
	return strings.Join(lines, "\n")
}

func mdContentChars(parsed mdParsed) int {
	n := 0
	for _, items := range parsed {
		for _, item := range items {
			n += pystr.Len(mdStoredTagRe.Sub("", mdTagRe.Sub("", item)))
		}
	}
	return n
}

func mdCleanItem(item string) string {
	text := pystr.Strip(item)
	if text == "" || pyrt.AnyIn(text, mdForbidden) {
		return ""
	}
	if _v317_is_sensitive_text(text) {
		return ""
	}
	return text
}

func memoryDocRenderMemberForChat(doc, chatName string) string {
	parsed := memoryDocParse(doc, MD_MEMBER_SECTIONS)
	if parsed == nil {
		return ""
	}
	var lines []string
	for _, name := range MD_MEMBER_SECTIONS {
		items := parsed[name]
		if name == MD_RELATION_SECTION {
			var kept []string
			for _, item := range items {
				if m := mdStoredTagRe.Match(item); m != nil && m.Group(1) == chatName {
					kept = append(kept, mdStoredTagRe.Sub("", item))
				}
			}
			items = kept
		}
		var nonEmpty []string
		for _, i := range items {
			if i != "" {
				nonEmpty = append(nonEmpty, i)
			}
		}
		if len(nonEmpty) > 0 {
			lines = append(lines, name+"：")
			for _, i := range nonEmpty {
				lines = append(lines, "- "+i)
			}
		}
	}
	return strings.Join(lines, "\n")
}

func memoryDocRenderMemberForOwner(doc string) string {
	parsed := memoryDocParse(doc, MD_MEMBER_SECTIONS)
	if parsed == nil {
		return ""
	}
	var lines []string
	for _, name := range MD_MEMBER_SECTIONS {
		if len(parsed[name]) > 0 {
			lines = append(lines, name+"：")
			for _, item := range parsed[name] {
				lines = append(lines, "- "+mdStoredTagRe.SubFunc(func(m *pyre.Match) string { return "（" + m.Group(1) + "）" }, item))
			}
		}
	}
	return strings.Join(lines, "\n")
}

func memoryDocRenderGroup(doc string) string {
	parsed := memoryDocParse(doc, MD_GROUP_SECTIONS)
	if parsed == nil {
		return ""
	}
	var lines []string
	for _, name := range MD_GROUP_SECTIONS {
		if len(parsed[name]) > 0 {
			lines = append(lines, name+"：")
			for _, item := range parsed[name] {
				lines = append(lines, "- "+item)
			}
		}
	}
	return strings.Join(lines, "\n")
}

// memoryDocsMemberContextBlock is memory_docs.member_context_block; lookup
// errors degrade to "" exactly like the Python try/except.
func memoryDocsMemberContextBlock(wxid, chatName string) (string, error) {
	if v3214Enabled() {
		if v3214OptedOutRead(wxid) {
			return "", nil
		}
		// v3.214: render from the live items, so expired plans and
		// forgotten items drop out without waiting for a rebuild.
		if doc, ok, err := v3214MemberDocFor(wxid, chatName); err != nil || ok {
			return memoryDocRenderMemberForChat(doc, chatName), err
		}
	}
	entry, err := memoryDocGet("member", wxid)
	if err != nil || entry == nil || entry.Doc == "" {
		return "", nil
	}
	return memoryDocRenderMemberForChat(entry.Doc, chatName), nil
}

func memoryDocsGroupContextBlock(chatName string) (string, error) {
	if v3214Enabled() {
		if doc, ok, err := v3214GroupDocFor(chatName); err != nil || ok {
			return memoryDocRenderGroup(doc), err
		}
	}
	entry, err := memoryDocGet("group", chatName)
	if err != nil || entry == nil || entry.Doc == "" {
		return "", nil
	}
	return memoryDocRenderGroup(entry.Doc), nil
}

// ------------------------------------------------------------------ validation

func memoryDocMemberBudget(nGroups int) int {
	return MD_MEMBER_MAX_CHARS + MD_MEMBER_EXTRA_GROUP*pyrt.MaxI(0, nGroups-1)
}

func memoryDocValidateMember(text string, tagMap map[string]string, nGroups int) (string, error) {
	parsed := memoryDocParse(mdStripFence(text), MD_MEMBER_SECTIONS)
	if parsed == nil {
		return "", mdErr("layout")
	}
	for _, name := range MD_MEMBER_SECTIONS {
		kept := []string{}
		for _, item := range parsed[name] {
			if name == MD_RELATION_SECTION {
				chat := ""
				if m := mdTagRe.Match(item); m != nil {
					chat = tagMap["G"+m.Group(1)]
				}
				body := ""
				if chat != "" {
					body = mdCleanItem(mdTagRe.Sub("", item))
				}
				if body != "" {
					kept = append(kept, "[群:"+chat+"] "+body)
				}
			} else if body := mdCleanItem(mdTagRe.Sub("", item)); body != "" {
				kept = append(kept, body)
			}
		}
		parsed[name] = kept
	}
	if mdContentChars(parsed) > memoryDocMemberBudget(nGroups) {
		return "", mdErr("too_long")
	}
	if mdAllEmpty(parsed) {
		return "", mdErr("empty")
	}
	return memoryDocCompose(parsed, MD_MEMBER_SECTIONS), nil
}

func mdAllEmpty(parsed mdParsed) bool {
	for _, v := range parsed {
		if len(v) > 0 {
			return false
		}
	}
	return true
}

func memoryDocValidateGroup(text string) (string, error) {
	parsed := memoryDocParse(mdStripFence(text), MD_GROUP_SECTIONS)
	if parsed == nil {
		return "", mdErr("layout")
	}
	for _, name := range MD_GROUP_SECTIONS {
		kept := []string{}
		for _, i := range parsed[name] {
			if b := mdCleanItem(i); b != "" {
				kept = append(kept, b)
			}
		}
		parsed[name] = kept
	}
	if mdContentChars(parsed) > MD_GROUP_MAX_CHARS {
		return "", mdErr("too_long")
	}
	if mdAllEmpty(parsed) {
		return "", mdErr("empty")
	}
	return memoryDocCompose(parsed, MD_GROUP_SECTIONS), nil
}

func memoryDocValidateSummary(text string) string {
	value := pystr.Strip(mdSummaryTagRe.Sub("", text))
	value = mdNewlineRe.Sub(" ", value)
	if value == "" || pystr.Len(value) > MD_SUMMARY_MAX_CHARS {
		return ""
	}
	if pyrt.AnyIn(value, mdForbidden) || _v317_is_sensitive_text(value) {
		return ""
	}
	return value
}

func mdStripFence(text string) string {
	value := pystr.Strip(text)
	if strings.HasPrefix(value, "```") {
		value = mdFenceOpenRe.Sub("", value)
		value = mdFenceCloseRe.Sub("", value)
	}
	return pystr.Strip(value)
}

// ---------------------------------------------------------------------- inputs

func mdEnabledGroups() []pyrt.GroupCfg {
	groups, err := loadGroupsConfig()
	if err != nil {
		return nil
	}
	var out []pyrt.GroupCfg
	for _, g := range groups {
		if v, ok := g["enabled"]; ok && v == false {
			continue
		}
		if !pyrt.Truthy(g["name"]) {
			continue
		}
		out = append(out, g)
	}
	return out
}

func mdLine(text string) string {
	value := _v317_clean_text(text, MD_LINE_MAX_CHARS)
	if i := strings.Index(value, "↳ 回复"); i >= 0 {
		value = pystr.Strip(value[:i])
	}
	if value == "" || mdMediaOnly[value] || _v317_is_sensitive_text(value) {
		return ""
	}
	if pyrt.AnyIn(value, mdForbidden) {
		return ""
	}
	return value
}

func mdSample(rows []string, limit int) []string {
	if len(rows) <= limit {
		return rows
	}
	step := float64(len(rows)) / float64(limit)
	picked := make([]string, 0, limit)
	for i := 0; i < limit-1; i++ {
		picked = append(picked, rows[int(float64(i)*step)])
	}
	return append(picked, rows[len(rows)-1])
}

func mdStamp(ts float64) string { return localStamp(ts, "01-02 15:04") }

func mdPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func mdArgs(first []any, chats []string) []any {
	out := append([]any{}, first...)
	for _, c := range chats {
		out = append(out, c)
	}
	return out
}
