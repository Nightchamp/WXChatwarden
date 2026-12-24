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
	p := &osPending{identity: id, kind: kind, summary: summary, value: value, wxid: wxid, memoryID: memoryID, created: o.clock()}
	if o.nlAuto.Load() && !osNLManualKinds[kind] {
		pyrt.Log("[v3.170-owner-settings] group=" + pyrt.Repr(id.Name) + " action=" + kind + " pending=yes")
		// Run this operation itself, not whatever is pending by then: a
		// model test may finish in the background at any moment, and its
		// result keeps waiting for the owner.
		o.resolve(p, true)
		return
	}
	if o.nlAuto.Load() {
		o.nlStop.Store(true)
	}
	o.askPending(p, preview, true)
}

// askPending stores p and asks the owner to confirm it. Results of background
// model tests come here directly: a running batch must never confirm them.
// Without replace it returns false when another operation is still waiting.
func (o *OwnerSettings) askPending(p *osPending, preview *string, replace bool) bool {
	o.askMu.Lock()
	defer o.askMu.Unlock()
	o.mu.Lock()
	if !replace && o.pending != nil && o.clock()-o.pending.created <= OS_CONFIRM_TTL {
		o.mu.Unlock()
		return false
	}
	replaced := o.pending != nil
	o.pending = p
	o.mu.Unlock()
	pyrt.Log("[v3.170-owner-settings] group=" + pyrt.Repr(p.identity.Name) + " action=" + p.kind + " pending=yes")
	var lines []string
	if replaced {
		lines = append(lines, "（之前的待确认操作已作废）")
	}
	lines = append(lines, "待确认："+p.summary)
	if preview != nil {
		lines = append(lines, "预览：\n"+pyrt.OrStr(pystr.Strip(*preview), "（空）"))
	}
	lines = append(lines, "2分钟内回复“确认”执行，回复“取消”放弃")
	o.reply(strings.Join(lines, "\n"))
	return true
}

// resolvePending takes the live operation in one step, so what is confirmed
// is what was waiting; false when nothing waits.
func (o *OwnerSettings) resolvePending(confirmed bool) bool {
	o.mu.Lock()
	p := o.pending
	o.pending = nil
	live := p != nil && o.clock()-p.created <= OS_CONFIRM_TTL
	o.mu.Unlock()
	return live && o.resolve(p, confirmed)
}

func (o *OwnerSettings) resolve(p *osPending, confirmed bool) bool {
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
					if len(committed) == 0 {
						return err
					}
					o.modelPartial(committed, "改用 "+modelWithChannel(ms.model), function, err)
					stop = true
					return nil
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
			done = "「" + osFunctionsLabel(committed) + "」已改用 " + modelWithChannel(ms.model) + osModelEffect(committed)
			if len(refused) > 0 {
				done += "；复核没通过、保持不变：" + strings.Join(refused, "；")
			}
		case "model_default":
			fns, _ := p.value.([]string)
			for n, name := range fns {
				if _, err := adminSetModel(name, "default", false); err != nil {
					if n == 0 {
						return err
					}
					o.modelPartial(fns[:n], "恢复默认模型", name, err)
					stop = true
					return nil
				}
			}
			label := osFunctionsLabel(fns)
			if label == "所有功能" {
				done = label + "已恢复默认模型"
			} else {
				done = "「" + label + "」已恢复默认模型"
			}
		case "search_set":
			service, _ := p.value.(searchService)
			text, changed, err := o.setSearch(service)
			if err != nil {
				return err
			}
			if done = text; !changed {
				o.reply(done)
				stop = true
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

// modelPartial reports a batch that stopped at failed after some functions
// had already changed.
func (o *OwnerSettings) modelPartial(changed []string, what, failed string, err error) {
	pyrt.Log("[v3.223-owner-model] partial=yes changed=" + pyrt.PyStr(len(changed)) + " failed=" + failed + " error=" + pyrt.ErrName(err))
	o.reply("「" + strings.Join(changed, "、") + "」已" + what + "；「" + failed + "」没有成功，后面的没有继续。发 /设置 模型 核对当前状态")
}
