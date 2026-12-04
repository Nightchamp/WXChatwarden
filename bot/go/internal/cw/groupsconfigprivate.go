// groups.json: private-chat overrides, contact and member candidates, runtime settings (groups_config.py).
package cw

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pystr"
)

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
		out[pystr.Strip(wxid)] = PrivateOverride{Enabled: enabled, Name: pystr.Strip(pyrt.CfgString(e, "name"))}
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

func notePrivateSessions(sessions map[string]store.PrivateSession) {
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
		if item, ok := it.(map[string]any); ok && pystr.Strip(pyrt.CfgString(item, "name")) == name {
			return item["muted"] == true
		}
	}
	return false
}

func updateRuntimeSetting(key string, value any) error {
	kind, ok := _V3170_RUNTIME_SETTING_KEYS[key]
	if !ok {
		return pyrt.NewErr("RuntimeError", "unsupported runtime setting %s", pyrt.Repr(key))
	}
	if kind == "bool" {
		if _, ok := value.(bool); !ok {
			return pyrt.NewErr("RuntimeError", "%s must be a boolean", key)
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

func groupMemberCandidates(chatName string, cfg pyrt.GroupCfg) map[string]MemberCandidate {
	chat := pystr.Strip(chatName)
	if cfg == nil {
		cfg = pyrt.GroupCfg{}
	}
	labels, _ := pyrt.OrAny(cfg["member_labels"], map[string]any{}).(map[string]any)
	verified, _ := pyrt.OrAny(cfg["verified_members"], map[string]any{}).(map[string]any)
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
					n, _ := store.AnyInt(c.v)
					stats[store.AnyStr(w.v)] = stat{n, len(_v317_parse_list(store.AnyStr(p.v))), len(_v317_parse_list(store.AnyStr(f.v)))}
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
