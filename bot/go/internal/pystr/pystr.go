// Package pystr holds string helpers with Python 3 str semantics.
//
// The bot was first written in Python and its prompts, limits and parsing
// rules count characters as Python does: in code points, with Python's
// definition of whitespace. These helpers keep the Go port byte-for-byte
// compatible with that behaviour.
package pystr

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
)

// IsSpace reports whether r is whitespace for Python's str.isspace,
// str.split() and str.strip().
func IsSpace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r', 0x1c, 0x1d, 0x1e, 0x1f, 0x85:
		return true
	}
	if r < 0x80 {
		return false
	}
	return unicode.Is(unicode.White_Space, r) && r != 0x200b ||
		unicode.In(r, unicode.Zs, unicode.Zl, unicode.Zp)
}

// Strip removes leading and trailing whitespace like str.strip().
func Strip(s string) string { return strings.TrimFunc(s, IsSpace) }

// LStrip is str.lstrip().
func LStrip(s string) string { return strings.TrimLeftFunc(s, IsSpace) }

// RStrip is str.rstrip().
func RStrip(s string) string { return strings.TrimRightFunc(s, IsSpace) }

// StripChars is str.strip(chars).
func StripChars(s, chars string) string { return strings.Trim(s, chars) }

// Split is str.split() with no arguments.
func Split(s string) []string { return strings.FieldsFunc(s, IsSpace) }

// JoinSplit is " ".join(s.split()).
func JoinSplit(s string) string { return strings.Join(Split(s), " ") }

// Len is len(s) for a Python str: the number of code points.
func Len(s string) int { return utf8.RuneCountInString(s) }

// Slice is s[start:end] with Python's clamping and negative indexes.
func Slice(s string, start, end int) string {
	n := Len(s)
	start = clamp(start, n)
	end = clamp(end, n)
	if start >= end {
		return ""
	}
	if n == len(s) {
		return s[start:end]
	}
	i, a, b := 0, -1, len(s)
	for off := range s {
		if i == start {
			a = off
		}
		if i == end {
			b = off
			break
		}
		i++
	}
	if a < 0 {
		return ""
	}
	return s[a:b]
}

// Head is s[:n].
func Head(s string, n int) string { return Slice(s, 0, n) }

// Tail is s[-n:] for n > 0.
func Tail(s string, n int) string {
	if n <= 0 {
		return ""
	}
	return Slice(s, -n, Len(s))
}

// From is s[start:].
func From(s string, start int) string { return Slice(s, start, Len(s)) }

func clamp(i, n int) int {
	if i < 0 {
		i += n
		if i < 0 {
			i = 0
		}
	}
	if i > n {
		i = n
	}
	return i
}

// Clip returns s cut to limit code points, ending in suffix when cut. The
// result is s[:limit-len(suffix)] + suffix, as most Python call sites do.
func Clip(s string, limit int, suffix string) string {
	if Len(s) <= limit {
		return s
	}
	keep := limit - Len(suffix)
	if keep < 0 {
		keep = 0
	}
	return Head(s, keep) + suffix
}

var folder = cases.Fold()

// Casefold is str.casefold().
func Casefold(s string) string { return folder.String(s) }

// Lower is str.lower().
func Lower(s string) string { return strings.ToLower(s) }

// Upper is str.upper().
func Upper(s string) string { return strings.ToUpper(s) }

// IsDigit is str.isdigit() for a non-empty string: Unicode decimal digits
// (Nd) plus the Numeric_Type=Digit characters (superscripts, circled
// digits, ...). Fractions and other numerics such as "½" are not digits.
func IsDigit(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) && !unicode.Is(numericTypeDigit, r) {
			return false
		}
	}
	return true
}

var numericTypeDigit = &unicode.RangeTable{
	R16: []unicode.Range16{
		{0x00B2, 0x00B3, 1}, {0x00B9, 0x00B9, 1}, {0x1369, 0x1371, 1}, {0x19DA, 0x19DA, 1},
		{0x2070, 0x2070, 1}, {0x2074, 0x2079, 1}, {0x2080, 0x2089, 1}, {0x2460, 0x2468, 1},
		{0x2474, 0x247C, 1}, {0x2488, 0x2490, 1}, {0x24EA, 0x24EA, 1}, {0x24F5, 0x24FD, 1},
		{0x24FF, 0x24FF, 1}, {0x2776, 0x277E, 1}, {0x2780, 0x2788, 1}, {0x278A, 0x2792, 1},
	},
	R32: []unicode.Range32{
		{0x10A40, 0x10A43, 1}, {0x10E60, 0x10E68, 1}, {0x11052, 0x1105A, 1}, {0x1F100, 0x1F10A, 1},
	},
}

