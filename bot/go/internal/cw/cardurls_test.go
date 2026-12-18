package cw

import (
	"html"
	"reflect"
	"testing"

	"wxchatwarden/bot/internal/pyrt"
	"wxchatwarden/bot/internal/store"
)

const cardTestURL = "https://mp.example.org/s?__biz=AAA&mid=1&idx=1&sn=abc#rd"

func cardTestXML(appType, url string) string {
	return `<?xml version="1.0"?><msg><appmsg appid="" sdkver="0"><title>一篇虚构的文章</title>` +
		`<des>虚构摘要</des><type>` + appType + `</type><url>` + html.EscapeString(url) + `</url></appmsg></msg>`
}

func cardQuoteXML(referType, content string) string {
	return `<msg><appmsg appid="" sdkver="0"><title>这篇讲了什么</title><type>57</type>` +
		`<refermsg><type>` + referType + `</type><svrid>9001</svrid><fromusr>wxid_member_a</fromusr>` +
		`<chatusr>wxid_member_a</chatusr><displayname>成员甲</displayname>` +
		`<content>` + html.EscapeString(content) + `</content></refermsg></appmsg></msg>`
}

func cardEnv(t *testing.T, on bool) {
	t.Helper()
	saved := REFERENCE_URLS
	REFERENCE_URLS = true
	t.Cleanup(func() { REFERENCE_URLS = saved })
	if on {
		t.Setenv("CW_V3221_CARD_URLS", "1")
	} else {
		t.Setenv("CW_V3221_CARD_URLS", "")
	}
}

