// Port of bot/chatwarden/groups_config.py and the settings helpers of
// core.py that read groups.json.
package cw

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pystr"
)

var (
	_GROUPS_CONFIG_WRITE_LOCK  sync.Mutex
	_V3170_SETTINGS_CACHE_LOCK sync.Mutex
	settingsCacheMtime         int64
	settingsCacheHave          bool
	settingsCacheRaw           map[string]any
)

func sessionKeyForChat(chatName string) string {
	return "wechat:group:" + sha256hex(chatName)[:20]
}

func normalizeSessionKey(value any, chatName string) string {
	v := pystr.Strip(pyStr(orAny(value, "")))
	if v == "" {
		return sessionKeyForChat(chatName)
	}
	for _, r := range v {
		if r > 0x7f {
			log("group " + repr(chatName) + " has non-ASCII session_key; using deterministic hash instead")
			return sessionKeyForChat(chatName)
		}
	}
	return v
}

func readGroupsRaw() (*pyjson.Object, []byte, error) {
	data, err := os.ReadFile(GROUPS_FILE)
	if err != nil {
		return nil, nil, err
	}
	v, err := pyjson.Loads(data)
	if err != nil {
		return nil, data, newErr("JSONDecodeError", "%v", err)
	}
	obj, ok := v.(*pyjson.Object)
	if !ok {
		return nil, data, errors.New("groups.json root must be an object")
	}
	return obj, data, nil
}

// loadGroupsConfig is groups_config.load_groups_config.
func loadGroupsConfig() ([]GroupCfg, error) {
	if _, err := os.Stat(GROUPS_FILE); err != nil {
		return nil, errors.New("groups.json missing; pure v3 requires explicit group config")
	}
	data, err := os.ReadFile(GROUPS_FILE)
	if err != nil {
		return nil, err
	}
	v, err := pyjson.Loads(data)
	if err != nil {
		return nil, newErr("JSONDecodeError", "%v", err)
	}
	return normalizeGroupsConfig(v)
}

func lenCode(s string) int { return pystr.Len(s) }

