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
