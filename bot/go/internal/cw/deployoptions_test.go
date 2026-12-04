package cw

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// The deployment options are read once from the environment at start, so
// both sides run in a child process with the same environment: the Python
// package, and this test binary in helper mode.

const deployOptionsPython = `
import json, os, sys
from chatwarden import config, decision_client, llm_client, owner_settings, paths

case = json.load(open(sys.argv[1], encoding='utf-8'))
menus = []
for path in case['menu_files']:
    os.environ['CW_MODEL_MENU_FILE'] = path
    menus.append(sorted(owner_settings._load_model_menu()))
before = [[m, *owner_settings.model_channel(m), owner_settings._model_note(m)] for m in case['ids']]
remembered = owner_settings.remember_model_sources(case['catalog'])
after = [[m, *owner_settings.model_channel(m), owner_settings._model_note(m)] for m in case['ids']]
print(json.dumps({
    'data_dir': str(paths.DATA_DIR),
    'groups_file': str(config.GROUPS_FILE),
    'db_file': str(config.DB_FILE),
    'pause_file': str(config.PAUSE_FILE),
    'imagegen_disable': str(config.IMAGE_GEN_DISABLE_FILE),
    'imagegen_key': str(config.IMAGE_GEN_KEY_FILE),
    'llm_key': str(llm_client.KEY_FILE),
    'owner_key': str(llm_client.OWNER_KEY_FILE),
    'decision_key': str(decision_client.KEY_FILE),
    'allowed_hosts': sorted(decision_client.ALLOWED_HOSTS),
    'gateway_dir': llm_client.GATEWAY_DIR,
    'server_name': llm_client.SERVER_NAME,
    'owner_display': config.owner_display(),
    'model_brand': config.MODEL_BRAND,
    'ops_matches': [bool(config._OWNER_OPS_TARGET_RE.search(t)) for t in case['ops_texts']],
    'help': owner_settings.HELP,
    'menu_default': owner_settings.MODEL_MENU_DEFAULT,
    'menu_hint': owner_settings.MODEL_MENU_SEARCH_HINT,
    'channels_before': before,
    'remembered': remembered,
    'channels_after': after,
    'urls': [llm_client.reference_urls(t) for t in case['texts']],
    'links': [llm_client.links_log_field(r) for r in case['results']],
    'menus': menus,
}, ensure_ascii=False, sort_keys=True))
`

var deployOptionsCase = map[string]any{
	"ids": []string{
		"demo-pro", "demo-pro@high", "other-model", "zzz-1", "hub/alpha/m1", "hub/beta/m2@low",
		"hub/m3", "hub/b/alpha/m4", "hub/unknown/m5", "hub/beta/m6", "plain/x",
	},
	"catalog": []any{
		map[string]any{"id": "hub/alpha/m1", "source": "a", "prefix": "alpha"},
		map[string]any{"id": "hub/beta/m2@low", "source": "b", "prefix": "beta"},
		map[string]any{"id": "hub/b/alpha/m4", "source": "b", "prefix": "alpha"},
		map[string]any{"id": "hub/m3", "source": "empty", "prefix": ""},
		map[string]any{"id": "hub/unknown/m5", "source": "c", "prefix": 5},
		map[string]any{"id": "hub/beta/m6", "source": "b", "prefix": "beta"},
		map[string]any{"id": "demo-pro", "source": "a"},
		map[string]any{"id": "hub/x", "source": ""},
	},
	"ops_texts": []string{"看看 DemoHost 的日志", "重启 edgebox", "今天天气", "查 nginx", "edge box 坏了",
		"c++ 编译挂了", "aXb", "a.b 呢", "[x 怎么了", "x y", "ſite 挂了", "SİTE 呢", "sıte"},
	"texts": []string{
		"看 https://code.example.com/demo/repo。还有 http://x.example/p?q=1) 和 https://z.example/",
		"no links here", "https://localhost/a and https://a.example/c", "https://a.example/x, https://a.example/x",
		"(https://demo.example/path).", "http://例子.测试/路径？",
	},
	"results": []any{map[string]any{"links": "1/2"}, map[string]any{"links": ""}, map[string]any{}},
}