// normalizeGroupsConfig is groups_config._normalize_groups_config. raw is
// a pyjson tree (*pyjson.Object at the root).
func normalizeGroupsConfig(rawV any) ([]GroupCfg, error) {
	root, ok := rawV.(*pyjson.Object)
	if !ok {
		return nil, errors.New("groups.json root must be an object")
	}
	if v, present := root.Get("private_nonowner_enabled"); present {
		if _, ok := v.(bool); !ok {
			return nil, errors.New("groups.json private_nonowner_enabled must be a boolean")
		}
	}
	if v, present := root.Get("private_runtime_privacy_enabled"); present {
		if _, ok := v.(bool); !ok {
			return nil, errors.New("groups.json private_runtime_privacy_enabled must be a boolean")
		}
	}
	pc, _ := root.Get("private_contacts")
	if err := _v3193_validate_private_contacts(pyjson.ToPlain(pc)); err != nil {
		return nil, err
	}
	rawGroups, _ := root.Get("groups")
	list, ok := rawGroups.([]any)
	if !ok {
		return nil, errors.New("groups.json groups must be a list")
	}
	var groups []GroupCfg
	seen := map[string]bool{}
	seenUsernames := map[string]string{}
	for _, it := range list {
		itemObj, ok := it.(*pyjson.Object)
		if !ok {
			return nil, errors.New("each group config must be an object")
		}
		item := pyjson.ToPlain(itemObj).(map[string]any)
		name := pystr.Strip(cfgString(item, "name"))
		if name == "" {
			return nil, errors.New("group name cannot be empty")
		}
		if seen[name] {
			return nil, newErr("RuntimeError", "duplicate group name: %s", repr(name))
		}
		seen[name] = true
		n := copyMap(item)
		n["name"] = name
		if v, ok := item["enabled"]; ok {
			n["enabled"] = truthy(v)
		} else {
			n["enabled"] = true
		}
		n["pending"] = truthy(item["pending"])
		n["session_key"] = normalizeSessionKey(item["session_key"], name)
		personality := pystr.Strip(cfgString(item, "personality"))
		if lenCode(personality) > 2000 {
			return nil, newErr("RuntimeError", "group %s personality exceeds 2000 characters", repr(name))
		}
		n["personality"] = personality
		var defaultPersonality string
		if v, ok := item["default_personality"]; ok {
			defaultPersonality = pystr.Strip(pyStr(v))
		} else {
			defaultPersonality = personality
		}
		if lenCode(defaultPersonality) > 2000 {
			return nil, newErr("RuntimeError", "group %s default_personality exceeds 2000 characters", repr(name))
		}
		n["default_personality"] = defaultPersonality
		namePrefix := pystr.Strip(cfgString(item, "name_prefix"))
		if lenCode(namePrefix) > 200 {
			return nil, newErr("RuntimeError", "group %s name_prefix exceeds 200 characters", repr(name))
		}
		if namePrefix != "" {
			n["name_prefix"] = namePrefix
		}
		if v, ok := item["muted"]; ok {
			b, isB := v.(bool)
			if !isB {
				return nil, newErr("RuntimeError", "group %s muted must be a boolean", repr(name))
			}
			n["muted"] = b
		}
		for _, key := range []string{"proactive_any_bot_cooldown_sec", "proactive_send_cooldown_sec"} {
			v, ok := item[key]
			if !ok {
				continue
			}
			f, okf := pyFloatOf(v)
			if !okf {
				return nil, newErr("RuntimeError", "group %s %s must be numeric", repr(name), key)
			}
			if !(f >= 0 && f <= 86400) {
				return nil, newErr("RuntimeError", "group %s %s must be between 0 and 86400 seconds", repr(name), key)
			}
			n[key] = pyjson.Float(f)
		}
		for _, key := range []string{"member_labels", "verified_members"} {
			v := orAny(item[key], map[string]any{})
			m, ok := v.(map[string]any)
			if !ok {
				return nil, newErr("RuntimeError", "group %s %s must be an object", repr(name), key)
			}
			clean := map[string]any{}
			for k, x := range m {
				if s := pystr.Strip(pyStr(x)); s != "" {
					clean[k] = s
				}
			}
			n[key] = clean
		}
		chatUsername := pystr.Strip(orStr(cfgString(item, "chat_username"), cfgString(item, "db_username")))
		if chatUsername != "" {
			if !strings.Contains(chatUsername, "@chatroom") {
				return nil, newErr("RuntimeError", "group %s chat_username is not a chatroom", repr(name))
			}
			if prev, ok := seenUsernames[chatUsername]; ok {
				return nil, newErr("RuntimeError", "duplicate chat_username %s: %s and %s", repr(chatUsername), repr(prev), repr(name))
			}
			seenUsernames[chatUsername] = name
			n["chat_username"] = chatUsername
		}
		groups = append(groups, n)
	}
	var enabled []GroupCfg
	for _, g := range groups {
		if g["enabled"] == true {
			enabled = append(enabled, g)
		}
	}
	if len(enabled) == 0 {
		return nil, errors.New("groups.json has no enabled groups")
	}
	return enabled, nil
}

func groupConfigMtime() (int64, bool) {
	info, err := os.Stat(GROUPS_FILE)
	if err != nil {
		return 0, false
	}
	return info.ModTime().UnixNano(), true
}

func groupsJSONText(raw *pyjson.Object) string {
	return pyjson.MustDumps(raw, pyjson.Options{Indent: 2}) + "\n"
}

// writeGroupsFileAtomic is core._write_groups_file_atomic.
func writeGroupsFileAtomic(raw *pyjson.Object, sourceInfo os.FileInfo, tmp string) error {
	defer os.Remove(tmp)
	if err := os.WriteFile(tmp, []byte(groupsJSONText(raw)), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, sourceInfo.Mode().Perm()|(sourceInfo.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky))); err != nil {
		return err
	}
	if err := chownLike(tmp, sourceInfo); err != nil {
		return err
	}
	if err := os.Rename(tmp, GROUPS_FILE); err != nil {
		return err
	}
	// File timestamps are only millisecond-granular (jiffies on Linux, the
	// clock tick on Windows), so a read right after this write can see the
	// same mtime as the cached copy. Drop the cache instead of trusting it.
	_V3170_SETTINGS_CACHE_LOCK.Lock()
	settingsCacheHave = false
	_V3170_SETTINGS_CACHE_LOCK.Unlock()
	return nil
}

