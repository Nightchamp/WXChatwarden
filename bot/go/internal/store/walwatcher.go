// Port of bot/chatwarden/wal_watcher.py: a small Linux inotify watcher that
// only wakes the DB-native parser. It never copies or archives data.
package store

import (
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"wxchatwarden/bot/internal/pyrt"
)

const (
	_IN_MODIFY      = 0x00000002
	_IN_ATTRIB      = 0x00000004
	_IN_CLOSE_WRITE = 0x00000008
	_IN_MOVED_TO    = 0x00000080
	_IN_CREATE      = 0x00000100
	_IN_DELETE      = 0x00000200
	_IN_DELETE_SELF = 0x00000400
	_IN_MOVE_SELF   = 0x00000800
	_IN_Q_OVERFLOW  = 0x00004000
	_IN_IGNORED     = 0x00008000
	_WATCH_MASK     = _IN_MODIFY | _IN_ATTRIB | _IN_CLOSE_WRITE | _IN_MOVED_TO | _IN_CREATE |
		_IN_DELETE | _IN_DELETE_SELF | _IN_MOVE_SELF
)

type inotifyEvent struct {
	wd   int
	mask uint32
	name string
}

// inotifyHandle is the OS layer (walwatcher_linux.go); elsewhere it is nil.
type inotifyHandle interface {
	addWatch(dir string, mask uint32) (int, error) // ENOENT/ENOTDIR -> (-1, nil)
	poll(timeout time.Duration) (bool, error)
	read() ([]inotifyEvent, error) // empty when nothing is pending
	close()
}

