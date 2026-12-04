package pyre

import "testing"

// Python results recorded with CPython 3.14 (str patterns, default flags).
func TestPythonShorthands(t *testing.T) {
	cases := []struct {
		pattern, repl, in, want string
	}{
		{`[\W_]+`, "", "❤️好的!", "好的"},         // U+FE0F is not a word char in Python
		{`[\W_]+`, "", "①号 a_b", "①号ab"},      // ① (No) is a word char in Python
		{`[\s\W_]+`, "", " x\x1cy ‿z", "xyz"}, // \x1c is space, ‿ (Pc) not a word char
		{`\w+`, "#", "ab①c‿d", "#‿#"},         // \w covers No, not Pc
		{`\s+`, "|", "a\x1fb　c​d", "a|b|c​d"}, // ZWSP is not space
		{`\S+`, "x", "a b", "x x"},
		{`\bmd\b`, "M", "md mdx a-md ́md", "M mdx a-M ́M"},
		{`[\s\S]+`, "*", "a\nb", "*"},
		{`[^\w\s]`, "", "a, b！", "a b"},
	}
	for _, c := range cases {
		got := MustCompile(c.pattern).Sub(c.repl, c.in)
		if got != c.want {
			t.Errorf("re.sub(%q, %q, %q) = %q, want %q", c.pattern, c.repl, c.in, got, c.want)
		}
	}
}
