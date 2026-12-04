// Package pyre wraps regexp2 with the subset of Python's re API the bot
// uses. Patterns are written exactly as in the Python source; the few
// syntax differences (named groups, \Z, \U escapes) are translated here.
// Group numbers follow Python's left-to-right order and positions are
// code-point offsets like Python's.
package pyre

import (
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/dlclark/regexp2"
)

// Flags mirror Python's re flags.
const (
	I = 1 << iota // re.IGNORECASE
	M             // re.MULTILINE
	S             // re.DOTALL
	X             // re.VERBOSE
)

// Regexp is a compiled Python-style pattern.
type Regexp struct {
	re      *regexp2.Regexp
	Pattern string
	opts    regexp2.RegexOptions
	dotnet  string
	names   map[string]int
}

const matchTimeout = 2 * time.Second

// MustCompile compiles a Python pattern or panics.
func MustCompile(pattern string, flags ...int) *Regexp {
	re, err := Compile(pattern, flags...)
	if err != nil {
		panic("pyre: " + err.Error() + ": " + pattern)
	}
	return re
}

// Compile compiles a Python pattern.
func Compile(pattern string, flags ...int) (*Regexp, error) {
	f := 0
	for _, v := range flags {
		f |= v
	}
	opts := regexp2.None
	if f&I != 0 {
		opts |= regexp2.IgnoreCase
	}
	if f&M != 0 {
		opts |= regexp2.Multiline
	}
	if f&S != 0 {
		opts |= regexp2.Singleline
	}
	if f&X != 0 {
		opts |= regexp2.IgnorePatternWhitespace
	}
	dotnet, names, global := translate(pattern, f&I != 0, f&X != 0)
	if strings.ContainsRune(global, 'x') && f&X == 0 {
		// Like sre_parse, a global (?x) restarts parsing in verbose mode,
		// where a "#" comment may hide what looked like flags.
		_, _, global = translate(pattern, f&I != 0, true)
		global += "x"
	}
	if strings.ContainsAny(global, "imsx") {
		// A global flag group anywhere applies to the whole pattern in
		// Python, so it is set for the engine too.
		for _, c := range global {
			switch c {
			case 'i':
				f, opts = f|I, opts|regexp2.IgnoreCase
			case 'm':
				opts |= regexp2.Multiline
			case 's':
				opts |= regexp2.Singleline
			case 'x':
				f, opts = f|X, opts|regexp2.IgnorePatternWhitespace
			}
		}
		dotnet, names, _ = translate(pattern, f&I != 0, f&X != 0)
	}
	re, err := regexp2.Compile(dotnet, opts)
	if err != nil {
		return nil, err
	}
	re.MatchTimeout = matchTimeout
	return &Regexp{re: re, Pattern: pattern, opts: opts, dotnet: dotnet, names: names}, nil
}

const backslash = '\\'

