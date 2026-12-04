// Port of bot/chatwarden/prefilter.py (v3.205 cheap rule layer) and
// bot/chatwarden/slow_ack.py ("still working" notice).
package cw

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

var (
	PREFILTER_MODES      = []string{"off", "shadow", "active"}
	_BRACKET_EMOJI_RE    = pyre.MustCompile(`\[[^\[\]\s]{1,6}\]`)
	_NON_WORD_RE         = pyre.MustCompile(`[\W_]+`)
	_INTERJECTION_RE     = pyre.MustCompile(`^(?:哈|呵|嘿|嘻|嗯|哦|噢|喔|啊|嗷|呜|额|呃|唉|哎|嚯|h|6)+$`)
	_PREFILTER_REACTIONS = pyrt.StrSet("笑死", "笑死我了", "草", "牛", "牛逼", "nb", "绝了", "赞", "顶",
		"离谱", "好家伙", "卧槽", "wc", "lol", "xswl", "yyds")
)

func prefilterMode() string {
	value := strings.ToLower(pystr.Strip(pyrt.EnvStr("CW_PREFILTER", "shadow")))
	if pyrt.ContainsStr(PREFILTER_MODES, value) {
		return value
	}
	return "shadow"
}

// prefilterCompact is prefilter.compact.
func prefilterCompact(text string) string {
	value := _BRACKET_EMOJI_RE.Sub("", text)
	return strings.ToLower(_NON_WORD_RE.Sub("", value))
}

func prefilterReactionOnly(text string) bool {
	value := prefilterCompact(text)
	if value == "" {
		return true
	}
	return _INTERJECTION_RE.Match(value) != nil || _PREFILTER_REACTIONS[value]
}

func prefilterOtherMentions(ev *store.Event, botWxid string) []string {
	own := pystr.Strip(botWxid)
	var out []string
	for _, item := range ev.MentionedWxids {
		item = pystr.Strip(item)
		if item != "" && item != own {
			out = append(out, item)
		}
	}
	return out
}

// prefilterFollowupRule returns why the follow-up classifier can be
// skipped, or "".
func prefilterFollowupRule(ev *store.Event, botWxid string) string {
	if ev == nil {
		return ""
	}
	own := pystr.Strip(botWxid)
	if ev.MentionedWxids != nil {
		for _, item := range ev.MentionedWxids {
			if pystr.Strip(item) == own {
				return ""
			}
		}
	}
	if len(prefilterOtherMentions(ev, botWxid)) > 0 {
		return "mentions-other"
	}
	if prefilterReactionOnly(ev.Text) {
		return "reaction-only"
	}
	return ""
}

// prefilterProactiveRule takes the texts of the judge window.
func prefilterProactiveRule(texts []string, hasVisual bool) string {
	if hasVisual || len(texts) == 0 {
		return ""
	}
	for _, t := range texts {
		if !prefilterReactionOnly(t) {
			return ""
		}
	}
	return "reactions-only"
}

// ------------------------------------------------------------- slow_ack

var VISION_ACK_TEXTS = []string{
	"图我在看了，稍等一下~",
	"收到图了，正在看，马上回你~",
	"这张图我看一下，稍等~",
}

func slowAckVisionDelay() float64 {
	raw := pystr.Strip(pyrt.EnvStr("CW_VISION_SLOW_ACK_SEC", "20"))
	value, ok := pystr.Atof(raw)
	if !ok {
		return 20.0
	}
	if value > 0 {
		return value
	}
	return 0
}

func slowAckVisionText() string {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(len(VISION_ACK_TEXTS))))
	if err != nil {
		return VISION_ACK_TEXTS[0]
	}
	return VISION_ACK_TEXTS[n.Int64()]
}

// SlowAck runs send once after delay unless Finish comes first; Finish
// waits for a notice that has already started.
type SlowAck struct {
	delay float64
	send  func() error
	label string
	mu    sync.Mutex
	done  bool
	timer *time.Timer
	acked bool
}

func NewSlowAck(delay float64, send func() error, label string) *SlowAck {
	return &SlowAck{delay: delay, send: send, label: label}
}

func (s *SlowAck) Start() *SlowAck {
	if s.delay <= 0 {
		return s
	}
	s.timer = time.AfterFunc(time.Duration(s.delay*float64(time.Second)), s.fire)
	return s
}

func (s *SlowAck) fire() {
	s.mu.Lock()
	if s.done {
		s.mu.Unlock()
		return
	}
	s.acked = true
	outcome := "sent"
	func() {
		defer func() {
			if r := recover(); r != nil {
				outcome = "failed:RuntimeError"
			}
		}()
		if err := s.send(); err != nil {
			outcome = "failed:" + pyrt.ErrName(err)
		}
	}()
	s.mu.Unlock()
	pyrt.Log(fmt.Sprintf("[v3.205-slow-ack] %s after=%.0fs notice=%s", s.label, s.delay, outcome))
}

// Finish stops the timer; it returns true if the notice was sent.
func (s *SlowAck) Finish() bool {
	if s.timer != nil {
		s.timer.Stop()
	}
	s.mu.Lock()
	s.done = true
	acked := s.acked
	s.mu.Unlock()
	return acked
}