var deployOptionsMenu = map[string]any{
	"default_model":       "demo-pro",
	"search_hint":         "按渠道搜，如 alpha、beta",
	"routed_prefix":       "hub/",
	"source_names":        map[string]any{"a": "Hub-A", "b": "Hub-B", "empty": "", "n": 1},
	"source_order":        []any{"a", "b", 3, "empty"},
	"prefix_names":        map[string]any{"alpha": "Alpha 账号", "beta": "Beta 订阅", "num": 5},
	"source_prefix_names": []any{[]any{"b", "alpha", "Alpha 个人"}, []any{"x"}, []any{"a", "beta", 7}},
	"direct_labels": []any{
		map[string]any{"prefix": "demo", "rank": 0, "label": "官方 · Demo"},
		map[string]any{"prefix": "zzz", "rank": "x", "label": "坏的 rank"},
		map[string]any{"prefix": "plain/", "rank": 2.5, "label": "小数 rank"},
		map[string]any{"prefix": "other", "rank": int64(2147483648), "label": "大 rank"},
		map[string]any{"prefix": "", "rank": 1, "label": "官方 · 其他"},
	},
	"unsourced_label":    "Hub",
	"no_prefix_label":    "无前缀（自动）",
	"notes":              []any{map[string]any{"prefix": "hub/b/alpha/", "note": "（同一路由）"}, map[string]any{"prefix": 1}},
	"source_ttl_seconds": 300,
}

func deployOptionsEnv(menuFile string) []string {
	return []string{
		"CW_DATA_DIR=/srv//demo/./data/",
		"CW_SECRETS_DIR=//srv/demo-secrets/",
		"CW_LLM_KEY_FILE=keys/./llm.key",
		"CW_DECISION_ALLOWED_HOSTS=10.0.0.1, 8.8.8.8,172.16.5.4, 172.32.0.1,192.168.1.1, localhost, 127.0.0.2, 1.2.3,010.0.0.1, ١٠.0.0.1,",
		"CW_GATEWAY_DIR=/srv/gw",
		"CW_SERVER_NAME=DemoHost",
		"CW_OWNER_DISPLAY=Alice",
		"CW_MODEL_BRAND=DemoModel",
		"CW_OWNER_OPS_EXTRA_TERMS=DemoHost|EdgeBox, edge box ,C++,a.b|[x||Site",
		"CW_SETTINGS_EXAMPLE_GROUPS=演示群, 测试群",
		"CW_LLM_REFERENCE_URLS=1",
		"CW_MODEL_MENU_FILE=" + menuFile,
	}
}