// translate rewrites Python-only syntax to .NET syntax. Named groups become
// plain groups so group numbers stay in Python's left-to-right order; the
// returned map gives each name's number.
//
// Under IGNORECASE (ci, tracked through scoped flag groups) literals and
// classes also take CPython's extra case equivalences. VERBOSE is tracked
// the same way for its comments. The flags of global flag groups such as
// (?i) are returned.
func translate(p string, ignoreCase, verbose bool) (string, map[string]int, string) {
	var b strings.Builder
	names := map[string]int{}
	group := 0
	ci, vx, global := ignoreCase, verbose, ""
	type scope struct{ ci, vx bool }
	var scopes []scope
	rs := []rune(p)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == '[':
			j := i + 1
			if j < len(rs) && rs[j] == '^' {
				j++
			}
			if j < len(rs) && rs[j] == ']' {
				j++
			}
			for j < len(rs) && rs[j] != ']' {
				if rs[j] == backslash {
					j++
				}
				j++
			}
			if j >= len(rs) {
				j = len(rs) - 1
			}
			if ci {
				b.WriteString(foldedClass(rs[i : j+1]))
			} else {
				b.WriteString(translateEscapes(rs[i:j+1], true))
			}
			i = j
		case r == '(' && i+1 < len(rs) && rs[i+1] != '?':
			group++
			scopes = append(scopes, scope{ci, vx})
			b.WriteRune(r)
		case r == '(' && i+3 < len(rs) && rs[i+1] == '?' && rs[i+2] == 'P' && rs[i+3] == '<':
			end := i + 4
			for end < len(rs) && rs[end] != '>' {
				end++
			}
			group++
			names[string(rs[i+4:end])] = group
			scopes = append(scopes, scope{ci, vx})
			b.WriteRune('(')
			i = end
		case r == '(' && i+3 < len(rs) && rs[i+1] == '?' && rs[i+2] == 'P' && rs[i+3] == '=':
			end := i + 4
			for end < len(rs) && rs[end] != ')' {
				end++
			}
			b.WriteString(string(backslash) + strconv.Itoa(names[string(rs[i+4:end])]))
			i = end
		case r == '(' && i+2 < len(rs) && rs[i+1] == '?' && rs[i+2] == '#':
			// (?#...) is a comment up to the first ")".
			for i < len(rs) && rs[i] != ')' {
				b.WriteRune(rs[i])
				i++
			}
			if i < len(rs) {
				b.WriteRune(')')
			}
		case r == '(' && i+1 < len(rs) && rs[i+1] == '?':
			// (?:, (?=, (?<=, (?i), (?-i:...) ...: the letters are flags,
			// never text. A scoped flag group sets IGNORECASE or VERBOSE
			// inside it; a global one applies to the whole pattern (see
			// Compile).
			j := i + 2
			for j < len(rs) && (rs[j] == '-' || rs[j] >= 'a' && rs[j] <= 'z' || rs[j] >= 'A' && rs[j] <= 'Z') {
				j++
			}
			flags := string(rs[i+2 : j])
			on, off, _ := strings.Cut(flags, "-")
			scopes = append(scopes, scope{ci, vx})
			switch {
			case j < len(rs) && rs[j] == ')' && off == "":
				global += on
			case j < len(rs) && rs[j] == ':':
				ci = ci && !strings.ContainsRune(off, 'i') || strings.ContainsRune(on, 'i')
				vx = vx && !strings.ContainsRune(off, 'x') || strings.ContainsRune(on, 'x')
			}
			b.WriteString("(?" + flags)
			i = j - 1
		case r == ')':
			if n := len(scopes); n > 0 {
				ci, vx, scopes = scopes[n-1].ci, scopes[n-1].vx, scopes[:n-1]
			}
			b.WriteRune(r)
		case r == '#' && vx:
			// A verbose-mode comment runs to the end of the line. It is
			// dropped, so text appended after the pattern (the Match and
			// FullMatch anchors) is not swallowed by it.
			for i < len(rs) && rs[i] != '\n' {
				i++
			}
			i--
		case r == backslash && i+1 < len(rs):
			n := 2
			if rs[i+1] == 'U' && i+9 < len(rs) {
				n = 10
			}
			if lit, size, ok := escapedLiteral(rs[i:]); ok && ci {
				if cls, ok := pyFoldClass(lit); ok {
					b.WriteString(cls)
					i += size - 1
					continue
				}
			}
			b.WriteString(translateEscapes(rs[i:i+n], false))
			i += n - 1
		default:
			if cls, ok := pyFoldClass(r); ok && ci {
				b.WriteString(cls)
				continue
			}
			b.WriteRune(r)
		}
	}
	return b.String(), names, global
}

// escapedLiteral decodes \xHH, \uHHHH and \UHHHHHHHH at the start of rs.
func escapedLiteral(rs []rune) (rune, int, bool) {
	if len(rs) < 2 {
		return 0, 0, false
	}
	size := map[rune]int{'x': 4, 'u': 6, 'U': 10}[rs[1]]
	if size == 0 || len(rs) < size {
		return 0, 0, false
	}
	n, err := strconv.ParseUint(string(rs[2:size]), 16, 32)
	if err != nil {
		return 0, 0, false
	}
	return rune(n), size, true
}

