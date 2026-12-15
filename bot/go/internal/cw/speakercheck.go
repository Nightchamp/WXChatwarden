// Speaker check (v3.216, Go only; off unless CW_V3216_SPEAKER_CHECK is on).
//
// The reply model sometimes credited one member's line to another, for
// example answering the person who asked with "you just said …" about a line
// someone else wrote. Every context line already carries its sender, so this
// marks the lines written by the current trigger sender and tells the model to
// check the sender of a line before it restates it.
package cw

import (
	"wxchatwarden/bot/internal/pyrt"
	"wxchatwarden/bot/internal/pystr"
)

func v3216SpeakerCheckEnabled() bool { return pyrt.EnvOn("CW_V3216_SPEAKER_CHECK", "0") }

// v3216TriggerMark is appended inside the sender brackets of context lines
// written by the current trigger sender.
const v3216TriggerMark = " | 当前触发者"

// v3216SameSender reports whether a stored group_messages sender is the
// trigger sender. Only real member wxids match; bot, unknown and empty
// senders never do.
func v3216SameSender(rowSender, triggerSender string) bool {
	a := v317SenderWxid(rowSender)
	return a != "" && a == v317SenderWxid(triggerSender)
}

// v3216FormalRule is added to the identity rules of group formal and vision
// replies.
const v3216FormalRule = "- 最近群聊上下文里带「当前触发者」标记的行，才是当前触发者本人发的；连续几行也可能来自不同的人。" +
	"用“你说”“你刚说”“你提到”等把一句话算到当前触发者头上之前，先核对那一行方括号里的发送者；" +
	"不是当前触发者说的，要么点明是谁说的，要么不提，拿不准是谁说的就不要点人。" +
	"群友说你记错人或说错话时，先自己对照上下文核对，再简短更正，不要让对方替你回忆。\n"

// v3216ProactiveRule is added to the proactive (unprompted) prompt.
const v3216ProactiveRule = "\n\n若 draft 提到、转述或调侃某位群友说过的话，必须与那一行方括号里的发送者一致；" +
	"相邻几行可能来自不同的人，要逐行核对，不要把两个人的话合成一个人的，拿不准是谁说的就不要点人。"

// v3216MarkTrigger returns label with the trigger mark when the row was
// written by the trigger sender and the check is on.
func v3216MarkTrigger(label, rowSender, triggerSender string) string {
	if pystr.Strip(triggerSender) == "" || !v3216SpeakerCheckEnabled() || !v3216SameSender(rowSender, triggerSender) {
		return label
	}
	return label + v3216TriggerMark
}
