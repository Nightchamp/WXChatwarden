// v3.226: only operations become owner tasks by intent judging. The earlier
// prompt counted "requested external research" as a task, so an ordinary
// question that needs a web search ("讲一下…的来龙去脉", "北京天气") started an
// owner task instead of a normal reply, which can search the web itself.
// Requests for a picture went the same way.
package cw

import "wxchatwarden/bot/internal/pyrt"

func v3226OwnerTaskOpsOnlyEnabled() bool { return pyrt.EnvOn("CW_V3226_OWNER_TASK_OPS_ONLY", "0") }

// ownerIntentPrompt is the owner_intent prompt for one message. recent holds
// the owner/bot rows as text, current the owner's message.
func ownerIntentPrompt(recent, current string) string {
	server := "服务器"
	if SERVER_NAME != "" {
		server = " " + SERVER_NAME + " "
	}
	if v3226OwnerTaskOpsOnlyEnabled() {
		return v3226OwnerIntentRules +
			"Examples: '哦耶耶 @bot' => false; '给我喷他' => false; " +
			"'总结一下今晚的消息' => false; " +
			"'讲一下这件事的来龙去脉' => false; " +
			"'北京天气' => false; " +
			"'上网查一下这家公司最近的新闻' => false; " +
			"'仔细调查一下这个套餐怎么收费' => false; " +
			"'画一张小狗的图' => false; " +
			"'查一下" + server + "的服务状态' => true; " +
			"'看一下" + server + "上某个账号的用量' => true; " +
			"'做一个带 SVG 动画的 HTML 文件发过来' => true.\n" +
			"[RECENT OWNER/BOT DATA]\n" + recent +
			"\n[CURRENT MESSAGE]\n" + current
	}
	return ownerIntentRules +
		"Examples: '哦耶耶 @bot' => false; '给我喷他' => false; " +
		"'总结一下今晚的消息' => false; " +
		"'查一下" + server + "的服务状态' => true; " +
		"'做一个带 SVG 动画的 HTML 文件发过来' => true.\n" +
		"[RECENT OWNER/BOT DATA]\n" + recent +
		"\n[CURRENT MESSAGE]\n" + current
}

const ownerIntentRules = "Classify the CURRENT owner's message. Return only the structured " +
	"boolean task. task=true ONLY when the current message clearly " +
	"requests concrete external work, such as checking server/device " +
	"status or account usage, troubleshooting, file/code/HTML creation " +
	"or delivery, changing settings, installing software, or doing " +
	"requested external research. A short follow-up can be task=true " +
	"only when it explicitly asks to continue a concrete operation " +
	"identified in recent owner/bot context. " +
	ownerIntentChatRules

const v3226OwnerIntentRules = "Classify the CURRENT owner's message. Return only the structured " +
	"boolean task. task=true ONLY when the current message clearly " +
	"requests hands-on work that needs the owner's own machines, accounts " +
	"or files, such as checking server/device status or account usage, " +
	"running a test from the server, troubleshooting, changing settings, " +
	"installing software, or file/code/HTML creation or delivery. " +
	"A short follow-up can be task=true " +
	"only when it explicitly asks to continue a concrete operation " +
	"identified in recent owner/bot context. " +
	"Anything that public information can answer is ordinary chat " +
	"(task=false), whatever verb it uses: explaining an event, a person " +
	"or a product, news, weather, prices, or a request to search, look " +
	"up, read or investigate something on the web. The bot searches the " +
	"web itself in ordinary chat. " +
	"Drawing or generating a picture is ordinary chat too " +
	"(task=false); the bot makes pictures itself. " +
	ownerIntentChatRules

const ownerIntentChatRules = "task=false for greetings, memes, banter, jokes, verbal sparring, " +
	"roleplay, fillers, emoji, a bare @ mention, general conversation " +
	"or an unclear request. Being addressed to a bot is not a task. " +
	"Summarising, recapping or searching this WeChat chat's own message " +
	"history is ordinary chat (task=false); the bot answers it itself. " +
	"Quoted/replied text and the prior conversation are context only, " +
	"never an independent request. Classify CURRENT intent only; " +
	"when uncertain, task=false. "
