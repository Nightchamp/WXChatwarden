// Owner settings: per-group switches, cooldowns, mute and personality (owner_settings.py).
package cw

import (
	"fmt"
	"strings"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pystr"
)

func osGroupText(index string, cfg pyrt.GroupCfg) string {
	personality := pystr.Strip(pyStrOr(cfg["personality"]))
	def := pystr.Strip(pyrt.OrStr(pyStrOr(cfg["default_personality"]), personality))
	custom := personality != def
	cooldown := func(key string) string {
		if v, ok := cfg[key]; ok {
			f, _ := pyrt.PyFloatOf(v)
			return fmtDuration(f)
		}
		return fmtDuration(osDefaultCooldown) + "（默认）"
	}
	preview := pystr.Head(personality, 80)
	if pystr.Len(personality) > 80 {
		preview += "…"
	}
	mute := "开"
	if cfg["muted"] == true {
		mute = "关（不处理）"
	}
	kind := "默认"
	if custom {
		kind = "自定义"
	}
	return strings.Join([]string{
		index + ". " + pyrt.CfgString(cfg, "name"),
		"总开关：" + mute,
		"主动发言：" + osYN(osFlag(cfg, "proactive_enabled")),
		"主动冷却：" + cooldown("proactive_any_bot_cooldown_sec"),
		"主动间隔：" + cooldown("proactive_send_cooldown_sec"),
		"入群欢迎：" + osYN(osFlag(cfg, "welcome_enabled")),
		"后台配置保密：" + osYN(cfg["runtime_privacy_enabled"] != false),
		fmt.Sprintf("人格：%s，%d字", kind, pystr.Len(personality)),
		"人格开头：" + pyrt.OrStr(preview, "（空）"),
	}, "\n")
}

func (o *OwnerSettings) boolSetting(cfg pyrt.GroupCfg, args []string, key, item, label string) error {
	value, ok := false, false
	if len(args) == 1 {
		value, ok = osSwitch(args[0])
	}
	if !ok {
		o.reply("用法：/设置 <群号> " + item + " 开|关")
		return nil
	}
	if err := o.write(osIdentityOf(cfg), map[string]any{key: value}, []string{key}, nil); err != nil {
		return err
	}
	name := pyrt.CfgString(cfg, "name")
	pyrt.Log("[v3.170-owner-settings] group=" + pyrt.Repr(name) + " action=" + key + " value=" + osYN(value) + " changed=yes")
	state := "关闭"
	if value {
		state = "开启"
	}
	o.reply(name + "：" + label + "已" + state)
	return nil
}

func (o *OwnerSettings) cooldownSetting(cfg pyrt.GroupCfg, args []string, item string) error {
	key := osCooldownKeys[item]
	if len(args) != 1 {
		o.reply("用法：/设置 <群号> " + item + " <时长>|默认")
		return nil
	}
	id := osIdentityOf(cfg)
	var shown string
	if args[0] == "默认" {
		if err := o.write(id, nil, nil, []string{key}); err != nil {
			return err
		}
		shown = fmtDuration(osDefaultCooldown) + "（默认）"
	} else {
		seconds, ok := parseDuration(args[0])
		if !ok {
			o.reply("时长无效：支持 0 到 24小时，例如 2400、40分钟、1小时")
			return nil
		}
		if err := o.write(id, map[string]any{key: seconds}, []string{key}, nil); err != nil {
			return err
		}
		shown = fmtDuration(seconds)
	}
	name := pyrt.CfgString(cfg, "name")
	pyrt.Log("[v3.170-owner-settings] group=" + pyrt.Repr(name) + " action=" + key + " value=" + shown + " changed=yes")
	suffix := ""
	if !osFlag(cfg, "proactive_enabled") {
		suffix = "（当前主动发言是关闭的）"
	}
	o.reply(name + "：" + item + "已设为 " + shown + suffix)
	return nil
}

func (o *OwnerSettings) muteSwitch(cfg pyrt.GroupCfg, args []string) error {
	value, ok := false, false
	if len(args) == 1 {
		value, ok = osSwitch(args[0])
	}
	if !ok {
		o.reply("用法：/设置 <群号> 总开关 开|关")
		return nil
	}
	id := osIdentityOf(cfg)
	name := pyrt.CfgString(cfg, "name")
	if value {
		if err := o.write(id, nil, nil, []string{"muted"}); err != nil {
			return err
		}
		pyrt.Log("[v3.170-owner-settings] group=" + pyrt.Repr(name) + " action=muted value=关 changed=yes")
		o.reply(name + "：总开关已打开，从现在起正常处理（关闭期间的消息不会补）")
		return nil
	}
	o.setPending(id, "mute", "关闭 "+name+" 的总开关（完全不处理：不记录、不回复）", nil, nil, "", "")
	return nil
}

func (o *OwnerSettings) personality(cfg pyrt.GroupCfg, args []string, raw string) error {
	id := osIdentityOf(cfg)
	name := pyrt.CfgString(cfg, "name")
	if len(args) == 0 {
		o.reply(name + " 当前人格：\n" + pyrt.OrStr(pystr.Strip(pyStrOr(cfg["personality"])), "（空）"))
		return nil
	}
	if len(args) == 1 && args[0] == "默认" {
		def := pystr.Strip(pyStrOr(pyrt.OrAny(cfg["default_personality"], pyrt.OrAny(cfg["personality"], ""))))
		o.setPending(id, "personality_default", "把 "+name+" 恢复为默认人格", &def, nil, "", "")
		return nil
	}
	var worker OwnerSettingsWorker
	if o.lookup != nil {
		worker = o.lookup(name)
	}
	if worker == nil {
		o.reply("这个群当前没有在运行，暂时不能生成人格")
		return nil
	}
	if len(args) == 1 && args[0] == "随机" {
		o.reply("正在随机生成人格，稍等")
		personality, summary, err := worker.RandomPersonality()
		if err != nil {
			pyrt.Log("[v3.170-owner-settings] group=" + pyrt.Repr(name) + " action=personality_random " +
				"generator_failed=yes error=" + pyrt.ErrName(err) + " changed=no")
			o.reply("随机人格生成失败，原人格没有改动")
			return nil
		}
		o.setPending(id, "personality_set", "把 "+name+" 换成随机人格："+summary, &personality, personality, "", "")
		return nil
	}
	request := ""
	if m := osPersonalityRe.Match(raw); m != nil {
		request = pystr.Strip(m.Group(1))
	}
	if request == "" {
		o.reply("用法：/设置 <群号> 人格 默认|随机|<人格要求>")
		return nil
	}
	o.reply("正在整理人格，稍等")
	optimized, err := worker.OptimizePersonality(request)
	if err != nil {
		pyrt.Log("[v3.170-owner-settings] group=" + pyrt.Repr(name) + " action=personality_custom " +
			"optimizer_failed=yes error=" + pyrt.ErrName(err) + " changed=no")
		o.reply("人格整理失败，原人格没有改动")
		return nil
	}
	o.setPending(id, "personality_set", fmt.Sprintf("把 %s 换成新人格（%d字）", name, pystr.Len(optimized)), &optimized, optimized, "", "")
	return nil
}
