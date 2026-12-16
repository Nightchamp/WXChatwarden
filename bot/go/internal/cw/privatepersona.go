// Per-contact private-chat persona (v3.217, Go only; off unless
// CW_V3217_PRIVATE_PERSONA is on).
//
// Every private chat used one fixed persona. The owner can now give one
// contact its own persona with "/设置 私聊 【名字】 人格 <内容>" (or "#编号"
// after a list or search). It is stored in groups.json under
// "private_personalities", keyed by the exact wxid, and placed in front of
// the fixed private-chat rules, which still apply.
package cw

import (
	"errors"
	"fmt"
	"strings"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pyrt"
	"wxchatwarden/bot/internal/pystr"
)

const v3217PersonaMax = 2000

func v3217PrivatePersonaEnabled() bool { return pyrt.EnvOn("CW_V3217_PRIVATE_PERSONA", "0") }

var (
	v3217PersonaNameRe = pyre.MustCompile(`^/设置`+osWS+`私聊`+osSpaceClass+`*【([^】]{1,40})】`+osSpaceClass+`*人格(?:`+osWS+`(.+))?$`, pyre.S)
	v3217PersonaRefRe  = pyre.MustCompile(`^/设置`+osWS+`私聊`+osWS+`(#\d{1,2})`+osWS+`人格(?:`+osWS+`(.+))?$`, pyre.S)
)

const v3217HelpLines = "\n/设置 私聊 【名字】 人格 —— 查看这个人的私聊人格\n" +
	"/设置 私聊 【名字】 人格 <内容>|默认 —— 单独设置这个人的私聊人格；默认=恢复通用人格（也可用 #编号）"

// privatePersonality returns the persona set for one contact, or "".
func privatePersonality(wxid string) string {
	if !v3217PrivatePersonaEnabled() || _v3170_live_settings_ignored() {
		return ""
	}
	wxid = pystr.Strip(wxid)
	if wxid == "" || wxid == pystr.Strip(ownerWxid()) {
		return ""
	}
	raw, _ := _v3170_groups_raw_cached()["private_personalities"].(map[string]any)
	e, _ := raw[wxid].(map[string]any)
	text, _ := e["personality"].(string)
	return pystr.Strip(text)
}

// v3217PersonaFor puts a contact's own persona in front of the fixed
// private-chat rules; without one it returns base unchanged.
func v3217PersonaFor(base, wxid string) string {
	return v3217PersonaWith(base, privatePersonality(wxid))
}

func v3217PersonaWith(base, custom string) string {
	if custom == "" {
		return base
	}
	return custom + "\n\n私聊基本规则（始终适用，优先于上面的人格）：\n" + base
}

// v3217SessionTag names the gateway session for one persona text, so a
// changed or cleared persona never continues a conversation held under the
// old one.
func v3217SessionTag(persona string) string { return pyrt.Sha256hex(persona)[:12] }

// updatePrivatePersonality sets (text != nil) or clears one contact's persona.
func updatePrivatePersonality(wxid string, text *string, name string) error {
	wxid = pystr.Strip(wxid)
	if wxid == "" {
		return errors.New("exact private peer wxid required")
	}
	if owner := pystr.Strip(ownerWxid()); owner != "" && wxid == owner {
		return errors.New("owner private chat has no per-contact persona")
	}
	value := ""
	if text != nil {
		value = pystr.Strip(*text)
		if value == "" {
			return errors.New("personality cannot be empty")
		}
		if pystr.Len(value) > v3217PersonaMax {
			return errors.New("personality exceeds 2000 characters")
		}
	}
	label := pystr.Head(pystr.Strip(name), _V3193_PRIVATE_NAME_MAX)
	return _v3170_rewrite_groups_config(func(raw *pyjson.Object) error {
		v, _ := raw.Get("private_personalities")
		all, ok := v.(*pyjson.Object)
		if !ok {
			all = pyjson.NewObject()
		}
		if text == nil {
			all.Delete(wxid)
		} else {
			all.Set(wxid, pyjson.NewObject().Set("personality", value).Set("name", label))
		}
		if len(all.Keys) > 0 {
			raw.Set("private_personalities", all)
		} else {
			raw.Delete("private_personalities")
		}
		return nil
	}, "private-personality")
}

