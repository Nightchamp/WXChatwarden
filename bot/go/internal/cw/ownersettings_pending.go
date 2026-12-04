// Owner settings: pending confirmations and batch apply (owner_settings.py).
package cw

import (
	"strings"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

func (o *OwnerSettings) livePending() *osPending {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.pending == nil {
		return nil
	}
	if o.clock()-o.pending.created > OS_CONFIRM_TTL {
		o.pending = nil
		return nil
	}
	return o.pending
}

func (o *OwnerSettings) setPending(id osIdentity, kind, summary string, preview *string, value any, wxid, memoryID string) {
	o.mu.Lock()
	replaced := o.pending != nil
	o.pending = &osPending{identity: id, kind: kind, summary: summary, value: value, wxid: wxid, memoryID: memoryID, created: o.clock()}
	o.mu.Unlock()
	pyrt.Log("[v3.170-owner-settings] group=" + pyrt.Repr(id.Name) + " action=" + kind + " pending=yes")
	if o.nlAuto.Load() {
		if !osNLManualKinds[kind] {
			o.resolvePending(true)
			return
		}
		o.nlStop.Store(true)
	}
	var lines []string
	if replaced {
		lines = append(lines, "（之前的待确认操作已作废）")
	}
	lines = append(lines, "待确认："+summary)
	if preview != nil {
		lines = append(lines, "预览：\n"+pyrt.OrStr(pystr.Strip(*preview), "（空）"))
	}
	lines = append(lines, "2分钟内回复“确认”执行，回复“取消”放弃")
	o.reply(strings.Join(lines, "\n"))
}

func (o *OwnerSettings) resolvePending(confirmed bool) bool {
	o.mu.Lock()
	p := o.pending
	o.pending = nil
	o.mu.Unlock()
	if p == nil || o.clock()-p.created > OS_CONFIRM_TTL {
		o.reply("待确认操作已过期，请重新发起")
		return true
	}
	id := p.identity
	if !confirmed {
		pyrt.Log("[v3.170-owner-settings] group=" + pyrt.Repr(id.Name) + " action=" + p.kind + " cancelled=yes changed=no")
		o.reply("已取消，配置没有改动")
		return true
	}
	var done string
	stop := false
	err := osCatch(func() error {
		switch p.kind {
		case "mute":
			if err := o.write(id, map[string]any{"muted": true}, []string{"muted"}, nil); err != nil {
				return err
			}
			done = id.Name + "：总开关已关闭，该群消息不再处理"
		case "personality_default":
			if err := o.checkIdentity(id); err != nil {
				return err
			}
			if _, err := updateGroupPersonalityConfig(id.Name, nil, true); err != nil {
				return err
			}
			done = id.Name + "：已恢复默认人格"
		case "personality_set":
			if err := o.checkIdentity(id); err != nil {
				return err
			}
			v, _ := p.value.(string)
			if _, err := updateGroupPersonalityConfig(id.Name, &v, false); err != nil {
				return err
			}
			done = id.Name + "：人格已更新"
		case "verify_set", "verify_clear":
			var value *string
			if p.kind == "verify_set" {
				v, _ := p.value.(string)
				value = &v
			}
			if err := updateGroupMemberMap(id.Name, id.ChatUsername, "verified_members", p.wxid, value); err != nil {
				return err
			}
			if p.kind == "verify_set" {
				done = id.Name + "：认证成员已设置"
			} else {
				done = id.Name + "：认证成员已取消"
			}
		case "profile_clear":
			if err := o.checkIdentity(id); err != nil {
				return err
			}
			if err := memberMemoryEdit(id.Name, p.wxid, "clear", "", "", 0, false); err != nil {
				return err
			}
			if err := memoryDocDelete("member", p.wxid); err != nil {
				return err
			}
			done = id.Name + "：该成员画像已清空"
		case "nl_batch":
			items, _ := p.value.([]osNLItem)
			o.runBatch(items)
			stop = true
		case "model_set":
			ms, _ := p.value.(osModelSet)
			var committed, refused []string
			for _, function := range ms.functions {
				result, err := adminSetModel(function, ms.model, false)
				if err != nil {
					return err
				}
				if result["committed"] == true {
					committed = append(committed, function)
				} else {
					probe, _ := result["probe"].(map[string]any)
					if probe == nil {
						probe = map[string]any{}
					}
					refused = append(refused, function+"："+osReason(probe))
				}
			}
			if len(committed) == 0 {
				o.reply(ms.model + " 复核没通过（" + strings.Join(refused, "；") + "）。没有改动")
				stop = true
				return nil
			}
			done = "「" + osFunctionsLabel(committed) + "」已改用 " + modelWithChannel(ms.model) + "，新对话立即生效"
			if len(refused) > 0 {
				done += "；复核没通过、保持不变：" + strings.Join(refused, "；")
			}
		case "model_default":
			fns, _ := p.value.([]string)
			for _, name := range fns {
				if _, err := adminSetModel(name, "default", false); err != nil {
					return err
				}
			}
			label := osFunctionsLabel(fns)
			if label == "所有功能" {
				done = label + "已恢复默认模型"
			} else {
				done = "「" + label + "」已恢复默认模型"
			}
		case "group_memory_delete":
			if err := o.checkIdentity(id); err != nil {
				return err
			}
			if err := groupMemoryEdit(id.Name, "delete", "", p.memoryID); err != nil {
				return err
			}
			done = id.Name + "：群记忆已删除"
		default:
			return pyrt.NewErr("RuntimeError", "unknown pending kind")
		}
		return nil
	})
	if err != nil {
		pyrt.Log("[v3.170-owner-settings] group=" + pyrt.Repr(id.Name) + " action=" + p.kind + " confirm_failed=yes error=" + pyrt.ErrName(err) + " changed=no")
		o.reply("执行失败，配置没有改动")
		return true
	}
	if stop {
		return true
	}
	pyrt.Log("[v3.170-owner-settings] group=" + pyrt.Repr(id.Name) + " action=" + p.kind + " confirmed=yes changed=yes")
	o.reply(done)
	return true
}
