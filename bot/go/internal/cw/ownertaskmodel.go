// v3.223: choose the model of owner tasks with "/设置 模型 任务 …", like the
// other functions. The gateway keeps the choice, tests a candidate and runs
// the tasks; it has to know the function (see PORTING.md).
package cw

import (
	"strings"

	"wxchatwarden/bot/internal/pyrt"
)

// v3223TaskFunction is the function name in the menu and in the gateway's
// model policy.
const v3223TaskFunction = "任务"

func v3223OwnerTaskModelEnabled() bool { return pyrt.EnvOn("CW_V3223_OWNER_TASK_MODEL", "0") }

// osModelFunctionNames lists the functions "/设置 模型" offers.
func osModelFunctionNames() []string {
	names := append([]string(nil), MODEL_FUNCTIONS...)
	if v3223OwnerTaskModelEnabled() {
		names = append(names, v3223TaskFunction)
	}
	return names
}

// v3223FunctionName accepts the full name of the function as well.
func v3223FunctionName(token string) string {
	if v3223OwnerTaskModelEnabled() && token == "管理员任务" {
		return v3223TaskFunction
	}
	return token
}

// ownerSettingsHelp is the help text with the functions on offer.
func ownerSettingsHelp() string {
	if !v3223OwnerTaskModelEnabled() {
		return OWNER_SETTINGS_HELP
	}
	list := "功能：" + strings.Join(MODEL_FUNCTIONS, " ")
	return strings.Replace(OWNER_SETTINGS_HELP, list, list+" "+v3223TaskFunction+"（任务=管理员任务）", 1)
}

// osModelEffect says when a model change of these functions takes effect.
func osModelEffect(functions []string) string {
	if len(functions) == 1 && functions[0] == v3223TaskFunction {
		return "，下一个管理员任务起生效"
	}
	return "，新对话立即生效"
}