func TestCardLinkURL(t *testing.T) {
	cases := []struct {
		raw, want string
	}{
		{cardTestXML("5", cardTestURL), cardTestURL},
		{"wxid_member_a:\n" + cardTestXML("5", cardTestURL), cardTestURL},
		{cardTestXML("5", "http://mp.example.org/s/plain"), "http://mp.example.org/s/plain"},
		{cardTestXML("6", cardTestURL), ""},
		{cardTestXML("5", "javascript:alert(1)"), ""},
		{cardTestXML("5", "https://a.example/有 空格"), ""},
		{cardTestXML("5", ""), ""},
		{"不是 XML", ""},
		{`<appmsg appid=""><type>5</type><url>https://mp.example.org/s/bare</url></appmsg>`, "https://mp.example.org/s/bare"},
		{`<!DOCTYPE x><msg><appmsg><type>5</type><url>https://a.example/x</url></appmsg></msg>`, ""},
	}
	for _, c := range cases {
		if got := cardLinkURL(c.raw); got != c.want {
			t.Errorf("cardLinkURL(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}

func TestV3221WithCardURLs(t *testing.T) {
	quote := &store.Event{LocalID: 7, RawContent: cardQuoteXML("49", "wxid_member_a:\n"+cardTestXML("5", cardTestURL))}
	cfg := pyrt.GroupCfg{"name": "测试群"}

	cardEnv(t, false)
	if got := v3221WithCardURLs(cfg, quote, "group=x"); len(got) != 1 {
		t.Fatalf("off: cfg changed: %v", got)
	}

	cardEnv(t, true)
	got := v3221WithCardURLs(cfg, quote, "group=x")
	if !reflect.DeepEqual(got[cardURLsKey], []string{cardTestURL}) {
		t.Fatalf("quote: card urls = %v", got[cardURLsKey])
	}
	if _, ok := cfg[cardURLsKey]; ok {
		t.Fatal("original cfg changed")
	}
	if got := v3221MergeCardURLs(referenceURLs("看看 https://a.example/x"), got); !reflect.DeepEqual(got, []string{"https://a.example/x", cardTestURL}) {
		t.Errorf("merged = %v", got)
	}
	if got := v3221MergeCardURLs([]string{"https://a.example/x", "https://b.example/y"}, got); len(got) != 2 {
		t.Errorf("limit: %v", got)
	}
	if got := v3221MergeCardURLs([]string{cardTestURL}, got); !reflect.DeepEqual(got, []string{cardTestURL}) {
		t.Errorf("dedupe: %v", got)
	}
	if got := v3221MergeCardURLs(nil, cfg); got != nil {
		t.Errorf("no card urls: %v", got)
	}

	// A quoted text message or file card names no link.
	for _, raw := range []string{cardQuoteXML("1", cardTestURL), cardQuoteXML("49", cardTestXML("6", cardTestURL))} {
		if got := v3221WithCardURLs(cfg, &store.Event{RawContent: raw}, "group=x"); len(got) != 1 {
			t.Errorf("no card link expected for %q: %v", raw, got)
		}
	}

	// The adjacent card follows the quoted one; duplicates collapse.
	adj := &store.Event{RawContent: "@机器人 这篇讲了什么"}
	adj.Set(adjacentCardURLKey, "https://mp.example.org/s/other")
	if got := v3221WithCardURLs(cfg, adj, "group=x"); !reflect.DeepEqual(got[cardURLsKey], []string{"https://mp.example.org/s/other"}) {
		t.Errorf("adjacent: %v", got[cardURLsKey])
	}
	quote.Set(adjacentCardURLKey, cardTestURL)
	if got := v3221WithCardURLs(cfg, quote, "group=x"); !reflect.DeepEqual(got[cardURLsKey], []string{cardTestURL}) {
		t.Errorf("duplicate: %v", got[cardURLsKey])
	}

	REFERENCE_URLS = false
	if got := v3221WithCardURLs(cfg, quote, "group=x"); len(got) != 1 {
		t.Errorf("link reading off: %v", got)
	}
}

func TestV3221AdjacentCardURL(t *testing.T) {
	for _, on := range []bool{false, true} {
		cardEnv(t, on)
		card := &store.Event{LocalID: 1, RawContent: cardTestXML("5", cardTestURL)}
		w := &GroupWorker{chatName: "测试群", adjacentQuoteMaxAge: 60, recentApp: map[string]*recentAppEntry{
			"wxid_member_a": {card, pyrt.Monotonic(), "[链接]\n标题：一篇虚构的文章", 5},
		}}
		ev := &store.Event{LocalID: 2, SenderUsername: "wxid_member_a"}
		if ctx := w.matchAdjacentAppContext(ev); ctx == "" {
			t.Fatal("adjacent context missing")
		}
		want := ""
		if on {
			want = cardTestURL
		}
		if got := ev.GetString(adjacentCardURLKey); got != want {
			t.Errorf("on=%v: adjacent url = %q, want %q", on, got, want)
		}
	}
}

// A cut-off copy of the card link in the quote preview must not take one
// of the two link slots.
func TestV3221ReferenceURLsSkipsPreview(t *testing.T) {
	cardEnv(t, true)
	current := "看看这个 https://a.example/x 和引用的文章\n  ↳ 回复 成员甲: 一篇虚构的文章 虚构摘要 5 https://mp.example.org/s?__biz=AAA&amp;mid=1&amp;i..."
	ev := &store.Event{LocalID: 3, RawContent: cardQuoteXML("49", cardTestXML("5", cardTestURL))}
	cfg := v3221WithCardURLs(pyrt.GroupCfg{}, ev, "group=x")
	if got := v3221ReferenceURLs(current, cfg); !reflect.DeepEqual(got, []string{"https://a.example/x", cardTestURL}) {
		t.Errorf("urls = %q", got)
	}
	// Without card links the search is unchanged (preview included).
	if got, want := v3221ReferenceURLs(current, pyrt.GroupCfg{}), referenceURLs(current); !reflect.DeepEqual(got, want) || len(got) != 2 {
		t.Errorf("no card: %q, want %q", got, want)
	}
}

// Only the rendered preview line is cut, not the same words typed inline.
func TestV3221ReferenceURLsKeepsInlineMarker(t *testing.T) {
	cardEnv(t, true)
	ev := &store.Event{LocalID: 4, RawContent: "@机器人 看看"}
	ev.Set(adjacentCardURLKey, cardTestURL)
	cfg := v3221WithCardURLs(pyrt.GroupCfg{}, ev, "group=x")
	current := "帮我看看“↳ 回复”这个符号在 https://a.example/guide 的用法"
	if got := v3221ReferenceURLs(current, cfg); !reflect.DeepEqual(got, []string{"https://a.example/guide", cardTestURL}) {
		t.Errorf("urls = %q", got)
	}
}

// Without a quoted card, a typed line that looks like the preview is kept.
func TestV3221ReferenceURLsAdjacentKeepsAllLines(t *testing.T) {
	cardEnv(t, true)
	ev := &store.Event{LocalID: 5, RawContent: "@机器人 对照一下"}
	ev.Set(adjacentCardURLKey, cardTestURL)
	cfg := v3221WithCardURLs(pyrt.GroupCfg{}, ev, "group=x")
	current := "@机器人 对照一下\n  ↳ 回复格式说明 https://a.example/guide"
	if got := v3221ReferenceURLs(current, cfg); !reflect.DeepEqual(got, []string{"https://a.example/guide", cardTestURL}) {
		t.Errorf("urls = %q", got)
	}
}

// The research prompt keeps the full quoted card link even when a pasted
// link and the cut-off preview copy come first.
func TestV3221ResearchURLs(t *testing.T) {
	cardEnv(t, true)
	ev := &store.Event{LocalID: 6, RawContent: cardQuoteXML("49", cardTestXML("5", cardTestURL))}
	cfg := v3221WithCardURLs(pyrt.GroupCfg{}, ev, "group=x")
	prompt := "历史：成员乙 https://b.example/old\n深度调查这篇，再对照 https://a.example/x\n  ↳ 回复 成员甲: 一篇虚构的文章 https://mp.example.org/s?__biz=AAA&amp;mid=1&amp;i..."
	if got := v3221ResearchURLs(prompt, cfg); !reflect.DeepEqual(got, []string{cardTestURL, "https://b.example/old"}) {
		t.Errorf("urls = %q", got)
	}
	cut := "对照 https://a.example/x\n  ↳ 回复 成员甲: https://mp.example.org/s?__biz=AAA&amp;mid=1&amp;i..."
	if got := v3221ResearchURLs(cut, cfg); !reflect.DeepEqual(got, []string{cardTestURL, "https://a.example/x"}) {
		t.Errorf("cut copy: %q", got)
	}
	if got, want := v3221ResearchURLs(prompt, pyrt.GroupCfg{}), referenceURLs(prompt); !reflect.DeepEqual(got, want) {
		t.Errorf("no card: %q, want %q", got, want)
	}
}
