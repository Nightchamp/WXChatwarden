package cw

import (
	"reflect"
	"strings"
	"testing"

	"wxchatwarden/bot/internal/pyjson"
)

// TestReferenceURLs mirrors the retired Python link reader smoke test.
func TestReferenceURLs(t *testing.T) {
	saved := REFERENCE_URLS
	REFERENCE_URLS = true
	defer func() { REFERENCE_URLS = saved }()
	cases := []struct {
		text string
		want []string
	}{
		{"介绍一下这个\n  ↳ 回复 Owner: https://code.example.com/demo-user/demo-assistant-G", []string{"https://code.example.com/demo-user/demo-assistant-G"}},
		{"看看https://example.com/a?b=1&c=2。还有（https://x.example/y）和 https://example.com/a?b=1&c=2", []string{"https://example.com/a?b=1&c=2", "https://x.example/y"}},
		{"三个 https://a.example/1 https://b.example/2 https://c.example/3", []string{"https://a.example/1", "https://b.example/2"}},
		{"[链接]\n标题：x\nURL：https://mp.example.org/s/abc_DEF-1\n摘要：..", []string{"https://mp.example.org/s/abc_DEF-1"}},
		{"见 https://a.example/c. 和 \"https://d.example/f\"", []string{"https://a.example/c", "https://d.example/f"}},
		{"HTTPS://UPPER.EXAMPLE http://localhost:8080 没有链接 code.example.com/x/y", nil},
		{"", nil},
		{"https://a.example/" + strings.Repeat("x", 2100), nil},
		{"中文路径 https://wiki.example.org/wiki/微信 结束", []string{"https://wiki.example.org/wiki/微信"}},
	}
	for _, c := range cases {
		if got := referenceURLs(c.text); !reflect.DeepEqual(got, c.want) {
			t.Errorf("referenceURLs(%q) = %q, want %q", c.text, got, c.want)
		}
	}
	if got := linksLogField(LLMResult{"links": "1/1"}); got != " links=1/1" {
		t.Errorf("links field = %q", got)
	}
	if got := linksLogField(LLMResult{}); got != " links=-" {
		t.Errorf("empty links field = %q", got)
	}
	REFERENCE_URLS = false
	if got := referenceURLs(cases[1].text); got != nil {
		t.Errorf("off: referenceURLs = %q", got)
	}
	if got := linksLogField(LLMResult{"links": "1/1"}); got != "" {
		t.Errorf("off: links field = %q", got)
	}
}

func TestWithURLs(t *testing.T) {
	saved := REFERENCE_URLS
	defer func() { REFERENCE_URLS = saved }()
	REFERENCE_URLS = false
	if p := withURLs(pyjson.NewObject(), []string{"https://a.example/x"}); len(p.Values) != 0 {
		t.Errorf("off: payload %v", p.Values)
	}
	REFERENCE_URLS = true
	p := withURLs(pyjson.NewObject().Set("task_kind", "formal"), nil)
	if _, ok := p.Values["urls"]; ok {
		t.Error("no urls: field present")
	}
	p = withURLs(pyjson.NewObject().Set("task_kind", "formal"), []string{"https://a.example/x", "https://b.example", "https://c.example"})
	if got := p.Values["urls"]; !reflect.DeepEqual(got, []string{"https://a.example/x", "https://b.example"}) {
		t.Errorf("urls = %v", got)
	}
	if got := pyjson.MustDumps(p, pyjson.Options{}); got != `{"task_kind": "formal", "urls": ["https://a.example/x", "https://b.example"]}` {
		t.Errorf("payload = %s", got)
	}
}
