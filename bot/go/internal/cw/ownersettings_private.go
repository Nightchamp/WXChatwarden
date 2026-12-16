// Owner settings: private-chat switches, privacy and the per-contact list (owner_settings.py).
package cw

import (
	"fmt"
	"sort"
	"strings"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

func (o *OwnerSettings) privateSwitch(args []string) error {
	value, ok := false, false
	if len(args) == 1 {
		value, ok = osSwitch(args[0])
	}
	if !ok {
		o.reply("用法：/设置 私聊 开|关")
		return nil
	}
	if err := updateRuntimeSetting("private_nonowner_enabled", value); err != nil {
		return err
	}
	pyrt.Log("[v3.170-owner-settings] action=private_nonowner value=" + osYN(value) + " changed=yes")
	overrides := privateContactOverrides()
	suffix := ""
	if len(overrides) > 0 {
		suffix = fmt.Sprintf("（另有 %d 人单独设置，不受影响；发 /设置 私聊 查看）", len(overrides))
	}
	state := "关闭"
	if value {
		state = "开启"
	}
	o.reply("除主人以外的私聊回复默认已" + state + suffix)
	return nil
}

func (o *OwnerSettings) privatePrivacy(args []string) error {
	if len(args) == 0 {
		o.reply("私聊后台配置保密：" + osYN(privateRuntimePrivacyEnabled()) + "\n用 /设置 私聊 保密 开|关 修改")
		return nil
	}
	value, ok := false, false
	if len(args) == 1 {
		value, ok = osSwitch(args[0])
	}
	if !ok {
		o.reply("用法：/设置 私聊 保密 开|关")
		return nil
	}
	if err := updateRuntimeSetting("private_runtime_privacy_enabled", value); err != nil {
		return err
	}
	pyrt.Log("[v3.170-owner-settings] action=private_runtime_privacy value=" + osYN(value) + " changed=yes")
	if value {
		o.reply("私聊后台配置保密已开启")
	} else {
		o.reply("私聊后台配置保密已关闭：被问到时会如实说出实际回答的模型名，提示词、路径、密钥等仍保密")
	}
	return nil
}

func osMemberTag(wxid string) string { return "id…" + pyrt.Sha256hex(wxid)[:6] }

func osPrivateName(wxid string, info PrivateCandidate) string {
	return pyrt.OrStr(info.Label, pyrt.OrStr(info.Contact, "未命名联系人（"+osMemberTag(wxid)+"）"))
}

func osPrivateState(info PrivateCandidate) string {
	if info.Override == nil {
		return osYN(privateNonownerEnabled()) + "（跟随默认）"
	}
	return osYN(*info.Override) + "（单独设置）"
}

func osPrivateLine(wxid string, info PrivateCandidate) string {
	line := osPrivateName(wxid, info) + " —— " + osPrivateState(info)
	if privatePersonality(wxid) != "" {
		line += " · 单独人格"
	}
	return line
}

func (o *OwnerSettings) privateSelect(wxids []string) {
	o.mu.Lock()
	o.privateSel = &osSelection{wxids: append([]string(nil), wxids...), created: o.clock()}
	o.mu.Unlock()
}

func (o *OwnerSettings) privateSelected(token string) (string, PrivateCandidate, bool) {
	m := osMemberRefRe.Match(token)
	o.mu.Lock()
	sel := o.privateSel
	o.mu.Unlock()
	if m == nil || sel == nil || o.clock()-sel.created > OS_SELECTION_TTL {
		return "", PrivateCandidate{}, false
	}
	n, _ := pystr.Atoi(m.Group(1))
	index := n - 1
	if index < 0 || index >= len(sel.wxids) {
		return "", PrivateCandidate{}, false
	}
	wxid := sel.wxids[index]
	info, ok := privateContactCandidates(true)[wxid]
	return wxid, info, ok
}

func (o *OwnerSettings) private(args []string, raw string) error {
	if len(args) == 0 {
		o.reply(o.privateOverview())
		return nil
	}
	if handled, err := o.privatePersona(raw); handled {
		return err
	}
	if args[0] == "保密" {
		return o.privatePrivacy(args[1:])
	}
	if len(args) == 1 {
		if _, ok := osSwitch(args[0]); ok {
			return o.privateSwitch(args)
		}
	}
	if named := osPrivateNameRe.Match(osStrip(raw)); named != nil {
		action := named.Group(2)
		if !osPrivateActions[action] {
			o.reply("用法：/设置 私聊 【名字】 开|关|默认")
			return nil
		}
		query := pystr.Strip(named.Group(1))
		hits := fuzzyMembers(privateFuzzyCands(privateContactCandidates(true)), query)
		if len(hits) == 0 {
			o.reply("没找到像“" + query + "”的联系人")
			return nil
		}
		if len(hits) > 1 && hits[0].Score-hits[1].Score < OS_FUZZY_MARGIN {
			o.privateShowCandidates(query, hits, action)
			return nil
		}
		info := privateContactCandidates(true)[hits[0].Wxid]
		return o.privateApply(hits[0].Wxid, info, action)
	}
	if osMemberRefRe.Match(args[0]) != nil {
		wxid, info, ok := o.privateSelected(args[0])
		if !ok {
			o.reply("编号无效或已过期（5分钟），先发 /设置 私聊 或搜索联系人")
			return nil
		}
		if len(args) == 1 {
			o.reply(osPrivateLine(wxid, info) + "\n用 /设置 私聊 " + args[0] + " 开|关|默认 修改")
			return nil
		}
		if len(args) == 2 && osPrivateActions[args[1]] {
			return o.privateApply(wxid, info, args[1])
		}
		o.reply("用法：/设置 私聊 #编号 开|关|默认")
		return nil
	}
	if len(args) == 2 && (args[0] == "搜" || args[0] == "搜索") {
		o.privateSearch(args[1])
		return nil
	}
	o.reply("用法：/设置 私聊 [开|关|搜 <关键词>|#编号 开|关|默认|【名字】 开|关|默认]")
	return nil
}

type osPrivEntry struct {
	wxid string
	info PrivateCandidate
}

func (o *OwnerSettings) privateOverview() string {
	cands := privateContactCandidates(false)
	lines := []string{
		"私聊开关（主人自己的私聊始终正常，不受影响）",
		"默认：" + osYN(privateNonownerEnabled()) + "（没单独设置的人按这个）",
		"后台配置保密：" + osYN(privateRuntimePrivacyEnabled()) + "（对所有私聊生效，含主人；/设置 私聊 保密 开|关）",
	}
	var overridden, recent []osPrivEntry
	for w, i := range cands {
		if i.Override != nil {
			overridden = append(overridden, osPrivEntry{w, i})
		}
		if i.Session {
			recent = append(recent, osPrivEntry{w, i})
		}
	}
	sort.Slice(overridden, func(a, b int) bool {
		x, y := overridden[a], overridden[b]
		if *x.info.Override != *y.info.Override {
			return *x.info.Override
		}
		nx, ny := osPrivateName(x.wxid, x.info), osPrivateName(y.wxid, y.info)
		if nx != ny {
			return nx < ny
		}
		return x.wxid < y.wxid
	})
	sort.Slice(recent, func(a, b int) bool {
		if recent[a].info.Last != recent[b].info.Last {
			return recent[a].info.Last > recent[b].info.Last
		}
		return recent[a].wxid < recent[b].wxid
	})
	if len(recent) > OS_PRIVATE_LIST_LIMIT {
		recent = recent[:OS_PRIVATE_LIST_LIMIT]
	}
	var shown []string
	for _, e := range append(append([]osPrivEntry(nil), overridden...), recent...) {
		if !pyrt.ContainsStr(shown, e.wxid) {
			shown = append(shown, e.wxid)
		}
	}
	o.privateSelect(shown)
	index := map[string]int{}
	for n, w := range shown {
		index[w] = n + 1
	}
	if len(overridden) > 0 {
		lines = append(lines, "单独设置：")
		for _, e := range overridden {
			lines = append(lines, fmt.Sprintf("#%d %s", index[e.wxid], osPrivateLine(e.wxid, e.info)))
		}
	} else {
		lines = append(lines, "单独设置：无")
	}
	var rest []osPrivEntry
	for _, e := range recent {
		if e.info.Override == nil {
			rest = append(rest, e)
		}
	}
	if len(rest) > 0 {
		lines = append(lines, "最近私聊过的人：")
		for _, e := range rest {
			lines = append(lines, fmt.Sprintf("#%d %s", index[e.wxid], osPrivateLine(e.wxid, e.info)))
		}
	}
	lines = append(lines, "用 /设置 私聊 #编号 开|关|默认 单独设置（5分钟内有效）；找别人用 /设置 私聊 搜 <关键词>")
	return strings.Join(lines, "\n")
}

func (o *OwnerSettings) privateSearch(keyword string) {
	keyword = pystr.Strip(keyword)
	needle := pystr.Casefold(keyword)
	type hit struct {
		exact, session int
		last           int64
		name, wxid     string
		info           PrivateCandidate
	}
	var hits []hit
	for wxid, info := range privateContactCandidates(true) {
		var names []string
		for _, n := range []string{info.Label, info.Contact} {
			if n != "" {
				names = append(names, n)
			}
		}
		matched, exact := false, false
		for _, n := range names {
			f := pystr.Casefold(n)
			matched = matched || strings.Contains(f, needle)
			exact = exact || f == needle
		}
		if !matched {
			continue
		}
		h := hit{1, 1, -info.Last, osPrivateName(wxid, info), wxid, info}
		if exact {
			h.exact = 0
		}
		if info.Session {
			h.session = 0
		}
		hits = append(hits, h)
	}
	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		if a.exact != b.exact {
			return a.exact < b.exact
		}
		if a.session != b.session {
			return a.session < b.session
		}
		if a.last != b.last {
			return a.last < b.last
		}
		if a.name != b.name {
			return a.name < b.name
		}
		return a.wxid < b.wxid
	})
	if len(hits) == 0 {
		o.reply("联系人里没找到“" + keyword + "”。用法：/设置 私聊 搜 <关键词>，或 /设置 私聊 【名字】 开|关|默认")
		return
	}
	shown := hits[:pyrt.MinI(OS_SEARCH_LIMIT, len(hits))]
	var wx []string
	for _, h := range shown {
		wx = append(wx, h.wxid)
	}
	o.privateSelect(wx)
	head := "联系人搜索“" + keyword + "”："
	if len(hits) > OS_SEARCH_LIMIT {
		head += fmt.Sprintf("（共%d人，只列前%d个，可换更精确的关键词）", len(hits), OS_SEARCH_LIMIT)
	}
	lines := []string{head}
	for n, h := range shown {
		lines = append(lines, fmt.Sprintf("#%d %s", n+1, osPrivateLine(h.wxid, h.info)))
	}
	lines = append(lines, "用 /设置 私聊 #编号 开|关|默认 继续（5分钟内有效）")
	o.reply(strings.Join(lines, "\n"))
}

