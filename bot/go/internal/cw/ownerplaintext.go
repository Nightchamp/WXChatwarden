// Owner task reports as WeChat plain text (v3.219, Go only; off unless
// CW_V3219_OWNER_PLAINTEXT is on).
//
// WeChat shows Markdown literally, so a finished or stopped owner task's
// answer (and the progress kept from a stopped one) loses its Markdown
// syntax before it is sent: headings, bold, strikethrough, inline code
// marks, quote marks, rules and fence lines are removed, bullets become
// "• ", links keep their address and table rows become " / "-separated
// cells. Lines inside a code fence are kept exactly, and inline code is
// never reformatted. With the setting off reports are byte-identical.

package cw

import (
	"regexp"
	"strconv"
	"strings"

	"wxchatwarden/bot/internal/pyrt"
	"wxchatwarden/bot/internal/pystr"
)

func v3219OwnerPlainTextEnabled() bool { return pyrt.EnvOn("CW_V3219_OWNER_PLAINTEXT", "0") }

var (
	// A fence may sit after quote marks or a list marker ("- ```yaml").
	opFenceRe    = regexp.MustCompile("^[ \t]*((?:>[ \t]?)*)(?:[-*+][ \t]+|\\d+[.)][ \t]+)?(`{3,}|~{3,})(.*)$")
	opQuoteOneRe = regexp.MustCompile(`^[ \t]*>[ \t]?`)
	opRuleRe     = regexp.MustCompile(`^ {0,3}([-*_])(\s*[-*_]){2,}\s*$`)
	opTableSepRe = regexp.MustCompile(`^\s*\|?\s*:?-{3,}:?\s*(\|\s*:?-{3,}:?\s*)*\|?\s*$`)
	opHeadingRe  = regexp.MustCompile(`^ {0,3}#{1,6}\s+(.*?)(\s+#+)?\s*$`)
	opQuoteRe    = regexp.MustCompile(`^\s*>\s?`)
	opBulletRe   = regexp.MustCompile(`^(\s*)[-*+]\s+`)
	// A link target may hold one level of balanced parentheses.
	opLinkRe     = regexp.MustCompile(`(!?)\[([^\]\n]*)\]\(((?:[^()\s]|\([^()\s]*\))+)\)`)
	opAutoLinkRe = regexp.MustCompile(`<(https?://[^>\s]+)>`)
	// Bold needs a non-word, non-"*" character (or the line edge) on both
	// sides and cannot start or end with a space or "/", so 2**10 and
	// src/**/x/** stay as written.
	opBoldRe   = regexp.MustCompile(`(^|[^\w*])\*\*([^\s*/](?:[^\n]*?[^\s*/])?)\*\*($|[^\w*])`)
	opStrikeRe = regexp.MustCompile(`(^|[^\w~])~~([^\s~](?:[^\n~]*?[^\s~])?)~~($|[^\w~])`)
	opCodeRe   = regexp.MustCompile("`+")
)

func opLinkText(text, url string) string {
	text = strings.TrimSpace(text)
	if text == "" || text == url {
		return url
	}
	return text + "（" + url + "）"
}

// opReplaceAll repeats a three-group (left, body, right) replacement so
// adjacent matches that share an edge character are all handled.
func opReplaceAll(re *regexp.Regexp, s string) string {
	for i := 0; i < 8; i++ {
		next := re.ReplaceAllString(s, "$1$2$3")
		if next == s {
			break
		}
		s = next
	}
	return s
}

func opProse(s string) string {
	s = opLinkRe.ReplaceAllStringFunc(s, func(m string) string {
		g := opLinkRe.FindStringSubmatch(m)
		return opLinkText(g[2], g[3])
	})
	s = opAutoLinkRe.ReplaceAllString(s, "$1")
	s = opReplaceAll(opBoldRe, s)
	return opReplaceAll(opStrikeRe, s)
}

// opCodeSpans returns the [start, end) byte ranges of the inline code
// spans in line, backticks included.
func opCodeSpans(line string) [][2]int {
	var spans [][2]int
	for pos := 0; pos < len(line); {
		loc := opCodeRe.FindStringIndex(line[pos:])
		if loc == nil {
			break
		}
		open, after := pos+loc[0], pos+loc[1]
		n := after - open
		// The closing run must be exactly as long as the opening one.
		closeEnd := -1
		for _, c := range opCodeRe.FindAllStringIndex(line[after:], -1) {
			if c[1]-c[0] == n {
				closeEnd = after + c[1]
				break
			}
		}
		if closeEnd < 0 {
			pos = after
			continue
		}
		spans = append(spans, [2]int{open, closeEnd})
		pos = closeEnd
	}
	return spans
}

const opMaskOpen, opMaskClose = "", ""

var opMaskRe = regexp.MustCompile(opMaskOpen + `(\d+)` + opMaskClose)

// opInline converts prose but leaves inline code spans untouched apart
// from dropping their backticks. Code spans are masked while the prose
// rules run, so bold around a command (**运行 `x` 确认**) still goes.
func opInline(line string) string {
	spans := opCodeSpans(line)
	if len(spans) == 0 {
		return opProse(line)
	}
	var b strings.Builder
	codes := make([]string, len(spans))
	last := 0
	for i, sp := range spans {
		b.WriteString(line[last:sp[0]])
		raw := line[sp[0]:sp[1]]
		n := len(raw) - len(strings.TrimLeft(raw, "`"))
		code := raw[n : len(raw)-n]
		if n > 1 {
			code = strings.TrimSpace(code)
		}
		codes[i] = code
		b.WriteString(opMaskOpen + strconv.Itoa(i) + opMaskClose)
		last = sp[1]
	}
	b.WriteString(line[last:])
	return opMaskRe.ReplaceAllStringFunc(opProse(b.String()), func(m string) string {
		i, _ := strconv.Atoi(m[len(opMaskOpen) : len(m)-len(opMaskClose)])
		return codes[i]
	})
}

