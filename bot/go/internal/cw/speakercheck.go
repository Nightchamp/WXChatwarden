// Speaker check (v3.216, Go only; off unless CW_V3216_SPEAKER_CHECK is on).
//
// The reply model sometimes credited one member's line to another, for
// example answering the person who asked with "you just said …" about a line
// someone else wrote. Every context line already carries its sender, so this
// marks the lines written by the current trigger sender and tells the model to
// check the sender of a line before it restates it.
package cw

import (
	"strings"

	"wxchatwarden/bot/internal/pyrt"
	"wxchatwarden/bot/internal/pystr"
)

func v3216SpeakerCheckEnabled() bool { return pyrt.EnvOn("CW_V3216_SPEAKER_CHECK", "0") }

// v3216TriggerMark is appended inside the sender brackets of context lines
// written by the current trigger sender.
const v3216TriggerMark = " | 当前触发者"

// v3216MemberID returns the database member id behind a stored or trigger
// sender ("dbwxid:<id>" or "<id>"), or "" for the bot, placeholders and
// legacy rows ("me", "other", "group", "member:…") whose sender is not a
// database-proven member id.
func v3216MemberID(sender string) string {
	raw := pystr.Strip(sender)
	if strings.HasPrefix(raw, "dbwxid:") {
		raw = pystr.Strip(strings.SplitN(raw, ":", 2)[1])
	}
	switch raw {
	case "", "bot", "unknown", "me", "other", "group":
		return ""
	}
	if strings.HasPrefix(raw, "member:") || (_DB_PRIMARY_BOT_WXID != "" && raw == _DB_PRIMARY_BOT_WXID) {
		return ""
	}
	return raw
}

// v3216SameSender reports whether a stored group_messages sender is the
// trigger sender, by exact member id.
func v3216SameSender(rowSender, triggerSender string) bool {
	a := v3216MemberID(rowSender)
	return a != "" && a == v3216MemberID(triggerSender)
}

// v3216SafeLabel keeps a sender label from imitating the context syntax: a
// display name cannot close the brackets or carry the trigger mark.
func v3216SafeLabel(label string) string {
	r := strings.NewReplacer("[", "［", "]", "］", "\n", " ", "\r", " ", "当前触发者", "当前·触发者")
	return r.Replace(label)
}

// v3216FormalRule is added to the identity rules of group formal and vision
// replies.
const v3216FormalRule = "- 最近群聊上下文里带「当前触发者」标记的行，才是当前触发者本人发的；连续几行也可能来自不同的人。" +
	"一行里“↳ 回复 某人:”之后的部分、以及引用块里的原文，是被引用者说的，不是这一行发送者说的。" +
	"用“你说”“你刚说”“你提到”等把一句话算到当前触发者头上之前，先核对它的发送者；" +
	"不是当前触发者说的，就点明是谁说的，或用不指人的说法（如“刚才有人提到”）。" +
	"群友说你记错人或说错话时，先自己对照上下文核对：确实错了就简短更正，没错就说明原话是谁说的，不要让对方替你回忆。\n"

// v3216ProactiveRule is added to the proactive (unprompted) prompt.
const v3216ProactiveRule = "\n\n若 draft 提到、转述或调侃某位群友说过的话，必须与那一行方括号里的发送者一致；" +
	"“↳ 回复 某人:”之后是被引用者的话，不是这一行发送者的。" +
	"相邻几行可能来自不同的人，要逐行核对，不要把两个人的话合成一个人的，拿不准是谁说的就不要点人。"

// v3216MarkTrigger returns label, made safe and marked when the row was
// written by the trigger sender, when the check is on; otherwise label as is.
func v3216MarkTrigger(label, rowSender, triggerSender string) string {
	if !v3216SpeakerCheckEnabled() {
		return label
	}
	label = v3216SafeLabel(label)
	if pystr.Strip(triggerSender) == "" || !v3216SameSender(rowSender, triggerSender) {
		return label
	}
	return label + v3216TriggerMark
}
