// Port of bot/chatwarden/db_reader.py: the message store reader - backend,
// names, snapshots and group resolution. The dbreader_*.go files hold the rest.
package store

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"sync"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

// DBMeta is one message shard's cached descriptor.
type DBMeta struct {
	RelKey       string
	filePath     string
	Tables       map[string]bool
	IDToUsername map[int64]string
	RefreshMode  string
	mu           sync.Mutex
}

// Path and setPath guard filePath: EventsAfter updates it on the runtime
// goroutine while workers read it for lookups.
func (d *DBMeta) Path() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.filePath
}

func (d *DBMeta) setPath(p string) {
	d.mu.Lock()
	d.filePath = p
	d.mu.Unlock()
}

func (d *DBMeta) IDUser(id int64) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.IDToUsername[id]
}

func (d *DBMeta) setIDUser(id int64, user string) {
	d.mu.Lock()
	d.IDToUsername[id] = user
	d.mu.Unlock()
}

// Snapshot is MessageDb.snapshot()'s result.
type Snapshot struct {
	Names          map[string]string
	NamesGen       int64
	DBs            []*DBMeta
	CreatedAt      float64
	ChangedRelKeys []string
	HasChanged     bool
	RefreshedDBs   int
	ReusedDBs      int
	RefreshSeconds float64
}

// ResolvedGroup is resolve_group's result.
type ResolvedGroup struct {
	ChatName     string
	ChatUsername string
	TableName    string
	GroupCfg     pyrt.GroupCfg
}

// PrivateTable is one entry of a resolved private chat's message_tables.
type PrivateTable struct {
	Path         string
	RelKey       string
	IDToUsername map[int64]string
	meta         *DBMeta
}

// ResolvedPrivate is v310_resolve_private's result.
type ResolvedPrivate struct {
	ChatName       string
	ChatUsername   string
	TableName      string
	MessageTables  []PrivateTable
	SendSafe       bool
	SendSafeReason string
}

// PrivateSession is one row of v310_private_sessions.
type PrivateSession struct {
	Username      string
	DisplayName   string
	Unread        int64
	LastTimestamp int64
	LastMsgType   int64
	LastMsgSender string
	Signature     [4]string
}

// GroupRoute is v3128_group_ui_route's result.
type GroupRoute struct {
	ChatUsername          string   `json:"chat_username"`
	UITitle               string   `json:"ui_title"`
	DuplicateTitle        bool     `json:"duplicate_title"`
	SameTitleUsernames    []string `json:"same_title_usernames"`
	UnreadCount           int64    `json:"unread_count"`
	Summary               string   `json:"summary"`
	LastSenderDisplayName string   `json:"last_sender_display_name"`
	LastTimestamp         int64    `json:"last_timestamp"`
	LastLocalID           int64    `json:"last_local_id"`
	LastMsgType           int64    `json:"last_msg_type"`
	LastMsgSubType        int64    `json:"last_msg_sub_type"`
	Status                int64    `json:"status"`
}

// MessageDb is db_reader.MessageDb.
type MessageDb struct {
	sink                     NameSink
	cacheLock                sync.Mutex
	namesMu                  sync.RWMutex
	names                    map[string]string
	namesGen                 int64
	namesAt                  float64
	namesTTL                 float64
	groupMemberNamesByChat   map[string]map[string]string
	resolvedGroupNamesByChat map[string]string
	v333GroupNamesLoaded     bool
	v3171MemberIDsByChat     map[string][]string
	snapshotDBCache          map[string]*DBMeta
	snapshotDBCacheLock      sync.Mutex
	backend                  Backend
	dbDir                    string
	accountRoot              string
	accountWxid              string
	identityMu               sync.RWMutex // guards dbDir, accountRoot, accountWxid
	resourceKeyCache         string
	voiceKeysCache           []string
	voiceKeysLoaded          bool
	directQuery              bool
	sessionKeyCache          string
	sessionKeyLoaded         bool
	privateSessionsMemo      *privateSessionsMemo
	keysMu                   sync.Mutex
}

type privateSessionsMemo struct {
	stamp    string
	namesGen int64
	out      map[string]PrivateSession
}

