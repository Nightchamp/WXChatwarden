package pystr

import "testing"

func TestAtoiUnicode(t *testing.T) {
	cases := map[string]int{"40": 40, "４０": 40, " -1_000 ": -1000, "+7": 7, "٣": 3, "𝟗": 9, "𝟘": 0}
	for in, want := range cases {
		if got, ok := Atoi(in); !ok || got != want {
			t.Errorf("Atoi(%q) = %d,%v want %d", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "_1", "1_", "1__0", "½", "①", "1.0", "-"} {
		if _, ok := Atoi(bad); ok {
			t.Errorf("Atoi(%q) accepted", bad)
		}
	}
	if IsDigit("½") || !IsDigit("①") || !IsDigit("４") || !IsDigit("²") {
		t.Error("IsDigit mismatch")
	}
}