func groupsTmp(tag string) string {
	base := filepath.Base(GROUPS_FILE)
	return filepath.Join(filepath.Dir(GROUPS_FILE), fmt.Sprintf(".%s.%s-%d.tmp", base, tag, os.Getpid()))
}

func objGroups(raw *pyjson.Object) ([]any, bool) {
	v, _ := raw.Get("groups")
	list, ok := v.([]any)
	return list, ok
}

func objStr(o *pyjson.Object, key string) string {
	v, _ := o.Get(key)
	if !truthy(pyjson.ToPlain(v)) {
		return ""
	}
	return pyStr(pyjson.ToPlain(v))
}

// AutoRegisterResult is auto_register_group_config's result.
type AutoRegisterResult struct {
	Created bool
	Group   GroupCfg
}

func autoRegisterGroupConfig(chatUsername, displayName string) (*AutoRegisterResult, error) {
	chatUsername = pystr.Strip(chatUsername)
	displayName = pystr.Strip(displayName)
	if chatUsername == "" || !strings.Contains(chatUsername, "@chatroom") {
		return nil, errors.New("auto-register requires an exact chatroom username")
	}
	if displayName == "" {
		return nil, errors.New("auto-register requires a non-empty group title")
	}
	_GROUPS_CONFIG_WRITE_LOCK.Lock()
	defer _GROUPS_CONFIG_WRITE_LOCK.Unlock()
	info, err := os.Stat(GROUPS_FILE)
	if err != nil {
		return nil, err
	}
	raw, _, err := readGroupsRaw()
	if err != nil {
		return nil, err
	}
	groups, ok := objGroups(raw)
	if !ok {
		return nil, errors.New("groups.json groups must be a list")
	}
	used := map[string]bool{}
	for _, it := range groups {
		item, ok := it.(*pyjson.Object)
		if !ok {
			continue
		}
		existing := pystr.Strip(orStr(objStr(item, "chat_username"), objStr(item, "db_username")))
		if existing == chatUsername {
			return &AutoRegisterResult{Created: false, Group: pyjson.ToPlain(item).(map[string]any)}, nil
		}
	}
	for _, it := range groups {
		if item, ok := it.(*pyjson.Object); ok {
			used[pystr.Strip(objStr(item, "name"))] = true
		}
	}
	logical := displayName
	if used[logical] {
		suffix := sha256hex(chatUsername)[:8]
		logical = displayName + " [" + suffix + "]"
		counter := 2
		for used[logical] {
			logical = fmt.Sprintf("%s [%s-%d]", displayName, suffix, counter)
			counter++
		}
	}
	item := pyjson.NewObject().
		Set("name", logical).
		Set("enabled", true).
		Set("pending", true).
		Set("chat_username", chatUsername).
		Set("session_key", sessionKeyForChat(logical)).
		Set("personality", _AUTO_GROUP_DEFAULT_PERSONALITY).
		Set("default_personality", _AUTO_GROUP_DEFAULT_PERSONALITY).
		Set("member_labels", pyjson.NewObject()).
		Set("verified_members", pyjson.NewObject()).
		Set("auto_registered", true).
		Set("muted", true)
	raw.Set("groups", append(groups, item))
	tmp := filepath.Join(filepath.Dir(GROUPS_FILE), fmt.Sprintf(".%s.autoreg-%d-%d.tmp", filepath.Base(GROUPS_FILE), os.Getpid(), goid()))
	if err := writeGroupsFileAtomic(raw, info, tmp); err != nil {
		return nil, err
	}
	return &AutoRegisterResult{Created: true, Group: pyjson.ToPlain(item).(map[string]any)}, nil
}

func findGroupObj(raw *pyjson.Object, name string) *pyjson.Object {
	groups, _ := objGroups(raw)
	for _, it := range groups {
		if item, ok := it.(*pyjson.Object); ok && pystr.Strip(objStr(item, "name")) == name {
			return item
		}
	}
	return nil
}