func NormaliseRelKey(value string) string {
	return strings.TrimLeft(strings.ReplaceAll(value, `\`, "/"), "./")
}

type walStamp struct {
	ok    bool
	mtime int64
	size  int64
}

// WalChangeWatcher is wal_watcher.WalChangeWatcher.
type WalChangeWatcher struct {
	DBDir         string
	SettleSeconds float64
	RelKeys       map[string]bool
	ForceFullScan bool
	Error         string
	h             inotifyHandle
	watchByDir    map[string]int
	dirByWatch    map[int]string
	stamps        map[string][5]walStamp
}

func NewWalChangeWatcher(dbDir string, relKeys []string, settle float64) *WalChangeWatcher {
	w := &WalChangeWatcher{
		DBDir: filepath.Clean(dbDir), SettleSeconds: pyrt.MaxF(0, settle), RelKeys: map[string]bool{},
		watchByDir: map[string]int{}, dirByWatch: map[int]string{}, stamps: map[string][5]walStamp{},
	}
	h, err := newInotify()
	if err != nil {
		w.Error = pyrt.ErrName(err) + ": " + err.Error()
		return w
	}
	w.h = h
	w.UpdateRelKeys(relKeys)
	return w
}

func (w *WalChangeWatcher) Available() bool { return w.h != nil }

func (w *WalChangeWatcher) WatchedDirs() []string {
	out := make([]string, 0, len(w.watchByDir))
	for d := range w.watchByDir {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

func (w *WalChangeWatcher) addDir(dir string) error {
	dir = filepath.Clean(dir)
	if _, ok := w.watchByDir[dir]; ok {
		return nil
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil
	}
	wd, err := w.h.addWatch(dir, _WATCH_MASK)
	if err != nil {
		return err
	}
	if wd < 0 {
		return nil
	}
	w.watchByDir[dir] = wd
	w.dirByWatch[wd] = dir
	return nil
}

func walStatStamp(p string) walStamp {
	info, err := os.Stat(p)
	if err != nil {
		return walStamp{}
	}
	return walStamp{true, info.ModTime().UnixNano(), info.Size()}
}

func (w *WalChangeWatcher) stamp(relKey string) [5]walStamp {
	db := filepath.Join(w.DBDir, filepath.FromSlash(relKey))
	return [5]walStamp{
		walStatStamp(db), walStatStamp(db + "-wal"),
		walStatStamp(db + "-first.material"), walStatStamp(db + "-incremental.material"), walStatStamp(db + "-last.material"),
	}
}

func (w *WalChangeWatcher) UpdateRelKeys(relKeys []string) {
	for _, rk := range relKeys {
		norm := NormaliseRelKey(rk)
		if norm == "" {
			continue
		}
		if !w.RelKeys[norm] {
			w.RelKeys[norm] = true
			w.stamps[norm] = w.stamp(norm)
		}
		if w.Available() {
			if err := w.addDir(filepath.Join(w.DBDir, filepath.FromSlash(path.Dir(norm)))); err != nil {
				w.Error = pyrt.ErrName(err) + ": " + err.Error()
				w.ForceFullScan = true
			}
		}
	}
	// A newly created numeric shard can appear between key refreshes.
	if w.Available() {
		if err := w.addDir(filepath.Join(w.DBDir, "message")); err != nil {
			w.Error = pyrt.ErrName(err) + ": " + err.Error()
			w.ForceFullScan = true
		}
	}
}

func (w *WalChangeWatcher) relKeyForEvent(dir, name string) string {
	if name == "" {
		return ""
	}
	switch {
	case strings.HasSuffix(name, ".db-wal"):
		name = name[:len(name)-4]
	case strings.HasSuffix(name, ".db"):
	default:
		found := false
		for _, suffix := range []string{"-first.material", "-incremental.material", "-last.material"} {
			if strings.HasSuffix(name, suffix) {
				name = name[:len(name)-len(suffix)]
				found = true
				break
			}
		}
		if !found || !strings.HasSuffix(name, ".db") {
			return ""
		}
	}
	parent, err := filepath.Rel(w.DBDir, dir)
	if err != nil || parent == ".." || strings.HasPrefix(parent, ".."+string(filepath.Separator)) {
		return ""
	}
	rel := NormaliseRelKey(filepath.ToSlash(filepath.Join(parent, name)))
	if w.RelKeys[rel] {
		return rel
	}
	if strings.HasPrefix(rel, "message/message_") && strings.HasSuffix(rel, ".db") {
		return rel
	}
	return ""
}

func (w *WalChangeWatcher) drain() map[string]bool {
	changed := map[string]bool{}
	if !w.Available() {
		return changed
	}
	for {
		events, err := w.h.read()
		if err != nil {
			w.Error = pyrt.ErrName(err) + ": " + err.Error()
			w.ForceFullScan = true
			w.Close()
			break
		}
		if len(events) == 0 {
			break
		}
		for _, ev := range events {
			if ev.mask&_IN_Q_OVERFLOW != 0 {
				w.ForceFullScan = true
				continue
			}
			if ev.mask&_IN_IGNORED != 0 {
				if dir, ok := w.dirByWatch[ev.wd]; ok {
					delete(w.dirByWatch, ev.wd)
					delete(w.watchByDir, dir)
				}
				w.ForceFullScan = true
				continue
			}
			dir, ok := w.dirByWatch[ev.wd]
			if !ok {
				continue
			}
			if rk := w.relKeyForEvent(dir, ev.name); rk != "" {
				changed[rk] = true
			}
		}
	}
	return changed
}

// ScanForChanges is the cheap stat fallback for a missed notification.
func (w *WalChangeWatcher) ScanForChanges() map[string]bool {
	changed := map[string]bool{}
	for rk := range w.RelKeys {
		current := w.stamp(rk)
		previous, ok := w.stamps[rk]
		if !ok {
			w.stamps[rk] = current
			continue
		}
		if current != previous {
			changed[rk] = true
			w.stamps[rk] = current
		}
	}
	return changed
}

// Wait blocks up to timeout seconds and returns the changed rel keys.
func (w *WalChangeWatcher) Wait(timeout float64) map[string]bool {
	timeout = pyrt.MaxF(0, timeout)
	d := time.Duration(timeout * float64(time.Second))
	if !w.Available() {
		if timeout > 0 {
			time.Sleep(d)
		}
		w.ForceFullScan = true
		return map[string]bool{}
	}
	ready, err := w.h.poll(d)
	if err != nil {
		w.Error = "inotify poll failed"
		w.ForceFullScan = true
		w.Close()
		return map[string]bool{}
	}
	if !ready {
		return map[string]bool{}
	}
	changed := w.drain()
	if w.SettleSeconds > 0 {
		time.Sleep(time.Duration(w.SettleSeconds * float64(time.Second)))
		for k := range w.drain() {
			changed[k] = true
		}
	}
	for rk := range changed {
		w.stamps[rk] = w.stamp(rk)
	}
	return changed
}

func (w *WalChangeWatcher) ConsumeForceFullScan() bool {
	v := w.ForceFullScan
	w.ForceFullScan = false
	return v
}

func (w *WalChangeWatcher) Close() {
	if w.h != nil {
		w.h.close()
		w.h = nil
	}
	w.watchByDir = map[string]int{}
	w.dirByWatch = map[int]string{}
	w.stamps = map[string][5]walStamp{}
}
