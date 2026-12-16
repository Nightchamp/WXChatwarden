// Port of bot/chatwarden/groups_config.py and the settings helpers of
// core.py that read groups.json.
package cw

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pystr"
)

var (
	_GROUPS_CONFIG_WRITE_LOCK  sync.Mutex
	_V3170_SETTINGS_CACHE_LOCK sync.Mutex
	settingsCacheMtime         int64
	settingsCacheHave          bool
	settingsCacheRaw           map[string]any
	// settingsCacheGen counts groups.json rewrites; a read that started
	// before a rewrite does not publish its (possibly older) copy.
	settingsCacheGen int64
)

func sessionKeyForChat(chatName string) string {
	return "wechat:group:" + pyrt.Sha256hex(chatName)[:20]
}

func normalizeSessionKey(value any, chatName string) string {
	v := pystr.Strip(pyrt.PyStr(pyrt.OrAny(value, "")))
	if v == "" {
		return sessionKeyForChat(chatName)
	}
	for _, r := range v {
		if r > 0x7f {
			pyrt.Log("group " + pyrt.Repr(chatName) + " has non-ASCII session_key; using deterministic hash instead")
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
		return nil, data, pyrt.NewErr("JSONDecodeError", "%v", err)
	}
	obj, ok := v.(*pyjson.Object)
	if !ok {
		return nil, data, errors.New("groups.json root must be an object")
	}
	return obj, data, nil
}

// loadGroupsConfig is groups_config.load_groups_config.
func loadGroupsConfig() ([]pyrt.GroupCfg, error) {
	if _, err := os.Stat(GROUPS_FILE); err != nil {
		return nil, errors.New("groups.json missing; pure v3 requires explicit group config")
	}
	data, err := os.ReadFile(GROUPS_FILE)
	if err != nil {
		return nil, err
	}
	v, err := pyjson.Loads(data)
	if err != nil {
		return nil, pyrt.NewErr("JSONDecodeError", "%v", err)
	}
	return normalizeGroupsConfig(v)
}

func lenCode(s string) int { return pystr.Len(s) }

// normalizeGroupsConfig is groups_config._normalize_groups_config. raw is
// a pyjson tree (*pyjson.Object at the root).
func normalizeGroupsConfig(rawV any) ([]pyrt.GroupCfg, error) {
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
	if v3217PrivatePersonaEnabled() {
		pp, _ := root.Get("private_personalities")
		if err := _v3217_validate_private_personalities(pyjson.ToPlain(pp)); err != nil {
			return nil, err
		}
	}
	rawGroups, _ := root.Get("groups")
	list, ok := rawGroups.([]any)
	if !ok {
		return nil, errors.New("groups.json groups must be a list")
	}
	var groups []pyrt.GroupCfg
	seen := map[string]bool{}
	seenUsernames := map[string]string{}
	for _, it := range list {
		itemObj, ok := it.(*pyjson.Object)
		if !ok {
			return nil, errors.New("each group config must be an object")
		}
		item := pyjson.ToPlain(itemObj).(map[string]any)
		name := pystr.Strip(pyrt.CfgString(item, "name"))
		if name == "" {
			return nil, errors.New("group name cannot be empty")
		}
		if seen[name] {
			return nil, pyrt.NewErr("RuntimeError", "duplicate group name: %s", pyrt.Repr(name))
		}
		seen[name] = true
		n := pyrt.CopyMap(item)
		n["name"] = name
		if v, ok := item["enabled"]; ok {
			n["enabled"] = pyrt.Truthy(v)
		} else {
			n["enabled"] = true
		}
		n["pending"] = pyrt.Truthy(item["pending"])
		n["session_key"] = normalizeSessionKey(item["session_key"], name)
		personality := pystr.Strip(pyrt.CfgString(item, "personality"))
		if lenCode(personality) > 2000 {
			return nil, pyrt.NewErr("RuntimeError", "group %s personality exceeds 2000 characters", pyrt.Repr(name))
		}
		n["personality"] = personality
		var defaultPersonality string
		if v, ok := item["default_personality"]; ok {
			defaultPersonality = pystr.Strip(pyrt.PyStr(v))
		} else {
			defaultPersonality = personality
		}
		if lenCode(defaultPersonality) > 2000 {
			return nil, pyrt.NewErr("RuntimeError", "group %s default_personality exceeds 2000 characters", pyrt.Repr(name))
		}
		n["default_personality"] = defaultPersonality
		namePrefix := pystr.Strip(pyrt.CfgString(item, "name_prefix"))
		if lenCode(namePrefix) > 200 {
			return nil, pyrt.NewErr("RuntimeError", "group %s name_prefix exceeds 200 characters", pyrt.Repr(name))
		}
		if namePrefix != "" {
			n["name_prefix"] = namePrefix
		}
		if v, ok := item["muted"]; ok {
			b, isB := v.(bool)
			if !isB {
				return nil, pyrt.NewErr("RuntimeError", "group %s muted must be a boolean", pyrt.Repr(name))
			}
			n["muted"] = b
		}
		for _, key := range []string{"proactive_any_bot_cooldown_sec", "proactive_send_cooldown_sec"} {
			v, ok := item[key]
			if !ok {
				continue
			}
			f, okf := pyrt.PyFloatOf(v)
			if !okf {
				return nil, pyrt.NewErr("RuntimeError", "group %s %s must be numeric", pyrt.Repr(name), key)
			}
			if !(f >= 0 && f <= 86400) {
				return nil, pyrt.NewErr("RuntimeError", "group %s %s must be between 0 and 86400 seconds", pyrt.Repr(name), key)
			}
			n[key] = pyjson.Float(f)
		}
		for _, key := range []string{"member_labels", "verified_members"} {
			v := pyrt.OrAny(item[key], map[string]any{})
			m, ok := v.(map[string]any)
			if !ok {
				return nil, pyrt.NewErr("RuntimeError", "group %s %s must be an object", pyrt.Repr(name), key)
			}
			clean := map[string]any{}
			for k, x := range m {
				if s := pystr.Strip(pyrt.PyStr(x)); s != "" {
					clean[k] = s
				}
			}
			n[key] = clean
		}
		chatUsername := pystr.Strip(pyrt.OrStr(pyrt.CfgString(item, "chat_username"), pyrt.CfgString(item, "db_username")))
		if chatUsername != "" {
			if !strings.Contains(chatUsername, "@chatroom") {
				return nil, pyrt.NewErr("RuntimeError", "group %s chat_username is not a chatroom", pyrt.Repr(name))
			}
			if prev, ok := seenUsernames[chatUsername]; ok {
				return nil, pyrt.NewErr("RuntimeError", "duplicate chat_username %s: %s and %s", pyrt.Repr(chatUsername), pyrt.Repr(prev), pyrt.Repr(name))
			}
			seenUsernames[chatUsername] = name
			n["chat_username"] = chatUsername
		}
		groups = append(groups, n)
	}
	var enabled []pyrt.GroupCfg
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
	settingsCacheGen++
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
	if !pyrt.Truthy(pyjson.ToPlain(v)) {
		return ""
	}
	return pyrt.PyStr(pyjson.ToPlain(v))
}

// AutoRegisterResult is auto_register_group_config's result.
type AutoRegisterResult struct {
	Created bool
	Group   pyrt.GroupCfg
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
		existing := pystr.Strip(pyrt.OrStr(objStr(item, "chat_username"), objStr(item, "db_username")))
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
		suffix := pyrt.Sha256hex(chatUsername)[:8]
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
	tmp := filepath.Join(filepath.Dir(GROUPS_FILE), fmt.Sprintf(".%s.autoreg-%d-%d.tmp", filepath.Base(GROUPS_FILE), os.Getpid(), pyrt.Goid()))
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
		return "", pyrt.NewErr("RuntimeError", "group not found: %s", pyrt.Repr(name))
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
		return "", pyrt.NewErr("RuntimeError", "group %s default_personality exceeds 2000 characters", pyrt.Repr(name))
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