func _v3217_validate_private_personalities(value any) error {
	if value == nil {
		return nil
	}
	m, ok := value.(map[string]any)
	if !ok {
		return errors.New("groups.json private_personalities must be an object")
	}
	for wxid, entry := range m {
		if pystr.Strip(wxid) == "" || wxid != pystr.Strip(wxid) {
			return errors.New("groups.json private_personalities keys must be exact wxids")
		}
		e, ok := entry.(map[string]any)
		if !ok {
			return errors.New("groups.json private_personalities entries need a personality string")
		}
		text, ok := e["personality"].(string)
		if !ok || pystr.Strip(text) == "" || pystr.Len(text) > v3217PersonaMax {
			return errors.New("groups.json private_personalities entries need a personality string of 1..2000 characters")
		}
		name, present := e["name"]
		if !present {
			name = ""
		}
		s, ok := name.(string)
		if !ok || pystr.Len(s) > _V3193_PRIVATE_NAME_MAX {
			return errors.New("groups.json private_personalities name must be a short string")
		}
	}
	return nil
}

// v3217PersonaCommand matches "/设置 私聊 【名字】|#编号 人格 [<内容>]";
// it returns the target, the text after 人格 ("" to view) and whether the
// target is a #编号.
func v3217PersonaCommand(raw string) (target, text string, ref, ok bool) {
	if !v3217PrivatePersonaEnabled() {
		return "", "", false, false
	}
	value := osStrip(raw)
	if m := v3217PersonaRefRe.Match(value); m != nil {
		return m.Group(1), pystr.Strip(m.Group(2)), true, true
	}
	if m := v3217PersonaNameRe.Match(value); m != nil {
		return pystr.Strip(m.Group(1)), pystr.Strip(m.Group(2)), false, true
	}
	return "", "", false, false
}

func v3217PersonaStructured(args []string) bool {
	if len(args) == 0 {
		return false
	}
	_, _, _, ok := v3217PersonaCommand(OS_COMMAND + " 私聊 " + strings.Join(args, " "))
	return ok
}

func v3217PersonaReadOnly(args []string) bool {
	if len(args) == 0 {
		return false
	}
	_, text, _, ok := v3217PersonaCommand(OS_COMMAND + " 私聊 " + strings.Join(args, " "))
	return ok && text == ""
}

// privatePersona handles a matched persona command; handled is false when
// raw is not one.
func (o *OwnerSettings) privatePersona(raw string) (bool, error) {
	target, text, ref, ok := v3217PersonaCommand(raw)
	if !ok {
		return false, nil
	}
	var wxid string
	var info PrivateCandidate
	if ref {
		var found bool
		wxid, info, found = o.privateSelected(target)
		if !found {
			o.reply("编号无效或已过期（5分钟），先发 /设置 私聊 或搜索联系人")
			return true, nil
		}
	} else {
		cands := privateContactCandidates(true)
		hits := fuzzyMembers(privateFuzzyCands(cands), target)
		if len(hits) == 0 {
			o.reply("没找到像“" + target + "”的联系人")
			return true, nil
		}
		if len(hits) > 1 && hits[0].Score-hits[1].Score < OS_FUZZY_MARGIN {
			o.privateShowCandidates(target, hits, "人格 …")
			return true, nil
		}
		wxid, info = hits[0].Wxid, cands[hits[0].Wxid]
	}
	return true, o.privatePersonaApply(wxid, info, text)
}

func (o *OwnerSettings) privatePersonaApply(wxid string, info PrivateCandidate, text string) error {
	name := osPrivateName(wxid, info)
	switch text {
	case "":
		current := privatePersonality(wxid)
		if current == "" {
			o.reply(name + " 的私聊人格：通用人格（没有单独设置）")
		} else {
			o.reply(name + " 的私聊人格（单独设置）：\n" + current)
		}
		return nil
	case "默认":
		if err := updatePrivatePersonality(wxid, nil, ""); err != nil {
			return err
		}
		pyrt.Log("[v3.217-private-persona] action=default member=" + osMemberTag(wxid) + " changed=yes")
		o.reply(name + "：私聊人格已恢复为通用人格")
		return nil
	}
	if n := pystr.Len(text); n > v3217PersonaMax {
		o.reply(fmt.Sprintf("人格太长（%d字），最多 %d 字，没有保存", n, v3217PersonaMax))
		return nil
	}
	if err := updatePrivatePersonality(wxid, &text, pyrt.OrStr(info.Label, info.Contact)); err != nil {
		return err
	}
	pyrt.Log(fmt.Sprintf("[v3.217-private-persona] action=set member=%s chars=%d changed=yes", osMemberTag(wxid), pystr.Len(text)))
	o.reply(fmt.Sprintf("%s：私聊人格已单独设置（%d字），下一条私聊起生效；通用的私聊规则仍然适用", name, pystr.Len(text)))
	return nil
}