func updateGroupPersonalityConfig(groupName string, personality *string, restoreDefault bool) (string, error) {
	name := pystr.Strip(groupName)
	if name == "" {
		return "", errors.New("group name cannot be empty")
	}
	if restoreDefault && personality != nil {
		return "", errors.New("restore_default cannot include personality text")
	}
	_GROUPS_CONFIG_WRITE_LOCK.Lock()
	defer _GROUPS_CONFIG_WRITE_LOCK.Unlock()
	info, err := os.Stat(GROUPS_FILE)
	if err != nil {
		return "", err
	}
	raw, _, err := readGroupsRaw()
	if err != nil {
		return "", err
	}
	if _, ok := objGroups(raw); !ok {
		return "", errors.New("groups.json groups must be a list")
	}
	target := findGroupObj(raw, name)
	if target == nil {
		return "", newErr("RuntimeError", "group not found: %s", repr(name))
	}
	current := pystr.Strip(objStr(target, "personality"))
	var defaultP string
	if _, ok := target.Get("default_personality"); ok {
		defaultP = pystr.Strip(objStr(target, "default_personality"))
	} else {
		defaultP = current
		target.Set("default_personality", defaultP)
	}
	if lenCode(defaultP) > 2000 {
		return "", newErr("RuntimeError", "group %s default_personality exceeds 2000 characters", repr(name))
	}
	var final string
	if restoreDefault {
		final = defaultP
	} else {
		if personality != nil {
			final = pystr.Strip(*personality)
		}
		if final == "" {
			return "", errors.New("personality cannot be empty")
		}
		if lenCode(final) > 2000 {
			return "", errors.New("personality exceeds 2000 characters")
		}
	}
	target.Set("personality", final)
	if err := writeGroupsFileAtomic(raw, info, groupsTmp("personality")); err != nil {
		return "", err
	}
	return final, nil
}

// _v3170_groups_raw_cached is groups_config._v3170_groups_raw_cached; it
// returns a plain (unordered) copy for reads, nil when the file is missing.
func _v3170_groups_raw_cached() map[string]any {
	info, err := os.Stat(GROUPS_FILE)
	if err != nil {
		return nil
	}
	mtime := info.ModTime().UnixNano()
	_V3170_SETTINGS_CACHE_LOCK.Lock()
	if settingsCacheHave && settingsCacheMtime == mtime {
		raw := settingsCacheRaw
		_V3170_SETTINGS_CACHE_LOCK.Unlock()
		return raw
	}
	lastGood := settingsCacheRaw
	_V3170_SETTINGS_CACHE_LOCK.Unlock()
	data, err := os.ReadFile(GROUPS_FILE)
	if err != nil {
		return lastGood
	}
	v, err := pyjson.Loads(data)
	if err != nil {
		return lastGood
	}
	obj, ok := v.(*pyjson.Object)
	if !ok {
		return lastGood
	}
	raw := pyjson.ToPlain(obj).(map[string]any)
	_V3170_SETTINGS_CACHE_LOCK.Lock()
	settingsCacheMtime, settingsCacheHave, settingsCacheRaw = mtime, true, raw
	_V3170_SETTINGS_CACHE_LOCK.Unlock()
	return raw
}

func _v3170_live_settings_ignored() bool {
	return os.Getenv("CW_IGNORE_LIVE_OWNER_SETTINGS") == "1"
}

func _v3193_validate_private_contacts(value any) error {
	if value == nil {
		return nil
	}
	m, ok := value.(map[string]any)
	if !ok {
		return errors.New("groups.json private_contacts must be an object")
	}
	for wxid, entry := range m {
		if pystr.Strip(wxid) == "" || wxid != pystr.Strip(wxid) {
			return errors.New("groups.json private_contacts keys must be exact wxids")
		}
		e, ok := entry.(map[string]any)
		if !ok {
			return errors.New("groups.json private_contacts entries need a boolean enabled")
		}
		if _, ok := e["enabled"].(bool); !ok {
			return errors.New("groups.json private_contacts entries need a boolean enabled")
		}
		name, present := e["name"]
		if !present {
			name = ""
		}
		s, ok := name.(string)
		if !ok || pystr.Len(s) > _V3193_PRIVATE_NAME_MAX {
			return errors.New("groups.json private_contacts name must be a short string")
		}
	}
	return nil
}

