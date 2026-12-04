package pybridge

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"wxchatwarden/bot/internal/pyrt"
)

// setup points the helper at the repository's bot directory and a local
// Python with sqlite3; it skips when there is none. Each test starts from a
// fresh helper.
func setup(t *testing.T) {
	t.Helper()
	py := os.Getenv("CW_PYTHON")
	if py == "" {
		for _, name := range []string{"python3", "python"} {
			// Windows may resolve python3 to an installer stub.
			if p, err := exec.LookPath(name); err == nil && exec.Command(p, "-c", "import sqlite3").Run() == nil {
				py = p
				break
			}
		}
	}
	if py == "" {
		t.Skip("no python available")
	}
	dir, _ := filepath.Abs(filepath.Join("..", "..", ".."))
	if !pyrt.FileExists(filepath.Join(dir, "pybridge.py")) {
		t.Skip("pybridge.py not found")
	}
	t.Setenv("CW_PYTHON", py)
	t.Setenv("CW_BOT_DIR", dir)
	Reset()
	t.Cleanup(Reset)
}

// noisySink writes a sink module that prints reply-shaped JSON for every
// likely request id, and returns its import spec.
func noisySink(t *testing.T) string {
	t.Helper()
	mod := t.TempDir()
	src := `import json
class NoisySink:
    name = 'noisy'
    def send_text(self, chat, text, private=False):
        for i in range(1, 200):
            print(json.dumps({'id': i, 'ok': False, 'error': {'type': 'Fake', 'message': 'printed'}}))
`
	if err := os.WriteFile(filepath.Join(mod, "cw_noisy_sink.py"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PYTHONPATH", mod)
	return "cw_noisy_sink:NoisySink"
}

func sendText() error {
	return Call("sink.send_text", map[string]any{"chat": "demo-group", "value": "hi", "private": false}, 10*time.Second, nil)
}

func TestConcurrentCallsAndErrors(t *testing.T) {
	setup(t)
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var name string
			if err := Call("sink.default_name", nil, 0, &name); err != nil {
				errs <- err
				return
			}
			if name == "" {
				errs <- errors.New("empty sink name")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	err := Call("no.such.op", nil, 0, nil)
	var be *Error
	if !errors.As(err, &be) || be.Type != "ValueError" {
		t.Errorf("unknown op error = %v", err)
	}
	if err := Call("ui.clear_group", map[string]any{"chat": "demo-group"}, 0, nil); err != nil {
		t.Errorf("clear_group: %v", err)
	}
	if !Started() {
		t.Error("Started() = false after calls")
	}
}

func TestValueKeepsBigIntegers(t *testing.T) {
	var v any
	if err := jsonNumberDecoder("9223372036854775807").Decode(&v); err != nil {
		t.Fatal(err)
	}
	if got := Value(v); got != int64(9223372036854775807) {
		t.Errorf("Value(big int) = %#v", got)
	}
}

// TestPrintedJSONIsNotAReply: printed lines never resolve a pending call.
func TestPrintedJSONIsNotAReply(t *testing.T) {
	setup(t)
	if err := Call("sink.load", map[string]any{"spec": noisySink(t)}, 0, nil); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err := sendText(); err != nil {
			t.Fatalf("send_text %d: %v", i, err)
		}
	}
}

// plainStore makes a small plain message store and points CW_PLAIN_DB_DIR
// at it.
func plainStore(t *testing.T) {
	t.Helper()
	store := filepath.Join(t.TempDir(), "wxid_demo_alice_a1b2", "db_storage")
	for _, rel := range []string{"message/message_0.db", "contact/contact.db"} {
		p := filepath.Join(store, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CW_PLAIN_DB_DIR", store)
	t.Setenv("CW_ACCOUNT_ID", "")
}

func relKeys(t *testing.T) []string {
	t.Helper()
	var keys []string
	if err := Call("backend.call", map[string]any{"method": "rel_keys"}, 0, &keys); err != nil {
		t.Fatalf("rel_keys: %v", err)
	}
	return keys
}

// TestRestartBacksOffAndReplaysLoads kills the helper: calls fail fast for
// a second, then the next call starts a new helper that has the backend and
// the sink loaded again.
func TestRestartBacksOffAndReplaysLoads(t *testing.T) {
	setup(t)
	plainStore(t)
	sink := noisySink(t) // sets PYTHONPATH, so before the helper starts
	if err := Call("backend.load", map[string]any{"spec": "chatwarden.db_backend:PlainBackend"}, 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := Call("sink.load", map[string]any{"spec": sink}, 0, nil); err != nil {
		t.Fatal(err)
	}
	before := relKeys(t)
	if len(before) != 2 {
		t.Fatalf("rel_keys before restart = %v", before)
	}
	bridgeMu.Lock()
	old := bridgeInst
	bridgeMu.Unlock()
	old.cmd.Process.Kill()
	for i := 0; i < 200 && !old.isDead(); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !old.isDead() {
		t.Fatal("helper did not die")
	}
	if err := sendText(); err == nil {
		t.Error("call within a second of the death did not back off")
	}
	time.Sleep(1100 * time.Millisecond)
	if err := sendText(); err != nil {
		t.Errorf("send_text after restart (sink.load replayed): %v", err)
	}
	if after := relKeys(t); !reflect.DeepEqual(after, before) {
		t.Errorf("rel_keys after restart (backend.load replayed) = %v, want %v", after, before)
	}
	bridgeMu.Lock()
	restarted := bridgeInst != old
	bridgeMu.Unlock()
	if !restarted {
		t.Error("helper was not restarted")
	}
}
