package pyre

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"unicode"
)

// casefoldPatterns are whole patterns (anchors included) with whether they
// are compiled with IGNORECASE.
var casefoldPatterns = []struct {
	Pattern string `json:"pattern"`
	I       bool   `json:"i"`
}{
	{`^s$`, true}, {`^S$`, true}, {`^[a-z]$`, true}, {`^[^a-z]$`, true}, {`^[a-]$`, true},
	{`^[-a]$`, true}, {`^[]s]$`, true}, {`^[\w]$`, true}, {`^[st]+$`, true}, {`^(?-i:S)$`, true},
	{`^(?-i:[a-z])$`, true}, {`^(?i:s)$`, false}, {`^(?i:[^s])$`, false}, {`(?i)^s$`, false},
	{`(?i)^[a-z]$`, false}, {`(?im)^s$`, false}, {`^\u0073$`, true}, {`^\x73$`, true},
	{`^\u017f$`, true}, {`^в$`, true}, {`^[в]$`, true}, {`^[а-я]$`, true}, {`^ﬆ$`, true},
	{`^µ$`, true}, {`^(?#s)s$`, true}, {`^(?P<s>s)(?P=s)$`, true}, {`^ſ$`, true}, {`^İ$`, true},
	{`^i$`, true}, {`^K$`, true}, {`^σ+$`, true}, {`^[^σ]$`, true}, {`^Site$`, true},
	{`^s$`, false}, {`^[a-z]$`, false}, {`^(?:a|s)$`, true}, {`^\bs\b$`, true}, {`^[\s]$`, true},
	{`^[^^s]$`, true}, {`^[\^s]$`, true}, {`^(?# (?i)s$`, false}, {`^s(?i)$`, false},
	{`^S(?i)$`, false}, {`(?i)^(?-i:s)S$`, false}, {`(?x)^ s $`, true}, {`^(?x: s )$`, true},
	{`(?x)^(?-x:#s)$`, true}, {`(?x)^ s # (?i) $`, false}, {`(?x)^[#]s$`, true},
}

func casefoldInputs() []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, set := range pyFoldEquivalences {
		for _, r := range set {
			add(string(r))
			add(string(unicode.ToUpper(r)))
		}
	}
	for _, s := range []string{"S", "s", "I", "i", "K", "k", "K", "İ", "ı", "a", "z", "-", "]", "Z",
		"ss", "sS", "sſ", "ſite", "SİTE", "sıte", "st", " ", "x", "#s", "#ſ", "Sſ", "sS", "SS"} {
		add(s)
	}
	return out
}

const casefoldPython = `
import json, re, sys
case = json.load(open(sys.argv[1], encoding='utf-8'))
out = []
for p in case['patterns']:
    try:
        rx = re.compile(p['pattern'], re.I if p['i'] else 0)
    except re.error:
        out.append(None)  # a late global flag is an error after 3.10
        continue
    out.append([bool(rx.search(s)) for s in case['inputs']])
print(json.dumps(out))
`

// TestCasefoldMatchesPython compares IGNORECASE matching with CPython for
// the case equivalence sets, flag scopes, escapes and classes.
func TestCasefoldMatchesPython(t *testing.T) {
	py := os.Getenv("CW_PYTHON")
	if py == "" {
		for _, name := range []string{"python3", "python"} {
			if p, err := exec.LookPath(name); err == nil {
				py = p
				break
			}
		}
	}
	if py == "" {
		t.Skip("no python available")
	}
	inputs := casefoldInputs()
	dir := t.TempDir()
	raw, _ := json.Marshal(map[string]any{"patterns": casefoldPatterns, "inputs": inputs})
	caseFile := dir + "/case.json"
	script := dir + "/probe.py"
	os.WriteFile(caseFile, raw, 0o644)
	os.WriteFile(script, []byte(casefoldPython), 0o644)
	cmd := exec.Command(py, script, caseFile)
	cmd.Env = append(os.Environ(), "PYTHONUTF8=1")
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("python: %v", err)
	}
	var want [][]bool
	if err := json.Unmarshal(out, &want); err != nil {
		t.Fatalf("python output: %v %s", err, out)
	}
	for pi, p := range casefoldPatterns {
		if want[pi] == nil {
			continue
		}
		var flags []int
		if p.I {
			flags = append(flags, I)
		}
		rx := MustCompile(p.Pattern, flags...)
		var bad []string
		for si, s := range inputs {
			if got := rx.Has(s); got != want[pi][si] {
				bad = append(bad, s)
			}
		}
		if len(bad) > 0 {
			t.Errorf("%q (I=%v) differs on %q", p.Pattern, p.I, strings.Join(bad, " "))
		}
	}
}
