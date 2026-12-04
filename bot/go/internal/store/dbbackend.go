// Port of bot/chatwarden/db_backend.py.
package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"wxchatwarden/bot/internal/pybridge"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyre"
)

var (
	_MESSAGE_SHARD = pyre.MustCompile(`^message_(\d+)\.db$`)
	_MEDIA_SHARD   = pyre.MustCompile(`(?:^|/)media_(\d+)\.db$`)
	_ACCOUNT_DIR   = pyre.MustCompile(`^(.+?)_[0-9a-fA-F]{4}$`)
)

func normRelKey(value string) string {
	return strings.TrimLeft(strings.ReplaceAll(value, "\\", "/"), "./")
}

// ErrDirectQueryUnavailable is db_backend.DirectQueryUnavailable.
var ErrDirectQueryUnavailable = pyrt.NewErr("DirectQueryUnavailable", "direct query unavailable")

// Backend is the message-source interface (db_backend.PlainBackend's
// attributes and methods).
type Backend interface {
	Name() string
	DirectQueryEnabled() bool
	DBDir() string
	AccountRoot() string
	AccountID() string
	Reload() error
	MaybeRefresh() bool
	RelKeys() []string
	MessageShards() []string
	UnreadableMessageShards() []string
	FindRelKey(suffix string) string
	MediaShards() []string
	PathWithStatus(relKey string) (path string, changed bool, mode string)
	Path(relKey string) string
	HasWalTail(relKey string) bool
	DirectQuery(relKey, query string, timeout float64) ([]map[string]any, error)
	Discard() int
	// ContactDBPath is the optional contact_db_path(); ok is false when the
	// backend does not provide it.
	ContactDBPath() (string, bool)
}

type stamp struct {
	ok    [2]bool
	mtime [2]int64
	size  [2]int64
}

// PlainBackend reads a directory of readable SQLite stores.
type PlainBackend struct {
	dbDir       string
	accountRoot string
	mu          sync.Mutex
	relKeys     []string
	stamps      map[string]stamp
}

// NewPlainBackend is PlainBackend.__init__.
func NewPlainBackend() (*PlainBackend, error) {
	root := pyrt.Strip(pyrt.EnvStr("CW_PLAIN_DB_DIR", ""))
	if root == "" {
		return nil, errors.New("CW_PLAIN_DB_DIR is not set; point it at a directory of readable SQLite stores")
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return nil, pyrt.NewErr("RuntimeError", "store directory not found: %s", root)
	}
	b := &PlainBackend{dbDir: root, accountRoot: filepath.Dir(filepath.Clean(root)), stamps: map[string]stamp{}}
	b.Reload()
	return b, nil
}

func (b *PlainBackend) Name() string             { return "plain" }
func (b *PlainBackend) DirectQueryEnabled() bool { return false }
func (b *PlainBackend) DBDir() string            { return b.dbDir }
func (b *PlainBackend) AccountRoot() string      { return b.accountRoot }

func (b *PlainBackend) AccountID() string {
	if explicit := pyrt.Strip(pyrt.EnvStr("CW_ACCOUNT_ID", "")); explicit != "" {
		return explicit
	}
	name := filepath.Base(b.accountRoot)
	if m := _ACCOUNT_DIR.Match(name); m != nil {
		return m.Group(1)
	}
	return name
}