// NewMessageDb is MessageDb.__init__. sink receives the names the reader
// learns (Python calls core.update_name_map and friends directly).
func NewMessageDb(sink NameSink) (*MessageDb, error) {
	db := &MessageDb{
		sink:                     sink,
		names:                    map[string]string{},
		namesTTL:                 30.0,
		groupMemberNamesByChat:   map[string]map[string]string{},
		resolvedGroupNamesByChat: map[string]string{},
		snapshotDBCache:          map[string]*DBMeta{},
	}
	backend, err := loadBackend()
	if err != nil {
		return nil, err
	}
	db.backend = backend
	db.syncBackend()
	db.directQuery = backend.DirectQueryEnabled()
	pyrt.Log("[v3.30-direct-query] " +
		"enabled=" + pyrt.YesNo(db.directQuery) + " " +
		"backend=" + backend.Name() + " " +
		"mode=readonly query=delta-local-id " +
		"fallback=store-file")
	return db, nil
}

// AccountWxid is MessageDb.account_wxid.
func (db *MessageDb) AccountWxid() string {
	db.identityMu.RLock()
	defer db.identityMu.RUnlock()
	return db.accountWxid
}

// Backend returns the message source.
func (db *MessageDb) Backend() Backend { return db.backend }

// AllKeys is MessageDb.all_keys.
func (db *MessageDb) AllKeys() []string { return db.backend.RelKeys() }

func (db *MessageDb) syncBackend() {
	b := db.backend
	dbDir, accountRoot, accountWxid := b.DBDir(), b.AccountRoot(), b.AccountID()
	db.identityMu.Lock()
	db.dbDir, db.accountRoot, db.accountWxid = dbDir, accountRoot, accountWxid
	db.identityMu.Unlock()
	db.snapshotDBCacheLock.Lock()
	db.snapshotDBCache = map[string]*DBMeta{}
	db.snapshotDBCacheLock.Unlock()
	db.keysMu.Lock()
	db.resourceKeyCache = ""
	db.voiceKeysCache = nil
	db.voiceKeysLoaded = false
	db.keysMu.Unlock()
}

// ReloadKeys is MessageDb.reload_keys.
func (db *MessageDb) ReloadKeys() {
	db.backend.Reload()
	db.syncBackend()
}

// NumericMsgKeys is MessageDb.numeric_msg_keys.
func (db *MessageDb) NumericMsgKeys() []string { return db.backend.MessageShards() }

// UnkeyedNumericShards is MessageDb.unkeyed_numeric_shards.
func (db *MessageDb) UnkeyedNumericShards() []string {
	return db.backend.UnreadableMessageShards()
}

// MaybeRefreshKeys is MessageDb.maybe_refresh_keys.
func (db *MessageDb) MaybeRefreshKeys() bool {
	if !db.backend.MaybeRefresh() {
		return false
	}
	db.syncBackend()
	return true
}

// Names returns the current contact-name map (read-only).
func (db *MessageDb) Names() map[string]string {
	db.namesMu.RLock()
	defer db.namesMu.RUnlock()
	return db.names
}

// RefreshNames is MessageDb.refresh_names.
func (db *MessageDb) RefreshNames(force bool) map[string]string {
	t := pyrt.Monotonic()
	db.namesMu.RLock()
	fresh := !force && len(db.names) > 0 && t-db.namesAt < db.namesTTL
	current := db.names
	db.namesMu.RUnlock()
	if fresh {
		return current
	}

	var names map[string]string
	var groupMemberNames map[string]map[string]string
	gotGroups := false
	func() {
		defer func() { recover() }()
		if path := db.contactDBPath(); path != "" {
			if n, err := loadContactNames(path); err == nil {
				names = n
			}
		}
	}()
	gm, err := db.loadGroupMemberNames()
	if err != nil {
		gm = map[string]map[string]string{}
		pyrt.Log("[v3.33-group-nickname] refresh_failed=yes " +
			"error=" + pyrt.ErrName(err) + " fallback=contact-name")
	}
	groupMemberNames = gm
	gotGroups = true

	if len(names) > 0 {
		db.namesMu.Lock()
		db.names = names
		db.namesGen++
		db.namesAt = t
		db.namesMu.Unlock()
		db.noteNames(names)
	}

	if gotGroups {
		db.cacheLock.Lock()
		changed := !equalNested(groupMemberNames, db.groupMemberNamesByChat)
		db.groupMemberNamesByChat = groupMemberNames
		resolved := make(map[string]string, len(db.resolvedGroupNamesByChat))
		for k, v := range db.resolvedGroupNamesByChat {
			resolved[k] = v
		}
		memberIDs := db.v3171MemberIDsByChat
		loaded := db.v333GroupNamesLoaded
		db.v333GroupNamesLoaded = true
		db.cacheLock.Unlock()
		for chatUsername, chatName := range resolved {
			db.noteGroupMemberNames(chatName, groupMemberNames[chatUsername])
			db.noteGroupMemberIDs(chatName, memberIDs[chatUsername])
		}
		if changed || !loaded {
			aliases := 0
			for _, v := range groupMemberNames {
				aliases += len(v)
			}
			pyrt.Log("[v3.33-group-nickname] loaded=yes " +
				"enabled=" + pyrt.YesNo(_V333_GROUP_NICKNAME_ENABLED) + " " +
				fmt.Sprintf("rooms=%d aliases=%d ", len(groupMemberNames), aliases) +
				"identity=wxid display=group-nickname " +
				"fallback=contact-name")
		}
	}
	return db.Names()
}

