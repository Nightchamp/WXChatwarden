// A message-store backend implemented in Python and reached through the helper
// (CW_DB_BACKEND=package.module:Class or a deployment's db_backend_local.py).
package store

import (
	"bytes"
	"encoding/json"
	"sync"

	"wxchatwarden/bot/internal/pybridge"

	"wxchatwarden/bot/internal/pyrt"
)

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
	if err := pybridge.Call("backend.load", map[string]any{"spec": spec}, 0, &info); err != nil {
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
	return pybridge.Call("backend.call", args, 0, out)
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
		return "", false, "", pyrt.NewErr("TypeError", "path_with_status returned %d values, expected 3", len(out))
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
			row[k] = pybridge.Value(v)
		}
	}
	return rows, nil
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
