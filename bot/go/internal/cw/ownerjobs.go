// Port of bot/chatwarden/owner_jobs.py: the bot-owned delivery outbox for
// source-authenticated owner jobs. Sending is at-most-once under ambiguity.
package cw

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"wxchatwarden/bot/internal/store"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyjson"
	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

var (
	OWNER_OUTBOX             = pyJoin(DATA_DIR, "owner-agent-outbox")
	OWNER_HANDOFF            = pyJoin(DATA_DIR, "owner-files")
	ojSafeFile               = pyre.MustCompile(`[A-Za-z0-9][A-Za-z0-9._-]{0,99}\Z`)
	ojMaxFileBytes     int64 = 20 * 1024 * 1024
	ojIdentifier             = pyre.MustCompile(`owner-[a-f0-9]{32}\Z`)
	ojTerminal               = pyrt.StrSet("succeeded", "failed", "interrupted")
	ojInterval               = 3 * time.Second
	ojLock             sync.Mutex
	ojStarted          bool
	ojOutstanding      = map[string]*pyjson.Object{}
	ojGroupWorkers     = map[string]OwnerGroupWorker{}
	OWNER_STOP_COMMAND = pyre.MustCompile(`^\s*(?:@\S+\s*)*(?:停止|终止|取消|中止|停掉|结束)\s*(?:管理员)?任务\s*` +
		`(?:#\s*([0-9a-fA-F]{6}))?\s*[。.!！]?\s*(?:@\S+\s*)*$`)
	ojFirstNoticeS = 45
	ojNoticeEveryS = 180
	ojToolLabels   = map[string]string{
		"run_command": "执行命令", "read_file": "读文件", "write_file": "写文件",
		"search_web": "搜索网页", "read_url_content": "读取网页",
		"view_file": "查看文件", "finish": "整理结果",
	}
	ojFailureReasons = map[string]string{
		"stalled":     "超过 10 分钟没有任何进展，判定为卡住，已终止",
		"safety_cap":  "运行达到 60 分钟保底上限，已终止",
		"tool_budget": "工具调用次数达到上限，已终止",
	}
)

// OwnerGroupWorker is what owner delivery needs from a group worker: its
// send lock and proactive cooldown accounting.
type OwnerGroupWorker interface {
	ChatName() string
	Stopped() bool
	ReplyGeneration() int64
	// ReplySendManyGuarded returns ok=false when the worker changed.
	ReplySendManyGuarded(generation int64, texts []string) (bool, error)
}

func ownerJobsIsStopCommand(text string) bool { return OWNER_STOP_COMMAND.Match(text) != nil }

// ownerJobsRegisterGroupWorker is owner_jobs.register_group_worker. The
// Python version holds weak references; Go workers unregister on stop.
func ownerJobsRegisterGroupWorker(w OwnerGroupWorker) {
	ojLock.Lock()
	ojGroupWorkers[w.ChatName()] = w
	ojLock.Unlock()
}

func ownerJobsUnregisterGroupWorker(w OwnerGroupWorker) {
	ojLock.Lock()
	if ojGroupWorkers[w.ChatName()] == w {
		delete(ojGroupWorkers, w.ChatName())
	}
	ojLock.Unlock()
}

func ojFile(rid string) (string, error) {
	if ojIdentifier.FullMatch(rid) == nil {
		return "", pyrt.NewErr("ValueError", "invalid owner task id")
	}
	return filepath.Join(OWNER_OUTBOX, rid+".json"), nil
}

