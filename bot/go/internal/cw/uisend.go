// Outgoing delivery: core.py's focus_and_send* family and sinks.py.
//
// The sink is picked by CW_SINK exactly like sinks.load_sink. console and
// jsonl run in Go. "pkg.mod:Class" sinks and the built-in desktop UI path
// (agent_wechat) run in the Python bridge; the UI path keeps the AT-SPI/X11
// code of core.py, and Go passes the per-group title state and exact route
// with every group send so the bridge holds no state of its own besides the
// identity-proven X11 window ids.
package cw

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"wxchatwarden/bot/internal/pybridge"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pystr"
)

const BUILT_IN_UI = "agent_wechat"

// Sink is the sinks.py interface. SendFile returns a short state word.
type Sink interface {
	Name() string
	SendText(chat, text string, private bool) error
	SendImage(chat, path string, private bool) error
	SendFile(chat, path string, private bool) (string, error)
}

type ConsoleSink struct{}

func (ConsoleSink) Name() string { return "console" }

func (ConsoleSink) emit(kind, chat string, private bool, payload string) {
	scope := "group"
	if private {
		scope = "private"
	}
	pyrt.LogMu.Lock()
	pyrt.LogOutput("[sink] " + kind + " -> " + scope + " " + pyrt.Repr(chat) + ": " + payload + "\n")
	pyrt.LogMu.Unlock()
}

func (s ConsoleSink) SendText(chat, text string, private bool) error {
	s.emit("text", chat, private, text)
	return nil
}

func (s ConsoleSink) SendImage(chat, path string, private bool) error {
	s.emit("image", chat, private, path)
	return nil
}

func (s ConsoleSink) SendFile(chat, path string, private bool) (string, error) {
	s.emit("file", chat, private, path)
	return "done", nil
}

type JsonlSink struct {
	path string
	mu   sync.Mutex
}

func NewJsonlSink(path string) *JsonlSink {
	if path == "" {
		path = pyrt.OrStr(os.Getenv("CW_SINK_JSONL"), "outbox.jsonl")
	}
	return &JsonlSink{path: path}
}

func (*JsonlSink) Name() string { return "jsonl" }

