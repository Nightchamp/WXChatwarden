// groups.json: cached reads, validated rewrites, group settings, member maps and UI titles (groups_config.py).
package cw

import (
	"errors"
	"os"
	"strings"
	"sync"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pystr"
)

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
	gen := settingsCacheGen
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
	if settingsCacheGen == gen {
		settingsCacheMtime, settingsCacheHave, settingsCacheRaw = mtime, true, raw
	}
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
				return pyrt.NewErr("RuntimeError", "%s must be a boolean", key)
			}
		}
		if kind == "float" {
			f, ok := pyrt.Num(value)
			_, isBool := value.(bool)
			if isBool || !ok || !(f >= 0 && f <= 86400) {
				return pyrt.NewErr("RuntimeError", "%s must be 0..86400 seconds", key)
			}
		}
		if !ok {
			return pyrt.NewErr("RuntimeError", "unsupported group setting %s", pyrt.Repr(key))
		}
	}
	for _, key := range unset {
		if _, ok := _V3170_GROUP_SETTING_KEYS[key]; !ok {
			return pyrt.NewErr("RuntimeError", "unsupported group setting %s", pyrt.Repr(key))
		}
	}
	return _v3170_rewrite_groups_config(func(raw *pyjson.Object) error {
		target := findGroupObj(raw, name)
		if target == nil {
			return pyrt.NewErr("RuntimeError", "group not found: %s", pyrt.Repr(name))
		}
		actual := pystr.Strip(pyrt.OrStr(objStr(target, "chat_username"), objStr(target, "db_username")))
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
				f, _ := pyrt.Num(value)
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
		return pyrt.NewErr("RuntimeError", "unsupported member map %s", pyrt.Repr(mapKey))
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
			return pyrt.NewErr("RuntimeError", "group not found: %s", pyrt.Repr(name))
		}
		actual := pystr.Strip(pyrt.OrStr(objStr(target, "chat_username"), objStr(target, "db_username")))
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
		pyrt.Log("[v3.124-group-ui-title] " +
			"group=" + pyrt.Repr(logical) + " previous_ui_title=" + pyrt.Repr(previous) + " " +
			"ui_title=" + pyrt.Repr(current) + " changed=yes")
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
	current := pystr.Strip(pyrt.OrStr(_GROUP_UI_TITLES[logical], logical))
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