// foldedClass is a translated character class plus the CPython case
// equivalents of its members: Python's IGNORECASE sets add every
// equivalence set that meets the class ([a-z] then also holds ſ).
func foldedClass(class []rune) string {
	out := translateEscapes(class, true)
	body := class[1 : len(class)-1]
	negated := len(body) > 0 && body[0] == '^'
	if negated {
		body = body[1:]
	}
	// Only literal members and ranges take equivalents, not \w, \s or \d.
	var members []rune
	for i := 0; i < len(body); i++ {
		if body[i] == backslash && i+1 < len(body) && strings.ContainsRune("wWsSdD", body[i+1]) {
			i++
			continue
		}
		members = append(members, body[i])
		if body[i] == backslash && i+1 < len(body) {
			i++
			members = append(members, body[i])
		}
	}
	if len(members) == 0 {
		return out
	}
	if members[0] == '^' {
		// A literal caret that now comes first must not negate the probe.
		members = append([]rune{backslash}, members...)
	}
	positive := "[" + string(members) + "]"
	probe, err := regexp2.Compile(translateEscapes([]rune(positive), true), regexp2.IgnoreCase)
	if err != nil {
		return out
	}
	var extra []rune
	for _, set := range pyFoldEquivalences {
		for _, m := range set {
			if ok, _ := probe.MatchString(string(m)); ok {
				extra = append(extra, set...)
				break
			}
		}
	}
	if len(extra) == 0 {
		return out
	}
	if negated {
		return "(?:(?![" + string(extra) + "])" + out + ")"
	}
	return "(?:" + out + "|[" + string(extra) + "])"
}

// pyFoldEquivalences are the extra case equivalences CPython's re applies
// under IGNORECASE (sre_compile._equivalences) beyond comparing lowercase
// forms, which is all .NET does: s matches ſ, i matches ı, and so on.
var pyFoldEquivalences = [][]rune{
	{0x69, 0x131}, {0x73, 0x17f}, {0xb5, 0x3bc}, {0x345, 0x3b9, 0x1fbe},
	{0x390, 0x1fd3}, {0x3b0, 0x1fe3}, {0x3b2, 0x3d0}, {0x3b5, 0x3f5},
	{0x3b8, 0x3d1}, {0x3ba, 0x3f0}, {0x3c0, 0x3d6}, {0x3c1, 0x3f1},
	{0x3c2, 0x3c3}, {0x3c6, 0x3d5}, {0x432, 0x1c80}, {0x434, 0x1c81},
	{0x43e, 0x1c82}, {0x441, 0x1c83}, {0x442, 0x1c84, 0x1c85}, {0x44a, 0x1c86},
	{0x463, 0x1c87}, {0x1c88, 0xa64b}, {0x1e61, 0x1e9b}, {0xfb05, 0xfb06},
}

var pyFolds = func() map[rune][]rune {
	out := map[rune][]rune{}
	for _, set := range pyFoldEquivalences {
		for _, r := range set {
			out[r] = set
		}
	}
	return out
}()

// pyFoldClass is the character class CPython matches a literal r with
// under IGNORECASE when that differs from .NET's lowercase comparison.
func pyFoldClass(r rune) (string, bool) {
	set, ok := pyFolds[unicode.ToLower(r)]
	if !ok {
		return "", false
	}
	return "[" + string(set) + "]", true
}

// Python's str-pattern shorthands differ from .NET's: Python \w is
// str.isalnum() plus "_" (letters, Nd, Nl, No) while .NET \w is letters, Mn,
// Nd and Pc (so an emoji variation selector would count as a word
// character); Python \s also covers -. \d is Nd in both.
const (
	pyWordSet  = `\p{L}\p{Nd}\p{Nl}\p{No}_`
	pySpaceSet = `\s-`
	pyWord     = `[` + pyWordSet + `]`
	pyNonWord  = `[^` + pyWordSet + `]`
	pySpace    = `[` + pySpaceSet + `]`
	pyNonSpace = `[^` + pySpaceSet + `]`
	pyBoundary = `(?:(?<=` + pyWord + `)(?!` + pyWord + `)|(?<!` + pyWord + `)(?=` + pyWord + `))`
	pyNonBound = `(?:(?<=` + pyWord + `)(?=` + pyWord + `)|(?<!` + pyWord + `)(?!` + pyWord + `))`
)