// _v3170_rewrite_groups_config validates then atomically replaces
// groups.json; the mutator edits the ordered tree.
func _v3170_rewrite_groups_config(mutator func(raw *pyjson.Object) error, tag string) error {
	_GROUPS_CONFIG_WRITE_LOCK.Lock()
	defer _GROUPS_CONFIG_WRITE_LOCK.Unlock()
	info, err := os.Stat(GROUPS_FILE)
	if err != nil {
		return err
	}
	raw, _, err := readGroupsRaw()
	if err != nil {
		return err
	}
	if _, ok := objGroups(raw); !ok {
		return errors.New("groups.json groups must be a list")
	}
	if err := mutator(raw); err != nil {
		return err
	}
	reparsed, err := pyjson.Loads([]byte(pyjson.MustDumps(raw, pyjson.Options{})))
	if err != nil {
		return err
	}
	if _, err := normalizeGroupsConfig(reparsed); err != nil {
		return err
	}
	return writeGroupsFileAtomic(raw, info, groupsTmp(tag))
}

// updateGroupSettings is groups_config.update_group_settings. Values are
// bool or float64.
func updateGroupSettings(groupName, expectedChatUsername string, setValues map[string]any, setOrder []string, unset []string) error {
	name := pystr.Strip(groupName)
	expected := pystr.Strip(expectedChatUsername)
	for _, key := range setOrder {
		value := setValues[key]
		kind, ok := _V3170_GROUP_SETTING_KEYS[key]
		if kind == "bool" {
			if _, ok := value.(bool); !ok {
				return newErr("RuntimeError", "%s must be a boolean", key)
			}
		}
		if kind == "float" {
			f, ok := num(value)
			_, isBool := value.(bool)
			if isBool || !ok || !(f >= 0 && f <= 86400) {
				return newErr("RuntimeError", "%s must be 0..86400 seconds", key)
			}
		}
		if !ok {
			return newErr("RuntimeError", "unsupported group setting %s", repr(key))
		}
	}
	for _, key := range unset {
		if _, ok := _V3170_GROUP_SETTING_KEYS[key]; !ok {
			return newErr("RuntimeError", "unsupported group setting %s", repr(key))
		}
	}
	return _v3170_rewrite_groups_config(func(raw *pyjson.Object) error {
		target := findGroupObj(raw, name)
		if target == nil {
			return newErr("RuntimeError", "group not found: %s", repr(name))
		}
		actual := pystr.Strip(orStr(objStr(target, "chat_username"), objStr(target, "db_username")))
		if actual != expected {
			return errors.New("group identity changed")
		}
		for _, key := range setOrder {
			value := setValues[key]
			if key == "muted" && value == false {
				target.Delete("muted")
				continue
			}
			if _V3170_GROUP_SETTING_KEYS[key] == "float" {
				f, _ := num(value)
				target.Set(key, pyjson.Float(f))
			} else {
				target.Set(key, value)
			}
		}
		for _, key := range unset {
			target.Delete(key)
		}
		return nil
	}, "settings")
}

