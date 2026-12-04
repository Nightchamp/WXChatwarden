// Port of the name/identity part of bot/chatwarden/core.py.
package cw

import (
	"strings"
	"sync"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

var (
	_NAMES_LOCK          sync.RWMutex
	_NAMES               = map[string]string{}
	_GROUP_MEMBER_NAMES  = map[string]map[string]string{}
	_GROUP_MEMBER_IDS    = map[string]map[string]bool{}
	_V3193_PRIVATE_PEERS = map[string]int64{}
	_V3193_PRIVATE_LOCK  sync.Mutex
)

// updateNameMap is core.update_name_map.
// The message store reports the names it learns into the maps below.
func init() {
	store.SetNameSink(store.NameSink{
		Names:            updateNameMap,
		GroupMemberNames: updateGroupMemberNameMap,
		GroupMemberIDs:   updateGroupMemberIDs,
	})
}

func updateNameMap(names map[string]string) {
	clean := map[string]string{}
	for k, v := range names {
		if pystr.Strip(k) != "" && pystr.Strip(v) != "" {
			clean[k] = pystr.Strip(v)
		}
	}
	if len(clean) == 0 {
		return
	}
	_NAMES_LOCK.Lock()
	for k, v := range clean {
		_NAMES[k] = v
	}
	_NAMES_LOCK.Unlock()
}

// updateGroupMemberNameMap is core.update_group_member_name_map.
func updateGroupMemberNameMap(chatName string, names map[string]string) {
	chat := pystr.Strip(chatName)
	if chat == "" {
		return
	}
	clean := map[string]string{}
	for k, v := range names {
		k = pystr.Strip(k)
		v = pystr.Strip(v)
		if k != "" && v != "" {
			clean[k] = v
		}
	}
	_NAMES_LOCK.Lock()
	if len(clean) > 0 {
		_GROUP_MEMBER_NAMES[chat] = clean
	} else {
		delete(_GROUP_MEMBER_NAMES, chat)
	}
	_NAMES_LOCK.Unlock()
}

// updateGroupMemberIDs is core.update_group_member_ids.
func updateGroupMemberIDs(chatName string, wxids []string) {
	chat := pystr.Strip(chatName)
	if chat == "" {
		return
	}
	ids := map[string]bool{}
	for _, w := range wxids {
		if w = pystr.Strip(w); w != "" {
			ids[w] = true
		}
	}
	_NAMES_LOCK.Lock()
	if len(ids) > 0 {
		_GROUP_MEMBER_IDS[chat] = ids
	} else {
		delete(_GROUP_MEMBER_IDS, chat)
	}
	_NAMES_LOCK.Unlock()
}

// resolveGroupMemberName is core.resolve_group_member_name.
func resolveGroupMemberName(chatName, wxid string) string {
	chatName = pystr.Strip(chatName)
	wxid = pystr.Strip(wxid)
	if chatName == "" || wxid == "" {
		return ""
	}
	_NAMES_LOCK.RLock()
	defer _NAMES_LOCK.RUnlock()
	return pystr.Strip(_GROUP_MEMBER_NAMES[chatName][wxid])
}

// resolveName is core.resolve_name.
func resolveName(wxid string) string {
	wxid = pystr.Strip(wxid)
	if wxid == "" {
		return ""
	}
	_NAMES_LOCK.RLock()
	defer _NAMES_LOCK.RUnlock()
	if v, ok := _NAMES[wxid]; ok {
		return v
	}
	return wxid
}

// senderLabel is core.sender_label.
func senderLabel(personID string, cfg pyrt.GroupCfg) string {
	raw := pystr.Strip(personID)
	labels := map[string]any{}
	if cfg != nil {
		if m, ok := cfg["member_labels"].(map[string]any); ok {
			labels = m
		} else if v, present := cfg["member_labels"]; present && v != nil {
			labels = nil
		}
	}
	if v, ok := labels[raw]; ok {
		return pystr.Strip(pyrt.PyStr(v))
	}
	if strings.HasPrefix(raw, "dbwxid:") {
		raw = pystr.Strip(strings.SplitN(raw, ":", 2)[1])
		if v, ok := labels[raw]; ok {
			return pystr.Strip(pyrt.PyStr(v))
		}
	}
	switch {
	case raw == "":
		return "未识别群成员"
	case raw == "bot":
		return "机器人"
	case _DB_PRIMARY_BOT_WXID != "" && raw == _DB_PRIMARY_BOT_WXID:
		return "机器人"
	case raw == "me":
		if _DB_PRIMARY_OWNER_WXID != "" {
			if r := resolveName(_DB_PRIMARY_OWNER_WXID); r != "" && r != _DB_PRIMARY_OWNER_WXID {
				return r
			}
		}
		return ME_LABEL
	case raw == "other":
		return OTHER_LABEL
	case raw == "unknown":
		return "未识别群成员"
	case raw == "group":
		return "未识别历史群成员"
	}
	if strings.HasPrefix(raw, "member:") {
		if v, ok := labels[raw]; ok {
			return pystr.Strip(pyrt.PyStr(v))
		}
		return "未识别历史群成员"
	}
	groupName := ""
	if cfg != nil {
		groupName = pystr.Strip(pyrt.CfgString(cfg, "name"))
	}
	if d := resolveGroupMemberName(groupName, raw); d != "" {
		return d
	}
	if strings.HasPrefix(raw, "wxid_") {
		return resolveName(raw)
	}
	return raw
}

// senderContextLabel is core.sender_context_label.
func senderContextLabel(personID string, cfg pyrt.GroupCfg) string {
	display := senderLabel(personID, cfg)
	raw := pystr.Strip(personID)
	verified, _ := cfgOrEmptyMap(cfg, "verified_members")
	memberKey := raw
	if strings.HasPrefix(memberKey, "dbwxid:") {
		memberKey = pystr.Strip(strings.SplitN(memberKey, ":", 2)[1])
	}
	verifiedLabel := ""
	if verified != nil {
		verifiedLabel = pystr.Strip(pyrt.PyStr(pyrt.OrAny(pyrt.OrAny(verified[raw], verified[memberKey]), "")))
	}
	memberSuffix := ""
	if verifiedLabel != "" {
		memberSuffix = " | verified-member:" + verifiedLabel
	}
	wxid := v317SenderWxid(raw)
	if wxid == "" && raw == "me" && _DB_PRIMARY_OWNER_WXID != "" {
		wxid = _DB_PRIMARY_OWNER_WXID
	}
	if wxid == "" {
		return display + memberSuffix
	}
	uid := pyrt.Sha256hex(wxid)[:10]
	suffix := ""
	if _DB_PRIMARY_OWNER_WXID != "" {
		if wxid == _DB_PRIMARY_OWNER_WXID {
			suffix = " | verified-owner"
		} else {
			suffix = " | not-owner"
		}
	}
	return "uid:" + uid + " | " + display + suffix + memberSuffix
}

// cfgOrEmptyMap is group_cfg.get(key, {}) if isinstance(group_cfg, dict)
// else {}; ok is false when the stored value is not a dict.
func cfgOrEmptyMap(cfg pyrt.GroupCfg, key string) (map[string]any, bool) {
	if cfg == nil {
		return map[string]any{}, true
	}
	v, present := cfg[key]
	if !present {
		return map[string]any{}, true
	}
	m, ok := v.(map[string]any)
	return m, ok
}

func botWxid() string   { return _DB_PRIMARY_BOT_WXID }
func ownerWxid() string { return _DB_PRIMARY_OWNER_WXID }