func equalNested(a, b map[string]map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok || len(av) != len(bv) {
			return false
		}
		for kk, x := range av {
			if y, ok := bv[kk]; !ok || x != y {
				return false
			}
		}
	}
	return true
}

// V3191DiscardSnapshots is MessageDb.v3191_discard_snapshots.
func (db *MessageDb) V3191DiscardSnapshots() int {
	dropped := db.backend.Discard()
	db.snapshotDBCacheLock.Lock()
	db.snapshotDBCache = map[string]*DBMeta{}
	db.snapshotDBCacheLock.Unlock()
	pyrt.Log(fmt.Sprintf("[v3.191-snapshot-retry] discarded=%d next=full-refresh", dropped))
	return dropped
}

// Snapshot is MessageDb.snapshot. changedRelKeys nil means "unknown".
func (db *MessageDb) Snapshot(forceNames bool, changedRelKeys []string, hasChanged bool, forceMessageRefresh bool) (*Snapshot, error) {
	db.MaybeRefreshKeys()
	var changed map[string]bool
	if hasChanged {
		changed = map[string]bool{}
		for _, v := range changedRelKeys {
			if pystr.Strip(v) != "" {
				changed[normRelKey(v)] = true
			}
		}
	}
	contactChanged := false
	for v := range changed {
		if strings.HasPrefix(v, "contact/contact.db") {
			contactChanged = true
		}
	}
	names := db.RefreshNames(forceNames || contactChanged)
	db.namesMu.RLock()
	gen := db.namesGen
	db.namesMu.RUnlock()

	started := pyrt.Monotonic()
	var dbs []*DBMeta
	refreshed, reused := 0, 0
	live := map[string]bool{}
	// The shard list and shard paths fail the snapshot when the backend
	// raises, as in Python (`DB snapshot error`, then retry), instead of
	// reading as an empty store.
	shards, err := backendMessageShards(db.backend)
	if err != nil {
		return nil, err
	}
	for _, relKey := range shards {
		norm := normRelKey(relKey)
		live[norm] = true
		db.snapshotDBCacheLock.Lock()
		cached := db.snapshotDBCache[norm]
		db.snapshotDBCacheLock.Unlock()

		if !forceMessageRefresh && db.directQuery && cached != nil {
			dbs = append(dbs, cached)
			reused++
			continue
		}
		if hasChanged && !changed[norm] && cached != nil {
			dbs = append(dbs, cached)
			reused++
			continue
		}
		path, cacheChanged, mode, err := backendPathWithStatus(db.backend, relKey)
		if err != nil {
			return nil, err
		}
		if path == "" {
			continue
		}
		if cached != nil && !cacheChanged && cached.Path() == path {
			dbs = append(dbs, cached)
			reused++
			continue
		}
		conn, err := pyrt.OpenSQLite(path)
		if err != nil {
			return nil, err
		}
		tables := map[string]bool{}
		rows, err := conn.Query("SELECT name FROM sqlite_master WHERE type='table' AND name LIKE 'Msg_%'")
		if err != nil {
			conn.Close()
			return nil, err
		}
		for rows.Next() {
			var name string
			if rows.Scan(&name) == nil {
				tables[name] = true
			}
		}
		rows.Close()
		idMap := loadName2IDMaps(conn)
		conn.Close()
		meta := &DBMeta{RelKey: relKey, filePath: path, Tables: tables, IDToUsername: idMap, RefreshMode: mode}
		db.snapshotDBCacheLock.Lock()
		db.snapshotDBCache[norm] = meta
		db.snapshotDBCacheLock.Unlock()
		dbs = append(dbs, meta)
		refreshed++
	}
	db.snapshotDBCacheLock.Lock()
	for k := range db.snapshotDBCache {
		if !live[k] {
			delete(db.snapshotDBCache, k)
		}
	}
	db.snapshotDBCacheLock.Unlock()

	snap := &Snapshot{
		Names:          names,
		NamesGen:       gen,
		DBs:            dbs,
		CreatedAt:      pyrt.Now(),
		HasChanged:     hasChanged,
		RefreshedDBs:   refreshed,
		ReusedDBs:      reused,
		RefreshSeconds: pyrt.Monotonic() - started,
	}
	if hasChanged {
		for k := range changed {
			snap.ChangedRelKeys = append(snap.ChangedRelKeys, k)
		}
		sort.Strings(snap.ChangedRelKeys)
	}
	return snap, nil
}

