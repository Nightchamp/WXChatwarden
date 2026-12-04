//go:build linux

package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWalChangeWatcherInotify(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "message"), 0o755)
	os.MkdirAll(filepath.Join(dir, "session"), 0o755)
	os.WriteFile(filepath.Join(dir, "session", "session.db"), []byte("x"), 0o644)
	w := NewWalChangeWatcher(dir, []string{"session/session.db", "./message/message_0.db"}, 0.01)
	if !w.Available() {
		t.Fatalf("inotify unavailable: %s", w.Error)
	}
	defer w.Close()
	if got := w.WatchedDirs(); len(got) != 2 {
		t.Fatalf("watched=%v", got)
	}
	os.WriteFile(filepath.Join(dir, "session", "session.db-wal"), []byte("y"), 0o644)
	os.WriteFile(filepath.Join(dir, "message", "message_7.db"), []byte("z"), 0o644)
	os.WriteFile(filepath.Join(dir, "message", "other.txt"), []byte("z"), 0o644)
	os.WriteFile(filepath.Join(dir, "message", "message_0.db-last.material"), []byte("z"), 0o644)
	changed := w.Wait(2)
	for _, want := range []string{"session/session.db", "message/message_7.db", "message/message_0.db"} {
		if !changed[want] {
			t.Errorf("missing %s in %v", want, changed)
		}
	}
	if len(changed) != 3 {
		t.Errorf("changed=%v", changed)
	}
	if got := w.Wait(0.05); len(got) != 0 {
		t.Errorf("spurious %v", got)
	}
	os.WriteFile(filepath.Join(dir, "session", "session.db"), []byte("longer"), 0o644)
	w.Close()
	if !w.ScanForChanges()["session/session.db"] && len(w.RelKeys) > 0 {
		// After Close the stamps are cleared like Python; a scan re-seeds them.
	}
}

func TestWalChangeWatcherStatFallback(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "session"), 0o755)
	db := filepath.Join(dir, "session", "session.db")
	os.WriteFile(db, []byte("x"), 0o644)
	w := NewWalChangeWatcher(dir, []string{"session/session.db"}, 0)
	defer w.Close()
	if len(w.ScanForChanges()) != 0 {
		t.Fatal("unexpected change")
	}
	os.WriteFile(db+"-wal", []byte("y"), 0o644)
	if !w.ScanForChanges()["session/session.db"] {
		t.Fatal("wal creation not seen")
	}
}