func (b *PlainBackend) scan() []string {
	var found []string
	filepath.WalkDir(b.dbDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".db") {
			return nil
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(b.dbDir, path)
		if err == nil {
			found = append(found, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(found)
	return found
}

func (b *PlainBackend) Reload() error {
	keys := b.scan()
	b.mu.Lock()
	b.relKeys = keys
	b.stamps = map[string]stamp{}
	b.mu.Unlock()
	return nil
}

func (b *PlainBackend) MaybeRefresh() bool {
	keys := b.scan()
	b.mu.Lock()
	defer b.mu.Unlock()
	if equalStrings(keys, b.relKeys) {
		return false
	}
	b.relKeys = keys
	b.stamps = map[string]stamp{}
	return true
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (b *PlainBackend) RelKeys() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.relKeys...)
}

func (b *PlainBackend) MessageShards() []string {
	type shard struct {
		n   int
		key string
	}
	var shards []shard
	for _, key := range b.RelKeys() {
		if !strings.HasPrefix(key, "message/") {
			continue
		}
		parts := strings.Split(key, "/")
		if m := _MESSAGE_SHARD.Match(parts[len(parts)-1]); m != nil {
			n, _ := strconv.Atoi(m.Group(1))
			shards = append(shards, shard{n, key})
		}
	}
	sort.SliceStable(shards, func(i, j int) bool {
		if shards[i].n != shards[j].n {
			return shards[i].n < shards[j].n
		}
		return shards[i].key < shards[j].key
	})
	out := make([]string, len(shards))
	for i, s := range shards {
		out[i] = s.key
	}
	return out
}

func (b *PlainBackend) UnreadableMessageShards() []string { return nil }

func (b *PlainBackend) FindRelKey(suffix string) string {
	for _, key := range b.RelKeys() {
		if strings.HasSuffix(key, suffix) {
			return key
		}
	}
	return ""
}

func (b *PlainBackend) MediaShards() []string {
	type shard struct {
		n   int
		key string
	}
	var shards []shard
	for _, key := range b.RelKeys() {
		if m := _MEDIA_SHARD.Search(key); m != nil {
			n, _ := strconv.Atoi(m.Group(1))
			shards = append(shards, shard{n, key})
		}
	}
	sort.SliceStable(shards, func(i, j int) bool {
		if shards[i].n != shards[j].n {
			return shards[i].n < shards[j].n
		}
		return shards[i].key < shards[j].key
	})
	out := make([]string, len(shards))
	for i, s := range shards {
		out[i] = s.key
	}
	return out
}

func fileStamp(path string) stamp {
	var st stamp
	for i, candidate := range []string{path, path + "-wal"} {
		info, err := os.Stat(candidate)
		if err != nil {
			continue
		}
		st.ok[i] = true
		st.mtime[i] = info.ModTime().UnixNano()
		st.size[i] = info.Size()
	}
	return st
}

func (b *PlainBackend) PathWithStatus(relKey string) (string, bool, string) {
	key := normRelKey(relKey)
	path := filepath.Join(b.dbDir, filepath.FromSlash(key))
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", false, "missing-db"
	}
	st := fileStamp(path)
	b.mu.Lock()
	old, ok := b.stamps[key]
	changed := !ok || old != st
	b.stamps[key] = st
	b.mu.Unlock()
	return path, changed, "plain"
}

func (b *PlainBackend) Path(relKey string) string {
	p, _, _ := b.PathWithStatus(relKey)
	return p
}

func (b *PlainBackend) HasWalTail(relKey string) bool {
	wal := filepath.Join(b.dbDir, filepath.FromSlash(normRelKey(relKey))) + "-wal"
	info, err := os.Stat(wal)
	return err == nil && info.Size() > 32
}

func (b *PlainBackend) DirectQuery(string, string, float64) ([]map[string]any, error) {
	return nil, ErrDirectQueryUnavailable
}

func (b *PlainBackend) Discard() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(b.stamps)
	b.stamps = map[string]stamp{}
	return n
}

func (b *PlainBackend) ContactDBPath() (string, bool) { return "", false }

// loadBackend is db_backend.load_backend. A Python backend (a deployment's
// db_backend_local.py or CW_DB_BACKEND=package.module:Class) is reached
// through the Python bridge.
func loadBackend() (Backend, error) {
	spec := pyrt.Strip(pyrt.EnvStr("CW_DB_BACKEND", ""))
	if spec == "" {
		if pybridge.HasLocalModule("db_backend_local") {
			return newBridgeBackend("")
		}
		return NewPlainBackend()
	}
	if spec == "plain" {
		return NewPlainBackend()
	}
	module, class, _ := strings.Cut(spec, ":")
	if module == "" || class == "" {
		return nil, errors.New("CW_DB_BACKEND must be 'plain' or 'package.module:ClassName'")
	}
	return newBridgeBackend(spec)
}