// ResolveGroup is MessageDb.resolve_group.
func (db *MessageDb) ResolveGroup(cfg pyrt.GroupCfg, snap *Snapshot) (*ResolvedGroup, error) {
	name := pystr.Strip(pyrt.CfgString(cfg, "name"))
	configured := pystr.Strip(pyrt.OrStr(pyrt.CfgString(cfg, "chat_username"), pyrt.CfgString(cfg, "db_username")))
	var username string
	if configured != "" {
		if !strings.Contains(configured, "@chatroom") {
			return nil, pyrt.NewErr("RuntimeError", "group %s: configured chat_username is not a chatroom", pyrt.Repr(name))
		}
		username = configured
	} else {
		var exact []string
		for u, display := range snap.Names {
			if strings.Contains(u, "@chatroom") && pystr.Strip(display) == name {
				exact = append(exact, u)
			}
		}
		switch {
		case len(exact) == 1:
			username = exact[0]
		case len(exact) > 1:
			return nil, pyrt.NewErr("RuntimeError", "group %s: %d exact display-name matches; set chat_username", pyrt.Repr(name), len(exact))
		default:
			folded := pystr.Casefold(name)
			var ci []string
			for u, display := range snap.Names {
				if strings.Contains(u, "@chatroom") && pystr.Casefold(pystr.Strip(display)) == folded {
					ci = append(ci, u)
				}
			}
			if len(ci) == 1 {
				username = ci[0]
			} else {
				prefix := pystr.Strip(pyrt.CfgString(cfg, "name_prefix"))
				var pm []string
				if prefix != "" {
					for u, display := range snap.Names {
						if strings.Contains(u, "@chatroom") && strings.HasPrefix(pystr.Strip(display), prefix) {
							pm = append(pm, u)
						}
					}
				}
				if len(pm) == 1 {
					username = pm[0]
				} else {
					return nil, pyrt.NewErr("RuntimeError", "group %s: could not uniquely resolve DB chatroom identity", pyrt.Repr(name))
				}
			}
		}
	}
	table := "Msg_" + pyrt.Md5hex(username)
	found := false
	for _, m := range snap.DBs {
		if m.Tables[table] {
			found = true
			break
		}
	}
	if !found {
		return nil, pyrt.NewErr("RuntimeError", "group %s: message table %s not found in keyed shards", pyrt.Repr(name), pyrt.Repr(table))
	}
	db.cacheLock.Lock()
	db.resolvedGroupNamesByChat[username] = name
	memberNames := db.groupMemberNamesByChat[username]
	memberIDs := db.v3171MemberIDsByChat[username]
	db.cacheLock.Unlock()
	db.noteGroupMemberNames(name, memberNames)
	db.noteGroupMemberIDs(name, memberIDs)
	return &ResolvedGroup{ChatName: name, ChatUsername: username, TableName: table, GroupCfg: cfg}, nil
}

// MaxLocalID is MessageDb.max_local_id.
func (db *MessageDb) MaxLocalID(resolved *ResolvedGroup, snap *Snapshot) (int64, error) {
	var maxID int64
	for _, m := range snap.DBs {
		if !m.Tables[resolved.TableName] {
			continue
		}
		conn, err := pyrt.OpenSQLite(m.Path())
		if err != nil {
			return 0, err
		}
		var v sql.NullInt64
		err = conn.QueryRow("SELECT MAX(local_id) FROM [" + resolved.TableName + "]").Scan(&v)
		conn.Close()
		if err != nil {
			return 0, err
		}
		if v.Valid && v.Int64 > maxID {
			maxID = v.Int64
		}
	}
	return maxID, nil
}

// AccountRootDir is the account root under identityMu.
func (db *MessageDb) AccountRootDir() string {
	db.identityMu.RLock()
	defer db.identityMu.RUnlock()
	return db.accountRoot
}

// DBDir is the store directory the backend reported, under identityMu.
func (db *MessageDb) DBDir() string {
	db.identityMu.RLock()
	defer db.identityMu.RUnlock()
	return db.dbDir
}

// DirectQueryEnabled reports whether the backend answers direct queries.
func (db *MessageDb) DirectQueryEnabled() bool { return db.directQuery }