// updateGroupMemberMap is groups_config.update_group_member_map; value nil
// removes the entry.
func updateGroupMemberMap(groupName, expectedChatUsername, mapKey, wxid string, value *string) error {
	if mapKey != "member_labels" && mapKey != "verified_members" {
		return newErr("RuntimeError", "unsupported member map %s", repr(mapKey))
	}
	name := pystr.Strip(groupName)
	expected := pystr.Strip(expectedChatUsername)
	wxid = pystr.Strip(wxid)
	if wxid == "" || strings.HasPrefix(wxid, "dbwxid:") {
		return errors.New("member id must be an exact raw wxid")
	}
	var clean *string
	if value != nil {
		v := pystr.Strip(pystr.JoinSplit(*value))
		if v == "" || pystr.Len(v) > 40 {
			return errors.New("member value must be 1..40 characters")
		}
		clean = &v
	}
	return _v3170_rewrite_groups_config(func(raw *pyjson.Object) error {
		target := findGroupObj(raw, name)
		if target == nil {
			return newErr("RuntimeError", "group not found: %s", repr(name))
		}
		actual := pystr.Strip(orStr(objStr(target, "chat_username"), objStr(target, "db_username")))
		if actual != expected {
			return errors.New("group identity changed")
		}
		existing, _ := target.Get(mapKey)
		mapping, ok := existing.(*pyjson.Object)
		if !ok {
			mapping = pyjson.NewObject()
		}
		mapping.Delete("dbwxid:" + wxid)
		if clean == nil {
			mapping.Delete(wxid)
		} else {
			mapping.Set(wxid, *clean)
		}
		target.Set(mapKey, mapping)
		return nil
	}, "member")
}

var (
	_GROUP_UI_TITLES_LOCK     sync.Mutex
	_GROUP_UI_TITLES          = map[string]string{}
	_GROUP_UI_PREVIOUS_TITLES = map[string]string{}
	_GROUP_EXACT_WINDOW_IDS   = map[string]string{}
)

// updateGroupUITitle is groups_config.update_group_ui_title.
func updateGroupUITitle(chatName, uiTitle string) {
	logical := pystr.Strip(chatName)
	current := pystr.Strip(uiTitle)
	if logical == "" {
		return
	}
	if current == "" {
		current = logical
	}
	_GROUP_UI_TITLES_LOCK.Lock()
	previous, ok := _GROUP_UI_TITLES[logical]
	if !ok {
		previous = logical
	}
	if previous != current {
		_GROUP_UI_PREVIOUS_TITLES[logical] = previous
	}
	_GROUP_UI_TITLES[logical] = current
	_GROUP_UI_TITLES_LOCK.Unlock()
	if previous != current {
		log("[v3.124-group-ui-title] " +
			"group=" + repr(logical) + " previous_ui_title=" + repr(previous) + " " +
			"ui_title=" + repr(current) + " changed=yes")
		uiTitleChanged(logical)
	}
}

func groupUITitleCandidates(chatName string) []string {
	logical := pystr.Strip(chatName)
	if logical == "" {
		return nil
	}
	_GROUP_UI_TITLES_LOCK.Lock()
	defer _GROUP_UI_TITLES_LOCK.Unlock()
	current := pystr.Strip(orStr(_GROUP_UI_TITLES[logical], logical))
	if current == "" {
		current = logical
	}
	previous := pystr.Strip(_GROUP_UI_PREVIOUS_TITLES[logical])
	out := []string{current}
	if previous != "" && previous != current {
		out = append(out, previous)
	}
	return out
}

func clearGroupUITitle(chatName string) {
	logical := pystr.Strip(chatName)
	if logical == "" {
		return
	}
	_GROUP_UI_TITLES_LOCK.Lock()
	delete(_GROUP_UI_TITLES, logical)
	delete(_GROUP_UI_PREVIOUS_TITLES, logical)
	delete(_GROUP_EXACT_WINDOW_IDS, logical)
	_GROUP_UI_TITLES_LOCK.Unlock()
	uiGroupCleared(logical)
}

// --- core.py settings helpers ---

func privateNonownerEnabled() bool {
	if _v3170_live_settings_ignored() {
		return true
	}
	v, ok := _v3170_groups_raw_cached()["private_nonowner_enabled"]
	if !ok {
		return true
	}
	b, isB := v.(bool)
	if !isB {
		return true
	}
	return b
}

// PrivateOverride is one private_contacts entry.
type PrivateOverride struct {
	Enabled bool
	Name    string
}

func privateContactOverrides() map[string]PrivateOverride {
	out := map[string]PrivateOverride{}
	if _v3170_live_settings_ignored() {
		return out
	}
	raw, _ := _v3170_groups_raw_cached()["private_contacts"].(map[string]any)
	for wxid, entry := range raw {
		e, ok := entry.(map[string]any)
		if pystr.Strip(wxid) == "" || !ok {
			continue
		}
		enabled, ok := e["enabled"].(bool)
		if !ok {
			continue
		}
		out[pystr.Strip(wxid)] = PrivateOverride{Enabled: enabled, Name: pystr.Strip(cfgString(e, "name"))}
	}
	return out
}

