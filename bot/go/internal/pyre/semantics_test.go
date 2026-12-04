package pyre

import "testing"

// TestPythonSemantics pins behaviours where Python's re differs from
// common regex defaults; the expected values come from CPython.
func TestPythonSemantics(t *testing.T) {
	m := MustCompile(`(?P<a>x)(y)`).Search("xy")
	if m.Group(1) != "x" || m.Group(2) != "y" || m.Named("a") != "x" {
		t.Errorf("groups = %q %q %q", m.Group(1), m.Group(2), m.Named("a"))
	}
	cases := []struct {
		name string
		got  bool
		want bool
	}{
		{"unicode digits", MustCompile(`^\d+$`).Has("١٢"), true},
		{"dollar before final newline", MustCompile(`abc$`).Has("abc\n"), true},
		{`\Z is the very end`, MustCompile(`abc\Z`).Has("abc\n"), false},
		{"match anchors at start", MustCompile(`b`).Match("ab") != nil, false},
		{"ignore case", MustCompile(`ABC`, I).Has("abc"), true},
		{"lookahead", MustCompile(`a(?=b)`).Has("ab"), true},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, c.got, c.want)
		}
	}
	if start := MustCompile(`好`).Search("你好").Start(); start != 1 {
		t.Errorf("start in code points = %d, want 1", start)
	}
}

// TestPythonIgnoreCase pins CPython's extra IGNORECASE equivalences
// (sre_compile._equivalences); the expected values come from CPython.
func TestPythonIgnoreCase(t *testing.T) {
	cases := []struct {
		pattern, text string
		want          bool
	}{
		{"site", "ſite", true}, {"Site", "ſITE", true}, {"site", "SİTE", true},
		{"site", "sıte", true}, {"MID", "mıd", true}, {"CCC", "ccc", true},
		{"K", "K", true}, {"k", "K", true}, {"σ", "ς", true},
		{"Σ", "ς", true}, {"µ", "μ", true}, {"µ", "Μ", true},
		{"st", "ﬆ", false}, {"ﬆ", "ﬅ", true}, {"ı", "I", true},
		{"İ", "i", true}, {"i", "İ", true}, {"ϐ", "Β", true},
		{"(?:s)", "ſ", true}, {"s+", "ſSs", true}, {"ᾳ", "ι", false},
		{"(?i:s)x", "ſx", true}, {"a(?<=a)s", "aſ", true}, {"(?P<s>s)(?P=s)", "sS", true},
	}
	for _, c := range cases {
		if got := MustCompile(`^(?:`+c.pattern+`)$`, I).Has(c.text); got != c.want {
			t.Errorf("%q ~ %q: got %v, want %v", c.pattern, c.text, got, c.want)
		}
	}
	if MustCompile(`s`).Has("ſ") {
		t.Error("case-sensitive s matched ſ")
	}
}

// TestVerboseTrailingComment: a trailing verbose comment must not swallow
// the anchors Match and FullMatch add (CPython 3.10 matches both).
func TestVerboseTrailingComment(t *testing.T) {
	for _, re := range []*Regexp{MustCompile(`s # trailing comment`, X), MustCompile(`^s$ # trailing comment (?x)`)} {
		if re.FullMatch("s") == nil || re.Match("s") == nil {
			t.Errorf("%q: Match/FullMatch failed", re.Pattern)
		}
	}
}
