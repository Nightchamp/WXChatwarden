package cw

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// The Python bridge runs bot/pybridge.py as one long-lived helper for the
// parts that stay in Python: custom message sources and local hooks, SILK
// voice decoding, and the desktop-automation sink. Requests and replies are
// JSON lines; requests may overlap.

var (
	bridgeMu   sync.Mutex
	bridgeInst *pyBridge
	// bridgeInit holds the load ops (backend.load, sink.load) that set up
	// Python-side state; a restarted bridge replays them before serving.
	bridgeInit     []bridgeInitCall
	bridgeLastFail float64
)

type bridgeInitCall struct {
	op   string
	args map[string]any
}

type pyBridge struct {
	mu      sync.Mutex // guards next, pending, dead and diedAt
	writeMu sync.Mutex // serialises writes to stdin; never held with mu
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	next    int64
	pending map[int64]chan bridgeReply
	dead    error
	diedAt  float64
}

// bridgeReplyMark starts every reply line. Anything else on the helper's
// stdout is text printed by Python code and goes to the log, even when it
// happens to be JSON.
const bridgeReplyMark = '\x1e'

type bridgeReply struct {
	ID     int64           `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Type     string          `json:"type"`
		Message  string          `json:"message"`
		Previous json.RawMessage `json:"previous"`
	} `json:"error"`
}

// BridgeError is an exception raised on the Python side.
type BridgeError struct {
	Type    string
	Message string
	// Previous is the group previous-title state a failed UI op left
	// behind; HasPrevious is false when the reply carried none.
	Previous    *string
	HasPrevious bool
}

func (e *BridgeError) Error() string  { return e.Type + ": " + e.Message }
func (e *BridgeError) PyName() string { return e.Type }

// botDir is the directory holding bot.py and the chatwarden package.
func botDir() string {
	if d := strip(envStr("CW_BOT_DIR", "")); d != "" {
		return d
	}
	candidates := []string{"/opt/chatwarden/bot"}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates, filepath.Join(dir, "bot"), filepath.Join(dir, "..", "bot"), filepath.Join(dir, ".."))
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(wd, "bot"), wd, filepath.Join(wd, "..", ".."), filepath.Join(wd, "..", "..", ".."))
	}
	for _, c := range candidates {
		if fileExists(filepath.Join(c, "pybridge.py")) && fileExists(filepath.Join(c, "chatwarden", "__init__.py")) {
			return filepath.Clean(c)
		}
	}
	return "/opt/chatwarden/bot"
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// bridgeHasLocalModule reports whether a deployment provides the optional
// chatwarden/<name>.py hook.
func bridgeHasLocalModule(name string) bool {
	pkg := filepath.Join(botDir(), "chatwarden")
	return fileExists(filepath.Join(pkg, name+".py")) || fileExists(filepath.Join(pkg, name, "__init__.py"))
}

func pythonExe() string {
	if p := strip(envStr("CW_PYTHON", "")); p != "" {
		return p
	}
	return "python3"
}

// bridge returns the running helper, starting (or restarting after it
// died) as needed. A restart replays the recorded load ops.
func bridge() (*pyBridge, error) {
	bridgeMu.Lock()
	defer bridgeMu.Unlock()
	if b := bridgeInst; b != nil {
		b.mu.Lock()
		dead, diedAt := b.dead != nil, b.diedAt
		b.mu.Unlock()
		if !dead {
			return b, nil
		}
		// Back off after a helper that started and then died, so a helper
		// that crashes on start cannot turn every call into a new process.
		if monotonic()-diedAt < 1.0 {
			return nil, errors.New("python bridge exited")
		}
	}
	if t := monotonic(); bridgeLastFail > 0 && t-bridgeLastFail < 1.0 {
		return nil, errors.New("python bridge exited")
	}
	b, err := startBridge()
	if err != nil {
		bridgeLastFail = monotonic()
		return nil, err
	}
	restarted := bridgeInst != nil
	bridgeInst = b
	if restarted {
		for _, c := range bridgeInit {
			if err := b.call(c.op, c.args, time.Minute, nil); err != nil {
				log(fmt.Sprintf("[go-bridge] replay_failed op=%s error=%s", c.op, errName(err)))
			}
		}
		log(fmt.Sprintf("[go-bridge] restarted replayed=%d", len(bridgeInit)))
	}
	return b, nil
}

func startBridge() (*pyBridge, error) {
	dir := botDir()
	cmd := exec.Command(pythonExe(), "-B", filepath.Join(dir, "pybridge.py"))
	cmd.Dir = dir
	cmd.Env = os.Environ()
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	b := &pyBridge{cmd: cmd, stdin: stdin, pending: map[int64]chan bridgeReply{}}
	go b.readLoop(stdout)
	log(fmt.Sprintf("[go-bridge] started pid=%d", cmd.Process.Pid))
	return b, nil
}

func (b *pyBridge) isDead() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dead != nil
}

func (b *pyBridge) readLoop(r io.Reader) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 1<<20), 64<<20)
	for scanner.Scan() {
		line := scanner.Bytes()
		var rep bridgeReply
		if len(line) == 0 || line[0] != bridgeReplyMark || json.Unmarshal(line[1:], &rep) != nil {
			// Anything printed by Python code goes to our log as-is.
			os.Stdout.Write(append(append([]byte(nil), line...), '\n'))
			continue
		}
		b.mu.Lock()
		ch := b.pending[rep.ID]
		delete(b.pending, rep.ID)
		b.mu.Unlock()
		if ch != nil {
			ch <- rep
		}
	}
	err := errors.New("python bridge exited")
	b.mu.Lock()
	b.dead = err
	b.diedAt = monotonic()
	for id, ch := range b.pending {
		close(ch)
		delete(b.pending, id)
	}
	b.mu.Unlock()
	// The loop also ends on a read error (such as an over-long line) while
	// the helper still runs: stop it, so it cannot block on a full pipe or
	// keep driving the UI next to its replacement, and unblock writers.
	b.stdin.Close()
	if b.cmd.Process != nil {
		b.cmd.Process.Kill()
	}
	b.cmd.Wait()
	log("[go-bridge] exited")
}

// call runs one bridge operation and decodes its result into out.
func (b *pyBridge) call(op string, args map[string]any, timeout time.Duration, out any) error {
	b.mu.Lock()
	if b.dead != nil {
		b.mu.Unlock()
		return b.dead
	}
	b.next++
	id := b.next
	ch := make(chan bridgeReply, 1)
	b.pending[id] = ch
	b.mu.Unlock()
	payload, err := json.Marshal(map[string]any{"id": id, "op": op, "args": args})
	if err == nil {
		// Written outside mu: a helper that stops reading blocks only the
		// writers, and its death closes stdin, which ends the write.
		b.writeMu.Lock()
		_, err = b.stdin.Write(append(payload, '\n'))
		b.writeMu.Unlock()
	}
	if err != nil {
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
		return err
	}
	var timer <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timer = t.C
	}
	select {
	case rep, ok := <-ch:
		if !ok {
			return errors.New("python bridge exited")
		}
		if !rep.OK {
			if rep.Error != nil {
				be := &BridgeError{Type: rep.Error.Type, Message: rep.Error.Message}
				if len(rep.Error.Previous) > 0 {
					be.HasPrevious = true
					json.Unmarshal(rep.Error.Previous, &be.Previous)
				}
				return be
			}
			return &BridgeError{Type: "RuntimeError", Message: "bridge call failed"}
		}
		if out != nil && len(rep.Result) > 0 {
			return json.Unmarshal(rep.Result, out)
		}
		return nil
	case <-timer:
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
		return newErr("TimeoutError", "python bridge %s timed out", op)
	}
}

// bridgeCall starts the bridge if needed and runs one operation.
func bridgeCall(op string, args map[string]any, timeout time.Duration, out any) error {
	b, err := bridge()
	if err != nil {
		return err
	}
	err = b.call(op, args, timeout, out)
	if err == nil && (op == "backend.load" || op == "sink.load") {
		bridgeMu.Lock()
		bridgeInit = append(bridgeInit, bridgeInitCall{op, args})
		bridgeMu.Unlock()
	}
	return err
}

// bridgeBackend forwards the Backend interface to a Python backend object.
type bridgeBackend struct {
	spec        string
	name        string
	direct      bool
	dbDir       string
	accountRoot string
	accountID   string
	hasContact  bool
	infoMu      sync.Mutex // guards dbDir and accountRoot, refreshed by MaybeRefresh/Reload
}

func newBridgeBackend(spec string) (*bridgeBackend, error) {
	var info struct {
		Name        string `json:"name"`
		Direct      bool   `json:"direct_query_enabled"`
		DBDir       string `json:"db_dir"`
		AccountRoot string `json:"account_root"`
		AccountID   string `json:"account_id"`
		HasContact  bool   `json:"has_contact_db_path"`
	}
	if err := bridgeCall("backend.load", map[string]any{"spec": spec}, 0, &info); err != nil {
		return nil, err
	}
	return &bridgeBackend{spec: spec, name: info.Name, direct: info.Direct, dbDir: info.DBDir,
		accountRoot: info.AccountRoot, accountID: info.AccountID, hasContact: info.HasContact}, nil
}

func (b *bridgeBackend) do(method string, args map[string]any, out any) error {
	if args == nil {
		args = map[string]any{}
	}
	args["method"] = method
	return bridgeCall("backend.call", args, 0, out)
}

func (b *bridgeBackend) Name() string             { return b.name }
func (b *bridgeBackend) DirectQueryEnabled() bool { return b.direct }
func (b *bridgeBackend) DBDir() string {
	b.infoMu.Lock()
	defer b.infoMu.Unlock()
	return b.dbDir
}

func (b *bridgeBackend) AccountRoot() string {
	b.infoMu.Lock()
	defer b.infoMu.Unlock()
	return b.accountRoot
}

func (b *bridgeBackend) AccountID() string {
	var id string
	if b.do("account_id", nil, &id) == nil {
		return id
	}
	return b.accountID
}

func (b *bridgeBackend) refreshInfo() {
	var info struct {
		DBDir       string `json:"db_dir"`
		AccountRoot string `json:"account_root"`
	}
	if b.do("info", nil, &info) == nil {
		b.infoMu.Lock()
		b.dbDir, b.accountRoot = info.DBDir, info.AccountRoot
		b.infoMu.Unlock()
	}
}

func (b *bridgeBackend) Reload() error {
	err := b.do("reload", nil, nil)
	b.refreshInfo()
	return err
}

func (b *bridgeBackend) MaybeRefresh() bool {
	var changed bool
	if b.do("maybe_refresh", nil, &changed) != nil {
		return false
	}
	if changed {
		b.refreshInfo()
	}
	return changed
}

func (b *bridgeBackend) list(method string) []string {
	var out []string
	b.do(method, nil, &out)
	return out
}

func (b *bridgeBackend) RelKeys() []string       { return b.list("rel_keys") }
func (b *bridgeBackend) MessageShards() []string { return b.list("message_shards") }
func (b *bridgeBackend) UnreadableMessageShards() []string {
	return b.list("unreadable_message_shards")
}
func (b *bridgeBackend) MediaShards() []string { return b.list("media_shards") }

func (b *bridgeBackend) FindRelKey(suffix string) string {
	var out *string
	b.do("find_rel_key", map[string]any{"suffix": suffix}, &out)
	if out == nil {
		return ""
	}
	return *out
}

func (b *bridgeBackend) PathWithStatus(relKey string) (string, bool, string) {
	path, changed, mode, err := b.PathWithStatusErr(relKey)
	if err != nil {
		return "", false, "bridge-error"
	}
	return path, changed, mode
}

// PathWithStatusErr is PathWithStatus with the backend's exception.
func (b *bridgeBackend) PathWithStatusErr(relKey string) (string, bool, string, error) {
	var out []any
	if err := b.do("path_with_status", map[string]any{"rel_key": relKey}, &out); err != nil {
		return "", false, "", err
	}
	if len(out) != 3 {
		return "", false, "", newErr("TypeError", "path_with_status returned %d values, expected 3", len(out))
	}
	path, _ := out[0].(string)
	changed, _ := out[1].(bool)
	mode, _ := out[2].(string)
	return path, changed, mode, nil
}

func (b *bridgeBackend) Path(relKey string) string {
	var out *string
	b.do("path", map[string]any{"rel_key": relKey}, &out)
	if out == nil {
		return ""
	}
	return *out
}

func (b *bridgeBackend) HasWalTail(relKey string) bool {
	var out bool
	b.do("has_wal_tail", map[string]any{"rel_key": relKey}, &out)
	return out
}

func (b *bridgeBackend) DirectQuery(relKey, query string, timeout float64) ([]map[string]any, error) {
	var raw json.RawMessage
	if err := b.do("direct_query", map[string]any{"rel_key": relKey, "sql": query, "timeout": timeout}, &raw); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var rows []map[string]any
	if err := dec.Decode(&rows); err != nil {
		return nil, err
	}
	for _, row := range rows {
		for k, v := range row {
			row[k] = bridgeValue(v)
		}
	}
	return rows, nil
}

// bridgeValue restores SQLite cell types: integers stay exact int64 (server
// ids exceed float64 precision) and {"$b64": ...} is a BLOB.
func bridgeValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		f, _ := x.Float64()
		return f
	case map[string]any:
		if s, ok := x["$b64"].(string); ok && len(x) == 1 {
			if data, err := base64.StdEncoding.DecodeString(s); err == nil {
				return data
			}
		}
	}
	return v
}

func (b *bridgeBackend) Discard() int {
	var n int
	b.do("discard", nil, &n)
	return n
}

func (b *bridgeBackend) ContactDBPath() (string, bool) {
	if !b.hasContact {
		return "", false
	}
	var out *string
	if b.do("contact_db_path", nil, &out) != nil || out == nil {
		return "", true
	}
	return *out, true
}

func jsonNumberDecoder(s string) *json.Decoder {
	dec := json.NewDecoder(bytes.NewReader([]byte(s)))
	dec.UseNumber()
	return dec
}

// MessageShardsErr is MessageShards with the backend's exception.
func (b *bridgeBackend) MessageShardsErr() ([]string, error) {
	var out []string
	err := b.do("message_shards", nil, &out)
	return out, err
}

// backendErrs is implemented by backends whose calls can fail (the bridge);
// the plain store cannot.
type backendErrs interface {
	MessageShardsErr() ([]string, error)
	PathWithStatusErr(relKey string) (string, bool, string, error)
}

func backendMessageShards(b Backend) ([]string, error) {
	if e, ok := b.(backendErrs); ok {
		return e.MessageShardsErr()
	}
	return b.MessageShards(), nil
}

func backendPathWithStatus(b Backend, relKey string) (string, bool, string, error) {
	if e, ok := b.(backendErrs); ok {
		return e.PathWithStatusErr(relKey)
	}
	path, changed, mode := b.PathWithStatus(relKey)
	return path, changed, mode, nil
}
