// Package pybridge is the client for bot/pybridge.py, one long-lived Python
// helper for the parts that stay in Python: custom message sources and
// deployment hooks, SILK voice decoding, and the desktop-automation sink.
// Requests and replies are JSON lines; requests may overlap. A helper that
// dies is restarted on the next call (after a one-second back-off) and the
// recorded load calls are replayed.
package pybridge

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

	"wxchatwarden/bot/internal/pyrt"
)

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
type Error struct {
	Type    string
	Message string
	// Previous is the group previous-title state a failed UI op left
	// behind; HasPrevious is false when the reply carried none.
	Previous    *string
	HasPrevious bool
}

func (e *Error) Error() string  { return e.Type + ": " + e.Message }
func (e *Error) PyName() string { return e.Type }

// botDir is the directory holding bot.py and the chatwarden package.
func BotDir() string {
	if d := pyrt.Strip(pyrt.EnvStr("CW_BOT_DIR", "")); d != "" {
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
		if pyrt.FileExists(filepath.Join(c, "pybridge.py")) && pyrt.FileExists(filepath.Join(c, "chatwarden", "__init__.py")) {
			return filepath.Clean(c)
		}
	}
	return "/opt/chatwarden/bot"
}

// bridgeHasLocalModule reports whether a deployment provides the optional
// chatwarden/<name>.py hook.
func HasLocalModule(name string) bool {
	pkg := filepath.Join(BotDir(), "chatwarden")
	return pyrt.FileExists(filepath.Join(pkg, name+".py")) || pyrt.FileExists(filepath.Join(pkg, name, "__init__.py"))
}

func pythonExe() string {
	if p := pyrt.Strip(pyrt.EnvStr("CW_PYTHON", "")); p != "" {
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
		if pyrt.Monotonic()-diedAt < 1.0 {
			return nil, errors.New("python bridge exited")
		}
	}
	if t := pyrt.Monotonic(); bridgeLastFail > 0 && t-bridgeLastFail < 1.0 {
		return nil, errors.New("python bridge exited")
	}
	b, err := startBridge()
	if err != nil {
		bridgeLastFail = pyrt.Monotonic()
		return nil, err
	}
	restarted := bridgeInst != nil
	bridgeInst = b
	if restarted {
		for _, c := range bridgeInit {
			if err := b.call(c.op, c.args, time.Minute, nil); err != nil {
				pyrt.Log(fmt.Sprintf("[go-bridge] replay_failed op=%s error=%s", c.op, pyrt.ErrName(err)))
			}
		}
		pyrt.Log(fmt.Sprintf("[go-bridge] restarted replayed=%d", len(bridgeInit)))
	}
	return b, nil
}

func startBridge() (*pyBridge, error) {
	dir := BotDir()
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
	pyrt.Log(fmt.Sprintf("[go-bridge] started pid=%d", cmd.Process.Pid))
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
	b.diedAt = pyrt.Monotonic()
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
	pyrt.Log("[go-bridge] exited")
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
				be := &Error{Type: rep.Error.Type, Message: rep.Error.Message}
				if len(rep.Error.Previous) > 0 {
					be.HasPrevious = true
					json.Unmarshal(rep.Error.Previous, &be.Previous)
				}
				return be
			}
			return &Error{Type: "RuntimeError", Message: "bridge call failed"}
		}
		if out != nil && len(rep.Result) > 0 {
			return json.Unmarshal(rep.Result, out)
		}
		return nil
	case <-timer:
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
		return pyrt.NewErr("TimeoutError", "python bridge %s timed out", op)
	}
}

// bridgeCall starts the bridge if needed and runs one operation.
func Call(op string, args map[string]any, timeout time.Duration, out any) error {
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

// bridgeValue restores SQLite cell types: integers stay exact int64 (server
// ids exceed float64 precision) and {"$b64": ...} is a BLOB.
func Value(v any) any {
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

func jsonNumberDecoder(s string) *json.Decoder {
	dec := json.NewDecoder(bytes.NewReader([]byte(s)))
	dec.UseNumber()
	return dec
}

// resetBridge stops the helper and forgets the recorded load calls, so the
// next call starts a fresh one. Tests use it to isolate themselves.
func Reset() {
	bridgeMu.Lock()
	defer bridgeMu.Unlock()
	if bridgeInst != nil {
		bridgeInst.stdin.Close()
	}
	bridgeInst, bridgeInit, bridgeLastFail = nil, nil, 0
}

// bridgeStarted reports whether the helper has been started.
func Started() bool {
	bridgeMu.Lock()
	defer bridgeMu.Unlock()
	return bridgeInst != nil
}