func ojSave(state *pyjson.Object) error {
	if err := os.MkdirAll(OWNER_OUTBOX, 0o700); err != nil {
		return err
	}
	os.Chmod(OWNER_OUTBOX, 0o700)
	target, err := ojFile(ojStr(state, "request_id"))
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(OWNER_OUTBOX, ".owner-")
	if err != nil {
		return err
	}
	temp := f.Name()
	defer os.Remove(temp)
	f.Chmod(0o600)
	data := pyjson.MustDumps(state, pyjson.Options{})
	if _, err := f.WriteString(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(temp, target)
}

func ojStr(o *pyjson.Object, key string) string {
	v, _ := o.Get(key)
	s, _ := v.(string)
	return s
}

func ojLoad() {
	entries, err := os.ReadDir(OWNER_OUTBOX)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "owner-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		path := filepath.Join(OWNER_OUTBOX, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		rid := strings.TrimSuffix(name, ".json")
		if _, err := ojFile(rid); err != nil {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		v, err := pyjson.Loads(raw)
		if err != nil {
			continue
		}
		item, ok := v.(*pyjson.Object)
		if !ok {
			continue
		}
		delivery := ojStr(item, "delivery")
		scope := ojStr(item, "scope")
		if ojStr(item, "request_id") != rid || (scope != "group" && scope != "private") ||
			!pyrt.StrSet("pending", "sending", "sent", "uncertain")[delivery] {
			continue
		}
		// A pre-crash send attempt may have reached WeChat; never duplicate
		// it automatically.
		if delivery == "sending" {
			item.Set("delivery", "uncertain")
			if ojSave(item) != nil {
				continue
			}
		}
		if delivery == "pending" {
			ojPut(rid, item)
		}
	}
}

func ownerJobsEnsureStarted() {
	if os.Getenv("CW_IGNORE_LIVE_OWNER_SETTINGS") == "1" {
		return
	}
	ojLock.Lock()
	defer ojLock.Unlock()
	if ojStarted {
		return
	}
	ojLoad()
	go ojMonitor()
	ojStarted = true
	pyrt.Log(fmt.Sprintf("[wechat-owner-async] delivery_monitor=ready retained=%d", len(ojOutstanding)))
}

// ownerJobsSubmit is owner_jobs.submit. An empty string with ok=false is
// Python's None (a duplicate ACK is suppressed).
func ownerJobsSubmit(ev *store.Event, instruction, chatName string, privateChat bool, context []OwnerContextItem) (string, bool, error) {
	owner := ownerWxid()
	if !verifiedOwnerEvent(ev, owner, privateChat) {
		return "", false, llmErr("owner_not_verified")
	}
	instruction = oqOwnText(ev, instruction)
	if ownerJobsIsStopCommand(instruction) {
		return ojStop(instruction, chatName, privateChat), true, nil
	}
	if v3220OwnerQuoteTooLong(ev, instruction) {
		return "管理员任务指令超过 12000 字，没有提交；请缩短后再发。", true, nil
	}
	instruction = v3220OwnerQuoteInstruction(ev, instruction)
	accepted, err := submitOwner(ev, instruction, owner, privateChat, context)
	if err != nil {
		return "", false, err
	}
	rid := pyrt.PyStr(accepted["request_id"])
	target, err := ojFile(rid)
	if err != nil {
		return "", false, err
	}
	ojLock.Lock()
	item := ojOutstanding[rid]
	if item == nil {
		if _, serr := os.Stat(target); serr == nil {
			ojLock.Unlock()
			return "", false, nil
		}
		scope := "group"
		if privateChat {
			scope = "private"
		}
		item = pyjson.NewObject().
			Set("request_id", rid).
			Set("scope", scope).
			Set("chat", chatName).
			Set("delivery", "pending").
			Set("started_at", pyjson.Float(pyrt.Now())).
			Set("last_notice", 0).
			Set("last_notice_tool_count", 0).
			Set("ack_claimed", false)
		if err := ojSave(item); err != nil {
			ojLock.Unlock()
			return "", false, err
		}
		ojPut(rid, item)
	}
	if v, _ := item.Get("ack_claimed"); pyrt.Truthy(v) {
		ojLock.Unlock()
		return "", false, nil
	}
	item.Set("ack_claimed", true)
	err = ojSave(item)
	ojLock.Unlock()
	if err != nil {
		return "", false, err
	}
	ownerJobsEnsureStarted()
	label := "深入处理"
	if accepted["effort"] == "medium" {
		label = "只读查询"
	}
	return "已接收管理员任务 #" + pystr.Tail(rid, 6) + "（" + label + "），正在处理。" +
		"任务完成后会自动回报；耗时较长时会发送阶段进度。", true, nil
}

func ojStop(instruction, chatName string, privateChat bool) string {
	suffix := strings.ToLower(OWNER_STOP_COMMAND.Match(instruction).Group(1))
	scope := "group"
	if privateChat {
		scope = "private"
	}
	ojLock.Lock()
	var candidates []string
	for rid, item := range ojOutstanding {
		if ojStr(item, "chat") == chatName && ojStr(item, "scope") == scope &&
			ojStr(item, "delivery") == "pending" && (suffix == "" || strings.HasSuffix(rid, suffix)) {
			candidates = append(candidates, rid)
		}
	}
	ojLock.Unlock()
	sort.Strings(candidates)
	label := ""
	if suffix != "" {
		label = " #" + suffix
	}
	if len(candidates) == 0 {
		return "没有找到正在进行的管理员任务" + label + "。"
	}
	if len(candidates) > 1 {
		var listed []string
		for _, rid := range candidates {
			listed = append(listed, "#"+pystr.Tail(rid, 6))
		}
		return "当前有多个管理员任务在进行：" + strings.Join(listed, "、") + "。请回复「停止任务 #编号」。"
	}
	rid := candidates[0]
	state, err := ownerCancel(rid)
	if err != nil {
		if e, ok := asLLMError(err); ok {
			pyrt.Log("[wechat-owner-async] cancel_failed=" + e.Kind)
			return "停止管理员任务 #" + pystr.Tail(rid, 6) + " 的请求没有发送成功，请稍后再试。"
		}
		pyrt.Log("[wechat-owner-async] cancel_failed=" + pyrt.ErrName(err))
		return "停止管理员任务 #" + pystr.Tail(rid, 6) + " 的请求没有发送成功，请稍后再试。"
	}
	pyrt.Log("[wechat-owner-async] cancel_requested=yes state=" + pyStrAny(state["state"]))
	if state["state"] == "succeeded" {
		return "管理员任务 #" + pystr.Tail(rid, 6) + " 已经完成，结果马上发出。"
	}
	return "收到，正在停止管理员任务 #" + pystr.Tail(rid, 6) + "，停下后会回报停止前的进展。"
}

// ojSeq keeps dict insertion order for the monitor's iteration.
var ojSeq = map[string]int64{}
var ojNextSeq int64

// ojPut stores an outstanding record; ojLock must be held.
func ojPut(rid string, item *pyjson.Object) {
	if _, ok := ojOutstanding[rid]; !ok {
		ojNextSeq++
		ojSeq[rid] = ojNextSeq
	}
	ojOutstanding[rid] = item
}

func ojClaim(rid string, terminal bool) *pyjson.Object {
	ojLock.Lock()
	defer ojLock.Unlock()
	item := ojOutstanding[rid]
	if item == nil || ojStr(item, "delivery") != "pending" {
		return nil
	}
	if terminal {
		item.Set("delivery", "sending")
		if err := ojSave(item); err != nil {
			// Python's _save raises here and nothing is sent; the record
			// stays "sending" in memory so this process never sends it.
			pyrt.Log("[wechat-owner-async] claim_save_failed=" + pyrt.ErrName(err))
			return nil
		}
	}
	return item.Copy()
}

func ojDelivered(rid string) {
	ojLock.Lock()
	defer ojLock.Unlock()
	if item := ojOutstanding[rid]; item != nil {
		item.Set("delivery", "sent")
		ojSave(item)
		delete(ojOutstanding, rid)
		delete(ojSeq, rid)
	}
}

// ojDeliver is the exact normal bot send guard.
func ojDeliver(item *pyjson.Object, message string) error {
	chat := ojStr(item, "chat")
	if chat == "" || pystr.Len(chat) > 160 {
		return pyrt.NewErr("ValueError", "invalid delivery chat")
	}
	prefix := BOT_PREFIX
	chunks := splitFormalReply(message)
	if len(chunks) == 0 {
		return pyrt.NewErr("ValueError", "empty owner final")
	}
	outgoing := make([]string, len(chunks))
	for i, part := range chunks {
		outgoing[i] = prefix + part
	}
	scope := ojStr(item, "scope")
	if scope == "private" {
		if _, _, err := privateFocusAndSendMany(chat, outgoing, nil); err != nil {
			return err
		}
	} else {
		if groupMuted(chat) {
			return errors.New("group muted")
		}
		ojLock.Lock()
		worker := ojGroupWorkers[chat]
		ojLock.Unlock()
		if worker == nil || worker.Stopped() {
			return errors.New("group worker unavailable")
		}
		ok, err := worker.ReplySendManyGuarded(worker.ReplyGeneration(), outgoing)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("group worker changed during owner delivery")
		}
	}
	key := chat
	if scope != "group" {
		key = "private:" + chat
	}
	return saveMessage(key, "bot", prefix+message)
}