func deployOptionsGo(caseFile string) map[string]any {
	raw, _ := os.ReadFile(caseFile)
	c, _ := decodeResult(raw)
	ids := []string{}
	for _, v := range c["ids"].([]any) {
		ids = append(ids, v.(string))
	}
	channels := func() [][]any {
		var out [][]any
		for _, m := range ids {
			r, label := modelChannel(m)
			out = append(out, []any{m, float64(r), label, modelNote(m)})
		}
		return out
	}
	var catalog []map[string]any
	for _, v := range c["catalog"].([]any) {
		catalog = append(catalog, v.(map[string]any))
	}
	before := channels()
	remembered := rememberModelSources(catalog)
	after := channels()
	hosts := []any{}
	for h := range DECISION_ALLOWED_HOSTS {
		hosts = append(hosts, h)
	}
	sort.Slice(hosts, func(i, j int) bool { return hosts[i].(string) < hosts[j].(string) })
	ops := []any{}
	for _, t := range c["ops_texts"].([]any) {
		ops = append(ops, _OWNER_OPS_TARGET_RE.Has(t.(string)))
	}
	urls := []any{}
	for _, t := range c["texts"].([]any) {
		found := []any{}
		for _, u := range referenceURLs(t.(string)) {
			found = append(found, u)
		}
		urls = append(urls, found)
	}
	menus := []any{}
	for _, p := range c["menu_files"].([]any) {
		os.Setenv("CW_MODEL_MENU_FILE", p.(string))
		keys := []any{}
		for k := range loadModelMenu() {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i].(string) < keys[j].(string) })
		menus = append(menus, keys)
	}
	links := []any{}
	for _, r := range c["results"].([]any) {
		links = append(links, linksLogField(LLMResult(r.(map[string]any))))
	}
	return map[string]any{
		"data_dir": DATA_DIR, "groups_file": GROUPS_FILE, "db_file": DB_FILE, "pause_file": PAUSE_FILE,
		"imagegen_disable": IMAGE_GEN_DISABLE_FILE, "imagegen_key": IMAGE_GEN_KEY_FILE,
		"llm_key": LLM_KEY_FILE, "owner_key": OWNER_KEY_FILE, "decision_key": DECISION_KEY_FILE,
		"allowed_hosts": hosts, "gateway_dir": GATEWAY_DIR, "server_name": SERVER_NAME,
		"owner_display": ownerDisplay(), "model_brand": MODEL_BRAND, "ops_matches": ops,
		"help": OWNER_SETTINGS_HELP, "menu_default": MODEL_MENU_DEFAULT, "menu_hint": MODEL_MENU_SEARCH_HINT,
		"channels_before": before, "remembered": remembered, "channels_after": after,
		"urls": urls, "links": links, "menus": menus,
	}
}

// TestDeployOptionsHelper prints the Go side when run as a child process.
func TestDeployOptionsHelper(t *testing.T) {
	caseFile := os.Getenv("CW_DEPLOY_OPTIONS_CASE")
	if caseFile == "" {
		t.Skip("helper for TestDeployOptionsMatchPython")
	}
	out, _ := json.Marshal(deployOptionsGo(caseFile))
	os.Stdout.Write(append(append([]byte("\x1eRESULT"), out...), '\n'))
}

