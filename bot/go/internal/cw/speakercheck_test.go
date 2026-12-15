package cw

import (
	"strings"
	"testing"
)

func TestV3216SpeakerCheck(t *testing.T) {
	for _, on := range []bool{false, true} {
		name := "off"
		if on {
			name = "on"
		}
		t.Run(name, func(t *testing.T) {
			w, _ := imageMemoryHarness(t, false, nil)
			if on {
				t.Setenv("CW_V3216_SPEAKER_CHECK", "1")
			} else {
				t.Setenv("CW_V3216_SPEAKER_CHECK", "0")
			}
			for _, m := range [][2]string{
				{"dbwxid:wxid_demo_alice", "我这周跑了三次步"},
				{"dbwxid:wxid_demo_bob", "周末想去爬山"},
				{"bot", "爬山记得带水"},
				{"dbwxid:wxid_demo_bob", "@机器人 爬山前要热身吗"},
			} {
				if err := saveMessage("测试群A", m[0], m[1]); err != nil {
					t.Fatal(err)
				}
			}

			got := recentContextFor("测试群A", w.cfg(), "wxid_demo_bob")
			lines := strings.Split(got, "\n")
			if len(lines) != 4 {
				t.Fatalf("context = %q", got)
			}
			marked := []bool{false, true, false, true}
			for i, line := range lines {
				has := strings.Contains(line, v3216TriggerMark+"]")
				if has != (on && marked[i]) {
					t.Fatalf("line %d mark=%v: %q", i, has, line)
				}
			}
			if plain := recentContext("测试群A", w.cfg()); strings.Contains(plain, v3216TriggerMark) {
				t.Fatalf("context without a trigger sender is marked: %q", plain)
			}
			if msgs := _wechat_context_messages(got); len(msgs) != 4 || msgs[2].label != "机器人" {
				t.Fatalf("style parser sees %+v", msgs)
			}

			snap := &ContextSnapshot{Context: got, HaveStyle: true, CurrentSender: senderContextLabel("wxid_demo_bob", w.cfg())}
			prompt, _, local := prepareFormalPrompt(w.cfg(), "爬山前要热身吗", "wxid_demo_bob", nil, snap, false)
			if local {
				t.Fatal("prompt answered locally")
			}
			if strings.Contains(prompt, v3216FormalRule) != on {
				t.Fatalf("formal rule present=%v", !on)
			}
			if strings.Contains(w.v39ShadowPrompt(nil, 1, 1, nil), strings.TrimSpace(v3216ProactiveRule)) != on {
				t.Fatalf("proactive rule present=%v", !on)
			}
		})
	}
}

func TestV3216SameSender(t *testing.T) {
	cases := []struct {
		row, trigger string
		want         bool
	}{
		{"dbwxid:wxid_demo_bob", "wxid_demo_bob", true},
		{"wxid_demo_bob", "dbwxid:wxid_demo_bob", true},
		{"dbwxid:wxid_demo_alice", "wxid_demo_bob", false},
		{"bot", "bot", false},
		{"unknown", "unknown", false},
		{"", "", false},
	}
	for _, c := range cases {
		if got := v3216SameSender(c.row, c.trigger); got != c.want {
			t.Errorf("v3216SameSender(%q, %q) = %v", c.row, c.trigger, got)
		}
	}
}