func privateReplyEnabled(peer string) bool {
	if _v3170_live_settings_ignored() {
		return true
	}
	peer = pystr.Strip(peer)
	if peer != "" {
		if e, ok := privateContactOverrides()[peer]; ok {
			return e.Enabled
		}
	}
	return privateNonownerEnabled()
}

// updatePrivateContact sets (enabled != nil) or clears one override.
func updatePrivateContact(wxid string, enabled *bool, name string) error {
	wxid = pystr.Strip(wxid)
	if wxid == "" {
		return errors.New("exact private peer wxid required")
	}
	if owner := pystr.Strip(ownerWxid()); owner != "" && wxid == owner {
		return errors.New("owner private chat cannot be overridden")
	}
	label := pystr.Head(pystr.Strip(name), _V3193_PRIVATE_NAME_MAX)
	return _v3170_rewrite_groups_config(func(raw *pyjson.Object) error {
		v, _ := raw.Get("private_contacts")
		contacts, ok := v.(*pyjson.Object)
		if !ok {
			contacts = pyjson.NewObject()
		}
		if enabled == nil {
			contacts.Delete(wxid)
		} else {
			contacts.Set(wxid, pyjson.NewObject().Set("enabled", *enabled).Set("name", label))
		}
		if len(contacts.Keys) > 0 {
			raw.Set("private_contacts", contacts)
		} else {
			raw.Delete("private_contacts")
		}
		return nil
	}, "private-contact")
}

func notePrivateSessions(sessions map[string]PrivateSession) {
	_V3193_PRIVATE_LOCK.Lock()
	defer _V3193_PRIVATE_LOCK.Unlock()
	for wxid, s := range sessions {
		wxid = pystr.Strip(wxid)
		if wxid != "" {
			_V3193_PRIVATE_PEERS[wxid] = s.LastTimestamp
		}
	}
}

// PrivateCandidate is one private_contact_candidates entry.
type PrivateCandidate struct {
	Contact  string
	Label    string
	Nickname string
	Last     int64
	Override *bool
	Session  bool
}

func privateContactCandidates(includeContacts bool) map[string]PrivateCandidate {
	_V3193_PRIVATE_LOCK.Lock()
	peers := map[string]int64{}
	for k, v := range _V3193_PRIVATE_PEERS {
		peers[k] = v
	}
	_V3193_PRIVATE_LOCK.Unlock()
	overrides := privateContactOverrides()
	_NAMES_LOCK.RLock()
	contacts := map[string]string{}
	for k, v := range _NAMES {
		contacts[k] = v
	}
	_NAMES_LOCK.RUnlock()
	ids := map[string]bool{}
	for k := range peers {
		ids[k] = true
	}
	for k := range overrides {
		ids[k] = true
	}
	if includeContacts {
		for w := range contacts {
			if strings.HasPrefix(w, "wxid_") && !strings.Contains(w, "@chatroom") {
				ids[w] = true
			}
		}
	}
	owner := pystr.Strip(ownerWxid())
	bot := pystr.Strip(_DB_PRIMARY_BOT_WXID)
	out := map[string]PrivateCandidate{}
	for wxid := range ids {
		wxid = pystr.Strip(wxid)
		if wxid == "" || wxid == owner || wxid == bot {
			continue
		}
		contact := pystr.Strip(contacts[wxid])
		if contact == wxid {
			contact = ""
		}
		c := PrivateCandidate{Contact: contact, Last: peers[wxid]}
		if o, ok := overrides[wxid]; ok {
			c.Label = o.Name
			e := o.Enabled
			c.Override = &e
		}
		_, c.Session = peers[wxid]
		out[wxid] = c
	}
	return out
}

func groupMuted(chatName string) bool {
	if _v3170_live_settings_ignored() {
		return false
	}
	name := pystr.Strip(chatName)
	groups, _ := _v3170_groups_raw_cached()["groups"].([]any)
	for _, it := range groups {
		if item, ok := it.(map[string]any); ok && pystr.Strip(cfgString(item, "name")) == name {
			return item["muted"] == true
		}
	}
	return false
}