// translateEscapes converts the escapes in one escape sequence or one whole
// character class.
func translateEscapes(rs []rune, class bool) string {
	if class {
		return translateClass(rs)
	}
	var b strings.Builder
	for i := 0; i < len(rs); {
		r := rs[i]
		if r != backslash || i+1 >= len(rs) {
			b.WriteRune(r)
			i++
			continue
		}
		next := rs[i+1]
		switch {
		case next == 'Z':
			b.WriteString(string(backslash) + "z")
			i += 2
		case next == 'w':
			b.WriteString(pyWord)
			i += 2
		case next == 'W':
			b.WriteString(pyNonWord)
			i += 2
		case next == 's':
			b.WriteString(pySpace)
			i += 2
		case next == 'S':
			b.WriteString(pyNonSpace)
			i += 2
		case next == 'b':
			b.WriteString(pyBoundary)
			i += 2
		case next == 'B':
			b.WriteString(pyNonBound)
			i += 2
		case next == 'U' && i+9 < len(rs):
			n, err := strconv.ParseUint(string(rs[i+2:i+10]), 16, 32)
			if err != nil {
				b.WriteRune(r)
				b.WriteRune(next)
				i += 2
				continue
			}
			b.WriteString(regexp2.Escape(string(rune(n))))
			i += 10
		default:
			b.WriteRune(r)
			b.WriteRune(next)
			i += 2
		}
	}
	return b.String()
}

// translateClass rewrites one [...] class. A positive class holding \W or
// \S becomes an alternation, because .NET cannot union a negated set into a
// class: [\W_] is (?:[^word]|[_]).
func translateClass(rs []rune) string {
	body := rs[1 : len(rs)-1]
	negated := len(body) > 0 && body[0] == '^'
	if negated {
		body = body[1:]
	}
	var rest strings.Builder
	var negParts []string
	has := map[rune]bool{}
	for i := 0; i < len(body); {
		r := body[i]
		if r != backslash || i+1 >= len(body) {
			rest.WriteRune(r)
			i++
			continue
		}
		next := body[i+1]
		switch {
		case next == 'w':
			rest.WriteString(pyWordSet)
			has['w'] = true
			i += 2
		case next == 's':
			rest.WriteString(pySpaceSet)
			has['s'] = true
			i += 2
		case next == 'W' && !negated:
			negParts = append(negParts, pyNonWord)
			has['W'] = true
			i += 2
		case next == 'S' && !negated:
			negParts = append(negParts, pyNonSpace)
			has['S'] = true
			i += 2
		case next == 'U' && i+9 < len(body):
			n, err := strconv.ParseUint(string(body[i+2:i+10]), 16, 32)
			if err != nil {
				rest.WriteRune(r)
				rest.WriteRune(next)
				i += 2
				continue
			}
			rest.WriteRune(rune(n))
			i += 10
		default:
			rest.WriteRune(r)
			rest.WriteRune(next)
			i += 2
		}
	}
	if (has['s'] && has['S']) || (has['w'] && has['W']) {
		return `[\s\S]`
	}
	open := "["
	if negated {
		open = "[^"
	}
	if len(negParts) == 0 {
		return open + rest.String() + "]"
	}
	alts := negParts
	if rest.Len() > 0 {
		alts = append(alts, "["+rest.String()+"]")
	}
	return "(?:" + strings.Join(alts, "|") + ")"
}

// Match is a successful match with Python-like accessors.
type Match struct {
	m     *regexp2.Match
	names map[string]int
}

