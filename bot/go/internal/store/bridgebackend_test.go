package store

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"wxchatwarden/bot/internal/pybridge"

	"wxchatwarden/bot/internal/pyrt"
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
	if !pyrt.FileExists(filepath.Join(dir, "pybridge.py")) {
		t.Skip("pybridge.py not found")
	}
	t.Setenv("CW_PYTHON", py)
	t.Setenv("CW_BOT_DIR", dir)
	// Each test gets a fresh helper so a failure cannot leak across tests.
	pybridge.Reset()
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
	_, err = pyBackend.DirectQuery("message/message_0.db", "SELECT 1", 1)
	var be *pybridge.Error
	if !errors.As(err, &be) || be.Type != "DirectQueryUnavailable" {
		t.Errorf("direct_query error = %v", err)
	}
}