func updateRuntimeSetting(key string, value any) error {
	kind, ok := _V3170_RUNTIME_SETTING_KEYS[key]
	if !ok {
		return newErr("RuntimeError", "unsupported runtime setting %s", repr(key))
	}
	if kind == "bool" {
		if _, ok := value.(bool); !ok {
			return newErr("RuntimeError", "%s must be a boolean", key)
		}
	}
	return _v3170_rewrite_groups_config(func(raw *pyjson.Object) error {
		raw.Set(key, value)
		return nil
	}, "runtime")
}

// MemberCandidate is one group_member_candidates entry.
type MemberCandidate struct {
	Label    string
	Verified string
	Nickname string
	Contact  string
	Messages int64
	Pinned   int
	Facts    int
	IsMember bool
}

func groupMemberCandidates(chatName string, cfg GroupCfg) map[string]MemberCandidate {
	chat := pystr.Strip(chatName)
	if cfg == nil {
		cfg = GroupCfg{}
	}
	labels, _ := orAny(cfg["member_labels"], map[string]any{}).(map[string]any)
	verified, _ := orAny(cfg["verified_members"], map[string]any{}).(map[string]any)
	_NAMES_LOCK.RLock()
	exact := map[string]bool{}
	for k := range _GROUP_MEMBER_IDS[chat] {
		exact[k] = true
	}
	nicknames := map[string]string{}
	for k, v := range _GROUP_MEMBER_NAMES[chat] {
		nicknames[k] = v
	}
	contacts := map[string]string{}
	for k, v := range _NAMES {
		contacts[k] = v
	}
	_NAMES_LOCK.RUnlock()
	ids := map[string]bool{}
	for k := range exact {
		ids[k] = true
	}
	type stat struct {
		count         int64
		pinned, facts int
	}
	stats := map[string]stat{}
	if db, err := stateRead(); err == nil {
		rows, err := db.Query("SELECT sender_wxid, message_count, facts_json, pinned_json FROM v317_user_memory WHERE chat=?", chat)
		if err == nil {
			for rows.Next() {
				var w, f, p anyScan
				var c anyScan
				if rows.Scan(&w.v, &c.v, &f.v, &p.v) == nil {
					n, _ := anyInt(c.v)
					stats[anyStr(w.v)] = stat{n, len(_v317_parse_list(anyStr(p.v))), len(_v317_parse_list(anyStr(f.v)))}
				}
			}
			rows.Close()
		}
	}
	var keys []string
	for k := range labels {
		keys = append(keys, k)
	}
	for k := range verified {
		keys = append(keys, k)
	}
	for _, key := range keys {
		key = pystr.Strip(key)
		if strings.HasPrefix(key, "dbwxid:") {
			key = pystr.Strip(strings.SplitN(key, ":", 2)[1])
		}
		switch key {
		case "", "me", "other", "bot", "unknown", "group":
			continue
		}
		ids[key] = true
	}
	for k := range nicknames {
		ids[k] = true
	}
	for k := range stats {
		ids[k] = true
	}
	bot := pystr.Strip(_DB_PRIMARY_BOT_WXID)
	out := map[string]MemberCandidate{}
	for wxid := range ids {
		wxid = pystr.Strip(wxid)
		if wxid == "" || wxid == bot || strings.HasPrefix(wxid, "member:") || strings.HasPrefix(wxid, "setting:") {
			continue
		}
		contact := pystr.Strip(contacts[wxid])
		if contact == wxid {
			contact = ""
		}
		s := stats[wxid]
		out[wxid] = MemberCandidate{
			Label:    _v3171_member_map_get(labels, wxid),
			Verified: _v3171_member_map_get(verified, wxid),
			Nickname: pystr.Strip(nicknames[wxid]),
			Contact:  contact,
			Messages: s.count,
			Pinned:   s.pinned,
			Facts:    s.facts,
			IsMember: exact[wxid],
		}
	}
	return out
}

var _ = sort.Strings
var _ = json.Number("")