// opTableRow splits a table row on "|" outside inline code (an escaped
// "\|" is a literal pipe) and joins the converted cells with " / ".
func opTableRow(line string) string {
	t := strings.TrimSpace(line)
	spans := opCodeSpans(t)
	inCode := func(i int) bool {
		for _, sp := range spans {
			if i >= sp[0] && i < sp[1] {
				return true
			}
		}
		return false
	}
	var cells []string
	var cell strings.Builder
	for i := 0; i < len(t); i++ {
		switch {
		case t[i] == '\\' && i+1 < len(t) && t[i+1] == '|':
			cell.WriteByte('|')
			i++
		case t[i] == '|' && !inCode(i):
			cells = append(cells, cell.String())
			cell.Reset()
		default:
			cell.WriteByte(t[i])
		}
	}
	cells = append(cells, cell.String())
	if strings.HasPrefix(t, "|") {
		cells = cells[1:]
	}
	if len(cells) > 0 && strings.HasSuffix(t, "|") && !strings.HasSuffix(t, `\|`) {
		cells = cells[:len(cells)-1]
	}
	for i, c := range cells {
		cells[i] = opInline(strings.TrimSpace(c))
	}
	return strings.Join(cells, " / ")
}

// ownerPlainText turns a Markdown owner-task report into WeChat plain text.
func ownerPlainText(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	fence := ""      // the opening fence run while inside a code block
	fenceCol := 0    // byte column of the opening fence run
	quoteLevels := 0 // quote marks before the opening fence
	inTable := false
	prevRaw, prevIdx := "", -1 // last prose line, for a table header
	blanks := 0
	emit := func(s string, verbatim bool) {
		if !verbatim && strings.TrimSpace(s) == "" {
			blanks++
			if blanks > 1 {
				return
			}
		} else {
			blanks = 0
		}
		out = append(out, s)
	}
	for _, line := range lines {
		if fence != "" {
			// A closing fence may not be indented deeper than the opening
			// one, so a fence inside the code (e.g. a Markdown example in a
			// YAML block) does not end it.
			if m := opFenceRe.FindStringSubmatchIndex(line); m != nil && line[m[4]] == fence[0] &&
				m[5]-m[4] >= len(fence) && m[4] <= fenceCol && strings.TrimSpace(line[m[6]:m[7]]) == "" {
				fence = ""
				continue
			}
			// Drop exactly the quote levels the fence was opened in.
			for i := 0; i < quoteLevels; i++ {
				if loc := opQuoteOneRe.FindStringIndex(line); loc != nil {
					line = line[loc[1]:]
				}
			}
			emit(line, true)
			continue
		}
		if m := opFenceRe.FindStringSubmatchIndex(line); m != nil &&
			!(line[m[4]] == '`' && strings.Contains(line[m[6]:m[7]], "`")) {
			fence = line[m[4]:m[5]]
			fenceCol = m[4]
			quoteLevels = strings.Count(line[m[2]:m[3]], ">")
			inTable = false
			continue
		}
		if strings.Contains(line, "|") && opTableSepRe.MatchString(line) {
			// The header row was emitted as prose; redo it as a table row.
			if !inTable && prevIdx >= 0 && prevIdx == len(out)-1 && strings.Contains(prevRaw, "|") {
				out[prevIdx] = opTableRow(prevRaw)
			}
			inTable = true
			continue
		}
		if opRuleRe.MatchString(line) || opTableSepRe.MatchString(line) {
			inTable = false
			continue
		}
		if t := strings.TrimSpace(line); inTable && strings.Contains(t, "|") ||
			len(t) > 1 && strings.HasPrefix(t, "|") && strings.HasSuffix(t, "|") {
			emit(opTableRow(line), false)
			continue
		}
		inTable = false
		if m := opHeadingRe.FindStringSubmatch(line); m != nil {
			emit(opInline(m[1]), false)
			continue
		}
		raw := line
		line = opQuoteRe.ReplaceAllString(line, "")
		line = opBulletRe.ReplaceAllString(line, "$1• ")
		n := len(out)
		emit(opInline(line), false)
		prevRaw, prevIdx = raw, -1
		if len(out) > n {
			prevIdx = n
		}
	}
	return strings.Join(out, "\n")
}

// ojPartialTail is the last 1500 characters of a failed task's progress.
// With the setting off it is exactly the old pystr.Strip + Tail. With it on,
// only blank lines and trailing space are trimmed, so the first line of a
// code excerpt keeps its indentation.
func ojPartialTail(partial string) string {
	if !v3219OwnerPlainTextEnabled() {
		return pystr.Tail(pystr.Strip(partial), 1500)
	}
	text := strings.TrimRight(ownerReportText(partial), " \t\r\n")
	for {
		nl := strings.IndexByte(text, '\n')
		if nl < 0 || strings.TrimSpace(text[:nl]) != "" {
			break
		}
		text = text[nl+1:]
	}
	return pystr.Tail(text, 1500)
}

// ownerReportText applies ownerPlainText when the setting is on. The
// conversion must not create text the protocol-field check would have
// refused (e.g. a backticked key followed by a colon); then, or when
// nothing would be left, the text is sent as it came.
func ownerReportText(text string) string {
	if !v3219OwnerPlainTextEnabled() {
		return text
	}
	plain := ownerPlainText(text)
	if pystr.Strip(plain) == "" || _INTERNAL_PROTOCOL_FIELD_RE.Has(plain) {
		return text
	}
	return plain
}