// TestDeployOptionsMatchPython sets every deployment option and compares
// what the Go and the Python bot derive from them.
func TestDeployOptionsMatchPython(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the options name POSIX paths")
	}
	py := testPython(t)
	dir := t.TempDir()
	write := func(name string, v any) string {
		p := filepath.Join(dir, name)
		raw, _ := json.Marshal(v)
		if err := os.WriteFile(p, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	menuFile := write("menu.json", deployOptionsMenu)
	var menuFiles []string
	for i, body := range []string{
		`{"default_model": "a"}`, `{"default_model": "a"}]`, `{"default_model": "a"} {}`, `{"rank": NaN}`,
		`{"x": Infinity}`, "\xef\xbb\xbf{\"a\": 1}", "{\"a\": \"\xff\"}", `[1, 2]`, `{"r": 123456789012345678901234567890}`,
		"{\"a\": 1}  \n", ``, `{"default_model": "\ud800"}`, `{"default_model": "�"}`,
		`{"default_model": "😀"}`, `{"default_model": "a", "x": ` + strings.Repeat("9", 4301) + `}`,
		`{"default_model": "\ud800", "default_model": "a"}`, `{"a": {"b": "\ud800"}, "a": 1}`,
		`{"a": [["x", "\udc00"]], "a": 1}`,
		`{"default_model": "a", "x": ` + strings.Repeat("[", 63) + strings.Repeat("]", 63) + `}`,
		`{"default_model": "a", "x": ` + strings.Repeat("[", 64) + strings.Repeat("]", 64) + `}`,
		`{"default_model": "a", "x": ` + strings.Repeat("[", 600) + strings.Repeat("]", 600) + `}`,
		`{"default_model": "a", "x": ` + strings.Repeat(`{"y":`, 5000) + "1" + strings.Repeat("}", 5000) + `}`,
		`{"default_model": "a", "x": ` + strings.Repeat("[", 64) + strings.Repeat("]", 64) + `, "x": 0}`,
		`{"default_model": "a", "x": "` + strings.Repeat("[", 80) + `\"{"}`,
	} {
		p := filepath.Join(dir, fmt.Sprintf("menu%d.json", i))
		os.WriteFile(p, []byte(body), 0o644)
		menuFiles = append(menuFiles, p)
	}
	deployOptionsCase["menu_files"] = menuFiles
	caseFile := write("case.json", deployOptionsCase)
	script := filepath.Join(dir, "probe.py")
	os.WriteFile(script, []byte(deployOptionsPython), 0o644)
	env := append(os.Environ(), deployOptionsEnv(menuFile)...)

	botDir, _ := filepath.Abs(filepath.Join("..", "..", ".."))
	pyCmd := exec.Command(py, script, caseFile)
	pyCmd.Env = append(env, "PYTHONPATH="+botDir)
	pyOut, err := pyCmd.Output()
	if err != nil {
		t.Fatalf("python: %v\n%s", err, stderrOf(err))
	}
	goCmd := exec.Command(os.Args[0], "-test.run=^TestDeployOptionsHelper$")
	goCmd.Env = append(env, "CW_DEPLOY_OPTIONS_CASE="+caseFile)
	goOut, err := goCmd.Output()
	if err != nil {
		t.Fatalf("go helper: %v\n%s", err, stderrOf(err))
	}
	i := indexOf(goOut, []byte("\x1eRESULT"))
	if i < 0 {
		t.Fatalf("go helper printed no result: %s", goOut)
	}
	goOut = goOut[i+len("\x1eRESULT"):]
	if j := indexOf(goOut, []byte("\n")); j >= 0 {
		goOut = goOut[:j]
	}
	var want, got map[string]any
	if err := json.Unmarshal(pyOut, &want); err != nil {
		t.Fatalf("python output: %v\n%s", err, pyOut)
	}
	if err := json.Unmarshal(goOut, &got); err != nil {
		t.Fatalf("go output: %v\n%s", err, goOut)
	}
	for k, w := range want {
		if !reflect.DeepEqual(got[k], w) {
			t.Errorf("%s:\n python %v\n     go %v", k, w, got[k])
		}
	}
	if len(got) != len(want) {
		t.Errorf("field count: python %d go %d", len(want), len(got))
	}
}

func stderrOf(err error) string {
	if ee, ok := err.(*exec.ExitError); ok {
		return string(ee.Stderr)
	}
	return ""
}

func indexOf(b, sub []byte) int {
	for i := 0; i+len(sub) <= len(b); i++ {
		if string(b[i:i+len(sub)]) == string(sub) {
			return i
		}
	}
	return -1
}

// testPython finds a Python with sqlite3 (CW_PYTHON first); it skips when
// there is none.
func testPython(t *testing.T) string {
	t.Helper()
	if py := os.Getenv("CW_PYTHON"); py != "" {
		return py
	}
	for _, name := range []string{"python3", "python"} {
		if p, err := exec.LookPath(name); err == nil && exec.Command(p, "-c", "import sqlite3").Run() == nil {
			return p
		}
	}
	t.Skip("no python available")
	return ""
}

// TestDeployOptionsRefuseDotDot: a ".." in a data directory stops both bots
// at start with the same message.
func TestDeployOptionsRefuseDotDot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the options name POSIX paths")
	}
	py := testPython(t)
	botDir, _ := filepath.Abs(filepath.Join("..", "..", ".."))
	env := append(os.Environ(), "CW_DATA_DIR=/srv/link/../state", "PYTHONPATH="+botDir)
	want := `CW_DATA_DIR must not contain "..": /srv/link/../state`
	pyCmd := exec.Command(py, "-c", "import chatwarden.config")
	pyCmd.Env = env
	pyOut, err := pyCmd.CombinedOutput()
	if err == nil || strings.TrimSpace(string(pyOut)) != want {
		t.Errorf("python: %v %q", err, pyOut)
	}
	goCmd := exec.Command(os.Args[0], "-test.run=^$")
	goCmd.Env = env
	goOut, err := goCmd.CombinedOutput()
	if err == nil || strings.TrimSpace(string(goOut)) != want {
		t.Errorf("go: %v %q", err, goOut)
	}
}