func (s *JsonlSink) appendRecord(kind, chat string, private bool, field, value string) error {
	rec := pyjson.NewObject().Set("ts", pyjson.Float(pyrt.Now())).Set("kind", kind).Set("chat", chat).
		Set("private", private).Set(field, value)
	line := pyjson.MustDumps(rec, pyjson.Options{})
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := os.OpenFile(s.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(line + "\n")
	return err
}

func (s *JsonlSink) SendText(chat, text string, private bool) error {
	return s.appendRecord("text", chat, private, "text", text)
}

func (s *JsonlSink) SendImage(chat, path string, private bool) error {
	return s.appendRecord("image", chat, private, "path", path)
}

func (s *JsonlSink) SendFile(chat, path string, private bool) (string, error) {
	return "done", s.appendRecord("file", chat, private, "path", path)
}

// bridgeSink forwards a Python "pkg.mod:Class" sink.
type bridgeSink struct{ name string }

func (b *bridgeSink) Name() string { return b.name }

func (b *bridgeSink) SendText(chat, text string, private bool) error {
	return pybridge.Call("sink.send_text", map[string]any{"chat": chat, "value": text, "private": private}, 0, nil)
}

func (b *bridgeSink) SendImage(chat, path string, private bool) error {
	return pybridge.Call("sink.send_image", map[string]any{"chat": chat, "value": path, "private": private}, 0, nil)
}

func (b *bridgeSink) SendFile(chat, path string, private bool) (string, error) {
	var out any
	err := pybridge.Call("sink.send_file", map[string]any{"chat": chat, "value": path, "private": private}, 0, &out)
	return pyStrAny(out), err
}

func pyStrAny(v any) string {
	if v == nil {
		return "None"
	}
	return pyrt.PyStr(v)
}

var (
	sinkMu   sync.Mutex
	sinkInst Sink
	sinkHave bool
)

func sinkDefaultName() (string, error) {
	if !pybridge.HasLocalModule("deploy_local") {
		return "console", nil
	}
	var name string
	if err := pybridge.Call("sink.default_name", nil, 0, &name); err != nil {
		return "", err
	}
	return pyrt.OrStr(name, "console"), nil
}

func loadSink() (Sink, error) {
	name := pystr.Strip(os.Getenv("CW_SINK"))
	if name == "" {
		n, err := sinkDefaultName()
		if err != nil {
			return nil, err
		}
		name = n
	}
	switch name {
	case BUILT_IN_UI:
		return nil, nil
	case "console":
		return ConsoleSink{}, nil
	case "jsonl":
		return NewJsonlSink(""), nil
	}
	module, class, _ := strings.Cut(name, ":")
	if module == "" || class == "" {
		return nil, pyrt.NewErr("ValueError", "CW_SINK must be console, jsonl, agent_wechat or 'package.module:ClassName'")
	}
	var info struct {
		Name string `json:"name"`
	}
	if err := pybridge.Call("sink.load", map[string]any{"spec": name}, 0, &info); err != nil {
		return nil, err
	}
	return &bridgeSink{name: pyrt.OrStr(info.Name, "custom")}, nil
}

// messageSink is core.message_sink: a nil Sink means the built-in UI path.
// A load failure is returned and retried on the next call, as Python
// re-runs load_sink until one succeeds.
func messageSink() (Sink, error) {
	sinkMu.Lock()
	defer sinkMu.Unlock()
	if sinkHave {
		return sinkInst, nil
	}
	s, err := loadSink()
	if err != nil {
		return nil, err
	}
	sinkInst, sinkHave = s, true
	label := BUILT_IN_UI
	if s != nil {
		label = s.Name()
	}
	pyrt.Log("[sink] outgoing=" + label)
	return s, nil
}

// SetMessageSink replaces the sink (tests and embedding).
func SetMessageSink(s Sink) {
	sinkMu.Lock()
	sinkInst, sinkHave = s, true
	sinkMu.Unlock()
}

// ------------------------------------------------------------ error types

type GroupMutedError struct{ msg string }

func (e *GroupMutedError) Error() string  { return e.msg }
func (e *GroupMutedError) PyName() string { return "GroupMutedError" }

type ImageSendUnconfirmedError struct{ msg string }

func (e *ImageSendUnconfirmedError) Error() string  { return e.msg }
func (e *ImageSendUnconfirmedError) PyName() string { return "ImageSendUnconfirmedError" }

type FileSendUnconfirmedError struct{ msg string }

func (e *FileSendUnconfirmedError) Error() string  { return e.msg }
func (e *FileSendUnconfirmedError) PyName() string { return "FileSendUnconfirmedError" }

// uiErr maps Python exception names coming back from the bridge.
func uiErr(err error) error {
	var be *pybridge.Error
	if !errors.As(err, &be) {
		return err
	}
	switch be.Type {
	case "GroupMutedError":
		return &GroupMutedError{be.Message}
	case "ImageSendUnconfirmedError":
		return &ImageSendUnconfirmedError{be.Message}
	case "FileSendUnconfirmedError":
		return &FileSendUnconfirmedError{be.Message}
	}
	return err
}

// --------------------------------------------------- recent outgoing digest

var (
	recentOutgoingMu sync.Mutex
	recentOutgoing   = map[string]float64{}
)

func noteRecentOutgoingText(chatName, text string) string {
	chat := pystr.Strip(chatName)
	normalized := pystr.Strip(text)
	if chat == "" || normalized == "" {
		return ""
	}
	digest := pyrt.Sha256hex(chat + "\x00" + normalized)
	recentOutgoingMu.Lock()
	recentOutgoing[digest] = pyrt.Monotonic() + _RECENT_OUTGOING_TEXT_TTL_SEC
	recentOutgoingMu.Unlock()
	return digest
}

func forgetRecentOutgoingText(digest string) {
	if digest == "" {
		return
	}
	recentOutgoingMu.Lock()
	delete(recentOutgoing, digest)
	recentOutgoingMu.Unlock()
}

func looksLikeOurMessage(chatName, text string) bool {
	chat := pystr.Strip(chatName)
	normalized := pystr.Strip(text)
	if chat == "" || normalized == "" {
		return false
	}
	digest := pyrt.Sha256hex(chat + "\x00" + normalized)
	t := pyrt.Monotonic()
	recentOutgoingMu.Lock()
	defer recentOutgoingMu.Unlock()
	for k, exp := range recentOutgoing {
		if exp < t {
			delete(recentOutgoing, k)
		}
	}
	return recentOutgoing[digest] >= t
}

// ------------------------------------------------------------- UI bridge

// uiLock is core._UI_LOCK. Go code never re-enters it, so a plain mutex is
// enough; the multi-send helpers hold it across their whole batch.
var uiLock sync.Mutex

// groupExactRouteProvider is runtime._v3128_group_exact_route.
var (
	groupExactRouteMu       sync.Mutex
	groupExactRouteProvider func(logical, currentTitle string) (map[string]any, error)
)

func setGroupExactRouteProvider(fn func(logical, currentTitle string) (map[string]any, error)) {
	groupExactRouteMu.Lock()
	groupExactRouteProvider = fn
	groupExactRouteMu.Unlock()
}

// uiGroupArgs carries the Go-owned title state for one group UI operation.
func uiGroupArgs(chat string, extra map[string]any) (map[string]any, error) {
	logical := pystr.Strip(chat)
	cands := groupUITitleCandidates(logical)
	args := map[string]any{"chat": logical, "titles": cands, "route_provider": false}
	groupExactRouteMu.Lock()
	provider := groupExactRouteProvider
	groupExactRouteMu.Unlock()
	if provider != nil && len(cands) > 0 {
		route, err := provider(logical, cands[0])
		if err != nil {
			return nil, err
		}
		args["route_provider"] = true
		if route != nil {
			args["route"] = route
		}
	}
	for k, v := range extra {
		args[k] = v
	}
	return args, nil
}

type uiGroupReply struct {
	Result   any     `json:"result"`
	Previous *string `json:"previous"`
}

// uiGroupCall runs one group UI op and writes back the previous-title state
// that resolve_group_send_title may have changed.
func uiGroupCall(op, chat string, extra map[string]any, timeout time.Duration) (any, error) {
	args, err := uiGroupArgs(chat, extra)
	if err != nil {
		return nil, err
	}
	var rep uiGroupReply
	logical := pystr.Strip(chat)
	before := previousTitle(logical)
	if err := pybridge.Call(op, args, timeout, &rep); err != nil {
		// resolve_group_send_title may have changed the previous title
		// before the send failed; Python keeps that change.
		var be *pybridge.Error
		if errors.As(err, &be) && be.HasPrevious {
			setPreviousTitleIf(logical, before, be.Previous)
		}
		return nil, uiErr(err)
	}
	setPreviousTitleIf(logical, before, rep.Previous)
	return rep.Result, nil
}

func previousTitle(logical string) string {
	_GROUP_UI_TITLES_LOCK.Lock()
	defer _GROUP_UI_TITLES_LOCK.Unlock()
	return _GROUP_UI_PREVIOUS_TITLES[logical]
}

// setPreviousTitleIf writes back the helper's previous-title result only if
// no rename was recorded while the UI call ran. In Python both happen in
// one process under one lock; here a rename seen by a worker during a long
// send must not be overwritten by the older state the helper started from.
func setPreviousTitleIf(logical, before string, previous *string) {
	_GROUP_UI_TITLES_LOCK.Lock()
	skipped := _GROUP_UI_PREVIOUS_TITLES[logical] != before
	if !skipped {
		if previous == nil || *previous == "" {
			delete(_GROUP_UI_PREVIOUS_TITLES, logical)
		} else {
			_GROUP_UI_PREVIOUS_TITLES[logical] = *previous
		}
	}
	_GROUP_UI_TITLES_LOCK.Unlock()
	if skipped {
		pyrt.Log(fmt.Sprintf("[go-bridge] group=%s previous_title_writeback=skipped reason=renamed-during-send", pyrt.Repr(logical)))
	}
}

func setPreviousTitle(logical string, previous *string) {
	_GROUP_UI_TITLES_LOCK.Lock()
	defer _GROUP_UI_TITLES_LOCK.Unlock()
	if previous == nil || *previous == "" {
		delete(_GROUP_UI_PREVIOUS_TITLES, logical)
	} else {
		_GROUP_UI_PREVIOUS_TITLES[logical] = *previous
	}
}

func uiPrivateCall(op string, args map[string]any, timeout time.Duration) (any, error) {
	var out any
	if err := pybridge.Call(op, args, timeout, &out); err != nil {
		return nil, uiErr(err)
	}
	return out, nil
}

// uiTitleChanged runs after the Go title map changed. Title state travels
// with each group send, so nothing needs to be pushed here.
func uiTitleChanged(string) {}

// uiGroupCleared drops the bridge's exact window binding for a group.
func uiGroupCleared(logical string) {
	if !pybridge.Started() {
		return
	}
	if sink, err := messageSink(); err != nil || sink != nil {
		return
	}
	pybridge.Call("ui.clear_group", map[string]any{"chat": logical}, 10*time.Second, nil)
}

func asSeconds(v any) float64 {
	f, _ := pyrt.Num(v)
	return f
}

const uiTimeout = 5 * time.Minute

// ------------------------------------------------------------ text sends

func focusAndSendUnlocked(chatName, text string) (float64, error) {
	if groupMuted(chatName) {
		return 0, &GroupMutedError{"refusing to send: group " + pyrt.Repr(chatName) + " is muted"}
	}
	normalized := _normalize_outgoing_bot_text(text)
	started := pyrt.Monotonic()
	digest := noteRecentOutgoingText(chatName, normalized)
	sink, err := messageSink()
	if err != nil {
		return 0, err
	}
	if sink != nil {
		if err := sink.SendText(chatName, normalized, false); err != nil {
			forgetRecentOutgoingText(digest)
			return 0, err
		}
		return pyrt.Monotonic() - started, nil
	}
	if _, err := uiGroupCall("ui.group_text", chatName, map[string]any{"text": text}, uiTimeout); err != nil {
		forgetRecentOutgoingText(digest)
		return 0, err
	}
	return pyrt.Monotonic() - started, nil
}

// focusAndSend is core.focus_and_send.
func focusAndSend(chatName, text string) (float64, error) {
	uiLock.Lock()
	defer uiLock.Unlock()
	return focusAndSendUnlocked(chatName, text)
}

func privateFocusAndSendUnlocked(chatName, text string) (float64, error) {
	sink, err := messageSink()
	if err != nil {
		return 0, err
	}
	if sink != nil {
		started := pyrt.Monotonic()
		if err := sink.SendText(chatName, _normalize_outgoing_bot_text(text), true); err != nil {
			return 0, err
		}
		return pyrt.Monotonic() - started, nil
	}
	out, err := uiPrivateCall("ui.private_text", map[string]any{"chat": chatName, "text": text}, uiTimeout)
	return asSeconds(out), err
}

func privateFocusAndSend(chatName, text string) (float64, error) {
	uiLock.Lock()
	defer uiLock.Unlock()
	return privateFocusAndSendUnlocked(chatName, text)
}

// privateFocusAndSendMany returns ok=false when isCurrent turned false.
func privateFocusAndSendMany(chatName string, texts []string, isCurrent func() bool) (float64, bool, error) {
	var items []string
	for _, t := range texts {
		if t != "" {
			items = append(items, t)
		}
	}
	if len(items) == 0 {
		return 0, true, nil
	}
	if len(items) == 1 && isCurrent == nil {
		s, err := privateFocusAndSend(chatName, items[0])
		return s, true, err
	}
	uiLock.Lock()
	defer uiLock.Unlock()
	total := 0.0
	for _, t := range items {
		if isCurrent != nil && !isCurrent() {
			return total, false, nil
		}
		s, err := privateFocusAndSendUnlocked(chatName, t)
		if err != nil {
			return total, true, err
		}
		total += s
	}
	return total, true, nil
}

// ----------------------------------------------------------- image sends

func focusAndSendImage(chatName, imagePath string) (float64, error) {
	uiLock.Lock()
	defer uiLock.Unlock()
	chatName = pystr.Strip(chatName)
	if groupMuted(chatName) {
		return 0, &GroupMutedError{"refusing image send: group " + pyrt.Repr(chatName) + " is muted"}
	}
	if chatName == "" {
		return 0, errors.New("refusing image send: exact chat name is empty")
	}
	imagePath = pystr.Strip(imagePath)
	if imagePath == "" {
		return 0, errors.New("refusing image send: image path is empty")
	}
	sink, err := messageSink()
	if err != nil {
		return 0, err
	}
	if sink != nil {
		started := pyrt.Monotonic()
		if err := sink.SendImage(chatName, imagePath, false); err != nil {
			return 0, err
		}
		return pyrt.Monotonic() - started, nil
	}
	out, err := uiGroupCall("ui.group_image", chatName, map[string]any{"path": imagePath}, uiTimeout)
	return asSeconds(out), err
}

func privateFocusAndSendImage(chatName, imagePath string) (float64, error) {
	uiLock.Lock()
	defer uiLock.Unlock()
	sink, err := messageSink()
	if err != nil {
		return 0, err
	}
	if sink != nil {
		started := pyrt.Monotonic()
		if err := sink.SendImage(chatName, imagePath, true); err != nil {
			return 0, err
		}
		return pyrt.Monotonic() - started, nil
	}
	out, err := uiPrivateCall("ui.private_image", map[string]any{"chat": chatName, "path": imagePath}, uiTimeout)
	return asSeconds(out), err
}

// ------------------------------------------------------------ file sends

// stageSendFile is core.stage_send_file. Staging needs the desktop user's
// uid, so it runs in the bridge unless a non-UI sink is active.
func stageSendFile(source, batch string) (string, error) {
	base := source
	if i := strings.LastIndexAny(base, `/`); i >= 0 {
		base = base[i+1:]
	}
	if _SAFE_FILE_NAME.FullMatch(base) == nil || _SAFE_FILE_BATCH.FullMatch(batch) == nil {
		return "", pyrt.NewErr("ValueError", "unsafe file name or batch")
	}
	sink, err := messageSink()
	if err != nil {
		return "", err
	}
	if sink != nil {
		info, err := os.Lstat(source)
		if err != nil || !info.Mode().IsRegular() {
			return "", pyrt.NewErr("ValueError", "source is not a regular file")
		}
		if info.Size() <= 0 || info.Size() > int64(MAX_SEND_FILE_BYTES) {
			return "", pyrt.NewErr("ValueError", "invalid file size")
		}
		return source, nil
	}
	out, err := uiPrivateCall("ui.stage_file", map[string]any{"source": source, "batch": batch}, time.Minute)
	if err != nil {
		return "", err
	}
	return pyrt.PyStr(out), nil
}

func unstageSendFile(staged string) {
	if sink, err := messageSink(); err != nil || sink != nil {
		return
	}
	uiPrivateCall("ui.unstage_file", map[string]any{"staged": staged}, time.Minute)
}

func focusAndSendFile(chatName, stagedPath string) (string, error) {
	uiLock.Lock()
	defer uiLock.Unlock()
	chatName = pystr.Strip(chatName)
	if chatName == "" {
		return "", errors.New("refusing file send: exact chat name is empty")
	}
	if groupMuted(chatName) {
		return "", &GroupMutedError{"refusing file send: group " + pyrt.Repr(chatName) + " is muted"}
	}
	sink, err := messageSink()
	if err != nil {
		return "", err
	}
	if sink != nil {
		return sink.SendFile(chatName, stagedPath, false)
	}
	out, err := uiGroupCall("ui.group_file", chatName, map[string]any{"path": stagedPath}, uiTimeout)
	return pyStrAny(out), err
}

func privateFocusAndSendFile(chatName, stagedPath string) (string, error) {
	uiLock.Lock()
	defer uiLock.Unlock()
	sink, err := messageSink()
	if err != nil {
		return "", err
	}
	if sink != nil {
		return sink.SendFile(chatName, stagedPath, true)
	}
	out, err := uiPrivateCall("ui.private_file", map[string]any{"chat": chatName, "path": stagedPath}, uiTimeout)
	return pyStrAny(out), err
}

// wechatUIReady is the runtime's check that the desktop client is present
// (core.wechat_ui_main_file().exists()).
// It asks the helper, so a deployment hook that moves the marker still
// applies. If the helper cannot answer, it checks the configured marker
// itself: a helper restart must not read as a logout, which would pause
// ingest and rebaseline away the messages that arrived meanwhile.
func wechatUIReady() bool {
	var ok bool
	if err := pybridge.Call("ui.main_file_exists", nil, 5*time.Second, &ok); err != nil {
		pyrt.Log(fmt.Sprintf("[go-bridge] ui_probe_failed=%s fallback=marker-file", pyrt.ErrName(err)))
		return pyrt.FileExists(UI_MAIN_MARKER_FILE)
	}
	return ok
}