func ojProgress(item *pyjson.Object, state map[string]any) {
	rid := ojStr(item, "request_id")
	startedV, _ := item.Get("started_at")
	started, _ := pyrt.Num(startedV)
	elapsed := pyrt.MaxF(0, pyrt.Now()-started)
	milestone := 0
	if elapsed >= float64(ojFirstNoticeS) {
		milestone = ojFirstNoticeS
	}
	if elapsed >= float64(ojNoticeEveryS) {
		milestone = int(elapsed/float64(ojNoticeEveryS)) * ojNoticeEveryS
	}
	lastV, _ := item.Get("last_notice")
	last, _ := pyrt.Num(lastV)
	if milestone == 0 || last >= float64(milestone) {
		return
	}
	toolCount := int64(0)
	if pyrt.Truthy(state["tool_count"]) {
		toolCount, _ = pyrt.PyInt(state["tool_count"])
	}
	phase := ""
	if pyrt.Truthy(state["phase"]) {
		phase = pyrt.PyStr(state["phase"])
	}
	lastToolV, _ := item.Get("last_notice_tool_count")
	lastTool, _ := pyrt.Num(lastToolV)
	if float64(toolCount) <= lastTool && phase == "starting" {
		return
	}
	minutes := pyrt.MaxI(1, int(elapsed/60))
	step := ""
	if pyrt.Truthy(state["last_tool"]) {
		step = ojToolLabels[pyrt.PyStr(state["last_tool"])]
	}
	status := "仍在处理中"
	switch phase {
	case "stopping":
		status = "正在停止"
	case "wrapup":
		status = "正在收尾整理结果"
	}
	msg := fmt.Sprintf("管理员任务 #%s %s：已运行约 %d 分钟，", pystr.Tail(rid, 6), status, minutes) +
		fmt.Sprintf("调用 %d 次工具", toolCount)
	if step != "" {
		msg += "，最近一步是" + step
	}
	msg += "。不需要了可以回复「"
	if ojStr(item, "scope") == "group" {
		msg += "@我 "
	}
	msg += "停止任务 #" + pystr.Tail(rid, 6) + "」。"
	if err := ojDeliver(item, msg); err != nil {
		pyrt.Log("[wechat-owner-async] progress_delivery_failed=" + pyrt.ErrName(err))
		return
	}
	ojLock.Lock()
	if current := ojOutstanding[rid]; current != nil {
		current.Set("last_notice", milestone)
		current.Set("last_notice_tool_count", toolCount)
		ojSave(current)
	}
	ojLock.Unlock()
}

