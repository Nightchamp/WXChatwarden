package main

import (
	"context"
	"strings"
	"sync"
	"time"
)

const (
	requestTTL  = 15 * time.Minute
	sessionIdle = 30 * time.Minute
)

type session struct {
	slot     chan struct{}
	users    int       // holders and waiters, protected by manager.mu
	used     time.Time // last successful use, protected by manager.mu
	messages []message
	turns    int
}

type manager struct {
	backend   *chatBackend
	turnLimit int
	search    *searcher // nil without CW_SEARCH_CONFIG
	started   time.Time

	mu                sync.Mutex
	seen              map[string]time.Time
	sessions          map[string]*session
	nextSweep         time.Time
	completed, failed int
}

func newManager(backend *chatBackend, turnLimit int) *manager {
	return &manager{
		backend: backend, turnLimit: turnLimit, started: time.Now(),
		seen: make(map[string]time.Time), sessions: make(map[string]*session),
	}
}

func (m *manager) claim(id string) bool {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if !now.Before(m.nextSweep) {
		for key, at := range m.seen {
			if now.Sub(at) > requestTTL {
				delete(m.seen, key)
			}
		}
		for key, s := range m.sessions {
			if s.users == 0 && now.Sub(s.used) > sessionIdle {
				delete(m.sessions, key)
			}
		}
		m.nextSweep = now.Add(time.Minute)
	}
	if at, exists := m.seen[id]; exists && now.Sub(at) <= requestTTL {
		return false
	}
	m.seen[id] = now
	return true
}

func (m *manager) acquire(key string) *session {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[key]
	now := time.Now()
	if s == nil || (s.users == 0 && now.Sub(s.used) > sessionIdle) {
		s = &session{slot: make(chan struct{}, 1), used: now}
		m.sessions[key] = s
	}
	s.users++
	return s
}

func (m *manager) release(s *session, success bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s.users--
	if success {
		s.used = time.Now()
	}
}

func (m *manager) run(ctx context.Context, p profile, history []message, prompt string, media *attachment, tier string, use *webUse) (string, map[string]any, *gatewayError) {
	if m.search != nil && p.searches != 0 {
		if provider := m.search.providers[m.search.current()]; provider != nil {
			text, failure := m.answerWithSearch(ctx, p, provider, history, prompt, tier, use)
			return text, nil, failure
		}
	}
	system := p.system
	hint := ""
	if p.fields != nil {
		hint = schemaHint(p.fields)
		system += "\n\n" + hint
	}
	messages := []message{{"system", system}}
	messages = append(messages, history...)
	messages = append(messages, message{"user", userContent(prompt, media)})
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	deadline, _ := ctx.Deadline()

	for attempt := 0; attempt < 2; attempt++ {
		if time.Until(deadline) < time.Second {
			return "", nil, &gatewayError{504, "timeout"}
		}
		raw, failure := m.backend.complete(ctx, messages, tier, p.fields != nil)
		if failure != nil {
			return "", nil, failure
		}
		text := strings.TrimSpace(thinkBlock.ReplaceAllString(raw, ""))
		if p.fields == nil {
			if text == "" {
				return "", nil, &gatewayError{502, "empty_response"}
			}
			return text, nil, nil
		}
		if result := parseStructured(text, p.fields); result != nil {
			return "", result, nil
		}
		if attempt == 0 {
			truncated := []rune(raw)
			messages = append(messages,
				message{"assistant", string(truncated[:min(len(truncated), 4000)])},
				message{"user", "That was not a valid answer. " + hint})
		}
	}
	return "", nil, &gatewayError{502, "invalid_structured_output"}
}

func (m *manager) withSession(ctx context.Context, t task, p profile, prompt, tier string, use *webUse) (string, int, *gatewayError) {
	s := m.acquire(t.session)
	success := false
	defer func() { m.release(s, success) }()
	select {
	case s.slot <- struct{}{}:
		defer func() { <-s.slot }()
	case <-ctx.Done():
		return "", 0, transportError(ctx.Err())
	}
	if s.turns >= m.turnLimit {
		s.messages = nil
		s.turns = 0
	}
	text, _, failure := m.run(ctx, p, s.messages, prompt, nil, tier, use)
	if failure != nil {
		return "", 0, failure
	}
	s.messages = append(s.messages, message{"user", prompt}, message{"assistant", text})
	s.turns++
	success = true
	return text, s.turns, nil
}

func (m *manager) execute(ctx context.Context, t task) (map[string]any, *gatewayError) {
	if !m.claim(t.id) {
		return nil, &gatewayError{409, "duplicate_request"}
	}
	p := profiles[t.kind]
	tier := t.modelTier(p)
	prompt := filledPrompt(t.prompt, t.modelToken, m.backend.model(tier))
	started := time.Now()
	var text string
	var structured map[string]any
	var failure *gatewayError
	turn := 1
	var use webUse
	if p.reusable {
		text, turn, failure = m.withSession(ctx, t, p, prompt, tier, &use)
	} else {
		text, structured, failure = m.run(ctx, p, nil, prompt, t.media, tier, &use)
	}
	m.mu.Lock()
	if failure == nil {
		m.completed++
	} else {
		m.failed++
	}
	m.mu.Unlock()
	if failure != nil {
		return nil, failure
	}
	image := t.media != nil && imageMIME[t.media.mime]
	audio := t.media != nil && audioFormat[t.media.mime] != ""
	tools := make([]string, use.calls)
	for i := range tools {
		tools[i] = "web_search"
	}
	return map[string]any{
		"ok": true, "request_id": t.id, "task_kind": t.kind,
		"text": text, "structured": structured, "session_turn": turn,
		"duration_ms": time.Since(started).Round(time.Millisecond).Milliseconds(),
		"web_used":    use.succeeded > 0, "tool_count": use.calls, "tools": tools,
		"image_viewed": image, "audio_viewed": audio, "model": m.backend.model(p.tier),
	}, nil
}

func (m *manager) health() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	health := map[string]any{
		"ok": true, "uptime_seconds": time.Since(m.started).Round(time.Second) / time.Second,
		"completed": m.completed, "failed": m.failed, "sessions": len(m.sessions),
		"session_turn_limit": m.turnLimit, "models": m.backend.models,
	}
	if m.search != nil {
		health["search_provider"] = m.search.current()
	}
	return health
}