func (r *Regexp) wrap(m *regexp2.Match, err error) *Match {
	if err != nil || m == nil {
		return nil
	}
	return &Match{m: m, names: r.names}
}

// Search is re.search.
func (r *Regexp) Search(s string) *Match { return r.wrap(r.re.FindStringMatch(s)) }

// SearchFrom is pattern.search(s, pos).
func (r *Regexp) SearchFrom(s string, pos int) *Match {
	return r.wrap(r.re.FindStringMatchStartingAt(s, pos))
}

// Has reports whether re.search finds a match.
func (r *Regexp) Has(s string) bool { return r.Search(s) != nil }

// Match is re.match: a match anchored at the start of s.
func (r *Regexp) Match(s string) *Match { return r.anchored(false).Search(s) }

// FullMatch is re.fullmatch.
func (r *Regexp) FullMatch(s string) *Match { return r.anchored(true).Search(s) }

type cacheKey struct {
	r    *Regexp
	full bool
}

var (
	cacheMu       sync.Mutex
	anchoredCache = map[cacheKey]*Regexp{}
)

func (r *Regexp) anchored(full bool) *Regexp {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if c, ok := anchoredCache[cacheKey{r, full}]; ok {
		return c
	}
	key := string(backslash) + "G(?:" + r.dotnet + ")"
	if full {
		key += string(backslash) + "z"
	}
	re := regexp2.MustCompile(key, r.opts)
	re.MatchTimeout = matchTimeout
	c := &Regexp{re: re, Pattern: r.Pattern, opts: r.opts, dotnet: r.dotnet, names: r.names}
	anchoredCache[cacheKey{r, full}] = c
	return c
}

// FindAll is re.findall for patterns with zero or one group. With one
// group it returns that group's text; otherwise the whole match.
func (r *Regexp) FindAll(s string) []string {
	var out []string
	for _, m := range r.FindIter(s) {
		if len(m.m.Groups()) > 1 {
			out = append(out, m.Group(1))
		} else {
			out = append(out, m.String())
		}
	}
	return out
}

// FindAllGroups is re.findall for patterns with several groups.
func (r *Regexp) FindAllGroups(s string) [][]string {
	var out [][]string
	for _, m := range r.FindIter(s) {
		out = append(out, m.Groups())
	}
	return out
}

// FindIter is re.finditer.
func (r *Regexp) FindIter(s string) []*Match {
	var out []*Match
	m, _ := r.re.FindStringMatch(s)
	for m != nil {
		out = append(out, &Match{m: m, names: r.names})
		m, _ = r.re.FindNextMatch(m)
	}
	return out
}

// Sub is re.sub with a replacement template that may use \1 or \g<name>.
func (r *Regexp) Sub(repl, s string) string { return r.SubN(repl, s, 0) }

// SubN is re.sub(pattern, repl, s, count=n); n == 0 replaces all.
func (r *Regexp) SubN(repl, s string, count int) string {
	return r.SubFuncN(func(m *Match) string { return m.Expand(repl) }, s, count)
}

// SubFunc is re.sub with a function replacement.
func (r *Regexp) SubFunc(fn func(*Match) string, s string) string {
	return r.SubFuncN(fn, s, 0)
}

// SubFuncN is re.sub with a function replacement and a count.
func (r *Regexp) SubFuncN(fn func(*Match) string, s string, count int) string {
	rs := []rune(s)
	var b strings.Builder
	last := 0
	n := 0
	m, _ := r.re.FindStringMatch(s)
	for m != nil {
		b.WriteString(string(rs[last:m.Index]))
		b.WriteString(fn(&Match{m: m, names: r.names}))
		last = m.Index + m.Length
		n++
		if count > 0 && n >= count {
			break
		}
		m, _ = r.re.FindNextMatch(m)
	}
	b.WriteString(string(rs[last:]))
	return b.String()
}