func ojHumanSize(size int64) string {
	if size < 1024 {
		return fmt.Sprintf("%d B", size)
	}
	if size < 1024*1024 {
		return fmt.Sprintf("%.1f KB", float64(size)/1024)
	}
	return fmt.Sprintf("%.1f MB", float64(size)/1024/1024)
}

type ojTaskFile struct {
	Name string
	Size int64
}

// exactInt is `type(v) is int` for decoded JSON.
func exactInt(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		if !pyjson.IsInt(x) {
			return 0, false
		}
		n, err := x.Int64()
		return n, err == nil
	case int:
		return int64(x), true
	case int64:
		return x, true
	}
	return 0, false
}

func ojTaskFiles(task map[string]any) []ojTaskFile {
	var files []ojTaskFile
	list, _ := task["files"].([]any)
	if len(list) > 3 {
		list = list[:3]
	}
	for _, entry := range list {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		name, ok := m["name"].(string)
		size, isInt := exactInt(m["size"])
		if ok && ojSafeFile.FullMatch(name) != nil && isInt && size > 0 && size <= ojMaxFileBytes {
			files = append(files, ojTaskFile{name, size})
		}
	}
	return files
}

func ojSendOneFile(item *pyjson.Object, name string) (string, error) {
	rid := ojStr(item, "request_id")
	source := filepath.Join(OWNER_HANDOFF, rid, name)
	staged, err := stageSendFile(source, pystr.Tail(rid, 12))
	if err != nil {
		return "", err
	}
	defer unstageSendFile(staged)
	if ojStr(item, "scope") == "private" {
		return privateFocusAndSendFile(ojStr(item, "chat"), staged)
	}
	if groupMuted(ojStr(item, "chat")) {
		return "", errors.New("group muted")
	}
	return focusAndSendFile(ojStr(item, "chat"), staged)
}