func (o *OwnerSettings) privateShowCandidates(query string, hits []osFuzzyHit, action string) {
	shown := hits[:pyrt.MinI(5, len(hits))]
	var wx []string
	for _, h := range shown {
		wx = append(wx, h.Wxid)
	}
	o.privateSelect(wx)
	cands := privateContactCandidates(true)
	lines := []string{"有几位像“" + query + "”，你指的是哪位？"}
	for n, h := range shown {
		lines = append(lines, fmt.Sprintf("#%d %s", n+1, osPrivateLine(h.Wxid, cands[h.Wxid])))
	}
	lines = append(lines, "回复如“/设置 私聊 #1 "+action+"”即可（5分钟内有效）")
	o.reply(strings.Join(lines, "\n"))
}

func (o *OwnerSettings) privateApply(wxid string, info PrivateCandidate, action string) error {
	name := osPrivateName(wxid, info)
	var state string
	switch action {
	case "忘记":
		removed, err := privateThreadForget(wxid)
		if err != nil {
			return err
		}
		state = fmt.Sprintf("私聊记忆已清除（%d 条存档和摘要），开关不变", removed)
	case "默认":
		if err := updatePrivateContact(wxid, nil, ""); err != nil {
			return err
		}
		state = "已取消单独设置，跟随默认（当前" + osYN(privateNonownerEnabled()) + "）"
	default:
		value, _ := osSwitch(action)
		label := pyrt.OrStr(info.Label, info.Contact)
		if err := updatePrivateContact(wxid, &value, label); err != nil {
			return err
		}
		if value {
			state = "私聊回复已单独开启"
		} else {
			state = "私聊回复已单独关闭"
		}
	}
	pyrt.Log("[v3.193-owner-settings] action=private_contact member=" + osMemberTag(wxid) + " value=" + action + " changed=yes")
	o.reply(name + "：" + state)
	return nil
}
