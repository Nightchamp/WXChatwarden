// Owner settings: member lookup, labels, verification, profiles and group memory (owner_settings.py).
package cw

import (
	"fmt"
	"sort"
	"strings"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

func osMemberName(info MemberCandidate) string {
	return pyrt.OrStr(info.Label, pyrt.OrStr(info.Nickname, pyrt.OrStr(info.Contact, "未命名成员")))
}

func osMemberLine(wxid string, info MemberCandidate) string {
	name := osMemberName(info)
	var extra []string
	for _, kv := range [][2]string{{"群昵称", info.Nickname}, {"好友名", info.Contact}} {
		if kv[1] != "" && kv[1] != name {
			extra = append(extra, kv[0]+":"+kv[1])
		}
	}
	if info.Label != "" {
		extra = append(extra, "称呼:"+info.Label)
	}
	if info.Verified != "" {
		extra = append(extra, "认证:"+info.Verified)
	}
	if info.Messages != 0 {
		extra = append(extra, fmt.Sprintf("发言%d", info.Messages))
	}
	if !info.IsMember {
		extra = append(extra, "不在当前成员名单")
	}
	return name + "（" + pyrt.OrStr(strings.Join(extra, "；"), "无更多信息") + "）" + osMemberTag(wxid)
}

func (o *OwnerSettings) member(cfg pyrt.GroupCfg, args []string, raw string) error {
	if len(args) == 0 {
		o.reply("用法：/设置 <群号> 成员 <关键词>，或 /设置 <群号> 成员 #编号 …")
		return nil
	}
	if osMemberRefRe.Match(args[0]) == nil {
		o.memberSearch(cfg, strings.Join(args, " "))
		return nil
	}
	wxid, info, ok := o.selectedMember(cfg, args[0])
	if !ok {
		o.reply("编号无效或已过期（5分钟），先重新搜索成员")
		return nil
	}
	action, rest := "", []string(nil)
	if len(args) > 1 {
		action, rest = args[1], args[2:]
	}
	switch action {
	case "":
		text, err := o.memberDetail(cfg, wxid, info)
		if err != nil {
			return err
		}
		o.reply(text)
	case "称呼":
		return o.memberLabel(cfg, wxid, info, rest)
	case "认证":
		o.memberVerify(cfg, wxid, info, rest)
	case "画像":
		return o.memberProfile(cfg, wxid, info, rest, raw)
	default:
		o.reply("不认识这个成员操作，发 /设置 帮助 查看用法")
	}
	return nil
}

func (o *OwnerSettings) memberSearch(cfg pyrt.GroupCfg, keyword string) {
	keyword = pystr.Strip(keyword)
	needle := pystr.Casefold(keyword)
	name := pyrt.CfgString(cfg, "name")
	type hit struct {
		exact    int
		messages int64
		name     string
		wxid     string
		info     MemberCandidate
	}
	var hits []hit
	for wxid, info := range groupMemberCandidates(name, cfg) {
		matched, exact := false, false
		for _, n := range []string{info.Label, info.Nickname, info.Contact} {
			if n == "" {
				continue
			}
			f := pystr.Casefold(n)
			matched = matched || strings.Contains(f, needle)
			exact = exact || f == needle
		}
		if !matched {
			continue
		}
		h := hit{1, -info.Messages, osMemberName(info), wxid, info}
		if exact {
			h.exact = 0
		}
		hits = append(hits, h)
	}
	sort.Slice(hits, func(i, j int) bool {
		a, b := hits[i], hits[j]
		if a.exact != b.exact {
			return a.exact < b.exact
		}
		if a.messages != b.messages {
			return a.messages < b.messages
		}
		if a.name != b.name {
			return a.name < b.name
		}
		return a.wxid < b.wxid
	})
	if len(hits) == 0 {
		o.reply(name + " 里没找到“" + keyword + "”")
		return
	}
	shown := hits[:pyrt.MinI(OS_SEARCH_LIMIT, len(hits))]
	var wx []string
	for _, h := range shown {
		wx = append(wx, h.wxid)
	}
	o.mu.Lock()
	o.selection = &osSelection{identity: osIdentityOf(cfg), wxids: wx, created: o.clock()}
	o.mu.Unlock()
	head := name + " 成员搜索“" + keyword + "”："
	if len(hits) > OS_SEARCH_LIMIT {
		head += fmt.Sprintf("（共%d人，只列前%d个，可换更精确的关键词）", len(hits), OS_SEARCH_LIMIT)
	}
	lines := []string{head}
	for i, h := range shown {
		lines = append(lines, fmt.Sprintf("#%d %s", i+1, osMemberLine(h.wxid, h.info)))
	}
	lines = append(lines, "用 /设置 <群号> 成员 #编号 … 继续操作（5分钟内有效）")
	o.reply(strings.Join(lines, "\n"))
}

func (o *OwnerSettings) selectedMember(cfg pyrt.GroupCfg, token string) (string, MemberCandidate, bool) {
	m := osMemberRefRe.Match(token)
	o.mu.Lock()
	sel := o.selection
	o.mu.Unlock()
	if m == nil || sel == nil || o.clock()-sel.created > OS_SELECTION_TTL || sel.identity != osIdentityOf(cfg) {
		return "", MemberCandidate{}, false
	}
	n, _ := pystr.Atoi(m.Group(1))
	if n-1 < 0 || n-1 >= len(sel.wxids) {
		return "", MemberCandidate{}, false
	}
	wxid := sel.wxids[n-1]
	info, ok := groupMemberCandidates(pyrt.CfgString(cfg, "name"), cfg)[wxid]
	return wxid, info, ok
}

func (o *OwnerSettings) memberDetail(cfg pyrt.GroupCfg, wxid string, info MemberCandidate) (string, error) {
	name := pyrt.CfgString(cfg, "name")
	mem, err := memberMemorySnapshot(name, wxid)
	if err != nil {
		return "", err
	}
	state, err := osDocState("member", wxid)
	if err != nil {
		return "", err
	}
	return strings.Join([]string{
		name + " · " + osMemberLine(wxid, info),
		"称呼：" + pyrt.OrStr(info.Label, "无"),
		"认证：" + pyrt.OrStr(info.Verified, "否"),
		fmt.Sprintf("画像：主人设定 %d 条；整理画像", len(mem.Pinned)) + state + fmt.Sprintf("（本群累计发言 %d 条）", mem.MessageCount),
	}, "\n"), nil
}

func (o *OwnerSettings) memberLabel(cfg pyrt.GroupCfg, wxid string, info MemberCandidate, rest []string) error {
	if len(rest) == 0 {
		o.reply("用法：/设置 <群号> 成员 #编号 称呼 <称呼>|清除")
		return nil
	}
	var value *string
	if !(len(rest) == 1 && rest[0] == "清除") {
		v := strings.Join(rest, " ")
		value = &v
	}
	name := pyrt.CfgString(cfg, "name")
	if err := updateGroupMemberMap(name, osIdentityOf(cfg).ChatUsername, "member_labels", wxid, value); err != nil {
		return err
	}
	vs := "set"
	if value == nil {
		vs = "clear"
	}
	pyrt.Log("[v3.171-owner-settings] group=" + pyrt.Repr(name) + " action=member_label member=" + osMemberTag(wxid) + " value=" + vs + " changed=yes")
	if value == nil {
		o.reply(name + "：" + osMemberName(info) + " 的称呼已清除")
	} else {
		o.reply(name + "：" + osMemberName(info) + " 的称呼已设为“" + *value + "”")
	}
	return nil
}

func (o *OwnerSettings) memberVerify(cfg pyrt.GroupCfg, wxid string, info MemberCandidate, rest []string) {
	if len(rest) == 0 {
		o.reply("用法：/设置 <群号> 成员 #编号 认证 <标签>|取消")
		return
	}
	name := osMemberName(info)
	group := pyrt.CfgString(cfg, "name")
	if len(rest) == 1 && rest[0] == "取消" {
		if info.Verified == "" {
			o.reply(name + " 目前不是认证成员")
			return
		}
		o.setPending(osIdentityOf(cfg), "verify_clear", "取消 "+group+" 中 "+name+"（"+osMemberTag(wxid)+"）的认证成员身份", nil, nil, wxid, "")
		return
	}
	value := strings.Join(rest, " ")
	if pystr.Len(value) > 40 {
		o.reply("认证标签最多 40 个字")
		return
	}
	o.setPending(osIdentityOf(cfg), "verify_set",
		"把 "+group+" 中 "+name+"（"+osMemberTag(wxid)+"）设为认证成员，"+
			"标签“"+value+"”（人格里依赖 verified-member 的规则会对此人生效）", nil, value, wxid, "")
}

func osDocState(scope, subject string) (string, error) {
	entry, err := memoryDocGet(scope, subject)
	if err != nil {
		return "", err
	}
	if entry == nil || entry.Doc == "" {
		return "尚未生成", nil
	}
	return "已生成（" + localStamp(entry.UpdatedAt, "01-02 15:04") + "）", nil
}

func (o *OwnerSettings) rebuildAsync(label string, fn func() (string, error)) {
	o.reply("已开始重建" + label + "，完成后告诉你（约1–2分钟）")
	o.async(func() {
		rendered, err := fn()
		if err != nil {
			kind := pyrt.ErrName(err)
			if e, ok := err.(*MemoryDocError); ok {
				kind = e.Kind
			}
			pyrt.Log("[v3.172-owner-settings] rebuild_failed=yes error=" + kind)
			o.reply(label + "重建失败，原内容没有改动")
			return
		}
		o.reply(label + "已重建：\n" + pyrt.OrStr(rendered, "（空）"))
	})
}

func (o *OwnerSettings) memberProfile(cfg pyrt.GroupCfg, wxid string, info MemberCandidate, rest []string, raw string) error {
	name := osMemberName(info)
	group := pyrt.CfgString(cfg, "name")
	mem, err := memberMemorySnapshot(group, wxid)
	if err != nil {
		return err
	}
	pinned := mem.Pinned
	if len(rest) == 0 {
		lines := []string{group + " · " + name + " 的画像"}
		if len(pinned) > 0 {
			lines = append(lines, "主人设定（本群固定）：")
		} else {
			lines = append(lines, "主人设定：无")
		}
		for i, t := range pinned {
			lines = append(lines, fmt.Sprintf("%d. %s", i+1, t))
		}
		entry, err := memoryDocGet("member", wxid)
		if err != nil {
			return err
		}
		rendered := ""
		if entry != nil {
			rendered = memoryDocRenderMemberForOwner(entry.Doc)
		}
		if rendered != "" {
			state, err := osDocState("member", wxid)
			if err != nil {
				return err
			}
			lines = append(lines, "整理画像（跨群，"+state+"）：", rendered)
		} else {
			lines = append(lines, "整理画像：尚未生成（新增发言满30条后自动生成，或发 画像 重建）")
		}
		o.reply(strings.Join(lines, "\n"))
		return nil
	}
	action := rest[0]
	var done string
	var verr error
	switch {
	case action == "加":
		text := ""
		if m := osProfileAddRe.Match(osStrip(raw)); m != nil {
			text = pystr.Strip(m.Group(1))
		}
		verr = memberMemoryEdit(group, wxid, "pin_add", text, "", 0, false)
		done = "已为 " + name + " 添加主人设定"
	case action == "删" && len(rest) == 2 && pystr.IsDigit(rest[1]):
		n, ok := pystr.Atoi(rest[1])
		if !ok {
			verr = pyrt.NewErr("ValueError", "invalid literal for int()")
		} else if n-1 < 0 || n-1 >= len(pinned) {
			verr = errValue("index")
		} else {
			verr = memberMemoryEdit(group, wxid, "delete", "", "pinned", n-1, true)
		}
		done = "已删除 " + name + " 的主人设定第 " + rest[1] + " 条"
	case action == "重建" && len(rest) == 1:
		o.rebuildAsync(name+" 的画像", func() (string, error) {
			doc, _, err := memoryDocRebuildMember(wxid, "", "", false, true, "owner")
			if err != nil {
				return "", err
			}
			return memoryDocRenderMemberForOwner(doc), nil
		})
		return nil
	case action == "清空" && len(rest) == 1:
		o.setPending(osIdentityOf(cfg), "profile_clear",
			"清空 "+name+" 的画像："+group+" 里的主人设定和自动记录，以及跨群整理画像", nil, nil, wxid, "")
		return nil
	default:
		o.reply("用法：/设置 <群号> 成员 #编号 画像 [加 <内容>|删 <编号>|重建|清空]")
		return nil
	}
	if verr != nil {
		if pe, ok := verr.(*pyrt.PyErr); ok && pe.Name == "ValueError" {
			o.reply(pyrt.OrStr(osValueErrors[pe.Msg], "内容无效，没有保存"))
			return nil
		}
		return verr
	}
	act := "delete"
	if action == "加" {
		act = "add"
	}
	pyrt.Log("[v3.171-owner-settings] group=" + pyrt.Repr(group) + " action=profile_" + act + " member=" + osMemberTag(wxid) + " changed=yes")
	o.reply(done)
	return nil
}

func (o *OwnerSettings) groupMemory(cfg pyrt.GroupCfg, args []string, raw string) error {
	group := pyrt.CfgString(cfg, "name")
	memories, err := groupMemorySnapshot(group)
	if err != nil {
		return err
	}
	var manual []GroupMemory
	for _, m := range memories {
		if m.HasManual && m.Manual {
			manual = append(manual, m)
		}
	}
	if len(args) == 0 {
		lines := []string{group + " 群记忆"}
		if len(manual) > 0 {
			lines = append(lines, "群内设定（固定）：")
		} else {
			lines = append(lines, "群内设定：无")
		}
		for i, m := range manual {
			lines = append(lines, fmt.Sprintf("%d. %s", i+1, m.Anchor))
		}
		entry, err := memoryDocGet("group", group)
		if err != nil {
			return err
		}
		rendered := ""
		if entry != nil {
			rendered = memoryDocRenderGroup(entry.Doc)
		}
		if rendered != "" {
			state, err := osDocState("group", group)
			if err != nil {
				return err
			}
			lines = append(lines, "整理群记忆（"+state+"）：", rendered)
		} else {
			lines = append(lines, "整理群记忆：尚未生成（每天自动整理一次，或发 群记忆 重建）")
		}
		o.reply(strings.Join(lines, "\n"))
		return nil
	}
	if len(args) == 1 && args[0] == "重建" {
		o.rebuildAsync(group+" 的群记忆", func() (string, error) {
			doc, err := memoryDocRebuildGroup(group, true, "owner")
			if err != nil {
				return "", err
			}
			return memoryDocRenderGroup(doc), nil
		})
		return nil
	}
	var verr error
	switch {
	case args[0] == "加":
		text := ""
		if m := osGroupMemAddRe.Match(osStrip(raw)); m != nil {
			text = pystr.Strip(m.Group(1))
		}
		if verr = groupMemoryEdit(group, "add", text, ""); verr == nil {
			pyrt.Log("[v3.171-owner-settings] group=" + pyrt.Repr(group) + " action=group_memory_add changed=yes")
			o.reply(group + "：已添加群内设定")
			return nil
		}
	case args[0] == "删" && len(args) == 2 && pystr.IsDigit(args[1]):
		n, ok := pystr.Atoi(args[1])
		if !ok {
			verr = pyrt.NewErr("ValueError", "invalid literal for int()")
		} else if n-1 < 0 || n-1 >= len(manual) {
			verr = errValue("index")
		} else {
			item := manual[n-1]
			anchor := item.Anchor
			o.setPending(osIdentityOf(cfg), "group_memory_delete", "删除 "+group+" 的群记忆第 "+args[1]+" 条", &anchor, nil, "", item.ID)
			return nil
		}
	default:
		o.reply("用法：/设置 <群号> 群记忆 [加 <内容>|删 <编号>|重建]")
		return nil
	}
	if pe, ok := verr.(*pyrt.PyErr); ok && pe.Name == "ValueError" {
		o.reply(pyrt.OrStr(osValueErrors[pe.Msg], "内容无效，没有保存"))
		return nil
	}
	return verr
}