func ojDeliverFiles(item *pyjson.Object, files []ojTaskFile) {
	rid := ojStr(item, "request_id")
	record := item.Copy()
	// The final text is already delivered; never let this copy resurrect
	// the pre-send "pending" state (that would replay the text on restart).
	record.Set("delivery", "sent")
	states := pyjson.NewObject()
	record.Set("files", states)
	var problems []string
	for _, entry := range files {
		name := entry.Name
		states.Set(name, "sending")
		// durable before the only UI attempt for this file
		if err := ojSave(record); err != nil {
			pyrt.Log("[wechat-owner-files] save_failed=" + pyrt.ErrName(err) + " remaining=skipped")
			return
		}
		upload, err := ojSendOneFile(item, name)
		result := "sent"
		var unconfirmed *FileSendUnconfirmedError
		switch {
		case errors.As(err, &unconfirmed):
			result = "uncertain"
		case err != nil:
			result = "failed"
			pyrt.Log("[wechat-owner-files] send_failed=" + pyrt.ErrName(err))
		case upload == "failed":
			result = "upload_failed"
		}
		states.Set(name, result)
		if err := ojSave(record); err != nil {
			pyrt.Log("[wechat-owner-files] save_failed=" + pyrt.ErrName(err) + " remaining=skipped")
			return
		}
		switch result {
		case "uncertain":
			problems = append(problems, name+" 发送结果不确定，为避免重复未重发")
		case "upload_failed":
			problems = append(problems, name+" 已提交但微信显示上传失败")
		case "failed":
			problems = append(problems, name+" 未能发送")
		}
	}
	pyrt.Log(fmt.Sprintf("[wechat-owner-files] task=%s files=%d problems=%d", pystr.Tail(rid, 6), len(files), len(problems)))
	if len(problems) > 0 {
		if err := ojDeliver(item, "管理员任务 #"+pystr.Tail(rid, 6)+" 的附件："+strings.Join(problems, "；")+"。"); err != nil {
			pyrt.Log("[wechat-owner-files] notice_failed=" + pyrt.ErrName(err))
		}
	}
}

func ojFailureText(rid string, task map[string]any) string {
	errText := "执行失败"
	if pyrt.Truthy(task["error"]) {
		errText = pyrt.PyStr(task["error"])
	}
	errText = pystr.Head(errText, 45)
	count := ""
	if tools, ok := exactInt(task["tool_count"]); ok && tools > 0 {
		count = fmt.Sprintf("，已调用 %d 次工具", tools)
	}
	partial, ok := task["partial"].(string)
	if !ok || pystr.Strip(partial) == "" || _INTERNAL_PROTOCOL_FIELD_RE.Has(partial) {
		partial = ""
	}
	if partial != "" && v3219OwnerPlainTextEnabled() && pystr.Strip(ownerPlainText(partial)) == "" {
		partial = "" // e.g. only an opening code fence
	}
	detail := ""
	if partial != "" {
		detail = "\n停止前的进展：\n" + ojPartialTail(partial)
	}
	if errText == "cancelled" {
		return "管理员任务 #" + pystr.Tail(rid, 6) + " 已按你的指令停止" + count + "。" + detail +
			"\n停止前的操作可能已经生效，未自动重试。"
	}
	if errText == "model_unavailable" || errText == "model_policy_unreadable" {
		// Refused before any tool could run.
		text := "管理员任务 #" + pystr.Tail(rid, 6) + " 没有开始执行：给管理员任务选的模型现在不可用。"
		if errText == "model_policy_unreadable" {
			text = "管理员任务 #" + pystr.Tail(rid, 6) + " 没有开始执行：网关读不到给管理员任务选的模型。可稍后重发。"
		}
		if !v3223OwnerTaskModelEnabled() {
			return text + "请在网关把管理员任务恢复为默认模型，再重发任务。"
		}
		return text + "私聊我「/设置 模型 任务 默认」可恢复默认模型，也可以换一个模型，再重发任务。"
	}
	reason := errText
	if r, ok := ojFailureReasons[errText]; ok {
		reason = r
	}
	return "管理员任务 #" + pystr.Tail(rid, 6) + " 未能完整完成（" + reason + count + "）。" + detail +
		"\n已有操作可能产生效果，未自动重试；请先检查现状。"
}