// decimalValue is unicodedata.decimal(r) for an Nd rune: Nd digits come in
// runs of ten starting at zero, so the value is the run offset mod 10.
func decimalValue(r rune) int {
	n := 0
	for p := r - 1; p >= 0 && unicode.IsDigit(p); p-- {
		n++
	}
	return n % 10
}

// IsASCIIDigits reports a non-empty run of 0-9.
func IsASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// Atoi is int(str(value).strip()) for decimal text, including non-ASCII
// Unicode decimal digits as Python accepts them ("４０" is 40); ok is false
// when Python would raise ValueError.
func Atoi(s string) (int, bool) {
	s = Strip(s)
	neg := false
	if s != "" && (s[0] == '+' || s[0] == '-') {
		neg = s[0] == '-'
		s = s[1:]
	}
	if s == "" {
		return 0, false
	}
	var b strings.Builder
	prevUnderscore := true
	for _, r := range s {
		switch {
		case r == '_':
			if prevUnderscore {
				return 0, false
			}
			prevUnderscore = true
			continue
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case unicode.IsDigit(r):
			b.WriteByte(byte('0' + decimalValue(r)))
		default:
			return 0, false
		}
		prevUnderscore = false
	}
	if prevUnderscore {
		return 0, false
	}
	n, err := strconv.ParseInt(b.String(), 10, 64)
	if err != nil {
		return 0, false
	}
	if neg {
		n = -n
	}
	return int(n), true
}

// AtoiDefault returns Atoi(s) or def.
func AtoiDefault(s string, def int) int {
	if n, ok := Atoi(s); ok {
		return n
	}
	return def
}

// Atof is float(str(value).strip()).
func Atof(s string) (float64, bool) {
	s = Strip(s)
	if s == "" {
		return 0, false
	}
	switch Lower(s) {
	case "inf", "+inf", "infinity", "+infinity", "-inf", "-infinity", "nan", "+nan", "-nan":
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil
	}
	f, err := strconv.ParseFloat(strings.ReplaceAll(s, "_", ""), 64)
	return f, err == nil
}

// Truthy is the common bool(str(value).strip().lower() not in {...}) test
// used by environment switches: it returns false for the given off words.
func Truthy(value string, off ...string) bool {
	v := Lower(Strip(value))
	if len(off) == 0 {
		off = []string{"0", "false", "no", "off"}
	}
	for _, o := range off {
		if v == o {
			return false
		}
	}
	return true
}

// InSet reports whether value is one of the given words.
func InSet(value string, words ...string) bool {
	for _, w := range words {
		if value == w {
			return true
		}
	}
	return false
}

