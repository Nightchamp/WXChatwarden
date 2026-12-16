package cw

import (
	"os"
	"strings"
	"testing"
)

const v3217Peer = "wxid_demo_alice"

func v3217Harness(t *testing.T, enabled bool) (*OwnerSettings, *[]string) {
	t.Helper()
	dir := t.TempDir()
	oldGroups, oldDB := GROUPS_FILE, DB_FILE
	resetScenarioState(dir)
	t.Cleanup(func() { GROUPS_FILE, DB_FILE = oldGroups, oldDB; resetStateDB() })
	groups := `{"version": 1, "groups": [{"name": "测试群A", "enabled": true, "chat_username": "20000000001@chatroom"}]}`
	if err := os.WriteFile(GROUPS_FILE, []byte(groups), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CW_IGNORE_LIVE_OWNER_SETTINGS", "0")
	if enabled {
		t.Setenv("CW_V3217_PRIVATE_PERSONA", "1")
	} else {
		t.Setenv("CW_V3217_PRIVATE_PERSONA", "0")
	}
	_NAMES_LOCK.Lock()
	_NAMES[v3217Peer] = "小爱"
	_NAMES["wxid_demo_bob"] = "阿波"
	_NAMES_LOCK.Unlock()
	var replies []string
	o := NewOwnerSettings(func(s string) { replies = append(replies, s) }, nil, func() float64 { return 100 })
	o.async = func(f func()) { f() }
	return o, &replies
}

func v3217Last(r *[]string) string {
	if len(*r) == 0 {
		return ""
	}
	return (*r)[len(*r)-1]
}

func TestV3217OffLeavesPromptAndCommandsAlone(t *testing.T) {
	_, _ = v3217Harness(t, false)
	if got := v3217PersonaFor("BASE", v3217Peer); got != "BASE" {
		t.Fatalf("persona changed with flag off: %q", got)
	}
	if osIsStructured(osTokens("/设置 私聊 【小爱】 人格 说话温柔一点")) {
		t.Fatal("persona command parsed with flag off")
	}
	if strings.Contains(OWNER_SETTINGS_HELP, "人格 <内容>|默认") {
		t.Fatal("base help mentions private persona")
	}
}

func TestV3217SetViewDefault(t *testing.T) {
	o, r := v3217Harness(t, true)
	if !o.Handle("/设置 私聊 【小爱】 人格 说话温柔一点，多用短句") {
		t.Fatal("not handled")
	}
	if !strings.Contains(v3217Last(r), "私聊人格已单独设置") {
		t.Fatalf("set reply: %q", v3217Last(r))
	}
	if got := privatePersonality(v3217Peer); got != "说话温柔一点，多用短句" {
		t.Fatalf("stored persona: %q", got)
	}
	if privatePersonality("wxid_demo_bob") != "" {
		t.Fatal("persona leaked to another contact")
	}
	got := v3217PersonaFor("BASE", v3217Peer)
	if !strings.HasPrefix(got, "说话温柔一点，多用短句\n\n") || !strings.HasSuffix(got, "优先于上面的人格）：\nBASE") {
		t.Fatalf("prompt persona: %q", got)
	}
	if v3217PersonaFor("BASE", "wxid_demo_bob") != "BASE" {
		t.Fatal("other contact lost the base persona")
	}

	o.Handle("/设置 私聊 【小爱】 人格")
	if !strings.Contains(v3217Last(r), "（单独设置）：\n说话温柔一点，多用短句") {
		t.Fatalf("view reply: %q", v3217Last(r))
	}
	o.Handle("/设置 私聊 搜 小爱")
	if !strings.Contains(v3217Last(r), "#1 小爱 —— ") || !strings.Contains(v3217Last(r), "· 单独人格") {
		t.Fatalf("search line: %q", v3217Last(r))
	}
	o.Handle("/设置 私聊 #1 人格 默认")
	if !strings.Contains(v3217Last(r), "已恢复为通用人格") || privatePersonality(v3217Peer) != "" {
		t.Fatalf("default reply: %q", v3217Last(r))
	}
	o.Handle("/设置 私聊 #1 人格")
	if !strings.Contains(v3217Last(r), "通用人格（没有单独设置）") {
		t.Fatalf("view after default: %q", v3217Last(r))
	}
	data, _ := os.ReadFile(GROUPS_FILE)
	if strings.Contains(string(data), "private_personalities") {
		t.Fatalf("empty map left behind: %s", data)
	}
}

func TestV3217ParseAndLimits(t *testing.T) {
	o, r := v3217Harness(t, true)
	for _, c := range []struct {
		text             string
		structured, read bool
	}{
		{"/设置 私聊 【小爱】 人格", true, true},
		{"/设置 私聊 【小爱】人格 活泼一点", true, false},
		{"/设置 私聊 #2 人格 默认", true, false},
		{"/设置 私聊 #2 人格", true, true},
		{"/设置 私聊 【小爱】 开", true, false},
	} {
		tokens := osTokens(c.text)
		if osIsStructured(tokens) != c.structured || osIsReadOnly(tokens) != c.read {
			t.Errorf("%s: structured=%v read=%v", c.text, osIsStructured(tokens), osIsReadOnly(tokens))
		}
	}
	o.Handle("/设置 私聊 【小爱】 人格 " + strings.Repeat("长", v3217PersonaMax+1))
	if !strings.Contains(v3217Last(r), "人格太长") || privatePersonality(v3217Peer) != "" {
		t.Fatalf("over-long persona: %q", v3217Last(r))
	}
	if err := updatePrivatePersonality(ownerWxid(), new(string), ""); err == nil {
		t.Fatal("owner persona accepted")
	}
	text := "x"
	if err := updatePrivatePersonality(ownerWxid(), &text, ""); err == nil {
		t.Fatal("owner persona accepted")
	}
	if privatePersonality(ownerWxid()) != "" {
		t.Fatal("owner persona returned")
	}
	o.Handle("/设置 私聊 #9 人格 活泼")
	if !strings.Contains(v3217Last(r), "编号无效") {
		t.Fatalf("stale ref: %q", v3217Last(r))
	}
	o.Handle("/设置")
	if !strings.Contains(v3217Last(r), "人格 <内容>|默认") {
		t.Fatal("help misses the persona lines with flag on")
	}
}

func TestV3217Validation(t *testing.T) {
	for _, bad := range []any{
		"x",
		map[string]any{" wxid_a": map[string]any{"personality": "p"}},
		map[string]any{"wxid_a": map[string]any{"personality": ""}},
		map[string]any{"wxid_a": map[string]any{"personality": 3}},
		map[string]any{"wxid_a": map[string]any{"personality": strings.Repeat("p", v3217PersonaMax+1)}},
		map[string]any{"wxid_a": map[string]any{"personality": "p", "name": 1}},
	} {
		if _v3217_validate_private_personalities(bad) == nil {
			t.Errorf("accepted %#v", bad)
		}
	}
	if err := _v3217_validate_private_personalities(map[string]any{"wxid_a": map[string]any{"personality": "p", "name": "甲"}}); err != nil {
		t.Fatal(err)
	}
}