func ojFinish(item *pyjson.Object, task map[string]any) {
	rid := ojStr(item, "request_id")
	state := task["state"]
	var files []ojTaskFile
	if state == "succeeded" {
		files = ojTaskFiles(task)
	}
	var text string
	switch state {
	case "succeeded":
		answer := ownerReportText(pyrt.PyStr(task["text"]))
		if task["stopped"] == true {
			text = "管理员任务 #" + pystr.Tail(rid, 6) + " 已按你的指令停止，停止前的情况：\n" + answer
		} else {
			text = "管理员任务 #" + pystr.Tail(rid, 6) + " 已完成：\n" + answer
		}
		if len(files) > 0 {
			var parts []string
			for _, f := range files {
				parts = append(parts, f.Name+"（"+ojHumanSize(f.Size)+"）")
			}
			text += "\n\n附件（随后发送）：" + strings.Join(parts, "、")
		}
	case "interrupted":
		text = "管理员任务 #" + pystr.Tail(rid, 6) + " 执行中断，之前的操作可能已部分生效。" +
			"为避免重复修改，未自动重试；请先核对现状再决定是否继续。"
	default:
		text = ojFailureText(rid, task)
	}
	if ojClaim(rid, true) == nil {
		return
	}
	if err := ojDeliver(item, text); err != nil {
		// WeChat send may have happened before an unconfirmed
		// acknowledgement. Keep 'sending'; on restart it becomes
		// 'uncertain', never replayed.
		pyrt.Log("[wechat-owner-async] final_delivery_uncertain=" + pyrt.ErrName(err))
		return
	}
	ojDelivered(rid)
	pyrt.Log("[wechat-owner-async] task_completed=yes state=" + pyStrAny(state) +
		" duration_ms=" + pyStrAny(task["duration_ms"]) + " tools=" + pyStrAny(task["tool_count"]))
	if len(files) > 0 {
		ojDeliverFiles(item, files)
	}
}

func ojMonitor() {
	for {
		ojLock.Lock()
		jobs := make([]*pyjson.Object, 0, len(ojOutstanding))
		rids := make([]string, 0, len(ojOutstanding))
		for rid := range ojOutstanding {
			rids = append(rids, rid)
		}
		sort.Slice(rids, func(i, j int) bool { return ojSeq[rids[i]] < ojSeq[rids[j]] })
		for _, rid := range rids {
			jobs = append(jobs, ojOutstanding[rid].Copy())
		}
		ojLock.Unlock()
		for _, item := range jobs {
			state, err := ownerStatus(ojStr(item, "request_id"))
			if err != nil {
				if e, ok := asLLMError(err); ok {
					if e.Kind != "owner_status_transport" && e.Kind != "owner_status_http" {
						pyrt.Log("[wechat-owner-async] status_error=" + e.Kind)
					}
				} else {
					pyrt.Log("[wechat-owner-async] status_error=" + pyrt.ErrName(err))
				}
				continue
			}
			func() {
				defer func() {
					if r := recover(); r != nil {
						pyrt.Log(fmt.Sprintf("[wechat-owner-async] monitor_error=RuntimeError: %v", r))
					}
				}()
				if st, _ := state["state"].(string); ojTerminal[st] {
					ojFinish(item, state)
				} else {
					ojProgress(item, state)
				}
			}()
		}
		oqMaybePrune(time.Now())
		time.Sleep(ojInterval)
	}
}