// Repr renders s the way Python's repr() renders a str, for log lines.
func Repr(s string) string {
	quote := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, "\"") {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for _, r := range s {
		switch {
		case r == rune(quote) || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			b.WriteString(`\x`)
			b.WriteString(hex2(int(r)))
		case r >= 0x80 && !isPrintable(r):
			switch {
			case r <= 0xff:
				b.WriteString(`\x` + hex2(int(r)))
			case r <= 0xffff:
				b.WriteString(`\u` + hexN(int(r), 4))
			default:
				b.WriteString(`\U` + hexN(int(r), 8))
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(quote)
	return b.String()
}

func isPrintable(r rune) bool {
	if r == ' ' {
		return true
	}
	if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Cs, unicode.Co, unicode.Cn, unicode.Zl, unicode.Zp, unicode.Zs) {
		return false
	}
	return unicode.IsPrint(r) || unicode.IsGraphic(r)
}

func hex2(n int) string { return hexN(n, 2) }

func hexN(n, width int) string {
	s := strconv.FormatInt(int64(n), 16)
	for len(s) < width {
		s = "0" + s
	}
	return s
}

// ReplaceN is str.replace(old, new, count) for count >= 0, or all when -1.
func ReplaceN(s, old, new string, count int) string { return strings.Replace(s, old, new, count) }

// SplitN is str.split(sep, maxsplit).
func SplitN(s, sep string, maxsplit int) []string {
	if maxsplit < 0 {
		return strings.Split(s, sep)
	}
	return strings.SplitN(s, sep, maxsplit+1)
}

// RSplitN is str.rsplit(sep, maxsplit).
func RSplitN(s, sep string, maxsplit int) []string {
	if maxsplit < 0 {
		return strings.Split(s, sep)
	}
	var parts []string
	for maxsplit > 0 {
		i := strings.LastIndex(s, sep)
		if i < 0 {
			break
		}
		parts = append([]string{s[i+len(sep):]}, parts...)
		s = s[:i]
		maxsplit--
	}
	return append([]string{s}, parts...)
}

// Partition is str.partition(sep).
func Partition(s, sep string) (string, string, string) {
	i := strings.Index(s, sep)
	if i < 0 {
		return s, "", ""
	}
	return s[:i], sep, s[i+len(sep):]
}

// SplitLines is str.splitlines().
func SplitLines(s string) []string {
	var out []string
	start := 0
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		switch rs[i] {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			out = append(out, string(rs[start:i]))
			start = i + 1
		case '\r':
			out = append(out, string(rs[start:i]))
			if i+1 < len(rs) && rs[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	if start < len(rs) {
		out = append(out, string(rs[start:]))
	}
	return out
}

// ZFill is str(n).zfill(width) for non-negative n.
func ZFill(n, width int) string {
	s := strconv.Itoa(n)
	for len(s) < width {
		s = "0" + s
	}
	return s
}

// Title-less helpers used by prompt builders.

// ContainsAny reports whether s contains any of the given substrings.
func ContainsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// HasAnyPrefix reports whether s starts with any of the given prefixes.
func HasAnyPrefix(s string, prefixes ...string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// HasAnySuffix reports whether s ends with any of the given suffixes.
func HasAnySuffix(s string, suffixes ...string) bool {
	for _, p := range suffixes {
		if strings.HasSuffix(s, p) {
			return true
		}
	}
	return false
}

// Ord returns the first code point of s, or -1.
func Ord(s string) rune {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return -1
	}
	return r
}

// Count is str.count(sub).
func Count(s, sub string) int {
	if sub == "" {
		return Len(s) + 1
	}
	return strings.Count(s, sub)
}

// Find is str.find(sub) in code points.
func Find(s, sub string) int {
	i := strings.Index(s, sub)
	if i < 0 {
		return -1
	}
	return utf8.RuneCountInString(s[:i])
}

// RFind is str.rfind(sub) in code points.
func RFind(s, sub string) int {
	i := strings.LastIndex(s, sub)
	if i < 0 {
		return -1
	}
	return utf8.RuneCountInString(s[:i])
}

// ValidUTF8 replaces invalid bytes the way bytes.decode("utf-8",
// errors="replace") does: one U+FFFD per maximal invalid subpart, so a
// truncated multi-byte sequence becomes a single replacement character.
func ValidUTF8(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r == utf8.RuneError && size <= 1 {
			sb.WriteRune(utf8.RuneError)
			b = b[invalidPrefixLen(b):]
			continue
		}
		sb.Write(b[:size])
		b = b[size:]
	}
	return sb.String()
}

// invalidPrefixLen is the length of the maximal subpart of an ill-formed
// sequence at the start of b (Unicode 3.9, as CPython implements it): the
// lead byte plus the continuation bytes that were still valid for it.
func invalidPrefixLen(b []byte) int {
	need, lo, hi := 0, byte(0x80), byte(0xBF)
	switch c := b[0]; {
	case c >= 0xC2 && c <= 0xDF:
		need = 1
	case c == 0xE0:
		need, lo = 2, 0xA0
	case c == 0xED:
		need, hi = 2, 0x9F
	case c >= 0xE1 && c <= 0xEF:
		need = 2
	case c == 0xF0:
		need, lo = 3, 0x90
	case c == 0xF4:
		need, hi = 3, 0x8F
	case c >= 0xF1 && c <= 0xF3:
		need = 3
	default:
		return 1
	}
	n := 1
	for n <= need && n < len(b) {
		c := b[n]
		if c < lo || c > hi {
			break
		}
		lo, hi = 0x80, 0xBF
		n++
	}
	return n
}
