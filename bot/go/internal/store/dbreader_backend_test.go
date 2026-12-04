package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"wxchatwarden/bot/internal/pybridge"

	"wxchatwarden/bot/internal/pyrt"
)

// failingBackend is a plain store whose error-aware calls fail, as a
// custom backend behind the bridge does when the helper raises.
type failingBackend struct {
	Backend
	shardsErr, pathErr error
}

func (f *failingBackend) MessageShardsErr() ([]string, error) {
	if f.shardsErr != nil {
		return nil, f.shardsErr
	}
	return f.Backend.MessageShards(), nil
}

func (f *failingBackend) PathWithStatusErr(relKey string) (string, bool, string, error) {
	if f.pathErr != nil {
		return "", false, "", f.pathErr
	}
	p, c, m := f.Backend.PathWithStatus(relKey)
	return p, c, m, nil
}

// TestSnapshotBackendFailure: a backend failure fails the snapshot (Python's
// "DB snapshot error") instead of producing a snapshot with no databases.
func TestSnapshotBackendFailure(t *testing.T) {
	store := filepath.Join(t.TempDir(), "wxid_demo_bot", "db_storage")
	os.MkdirAll(filepath.Join(store, "message"), 0o755)
	conn, err := pyrt.OpenSQLite(filepath.Join(store, "message", "message_0.db"))
	if err != nil {
		t.Fatal(err)
	}
	conn.Exec("CREATE TABLE Name2Id(user_name TEXT PRIMARY KEY)")
	conn.Close()
	t.Setenv("CW_PLAIN_DB_DIR", store)
	t.Setenv("CW_ACCOUNT_ID", "wxid_demo_bot")
	t.Setenv("CW_DB_BACKEND", "")
	db, err := NewMessageDb(NameSink{})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := db.Snapshot(true, nil, false, true)
	if err != nil || snap == nil || len(snap.DBs) == 0 {
		t.Fatalf("plain snapshot: %v, %+v", err, snap)
	}
	boom := &pybridge.Error{Type: "OSError", Message: "store not ready"}
	for _, fb := range []*failingBackend{{Backend: db.backend, shardsErr: boom}, {Backend: db.backend, pathErr: boom}} {
		db.backend = fb
		if _, err := db.Snapshot(true, nil, false, true); !errors.Is(err, boom) {
			t.Errorf("snapshot with failing backend: err = %v", err)
		}
		db.backend = fb.Backend
	}
}
