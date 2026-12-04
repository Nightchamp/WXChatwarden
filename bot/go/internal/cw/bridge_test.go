package cw

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

// bridgeTestSetup points the bridge at the repository's bot directory and a
// local Python; it skips when no Python with the package is available.
func bridgeTestSetup(t *testing.T) {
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
	if !fileExists(filepath.Join(dir, "pybridge.py")) {
		t.Skip("pybridge.py not found")
	}
	t.Setenv("CW_PYTHON", py)
	t.Setenv("CW_BOT_DIR", dir)
	// Each test gets a fresh helper so a failure cannot leak across tests.
	bridgeMu.Lock()
	if bridgeInst != nil {
		bridgeInst.stdin.Close()
	}
	bridgeInst, bridgeInit, bridgeLastFail = nil, nil, 0
	bridgeMu.Unlock()
}

func TestBridgePlainBackendParity(t *testing.T) {
	bridgeTestSetup(t)
	root := t.TempDir()
	store := filepath.Join(root, "wxid_demo_alice_a1b2", "db_storage")
	for _, rel := range []string{"message/message_0.db", "message/message_1.db", "message/media_0.db", "contact/contact.db", "session/session.db"} {
		p := filepath.Join(store, filepath.FromSlash(rel))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("x"), 0o644)
	}
	os.WriteFile(filepath.Join(store, "message", "message_1.db-wal"), make([]byte, 64), 0o644)
	t.Setenv("CW_PLAIN_DB_DIR", store)
	t.Setenv("CW_ACCOUNT_ID", "")

	goBackend, err := NewPlainBackend()
	if err != nil {
		t.Fatal(err)
	}
	pyBackend, err := newBridgeBackend("chatwarden.db_backend:PlainBackend")
	if err != nil {
		t.Fatal(err)
	}
	check := func(name string, got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: python=%#v go=%#v", name, got, want)
		}
	}
	check("name", pyBackend.Name(), goBackend.Name())
	check("account_id", pyBackend.AccountID(), goBackend.AccountID())
	check("rel_keys", pyBackend.RelKeys(), goBackend.RelKeys())
	check("message_shards", pyBackend.MessageShards(), goBackend.MessageShards())
	check("media_shards", pyBackend.MediaShards(), goBackend.MediaShards())
	check("find_rel_key", pyBackend.FindRelKey("contact.db"), goBackend.FindRelKey("contact.db"))
	check("has_wal_tail", pyBackend.HasWalTail("message/message_1.db"), goBackend.HasWalTail("message/message_1.db"))
	check("has_wal_tail0", pyBackend.HasWalTail("message/message_0.db"), goBackend.HasWalTail("message/message_0.db"))
	for i := 0; i < 2; i++ {
		pp, pc, pm := pyBackend.PathWithStatus("message/message_0.db")
		gp, gc, gm := goBackend.PathWithStatus("message/message_0.db")
		check(fmt.Sprintf("path_with_status[%d]", i), []any{filepath.Clean(pp), pc, pm}, []any{filepath.Clean(gp), gc, gm})
	}
	pp, pc, pm := pyBackend.PathWithStatus("message/missing.db")
	gp, gc, gm := goBackend.PathWithStatus("message/missing.db")
	check("missing", []any{pp, pc, pm}, []any{gp, gc, gm})
	// Kill the helper: the next call restarts it and replays backend.load.
	bridgeMu.Lock()
	old := bridgeInst
	bridgeMu.Unlock()
	old.cmd.Process.Kill()
	for i := 0; i < 200 && !old.isDead(); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !old.isDead() {
		t.Fatal("bridge did not die")
	}
	// Within a second of the death, calls fail fast instead of respawning.
	if err := bridgeCall("sink.default_name", nil, 0, nil); err == nil {
		t.Error("restart did not back off")
	}
	time.Sleep(1100 * time.Millisecond)
	check("rel_keys after restart", pyBackend.RelKeys(), goBackend.RelKeys())
	_, err = pyBackend.DirectQuery("message/message_0.db", "SELECT 1", 1)
	var be *BridgeError
	if !errors.As(err, &be) || be.Type != "DirectQueryUnavailable" {
		t.Errorf("direct_query error = %v", err)
	}
}

func TestBridgeConcurrentAndErrors(t *testing.T) {
	bridgeTestSetup(t)
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var name string
			if err := bridgeCall("sink.default_name", nil, 0, &name); err != nil {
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
	err := bridgeCall("no.such.op", nil, 0, nil)
	var be *BridgeError
	if !errors.As(err, &be) || be.Type != "ValueError" {
		t.Errorf("unknown op error = %v", err)
	}
	if err := bridgeCall("ui.clear_group", map[string]any{"chat": "demo-group"}, 0, nil); err != nil {
		t.Errorf("clear_group: %v", err)
	}
	if got := bridgeValue(mustNumber("9223372036854775807")); got != int64(9223372036854775807) {
		t.Errorf("bridgeValue big int = %#v", got)
	}
}

// TestBridgePrintedJSONIsNotAReply loads a sink that prints reply-shaped
// JSON for every likely request id; the real replies must still win.
func TestBridgePrintedJSONIsNotAReply(t *testing.T) {
	bridgeTestSetup(t)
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
	if err := bridgeCall("sink.load", map[string]any{"spec": "cw_noisy_sink:NoisySink"}, 0, nil); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		args := map[string]any{"chat": "demo-group", "value": "hi", "private": false}
		if err := bridgeCall("sink.send_text", args, 10*time.Second, nil); err != nil {
			t.Fatalf("send_text %d: %v", i, err)
		}
	}
}

func mustNumber(s string) any {
	var v any
	dec := jsonNumberDecoder(s)
	dec.Decode(&v)
	return v
}
