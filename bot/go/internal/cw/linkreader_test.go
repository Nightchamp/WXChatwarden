package cw

import (
	"reflect"
	"strings"
	"testing"

	"wxchatwarden/bot/internal/pyjson"
)

// TestReferenceURLs mirrors bot/v3_v3210_link_reader_smoke.py.
func TestReferenceURLs(t *testing.T) {
	saved := REFERENCE_URLS
	REFERENCE_URLS = true
	defer func() { REFERENCE_URLS = saved }()
	cases := []struct {
		text string
		want []string
	}{
		{"介绍一下这个\n  ↳ 回复 Owner: https://github.com/demo-user/demo-assistant-G", []string{"https://github.com/demo-user/demo-assistant-G"}},
		{"看看https://example.com/a?b=1&c=2。还有（https://x.org/y）和 https://example.com/a?b=1&c=2", []string{"https://example.com/a?b=1&c=2", "https://x.org/y"}},
		{"三个 https://a.com/1 https://b.com/2 https://c.com/3", []string{"https://a.com/1", "https://b.com/2"}},
		{"[链接]\n标题：x\nURL：https://mp.weixin.qq.com/s/abc_DEF-1\n摘要：..", []string{"https://mp.weixin.qq.com/s/abc_DEF-1"}},
		{"见 https://a.b/c. 和 \"https://d.e/f\"", []string{"https://a.b/c", "https://d.e/f"}},
		{"HTTPS://UPPER.COM http://localhost:8080 没有链接 github.com/x/y", nil},
		{"", nil},
		{"https://a.com/" + strings.Repeat("x", 2100), nil},
		{"中文路径 https://zh.wikipedia.org/wiki/微信 结束", []string{"https://zh.wikipedia.org/wiki/微信"}},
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
	p := withURLs(pyjson.NewObject().Set("task_kind", "formal"), nil)
	if _, ok := p.Values["urls"]; ok {
		t.Error("no urls: field present")
	}
	p = withURLs(pyjson.NewObject().Set("task_kind", "formal"), []string{"https://a.com/x", "https://b.com", "https://c.com"})
	if got := p.Values["urls"]; !reflect.DeepEqual(got, []string{"https://a.com/x", "https://b.com"}) {
		t.Errorf("urls = %v", got)
	}
	if got := pyjson.MustDumps(p, pyjson.Options{}); got != `{"task_kind": "formal", "urls": ["https://a.com/x", "https://b.com"]}` {
		t.Errorf("payload = %s", got)
	}
}