// Split is re.split; captured groups are included like Python's.
func (r *Regexp) Split(s string) []string {
	rs := []rune(s)
	var out []string
	last := 0
	m, _ := r.re.FindStringMatch(s)
	for m != nil {
		if m.Length == 0 && m.Index >= len(rs) {
			break
		}
		out = append(out, string(rs[last:m.Index]))
		mm := &Match{m: m, names: r.names}
		out = append(out, mm.Groups()...)
		last = m.Index + m.Length
		m, _ = r.re.FindNextMatch(m)
	}
	return append(out, string(rs[last:]))
}

// Group returns group n's text; "" when it did not participate.
func (m *Match) Group(n int) string {
	if !m.Has(n) {
		return ""
	}
	return m.m.Groups()[n].String()
}

// Has reports whether group n participated in the match.
func (m *Match) Has(n int) bool {
	groups := m.m.Groups()
	return n >= 0 && n < len(groups) && len(groups[n].Captures) > 0
}

// Named returns a named group's text; "" when it did not participate.
func (m *Match) Named(name string) string { return m.Group(m.index(name)) }

// HasNamed reports whether the named group participated.
func (m *Match) HasNamed(name string) bool { return m.Has(m.index(name)) }

func (m *Match) index(name string) int {
	if n, ok := m.names[name]; ok {
		return n
	}
	return -1
}

// String is m.group(0).
func (m *Match) String() string { return m.m.String() }

// Start is m.start() in code points.
func (m *Match) Start() int { return m.m.Index }

// End is m.end() in code points.
func (m *Match) End() int { return m.m.Index + m.m.Length }

// GroupStart is m.start(n); -1 when the group did not participate.
func (m *Match) GroupStart(n int) int {
	if !m.Has(n) {
		return -1
	}
	return m.m.Groups()[n].Index
}

// GroupEnd is m.end(n); -1 when the group did not participate.
func (m *Match) GroupEnd(n int) int {
	if !m.Has(n) {
		return -1
	}
	g := m.m.Groups()[n]
	return g.Index + g.Length
}

// NamedStart is m.start(name).
func (m *Match) NamedStart(name string) int { return m.GroupStart(m.index(name)) }

// NamedEnd is m.end(name).
func (m *Match) NamedEnd(name string) int { return m.GroupEnd(m.index(name)) }

// Groups is m.groups() with "" for groups that did not participate.
func (m *Match) Groups() []string {
	n := len(m.m.Groups())
	out := make([]string, 0, n)
	for i := 1; i < n; i++ {
		out = append(out, m.Group(i))
	}
	return out
}

// Expand applies a Python replacement template (\1, \g<1>, \g<name>, \n).
func (m *Match) Expand(tmpl string) string {
	if !strings.ContainsRune(tmpl, backslash) {
		return tmpl
	}
	var b strings.Builder
	rs := []rune(tmpl)
	for i := 0; i < len(rs); i++ {
		if rs[i] != backslash || i+1 >= len(rs) {
			b.WriteRune(rs[i])
			continue
		}
		c := rs[i+1]
		switch {
		case c >= '0' && c <= '9':
			j := i + 1
			for j < len(rs) && j < i+3 && rs[j] >= '0' && rs[j] <= '9' {
				j++
			}
			n, _ := strconv.Atoi(string(rs[i+1 : j]))
			b.WriteString(m.Group(n))
			i = j - 1
		case c == 'g' && i+2 < len(rs) && rs[i+2] == '<':
			end := i + 3
			for end < len(rs) && rs[end] != '>' {
				end++
			}
			name := string(rs[i+3 : end])
			if n, err := strconv.Atoi(name); err == nil {
				b.WriteString(m.Group(n))
			} else {
				b.WriteString(m.Named(name))
			}
			i = end
		case c == 'n':
			b.WriteByte('\n')
			i++
		case c == 't':
			b.WriteByte('\t')
			i++
		case c == 'r':
			b.WriteByte('\r')
			i++
		case c == backslash:
			b.WriteRune(backslash)
			i++
		default:
			b.WriteRune(backslash)
			b.WriteRune(c)
			i++
		}
	}
	return b.String()
}

// Escape is re.escape.
func Escape(s string) string { return regexp2.Escape(s) }
