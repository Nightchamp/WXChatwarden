package cw

import (
	"strconv"
	"strings"
	"testing"
)

func TestV39ParseShadowDecisionNested(t *testing.T) {
	cases := []struct {
		name, raw, decision, draft, reason string
	}{
		{"plain", `{"decision":"SPEAK","draft":"周末记得带伞","reason":"接话"}`, "SPEAK", "周末记得带伞", "接话"},
		{"nested speak",
			`{"decision":"SPEAK","draft":"{\"decision\":\"SPEAK\",\"draft\":\"周末记得带伞\",\"reason\":\"接话\"}","reason":"外层"}`,
			"SPEAK", "周末记得带伞", "接话"},
		{"nested silent",
			`{"decision":"SPEAK","draft":"{\"decision\":\"SILENT\",\"draft\":\"\",\"reason\":\"不必插话\"}","reason":"外层"}`,
			"SILENT", "", "不必插话"},
		{"nested keeps outer image note",
			`{"decision":"SPEAK","draft":"{\"decision\":\"SPEAK\",\"draft\":\"好看\",\"reason\":\"接话\"}","reason":"图：一只橘猫趴在键盘上；接话"}`,
			"SPEAK", "好看", "图：一只橘猫趴在键盘上；接话"},
		{"silent", `{"decision":"SILENT","draft":"","reason":"不必插话"}`, "SILENT", "", "不必插话"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, dr, r := v39ParseShadowDecision(c.raw)
			if d != c.decision || dr != c.draft || r != c.reason {
				t.Fatalf("got %q %q %q, want %q %q %q", d, dr, r, c.decision, c.draft, c.reason)
			}
		})
	}
}

func TestV39ParseShadowDecisionUnwrapsOneLevelOnly(t *testing.T) {
	inner := `{"decision":"SPEAK","draft":"周末记得带伞","reason":"接话"}`
	mid := `{"decision":"SPEAK","draft":` + jsonQuote(inner) + `,"reason":"中层"}`
	outer := `{"decision":"SPEAK","draft":` + jsonQuote(mid) + `,"reason":"外层"}`
	// Two levels of nesting: one is unwrapped, the rest is protocol JSON, so
	// the decision is INVALID and the caller retries once.
	if d, dr, _ := v39ParseShadowDecision(outer); d != "INVALID" || dr != "" {
		t.Fatalf("got %q %q", d, dr)
	}
	if !v39ProactiveDraftSafe("周末记得带伞") || v39ProactiveDraftSafe(inner) {
		t.Fatal("draft guard")
	}
}

func TestV39ParseShadowDecisionProtocolDraftIsInvalid(t *testing.T) {
	for _, raw := range []string{
		// inner object invalid (empty SPEAK draft)
		`{"decision":"SPEAK","draft":"{\"decision\":\"SPEAK\",\"draft\":\"\",\"reason\":\"接话\"}","reason":"外层"}`,
		// escaped keys followed by trailing text
		`{"decision":"SPEAK","draft":"{\"\\u0064ecision\":\"SPEAK\",\"\\u0064raft\":\"带伞\",\"\\u0072eason\":\"接话\"}\n带伞","reason":"外层"}`,
		// protocol JSON in the middle of a draft
		`{"decision":"SPEAK","draft":"好的 {\"draft\":\"带伞\",\"reason\":\"接话\"} 就这样","reason":"外层"}`,
		// malformed inner objects
		`{"decision":"SPEAK","draft":"可以这么回：{\"decision\":\"SPEAK\",\"draft\":\"带伞\",\"reason\":\"接话\",}","reason":"外层"}`,
		`{"decision":"SPEAK","draft":"{\"decision\":\"SPEAK\",\"draft\":\"带伞\",\"reason\":\"接话\",}","reason":"外层"}`,
		`{"decision":"SPEAK","draft":"{\"version\":1,\"decision\":\"SPEAK\",\"draft\":\"带伞\",\"reason\":\"接话\"}","reason":"外层"}`,
	} {
		if d, dr, _ := v39ParseShadowDecision(raw); d != "INVALID" || dr != "" {
			t.Errorf("%s: got %q %q", raw, d, dr)
		}
	}
}

func jsonQuote(s string) string { return strconv.Quote(s) }

func TestV39ProactiveDraftSafeBlocksProtocol(t *testing.T) {
	blocked := []string{
		`{"decision":"SPEAK","draft":"周末记得带伞","reason":"接话"}`,
		`{"draft": "周末记得带伞"}`,
		`{'decision': 'SPEAK', 'draft': '带伞'}`,
		`可以这么回：{"decision":"SPEAK","draft":"带伞","reason":"接话",}`,
		`"{\"decision\":\"SPEAK\",\"draft\":\"周末带伞\",\"reason\":\"接话\"}"`,
		`{"\u0064ecision":"SPEAK","\u0064raft":"周末记得带伞","\u0072eason":""}`,
		`{"\u0064ecision":"SPEAK","\u0064raft":"带伞","\u0072eason":"接话"}` + "\n带伞",
		`那就 {"draft": "带伞", "reason": "接话"} 吧`,
		strings.Repeat("{}", 20) + ` {"decision":"SPEAK","draft":"带伞","reason":"接话"}`,
		"decision: SPEAK",
		"好的\nreason：接话",
		"SPEAK\n周末记得带伞",
		"```json\n{}\n```",
	}
	for _, s := range blocked {
		if v39ProactiveDraftSafe(s) {
			t.Errorf("draft should be blocked: %q", s)
		}
	}
	allowed := []string{
		"周末记得带伞",
		"这个决定（decision）挺难做的",
		"理由很简单，下雨了",
		"draft 版本先发我看看",
		"I'm in, reason: we already paid.",
		"先定方向, draft: 明天再写",
		"小改一下，“draft”：改成“初稿”就行。",
		"{笑} 这也太巧了",
		`{"draft":true} 这样传就行。`,
		`先发 {"draft":true}，失败时再传 {"reason":"retry"}。`,
		`那就 {"reason": "接话"} 吧`,
		`把 {"draft":true} 发给接口就行。`,
	}
	for _, s := range allowed {
		if !v39ProactiveDraftSafe(s) {
			t.Errorf("draft should pass: %q", s)
		}
	}
}
