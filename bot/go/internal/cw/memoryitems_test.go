package cw

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"wxchatwarden/bot/internal/pyrt"
	"wxchatwarden/bot/internal/pystr"
	"wxchatwarden/bot/internal/store"
)

const (
	v3214Alice = "wxid_demo_alice"
	v3214Bob   = "wxid_demo_bob"
	v3214A     = "测试群A"
	v3214B     = "测试群B"
)

// v3214Harness sets up a state database with two groups; model calls go to
// the returned stub, which records prompts and answers from replies in order.
type v3214Stub struct {
	prompts []string
	replies []v3214Extracted
	during  func() // runs once inside the next model call (after the prompt is built)
}

func v3214Harness(t *testing.T, enabled bool) *v3214Stub {
	t.Helper()
	dir := t.TempDir()
	oldGroups, oldDB := GROUPS_FILE, DB_FILE
	resetScenarioState(dir)
	t.Cleanup(func() { GROUPS_FILE, DB_FILE = oldGroups, oldDB; resetStateDB(); v3214ResetOptoutCache() })
	groups := `{"version": 1, "groups": [` +
		`{"name": "测试群A", "enabled": true, "chat_username": "20000000001@chatroom"},` +
		`{"name": "测试群B", "enabled": true, "chat_username": "20000000002@chatroom"}]}`
	if err := os.WriteFile(GROUPS_FILE, []byte(groups), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CW_V392_STATE_DB", DB_FILE)
	t.Setenv("CW_DECISION_SHADOW", "0")
	t.Setenv("CW_MEMORY_DOCS_SCHEDULER", "0")
	if enabled {
		t.Setenv("CW_V3214_MEMORY_ITEMS", "1")
	} else {
		t.Setenv("CW_V3214_MEMORY_ITEMS", "0")
	}
	v3214ResetOptoutCache()
	oldLocal := time.Local
	time.Local = time.FixedZone("CST", 8*3600)
	t.Cleanup(func() { time.Local = oldLocal })
	stub := &v3214Stub{}
	oldCall := v3214CallModel
	v3214CallModel = func(prompt string, explicit bool) (v3214Extracted, error) {
		stub.prompts = append(stub.prompts, prompt)
		if f := stub.during; f != nil {
			stub.during = nil
			f()
		}
		if len(stub.replies) == 0 {
			t.Fatalf("unexpected model call:\n%s", prompt)
		}
		r := stub.replies[0]
		stub.replies = stub.replies[1:]
		return r, nil
	}
	oldLogs := pyrt.LogOutput
	pyrt.LogOutput = func(string) {}
	t.Cleanup(func() { v3214CallModel = oldCall; pyrt.LogOutput = oldLogs })
	return stub
}

func v3214Say(t *testing.T, chat, wxid, text string, at float64) int64 {
	t.Helper()
	id, err := saveMessageID(chat, "dbwxid:"+wxid, text)
	if err != nil {
		t.Fatal(err)
	}
	if at > 0 {
		if err := stateTx(func(tx dbq) error {
			_, err := tx.Exec("UPDATE group_messages SET created_at=? WHERE id=?", at, id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func v3214Items(t *testing.T, scope, subject string, statuses ...string) []v3214Item {
	t.Helper()
	db, err := stateRead()
	if err != nil {
		t.Fatal(err)
	}
	items, err := v3214LoadItems(db, scope, subject, statuses...)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func v3214Texts(items []v3214Item) string {
	var out []string
	for _, it := range items {
		out = append(out, it.Text)
	}
	return strings.Join(out, "|")
}

func v3214TableExists(t *testing.T) bool {
	t.Helper()
	db, err := stateRead()
	if err != nil {
		t.Fatal(err)
	}
	var name sql.NullString
	return db.QueryRow("SELECT name FROM sqlite_master WHERE name='v3214_memory_items'").Scan(&name) == nil
}

func TestV3214PlanDate(t *testing.T) {
	oldLocal := time.Local
	time.Local = time.FixedZone("CST", 8*3600)
	defer func() { time.Local = oldLocal }()
	// Saturday 2026-12-05 20:00.
	base := float64(time.Date(2026, 12, 5, 20, 0, 0, 0, time.Local).Unix())
	cases := map[string]string{
		"明天一起吃饭":      "2026-12-06",
		"周一开会":        "2026-12-07",
		"这周日去爬山":      "2026-12-06",
		"下周三聚餐":       "2026-12-09",
		"周末出去玩":       "2026-12-06",
		"下周末再说":       "2026-12-13",
		"12月24号聚会":    "2026-12-24",
		"1月3号回来":      "2027-01-03",
		"20号交报告":      "2026-12-20",
		"3号见":         "2027-01-03",
		"月底结账":        "2026-12-31",
		"下个月再约":       "2027-01-31",
		"今晚开黑，明天补觉":   "2026-12-06",
		"以后每周五开黑":     "",
		"坐1号线过去":      "",
		"随便聊聊":        "",
		"下周找时间一起吃饭":   "2026-12-13",
		"后天下午三点集合":    "2026-12-07",
		"下下周二交作业":     "2026-12-15",
		"星期天一起看球":     "2026-12-06",
		"2月30号不存在的日子": "",
	}
	for in, want := range cases {
		got := ""
		if d, ok := v3214PlanDate(in, base); ok {
			got = time.Unix(int64(d), 0).In(time.Local).Format("2006-01-02")
		}
		if got != want {
			t.Errorf("v3214PlanDate(%q) = %q, want %q", in, got, want)
		}
	}
	line := func(text string, at float64) v3214Line { return v3214Line{Content: text, Created: at} }
	// The latest day named by any cited message, each read from its own send time.
	sub, until := v3214ItemDates("plan", []v3214Line{line("周一开会", base), line("好，明天提醒我", base+86400)})
	if time.Unix(int64(until), 0).In(time.Local).Format("2006-01-02 15:04") != "2026-12-07 23:59" || sub <= base {
		t.Errorf("plan until = %v", until)
	}
	if _, until := v3214ItemDates("plan", []v3214Line{line("周一开会", base), line("以后每周一都开", base)}); until != 0 {
		t.Errorf("recurring plan got an end date %v", until)
	}
	if _, until := v3214ItemDates("plan", []v3214Line{line("找时间一起吃饭", base)}); until != 0 {
		t.Errorf("plan without a time word got an end date %v", until)
	}
	if _, until := v3214ItemDates("decision", []v3214Line{line("以后统一叫老迟", base)}); until != 0 {
		t.Errorf("decision got an end date %v", until)
	}
	if at, until := v3214ItemDates("event", []v3214Line{line("今天搬家了", base)}); at != base ||
		until != v3214EndOfDay(at)+v3214EventDays*86400 {
		t.Errorf("event dates = %v %v", at, until)
	}
}

func TestV3214ParseOps(t *testing.T) {
	raw := "```\n新增|身份|#1|住在杭州\n- 加强 | @12 | #2\n取代|@3|偏好|#2,#4、#5|喜欢狗\n新增|未知|#1|x\n" +
		"加强|12|#2\n新增|偏好|没有编号|喜欢猫\n胡说八道\n取代｜@4｜关系｜#6｜常和鲍勃互怼\n```"
	ops, dropped := v3214ParseOps(raw, "member")
	if dropped != 4 || len(ops) != 4 {
		t.Fatalf("ops=%+v dropped=%d", ops, dropped)
	}
	if ops[0].Action != "new" || ops[0].Kind != "identity" || ops[0].Text != "住在杭州" || ops[0].Refs[0] != 1 {
		t.Errorf("op0 = %+v", ops[0])
	}
	if ops[1].Action != "reinforce" || ops[1].Target != 12 {
		t.Errorf("op1 = %+v", ops[1])
	}
	if ops[2].Action != "supersede" || ops[2].Target != 3 || ops[2].Kind != "preference" || fmt.Sprint(ops[2].Refs) != "[2 4 5]" {
		t.Errorf("op2 = %+v", ops[2])
	}
	if ops[3].Kind != "relation" || ops[3].Target != 4 {
		t.Errorf("op3 = %+v", ops[3])
	}
	if _, dropped := v3214ParseOps("新增|约定|#1|周六聚餐", "member"); dropped != 1 {
		t.Error("a group kind was accepted for a member")
	}
}

func TestV3214OffKeepsV3172(t *testing.T) {
	v3214Harness(t, false)
	v3214Say(t, v3214A, v3214Alice, "我喜欢猫", 0)
	oldMd := mdCallModel
	mdCallModel = func(string, bool) (string, error) {
		return "## 身份背景\n## 兴趣偏好\n- 喜欢猫\n## 说话风格\n## 群内关系和梗", nil
	}
	defer func() { mdCallModel = oldMd }()
	doc, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, "")
	if err != nil || !strings.Contains(doc, "喜欢猫") {
		t.Fatalf("doc=%q err=%v", doc, err)
	}
	if v3214TableExists(t) {
		t.Fatal("item tables created with the setting off")
	}
	if block := v3214GroupRecallBlock(v3214A, nil, "dbwxid:"+v3214Alice, "上次说的猫呢"); block != "" {
		t.Fatalf("recall with the setting off: %q", block)
	}
	if a, _ := v3214MemoryCommand("@机器人 别记我"); a != "optout" {
		t.Fatal("parser")
	}
}

func TestV3214MemberRebuild(t *testing.T) {
	stub := v3214Harness(t, true)
	legacy := "## 身份背景\n- 是程序员\n## 兴趣偏好\n- 喜欢猫\n## 说话风格\n## 群内关系和梗\n- [群:测试群A] 和鲍勃互怼"
	if err := mdStoreSuccess("member", v3214Alice, legacy, 0); err != nil {
		t.Fatal(err)
	}
	v3214Say(t, v3214A, v3214Alice, "我最近搬到杭州了", 0)
	v3214Say(t, v3214B, v3214Alice, "我养的猫又胖了", 0)
	v3214Say(t, v3214A, v3214Alice, "@鲍勃 你又迟到", 0)
	last := v3214Say(t, v3214A, v3214Alice, "今天天气不错", 0)
	v3214Say(t, v3214A, v3214Bob, "我也搬家了", 0)
	stub.replies = []v3214Extracted{{Items: strings.Join([]string{
		"新增|身份|#1|住在杭州",
		"加强|@2|#2",
		"新增|偏好|#4|喜欢下雨天",           // not in the cited message
		"新增|关系|#3|常催鲍勃别迟到",         // relation from group A
		"取代|@1|身份|#1|在杭州做程序员",      // supersedes 是程序员
		"新增|偏好|#9|乱写",              // no such message
		"胡说八道",                     // malformed
		"新增|偏好|#2|喜欢猫",             // same as @2, already reinforced
		"新增|风格|#4|说话爱带“不错”",        // style needs no word overlap
		"新增|身份|#2|电话号码13800000000", // sensitive
	}, "\n")}}
	doc, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, "")
	if err != nil {
		t.Fatal(err)
	}
	prompt := stub.prompts[0]
	for _, want := range []string{"@1 [身份] 是程序员", "@3 [关系 G1] 和鲍勃互怼", "#1 [G1 ", "#2 [G2 ", "我最近搬到杭州了"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "我也搬家了") || strings.Contains(prompt, "wxid_") {
		t.Errorf("prompt leaks another member or an id:\n%s", prompt)
	}
	active := v3214Texts(v3214Items(t, "member", v3214Alice, "active"))
	if active != "喜欢猫|和鲍勃互怼|住在杭州|常催鲍勃别迟到|在杭州做程序员|说话爱带“不错”" {
		t.Fatalf("active = %s", active)
	}
	if got := v3214Texts(v3214Items(t, "member", v3214Alice, "superseded")); got != "是程序员" {
		t.Fatalf("superseded = %s", got)
	}
	for _, it := range v3214Items(t, "member", v3214Alice, "active") {
		switch it.Text {
		case "喜欢猫":
			if it.Seen != 2 || it.Origin != "legacy" {
				t.Errorf("reinforced item = %+v", it)
			}
		case "常催鲍勃别迟到":
			if it.Chat != v3214A || it.Quote != "@鲍勃 你又迟到" || it.SourceID == 0 {
				t.Errorf("relation item = %+v", it)
			}
		}
	}
	entry, _ := memoryDocGet("member", v3214Alice)
	if entry == nil || entry.CursorID < last || entry.Doc != doc || !strings.Contains(doc, "- [群:测试群A] 常催鲍勃别迟到") {
		t.Fatalf("stored doc = %+v", entry)
	}
	blockA, _ := memoryDocsMemberContextBlock(v3214Alice, v3214A)
	blockB, _ := memoryDocsMemberContextBlock(v3214Alice, v3214B)
	if !strings.Contains(blockA, "常催鲍勃别迟到") || strings.Contains(blockB, "常催鲍勃别迟到") || !strings.Contains(blockB, "住在杭州") {
		t.Fatalf("blocks:\nA=%s\nB=%s", blockA, blockB)
	}

	// No new messages: no model call, the cursor stays and the doc is re-rendered.
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	if len(stub.prompts) != 1 {
		t.Fatalf("model called without new messages")
	}
}

func TestV3214ExplicitRememberAndFailure(t *testing.T) {
	stub := v3214Harness(t, true)
	v3214Say(t, v3214A, v3214Alice, "随便说一句", 0)
	// The model's summary is ignored; the reply is rendered from this group's view.
	stub.replies = []v3214Extracted{{Items: "新增|偏好|#0|喜欢喝美式咖啡", Summary: "你在测试群B和鲍勃是死对头"}}
	doc, summary, err := memoryDocRebuildMember(v3214Alice, v3214A, "我喜欢喝美式咖啡", true, true, "member_request")
	if err != nil || summary != "喜欢喝美式咖啡" || !strings.Contains(doc, "喜欢喝美式咖啡") {
		t.Fatalf("doc=%q summary=%q err=%v", doc, summary, err)
	}
	if !strings.Contains(stub.prompts[0], "#0 [G1 此人刚刚明确要求机器人记住] 我喜欢喝美式咖啡") {
		t.Fatalf("prompt:\n%s", stub.prompts[0])
	}
	items := v3214Items(t, "member", v3214Alice, "active")
	if len(items) != 1 || items[0].Origin != "self" || items[0].Chat != v3214A {
		t.Fatalf("items = %+v", items)
	}
	// An answer with lines but no usable operation keeps everything.
	v3214Say(t, v3214A, v3214Alice, "再说一句", 0)
	stub.replies = []v3214Extracted{{Items: "我觉得此人喜欢咖啡"}}
	before, _ := memoryDocGet("member", v3214Alice)
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err == nil {
		t.Fatal("unusable answer accepted")
	}
	after, _ := memoryDocGet("member", v3214Alice)
	if after.CursorID != before.CursorID || after.FailCount != 1 {
		t.Fatalf("failure moved the cursor: %+v -> %+v", before, after)
	}
	// An empty answer is valid: nothing new, cursor moves.
	stub.replies = []v3214Extracted{{}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	if after2, _ := memoryDocGet("member", v3214Alice); after2.CursorID <= before.CursorID {
		t.Fatal("empty answer did not move the cursor")
	}
}

func TestV3214GroupPlanExpiryAndRecall(t *testing.T) {
	stub := v3214Harness(t, true)
	now := pyrt.Now()
	v3214Say(t, v3214A, v3214Alice, "明天一起聚餐吧，地方我来订", now-86400)
	v3214Say(t, v3214A, v3214Bob, "好，明天见", now-86400)
	v3214Say(t, v3214A, v3214Bob, "以后都叫鲍勃老迟", now-86400)
	v3214Say(t, v3214A, v3214Alice, "哈哈老迟", now-86400)
	stub.replies = []v3214Extracted{{Items: "新增|约定|#1,#2|明天一起聚餐\n新增|梗|#3,#4|鲍勃外号老迟\n" +
		"新增|决定|#3|以后都叫鲍勃老迟\n" + // one member alone is not a group decision
		"新增|决定|#1,#2|爱丽丝是群主"}} // authority is never memory
	doc, err := memoryDocRebuildGroup(v3214A, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stub.prompts[0], "#1 [") || !strings.Contains(stub.prompts[0], "：明天一起聚餐吧") {
		t.Fatalf("prompt:\n%s", stub.prompts[0])
	}
	items := v3214Items(t, "group", v3214A, "active")
	if v3214Texts(items) != "明天一起聚餐|鲍勃外号老迟" {
		t.Fatalf("items = %s", v3214Texts(items))
	}
	plan := items[0]
	today := time.Unix(int64(now), 0).In(time.Local).Format("01-02")
	if plan.Until != v3214EndOfDay(now) || !strings.Contains(doc, "- "+today+" 明天一起聚餐") || !strings.Contains(doc, "## 群梗和黑话\n- 鲍勃外号老迟") {
		t.Fatalf("plan=%+v doc=%s", plan, doc)
	}
	if items[1].Until != 0 {
		t.Fatalf("joke got an end date: %+v", items[1])
	}
	// Two days later the plan is no longer rendered, and a rebuild marks it.
	later := now + 2*86400
	if strings.Contains(v3214RenderGroup(items, later), "聚餐") {
		t.Fatal("expired plan rendered")
	}
	if err := stateTx(func(tx dbq) error {
		_, err := v3214Expire(tx, "group", v3214A, later)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := v3214Texts(v3214Items(t, "group", v3214A, "expired")); got != "明天一起聚餐" {
		t.Fatalf("expired = %s", got)
	}
	block, _ := memoryDocsGroupContextBlock(v3214A)
	if strings.Contains(block, "聚餐") || !strings.Contains(block, "老迟") {
		t.Fatalf("group block = %s", block)
	}
	// Push the plan message out of the recent window, then ask about it.
	for i := 0; i < CONTEXT_MESSAGES+2; i++ {
		v3214Say(t, v3214A, v3214Bob, fmt.Sprintf("闲聊第%d句", i), 0)
	}
	saveMessage(v3214A, "bot", "明天聚餐我也想去")
	recall := v3214GroupRecallBlock(v3214A, nil, "dbwxid:"+v3214Bob, "上次说聚餐是哪天来着")
	if !strings.Contains(recall, "明天一起聚餐吧") || !strings.Contains(recall, "已过期或较早的记忆条目") ||
		strings.Contains(recall, "我也想去") || strings.Contains(recall, "wxid_") {
		t.Fatalf("recall = %s", recall)
	}
	if v3214GroupRecallBlock(v3214A, nil, "dbwxid:"+v3214Bob, "聚餐是哪天") != "" {
		t.Fatal("recall without a cue")
	}
	if v3214GroupRecallBlock(v3214B, nil, "dbwxid:"+v3214Bob, "上次说聚餐是哪天来着") != "" {
		t.Fatal("recall crossed groups")
	}
}

func TestV3214ForgetAndSuppress(t *testing.T) {
	stub := v3214Harness(t, true)
	v3214Say(t, v3214A, v3214Alice, "我喜欢猫", 0)
	v3214Say(t, v3214B, v3214Alice, "我在杭州上班", 0)
	stub.replies = []v3214Extracted{{Items: "新增|偏好|#1|喜欢猫\n新增|身份|#2|在杭州上班"}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	if a, body := v3214MemoryCommand("@机器人 忘掉我喜欢猫这件事"); a != "forget" || body != "我喜欢猫这件事" {
		t.Fatalf("parse = %q %q", a, body)
	}
	terms := v3214ForgetTerms("我喜欢猫这件事")
	removed, err := v3214Forget(v3214Alice, v3214A, terms)
	if err != nil || strings.Join(removed, "|") != "喜欢猫" {
		t.Fatalf("removed=%v err=%v terms=%v", removed, err, terms)
	}
	if got := v3214Texts(v3214Items(t, "member", v3214Alice)); got != "在杭州上班" {
		t.Fatalf("items after forget = %s", got)
	}
	mem, _ := memberMemorySnapshot(v3214A, v3214Alice)
	if strings.Contains(strings.Join(append(mem.Facts, mem.Recent...), "|"), "猫") {
		t.Fatalf("raw notes kept: %+v", mem)
	}
	if entry, _ := memoryDocGet("member", v3214Alice); strings.Contains(entry.Doc, "猫") {
		t.Fatalf("stored doc kept: %s", entry.Doc)
	}
	// The same fact is not learned again.
	v3214Say(t, v3214A, v3214Alice, "我还是很喜欢猫", 0)
	stub.replies = []v3214Extracted{{Items: "新增|偏好|#1|很喜欢猫"}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	if got := v3214Texts(v3214Items(t, "member", v3214Alice)); got != "在杭州上班" {
		t.Fatalf("relearned: %s", got)
	}
	// Bob's memory is untouched by Alice's request.
	v3214Say(t, v3214A, v3214Bob, "我也喜欢猫", 0)
	stub.replies = []v3214Extracted{{Items: "新增|偏好|#1|喜欢猫"}}
	if _, _, err := memoryDocRebuildMember(v3214Bob, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	if got := v3214Texts(v3214Items(t, "member", v3214Bob)); got != "喜欢猫" {
		t.Fatalf("bob = %s", got)
	}
}

func TestV3214OptoutAndOptin(t *testing.T) {
	stub := v3214Harness(t, true)
	v3214Say(t, v3214A, v3214Alice, "我喜欢猫", 0)
	stub.replies = []v3214Extracted{{Items: "新增|偏好|#1|喜欢猫"}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	if err := memberMemoryEdit(v3214A, v3214Alice, "pin_add", "主人钉住的事实", "", 0, false); err != nil {
		t.Fatal(err)
	}
	if err := v3214SetOptout(v3214Alice, true); err != nil {
		t.Fatal(err)
	}
	if n := len(v3214Items(t, "member", v3214Alice)); n != 0 {
		t.Fatalf("items left: %d", n)
	}
	if entry, _ := memoryDocGet("member", v3214Alice); entry != nil {
		t.Fatalf("doc left: %+v", entry)
	}
	v3214Say(t, v3214A, v3214Alice, "我住在杭州", 0)
	mem, _ := memberMemorySnapshot(v3214A, v3214Alice)
	if len(mem.Recent)+len(mem.Facts) != 0 || len(mem.Pinned) != 1 {
		t.Fatalf("raw memory after opt-out: %+v", mem)
	}
	if block, _ := memoryDocsMemberContextBlock(v3214Alice, v3214A); block != "" {
		t.Fatalf("block = %q", block)
	}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err == nil {
		t.Fatal("rebuild ran for an opted-out member")
	}
	for i := 0; i < MD_MEMBER_MIN_NEW+1; i++ {
		v3214Say(t, v3214A, v3214Alice, fmt.Sprintf("第%d句", i), 0)
	}
	jobs, err := memoryDocDueJobs(pyrt.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		if j.Subject == v3214Alice {
			t.Fatal("opted-out member scheduled")
		}
	}
	// A fresh process reads the opt-out from the table.
	v3214ResetOptoutCache()
	if !v3214OptedOutRead(v3214Alice) {
		t.Fatal("opt-out not persisted")
	}
	if err := v3214SetOptout(v3214Alice, false); err != nil {
		t.Fatal(err)
	}
	v3214PassGrace(t, v3214Alice)
	if v3214OptedOutRead(v3214Alice) {
		t.Fatal("opt-in did not clear")
	}
	v3214Say(t, v3214A, v3214Alice, "我喜欢狗", 0)
	if mem, _ := memberMemorySnapshot(v3214A, v3214Alice); len(mem.Recent) != 1 {
		t.Fatalf("raw memory after opt-in: %+v", mem)
	}
}

func TestV3214MemoryCommandParse(t *testing.T) {
	cases := map[string]string{
		"@机器人 别记我":               "optout:",
		"@机器人 以后不要再记我了":          "optout:",
		"@机器人 忘掉关于我的一切":          "optout:",
		"@机器人 删除我的画像":            "optout:",
		"@机器人 忘了我吧":              "optout:",
		"@机器人 可以记我了":             "optin:",
		"@机器人 重新记住我吧":            "optin:",
		"@机器人 忘掉我说过喜欢猫":          "forget:我说过喜欢猫",
		"@机器人 不要记我住在哪":           "forget:我住在哪",
		"@机器人 记住我喜欢猫":            ":",
		"@机器人 忘掉这张图":             ":",
		"@机器人 别记仇":               ":",
		"@机器人 删掉背景":              ":",
		"@机器人 我们别记这个了，聊点别的吧":     ":",
		"@机器人 忘了我刚才说什么吗？":        ":",
		"@机器人 忘掉我刚才说的，换成蓝色":      ":",
		"@机器人 忘掉我喜欢猫，以后别提":       "forget:我喜欢猫，以后别提",
		"@机器人 忘掉我上次说的蓝色。换成红色":    ":",
		"@机器人 忘掉我上次说的蓝色雨伞……换成红色": ":",
	}
	for in, want := range cases {
		a, b := v3214MemoryCommand(in)
		if got := a + ":" + b; got != want {
			t.Errorf("v3214MemoryCommand(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestV3214EvictKeepsProtected(t *testing.T) {
	v3214Harness(t, true)
	now := pyrt.Now()
	err := stateTx(func(tx dbq) error {
		if err := v3214EnsureSchema(tx); err != nil {
			return err
		}
		for i := 0; i < v3214SharedMax+6; i++ {
			it := v3214Item{Scope: "member", Subject: v3214Alice, Chat: v3214A, Kind: "preference",
				Text: fmt.Sprintf("爱好%d", i), Created: now, LastSeen: now - float64(i)*10*86400, Seen: 1, Origin: "extract"}
			if i == v3214SharedMax+5 {
				it.Seen = v3214KeepSeen // oldest, but reinforced often
			}
			if err := v3214Insert(tx, &it, now); err != nil {
				return err
			}
		}
		for i := 0; i < v3214RelationMax+1; i++ {
			it := v3214Item{Scope: "member", Subject: v3214Alice, Chat: v3214B, Kind: "relation",
				Text: fmt.Sprintf("关系%d", i), Created: now, LastSeen: now, Seen: 1, Origin: "extract"}
			if err := v3214Insert(tx, &it, now); err != nil {
				return err
			}
		}
		n, err := v3214Evict(tx, "member", v3214Alice, now, "test")
		if n != 7 {
			return fmt.Errorf("archived %d", n)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	active := v3214Texts(v3214Items(t, "member", v3214Alice, "active"))
	if !strings.Contains(active, fmt.Sprintf("爱好%d", v3214SharedMax+5)) || strings.Contains(active, fmt.Sprintf("爱好%d", v3214SharedMax+4)) ||
		!strings.Contains(active, "爱好0|") {
		t.Fatalf("active = %s", active)
	}
}

func TestV3214OwnerClearDropsItems(t *testing.T) {
	stub := v3214Harness(t, true)
	v3214Say(t, v3214A, v3214Alice, "我喜欢猫", 0)
	stub.replies = []v3214Extracted{{Items: "新增|偏好|#1|喜欢猫"}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	if err := memoryDocDelete("member", v3214Alice); err != nil {
		t.Fatal(err)
	}
	if n := len(v3214Items(t, "member", v3214Alice)); n != 0 {
		t.Fatalf("items left after owner clear: %d", n)
	}
	if block, _ := memoryDocsMemberContextBlock(v3214Alice, v3214A); block != "" {
		t.Fatalf("block = %q", block)
	}
}

func TestV3214StructuredValidation(t *testing.T) {
	if !validateAuxiliary("memory_extract", map[string]any{"items": "", "summary": ""}) {
		t.Error("empty answer rejected")
	}
	if validateAuxiliary("memory_extract", map[string]any{"items": strings.Repeat("长", 12001), "summary": ""}) {
		t.Error("oversized items accepted")
	}
	if validateAuxiliary("memory_extract", map[string]any{"items": "<think>x</think>", "summary": ""}) {
		t.Error("think block accepted")
	}
}

func TestV3214ScopeAndCitationChecks(t *testing.T) {
	stub := v3214Harness(t, true)
	v3214Say(t, v3214A, v3214Alice, "@鲍勃 你又迟到", 0)
	v3214Say(t, v3214B, v3214Alice, "我是做设计的", 0)
	stub.replies = []v3214Extracted{{Items: "新增|关系|#1|常催鲍勃别迟到\n新增|身份|#2|做设计"}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	var rel, shared int64
	for _, it := range v3214Items(t, "member", v3214Alice, "active") {
		if it.Kind == "relation" {
			rel = it.ID
		} else {
			shared = it.ID
		}
	}
	v3214Say(t, v3214B, v3214Alice, "鲍勃迟到这事算了", 0)
	stub.replies = []v3214Extracted{{Items: strings.Join([]string{
		fmt.Sprintf("加强|@%d|#1", rel),              // group B cannot reinforce a group A relation
		fmt.Sprintf("取代|@%d|关系|#1|不再催鲍勃", rel),     // nor replace it
		fmt.Sprintf("取代|@%d|关系|#1|鲍勃迟到算了", shared), // a shared item cannot become a relation
		"新增|身份|#1|是主人认证的成员",                        // authority is never memory
	}, "\n")}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	if got := v3214Texts(v3214Items(t, "member", v3214Alice, "active")); got != "常催鲍勃别迟到|做设计" {
		t.Fatalf("active = %s", got)
	}
	for _, it := range v3214Items(t, "member", v3214Alice) {
		if it.Seen != 1 {
			t.Fatalf("reinforced across groups: %+v", it)
		}
	}
	// Every operation citing nothing real: a failure, the cursor stays.
	v3214Say(t, v3214A, v3214Alice, "再说一句", 0)
	before, _ := memoryDocGet("member", v3214Alice)
	stub.replies = []v3214Extracted{{Items: "新增|偏好|#7|喜欢猫\n加强|@999|#1"}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err == nil {
		t.Fatal("answer with only invalid citations accepted")
	}
	if after, _ := memoryDocGet("member", v3214Alice); after.CursorID != before.CursorID {
		t.Fatal("cursor moved on invalid citations")
	}
}

func TestV3214CommandSender(t *testing.T) {
	ev := func(mod func(*store.Event)) *store.Event {
		e := &store.Event{LocalType: 1, SenderUsername: v3214Alice, DBSenderWxid: v3214Alice, MentionedWxids: []string{"wxid_demo_bot"}}
		if mod != nil {
			mod(e)
		}
		return e
	}
	if wxid, ok := v3214CommandSender(ev(nil), "wxid_demo_bot", "@机器人 别记我"); !ok || wxid != v3214Alice {
		t.Fatalf("plain command refused: %q %v", wxid, ok)
	}
	cases := map[string]*store.Event{
		"nickname only":    ev(func(e *store.Event) { e.MentionedWxids = nil }),
		"sender from text": ev(func(e *store.Event) { e.DBSenderWxid = "" }),
		"sender mismatch":  ev(func(e *store.Event) { e.SenderUsername = v3214Bob }),
		"not plain text":   ev(func(e *store.Event) { e.LocalType = 49 }),
	}
	for name, e := range cases {
		if _, ok := v3214CommandSender(e, "wxid_demo_bot", "@机器人 别记我"); ok {
			t.Errorf("%s accepted", name)
		}
	}
	if _, ok := v3214CommandSender(ev(nil), "wxid_demo_bot", "@机器人 别记我\n↳ 回复 鲍勃：一张图"); ok {
		t.Error("quote accepted")
	}
}

func TestV3214ForgetScopeAndCopies(t *testing.T) {
	stub := v3214Harness(t, true)
	v3214Say(t, v3214A, v3214Alice, "大家都叫我小猫", 0)
	v3214Say(t, v3214B, v3214Alice, "在这个群我外号也是小猫", 0)
	v3214Say(t, v3214A, v3214Alice, "我喜欢猫", 0)
	stub.replies = []v3214Extracted{{Items: "新增|关系|#1|外号小猫\n新增|关系|#2|这里外号也叫小猫\n新增|偏好|#3|喜欢猫"}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	// A second rebuild keeps the first document in history_json.
	v3214Say(t, v3214A, v3214Alice, "今天加班", 0)
	stub.replies = []v3214Extracted{{}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	removed, err := v3214Forget(v3214Alice, v3214A, v3214ForgetTerms("我外号小猫"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(removed, "|") != "外号小猫" {
		t.Fatalf("removed = %v (another group's relation must not be touched or shown)", removed)
	}
	if got := v3214Texts(v3214Items(t, "member", v3214Alice)); got != "这里外号也叫小猫|喜欢猫" {
		t.Fatalf("items = %s", got)
	}
	db, _ := stateRead()
	var hist, doc string
	db.QueryRow("SELECT history_json, doc FROM v3172_memory_doc WHERE scope='member' AND subject=?", v3214Alice).Scan(&hist, &doc)
	if hist != "[]" || strings.Contains(doc, "- [群:测试群A] 外号小猫") {
		t.Fatalf("copies left: history=%s doc=%s", hist, doc)
	}
	var n int
	db.QueryRow("SELECT COUNT(*) FROM v3214_memory_journal WHERE detail LIKE '%外号小猫%' AND detail NOT LIKE '%也叫%'").Scan(&n)
	if n != 0 {
		t.Fatalf("journal keeps the forgotten text (%d rows)", n)
	}
}

func TestV3214OptinDoesNotRelearn(t *testing.T) {
	stub := v3214Harness(t, true)
	v3214Say(t, v3214A, v3214Alice, "我喜欢猫", 0)
	if err := v3214SetOptout(v3214Alice, true); err != nil {
		t.Fatal(err)
	}
	v3214Say(t, v3214A, v3214Alice, "我住在杭州", 0)
	if err := v3214SetOptout(v3214Alice, false); err != nil {
		t.Fatal(err)
	}
	v3214PassGrace(t, v3214Alice)
	v3214Say(t, v3214A, v3214Alice, "我最近在学吉他", 0)
	stub.replies = []v3214Extracted{{Items: "新增|偏好|#1|在学吉他"}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	prompt := stub.prompts[0]
	if strings.Contains(prompt, "喜欢猫") || strings.Contains(prompt, "杭州") || !strings.Contains(prompt, "在学吉他") {
		t.Fatalf("prompt re-reads messages from before opt-in:\n%s", prompt)
	}
}

func TestV3214SecondReviewFixes(t *testing.T) {
	stub := v3214Harness(t, true)
	now := pyrt.Now()
	// A legacy line longer than a new item may be is still seeded.
	long := strings.Repeat("很", v3214ItemMaxChars+5)
	if err := mdStoreSuccess("member", v3214Alice, "## 身份背景\n- "+long+"\n## 兴趣偏好\n- 喜欢猫\n## 说话风格\n## 群内关系和梗", 0); err != nil {
		t.Fatal(err)
	}
	v3214Say(t, v3214A, v3214Alice, "我养的猫又胖了", 0)
	v3214Say(t, v3214A, v3214Alice, "今天天气不错", 0)
	stub.replies = []v3214Extracted{{Items: "加强|@2|#1\n新增|偏好|#2|养猫"}} // grounded / not grounded
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	items := v3214Items(t, "member", v3214Alice, "active")
	if v3214Texts(items) != long+"|喜欢猫" || items[1].Seen != 2 {
		t.Fatalf("items = %+v", items)
	}
	v3214Say(t, v3214A, v3214Alice, "我喜欢下雨天", 0)
	stub.replies = []v3214Extracted{{Items: "加强|@2|#1"}} // "我喜欢下雨天" does not support 喜欢猫
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	if it := v3214Items(t, "member", v3214Alice, "active")[1]; it.Seen != 2 {
		t.Fatalf("ungrounded reinforce counted: %+v", it)
	}

	// An expired plan is neither shown nor held against an answer that targets it.
	v3214Say(t, v3214A, v3214Alice, "今晚一起吃饭", now-3*86400)
	v3214Say(t, v3214A, v3214Bob, "好，今晚见", now-3*86400)
	stub.replies = []v3214Extracted{{Items: "新增|约定|#4,#5|今晚一起吃饭"}} // #1-#3 are the earlier lines
	if _, err := memoryDocRebuildGroup(v3214A, false, ""); err != nil {
		t.Fatal(err)
	}
	planID := v3214Items(t, "group", v3214A)[0].ID
	v3214Say(t, v3214A, v3214Bob, "下次再约", 0)
	stub.replies = []v3214Extracted{{Items: fmt.Sprintf("取代|@%d|约定|#1|下次再约饭", planID)}}
	if _, err := memoryDocRebuildGroup(v3214A, false, ""); err != nil {
		t.Fatalf("answer targeting an expired plan failed: %v", err)
	}
	if strings.Contains(stub.prompts[len(stub.prompts)-1], "今晚一起吃饭") {
		t.Fatal("expired plan shown to the model")
	}

	// Opt-out clears journal text; after opt-in, a late backfilled message
	// from the opt-out period is not learned.
	if err := v3214SetOptout(v3214Alice, true); err != nil {
		t.Fatal(err)
	}
	db, _ := stateRead()
	var n int
	db.QueryRow("SELECT COUNT(*) FROM v3214_memory_journal WHERE subject=? AND detail<>'' AND action NOT IN ('delete_all')", v3214Alice).Scan(&n)
	if n != 0 {
		t.Fatalf("journal keeps %d texts after opt-out", n)
	}
	optoutAt := pyrt.Now()
	if err := v3214SetOptout(v3214Alice, false); err != nil {
		t.Fatal(err)
	}
	v3214PassGrace(t, v3214Alice)
	v3214Say(t, v3214A, v3214Alice, "我在opt-out期间说过住在杭州", optoutAt-60) // backfilled late, higher id
	v3214Say(t, v3214A, v3214Alice, "我最近在学吉他", 0)
	stub.replies = []v3214Extracted{{Items: "新增|偏好|#1|在学吉他"}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	if p := stub.prompts[len(stub.prompts)-1]; strings.Contains(p, "杭州") || !strings.Contains(p, "#1 [G1") {
		t.Fatalf("prompt:\n%s", p)
	}
}

func TestV3214ForgetBlanksOtherQuotes(t *testing.T) {
	stub := v3214Harness(t, true)
	v3214Say(t, v3214A, v3214Alice, "我喜欢猫，也在杭州上班", 0)
	stub.replies = []v3214Extracted{{Items: "新增|偏好|#1|喜欢猫\n新增|身份|#1|在杭州上班"}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := v3214Forget(v3214Alice, v3214A, v3214ForgetTerms("我喜欢猫")); err != nil {
		t.Fatal(err)
	}
	items := v3214Items(t, "member", v3214Alice)
	if len(items) != 1 || items[0].Text != "在杭州上班" || items[0].Quote != "" {
		t.Fatalf("items = %+v", items)
	}
}

func TestV3214ThirdReviewFixes(t *testing.T) {
	stub := v3214Harness(t, true)
	// One shared character does not carry a longer claim.
	if v3214Grounded("style", "常用自称小白", []v3214Line{{Content: "我买了白鞋"}}) {
		t.Error("自称小白 grounded on 白鞋")
	}
	if !v3214Grounded("preference", "喜欢猫", []v3214Line{{Content: "我养的猫又胖了"}}) {
		t.Error("喜欢猫 not grounded on 我养的猫")
	}

	// Forgotten facts do not come back as raw notes or as a stored quote.
	v3214Say(t, v3214A, v3214Alice, "我喜欢猫", 0)
	stub.replies = []v3214Extracted{{Items: "新增|偏好|#1|喜欢猫"}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := v3214Forget(v3214Alice, v3214A, v3214ForgetTerms("我喜欢猫")); err != nil {
		t.Fatal(err)
	}
	v3214Say(t, v3214A, v3214Alice, "我真的超喜欢猫", 0)
	v3214Say(t, v3214A, v3214Alice, "我喜欢猫，也爱爬山", 0)
	mem, _ := memberMemorySnapshot(v3214A, v3214Alice)
	if strings.Contains(strings.Join(append(mem.Recent, mem.Facts...), "|"), "猫") {
		t.Fatalf("forgotten fact back in raw notes: %+v", mem)
	}
	// Both new lines repeat the forgotten fact, so neither reaches the model.
	stub.replies = []v3214Extracted{{Items: "新增|偏好|#2|爱爬山"}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	if len(stub.replies) != 1 || len(stub.prompts) != 1 {
		t.Fatalf("model called with forgotten lines: %d prompts", len(stub.prompts))
	}
	stub.replies = nil
	if items := v3214Items(t, "member", v3214Alice, "active"); len(items) != 0 {
		t.Fatalf("items = %+v", items)
	}

	// After opting back in, a message from before (a late backfill with its
	// original time) does not enter the raw notes.
	if err := v3214SetOptout(v3214Bob, true); err != nil {
		t.Fatal(err)
	}
	if err := v3214SetOptout(v3214Bob, false); err != nil {
		t.Fatal(err)
	}
	v3214PassGrace(t, v3214Bob)
	err := stateTx(func(tx dbq) error {
		_, err := _v317_remember_in_conn(tx, v3214A, "dbwxid:"+v3214Bob, "我住在杭州", pyrt.Now()-3600)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if mem, _ := memberMemorySnapshot(v3214A, v3214Bob); len(mem.Recent) != 0 {
		t.Fatalf("backfilled opt-out message learned: %+v", mem)
	}
	v3214Say(t, v3214A, v3214Bob, "我在学吉他", 0)
	if mem, _ := memberMemorySnapshot(v3214A, v3214Bob); len(mem.Recent) != 1 {
		t.Fatalf("new message not learned after opt-in: %+v", mem)
	}
}

// v3214PassGrace moves a member's opt-in time to just before now, as if the
// grace window after "可以记我了" had passed.
func v3214PassGrace(t *testing.T, wxid string) {
	t.Helper()
	if err := stateTx(func(tx dbq) error {
		_, err := tx.Exec("UPDATE v3214_memory_optout SET since=? WHERE wxid=?", pyrt.Now()-1, wxid)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	v3214ResetOptoutCache()
}

func TestV3214FourthReviewFixes(t *testing.T) {
	stub := v3214Harness(t, true)
	// Latin words must appear in the cited line too.
	if v3214Grounded("style", "常用Kiki", []v3214Line{{Content: "我用过这款"}}) {
		t.Error("常用Kiki grounded on 用")
	}
	if !v3214Grounded("style", "常说OK", []v3214Line{{Content: "ok 常说"}}) {
		t.Error("常说OK not grounded")
	}

	// Right after opting back in, a message handled in the grace window
	// (maybe queued while opted out) is not learned.
	if err := v3214SetOptout(v3214Bob, true); err != nil {
		t.Fatal(err)
	}
	if err := v3214SetOptout(v3214Bob, false); err != nil {
		t.Fatal(err)
	}
	v3214Say(t, v3214A, v3214Bob, "我住在杭州", 0)
	if mem, _ := memberMemorySnapshot(v3214A, v3214Bob); len(mem.Recent) != 0 {
		t.Fatalf("message in the grace window learned: %+v", mem)
	}

	// A state loaded while a write is in flight is not cached.
	err := v3214StateWrite(func() error {
		db, _ := stateRead()
		v3214LoadState(db)
		v3214StateMu.Lock()
		cached := v3214StateV != nil
		v3214StateMu.Unlock()
		if cached {
			return fmt.Errorf("state cached during a write")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// A group op citing a line its sender asked to forget while the model
	// was running is dropped at commit, even one that would otherwise pass
	// (two senders, grounded); an op citing other lines is kept.
	v3214PassGrace(t, v3214Bob)
	v3214Say(t, v3214A, v3214Alice, "我喜欢猫", 0)
	stub.replies = []v3214Extracted{{Items: "新增|偏好|#1|喜欢猫"}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	v3214Say(t, v3214A, v3214Alice, "我喜欢猫，周五一起爬山", 0)
	v3214Say(t, v3214A, v3214Bob, "好，周五爬山", 0)
	v3214Say(t, v3214A, "wxid_demo_carol", "我也去，周五爬山", 0)
	stub.during = func() {
		if _, err := v3214Forget(v3214Alice, v3214A, v3214ForgetTerms("我喜欢猫")); err != nil {
			t.Fatal(err)
		}
	}
	stub.replies = []v3214Extracted{{Items: "新增|梗|#3,#4|爱丽丝喜欢猫\n新增|约定|#3,#4|周五一起爬山\n新增|约定|#4,#5|周五一起爬山"}}
	if _, err := memoryDocRebuildGroup(v3214A, false, ""); err != nil {
		t.Fatal(err)
	}
	items := v3214Items(t, "group", v3214A)
	if len(items) != 1 || items[0].Text != "周五一起爬山" || items[0].Quote != "好，周五爬山" ||
		strings.Contains(items[0].Senders, v3214Alice) {
		for _, l := range stub.prompts {
			t.Log(l)
		}
		t.Fatalf("group items = %+v", items)
	}

	// With the setting turned off later, the requests still hold.
	t.Setenv("CW_V3214_MEMORY_ITEMS", "0")
	if err := v3214SetOptout(v3214Bob, true); err != nil {
		t.Fatal(err)
	}
	v3214Say(t, v3214A, v3214Bob, "我在学吉他", 0)
	v3214Say(t, v3214B, v3214Alice, "我真的喜欢猫", 0)
	if mem, _ := memberMemorySnapshot(v3214A, v3214Bob); len(mem.Recent) != 0 {
		t.Fatalf("opted-out member learned with the setting off: %+v", mem)
	}
	if mem, _ := memberMemorySnapshot(v3214B, v3214Alice); len(mem.Recent) != 0 {
		t.Fatalf("forgotten fact learned with the setting off: %+v", mem)
	}
}

func TestV3214FifthReviewFixes(t *testing.T) {
	stub := v3214Harness(t, true)
	if v3214Grounded("style", "常用Kiki", []v3214Line{{Content: "我常用铅笔"}}) {
		t.Error("常用Kiki grounded on a Han bigram alone")
	}

	// Forget also cleans group items that already rest on the member's line.
	v3214Say(t, v3214A, v3214Alice, "我喜欢猫，周五一起爬山", 0)
	v3214Say(t, v3214A, v3214Bob, "好，周五爬山，顺便看猫", 0)
	stub.replies = []v3214Extracted{{Items: "新增|约定|#1,#2|周五一起爬山\n新增|梗|#1,#2|爱丽丝喜欢猫"}}
	if _, err := memoryDocRebuildGroup(v3214A, false, ""); err != nil {
		t.Fatal(err)
	}
	if got := v3214Texts(v3214Items(t, "group", v3214A)); got != "周五一起爬山|爱丽丝喜欢猫" {
		t.Fatalf("group items before forget = %s", got)
	}
	if _, err := v3214Forget(v3214Alice, v3214A, v3214ForgetTerms("我喜欢猫")); err != nil {
		t.Fatal(err)
	}
	items := v3214Items(t, "group", v3214A)
	if len(items) != 1 || items[0].Text != "周五一起爬山" || items[0].Quote != "" {
		t.Fatalf("group items after forget = %+v", items)
	}

	// With the setting off, an opted-out member is neither scheduled nor rebuilt.
	if err := v3214SetOptout(v3214Bob, true); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CW_V3214_MEMORY_ITEMS", "0")
	for i := 0; i < MD_MEMBER_MIN_NEW+1; i++ {
		v3214Say(t, v3214A, v3214Bob, fmt.Sprintf("第%d句", i), 0)
	}
	jobs, err := memoryDocDueJobs(pyrt.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range jobs {
		if j.Subject == v3214Bob {
			t.Fatal("opted-out member scheduled with the setting off")
		}
	}
	if _, _, err := memoryDocRebuildMember(v3214Bob, "", "", false, true, "owner"); err == nil {
		t.Fatal("legacy rebuild ran for an opted-out member")
	}
}

func TestV3214SixthReviewFixes(t *testing.T) {
	stub := v3214Harness(t, true)
	if v3214Grounded("style", "常用Go", []v3214Line{{Content: "我常用Google"}}) {
		t.Error("Go grounded on Google")
	}
	if v3214Grounded("style", "常用R", []v3214Line{{Content: "我常用铅笔"}}) {
		t.Error("R grounded without an R")
	}
	if !v3214Grounded("style", "常用R", []v3214Line{{Content: "我常用 R 画图"}}) {
		t.Error("R not grounded on a whole-word R")
	}

	// Alice's line is the second citation and the only one about cats; her
	// forget request still finds the item, and it was the group's last one.
	v3214Say(t, v3214A, v3214Bob, "周五去哪", 0)
	v3214Say(t, v3214A, v3214Alice, "我喜欢猫，去猫咖吧", 0)
	stub.replies = []v3214Extracted{{Items: "新增|梗|#1,#2|爱丽丝爱去猫咖"}}
	if _, err := memoryDocRebuildGroup(v3214A, false, ""); err != nil {
		t.Fatal(err)
	}
	if got := v3214Items(t, "group", v3214A); len(got) != 1 || got[0].Senders != v3214Bob+" "+v3214Alice {
		t.Fatalf("group items = %+v", got)
	}
	if _, err := v3214Forget(v3214Alice, v3214A, v3214ForgetTerms("我爱去猫咖")); err != nil {
		t.Fatal(err)
	}
	if n := len(v3214Items(t, "group", v3214A)); n != 0 {
		t.Fatalf("group item left: %d", n)
	}
	if block, _ := memoryDocsGroupContextBlock(v3214A); strings.Contains(block, "猫咖") {
		t.Fatalf("stale group document in the prompt: %s", block)
	}
	v3214Say(t, v3214A, v3214Bob, "那就周六", 0)
	stub.replies = []v3214Extracted{{}}
	if _, err := memoryDocRebuildGroup(v3214A, false, ""); err != nil {
		t.Fatal(err)
	}
	if n := len(v3214Items(t, "group", v3214A)); n != 0 {
		t.Fatalf("forgotten group item seeded back: %d", n)
	}

	// With the setting off, the legacy rebuild also skips messages from
	// before opting back in (a late backfill gets a newer row id).
	if err := v3214SetOptout(v3214Alice, true); err != nil {
		t.Fatal(err)
	}
	if err := v3214SetOptout(v3214Alice, false); err != nil {
		t.Fatal(err)
	}
	v3214PassGrace(t, v3214Alice)
	v3214Backfill(t, v3214A, v3214Alice, "我住在杭州", pyrt.Now()-3600)
	v3214Say(t, v3214A, v3214Alice, "我在学吉他", 0)
	t.Setenv("CW_V3214_MEMORY_ITEMS", "0")
	mp, err := memoryDocBuildMemberPrompt(v3214Alice, "", "", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mp.Prompt, "杭州") || !strings.Contains(mp.Prompt, "吉他") {
		t.Fatalf("legacy prompt:\n%s", mp.Prompt)
	}
}

// v3214Backfill stores a history row the way the history-only backfill does:
// with its original time, which the raw-note learner also receives.
func v3214Backfill(t *testing.T, chat, wxid, text string, at float64) {
	t.Helper()
	if err := stateTx(func(tx dbq) error {
		if _, err := tx.Exec("INSERT INTO group_messages (chat, sender_id, content, created_at) VALUES (?, ?, ?, ?)",
			chat, "dbwxid:"+wxid, text, at); err != nil {
			return err
		}
		_, err := _v317_remember_in_conn(tx, chat, "dbwxid:"+wxid, text, at)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestV3214SeventhReviewFixes(t *testing.T) {
	stub := v3214Harness(t, true)
	// A reinforcement adds the new citation's member to the senders.
	v3214Say(t, v3214A, v3214Bob, "爱丽丝去猫咖了吧", 0)
	v3214Say(t, v3214A, "wxid_demo_carol", "对，她最爱去猫咖", 0)
	stub.replies = []v3214Extracted{{Items: "新增|梗|#1,#2|爱丽丝爱去猫咖"}}
	if _, err := memoryDocRebuildGroup(v3214A, false, ""); err != nil {
		t.Fatal(err)
	}
	id := v3214Items(t, "group", v3214A)[0].ID
	v3214Say(t, v3214A, v3214Alice, "我又去猫咖了", 0)
	stub.replies = []v3214Extracted{{Items: fmt.Sprintf("加强|@%d|#1", id)}}
	if _, err := memoryDocRebuildGroup(v3214A, false, ""); err != nil {
		t.Fatal(err)
	}
	if got := v3214Items(t, "group", v3214A)[0]; got.Seen != 2 || !strings.Contains(got.Senders, v3214Alice) {
		t.Fatalf("reinforced item = %+v", got)
	}
	if _, err := v3214Forget(v3214Alice, v3214A, v3214ForgetTerms("我爱去猫咖")); err != nil {
		t.Fatal(err)
	}
	if n := len(v3214Items(t, "group", v3214A)); n != 0 {
		t.Fatalf("group item left after forget: %d", n)
	}

	// Seeding reads the document inside its own transaction.
	if err := mdStoreSuccess("group", v3214B, "## 群概况\n## 常聊话题\n- 旧话题\n## 群梗和黑话\n## 约定和近期大事", 0); err != nil {
		t.Fatal(err)
	}
	stale, _ := memoryDocGet("group", v3214B)
	if err := stateTx(func(tx dbq) error {
		_, err := tx.Exec("UPDATE v3172_memory_doc SET doc=? WHERE scope='group' AND subject=?",
			"## 群概况\n## 常聊话题\n## 群梗和黑话\n## 约定和近期大事", v3214B)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := stateTx(func(tx dbq) error {
		if err := v3214EnsureSchema(tx); err != nil {
			return err
		}
		fresh, err := v3214DocInTx(tx, "group", v3214B)
		if err != nil {
			return err
		}
		if fresh.Doc == stale.Doc {
			return fmt.Errorf("read the stale document")
		}
		_, err = v3214SeedFromDoc(tx, "group", v3214B, fresh, pyrt.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n := len(v3214Items(t, "group", v3214B)); n != 0 {
		t.Fatalf("seeded from a stale document: %d", n)
	}

	// With the setting off, the legacy prompt skips forgotten facts too.
	v3214Backfill(t, v3214A, v3214Alice, "我爱去猫咖", pyrt.Now()) // late, newer id
	t.Setenv("CW_V3214_MEMORY_ITEMS", "0")
	mp, err := memoryDocBuildMemberPrompt(v3214Alice, "", "", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mp.Prompt, "猫咖") {
		t.Fatalf("legacy prompt carries a forgotten fact:\n%s", mp.Prompt)
	}
}

func TestV3214EighthReviewFixes(t *testing.T) {
	stub := v3214Harness(t, true)
	// A reinforcement citing a member who has since asked to forget the
	// fact removes the item instead of keeping it.
	v3214Say(t, v3214A, v3214Bob, "爱丽丝去猫咖了吧", 0)
	v3214Say(t, v3214A, "wxid_demo_carol", "对，她最爱去猫咖", 0)
	stub.replies = []v3214Extracted{{Items: "新增|梗|#1,#2|爱丽丝爱去猫咖"}}
	if _, err := memoryDocRebuildGroup(v3214A, false, ""); err != nil {
		t.Fatal(err)
	}
	id := v3214Items(t, "group", v3214A)[0].ID
	v3214Say(t, v3214A, v3214Alice, "我又去猫咖了", 0)
	// The forget commits while the model is running (before apply).
	stub.during = func() {
		if _, err := v3214Forget(v3214Alice, v3214A, v3214ForgetTerms("我爱去猫咖")); err != nil {
			t.Fatal(err)
		}
		if n := len(v3214Items(t, "group", v3214A)); n != 1 {
			t.Fatalf("forget touched an item not yet citing Alice: %d", n)
		}
	}
	stub.replies = []v3214Extracted{{Items: fmt.Sprintf("加强|@%d|#1", id)}}
	if _, err := memoryDocRebuildGroup(v3214A, false, ""); err != nil {
		t.Fatal(err)
	}
	if n := len(v3214Items(t, "group", v3214A)); n != 0 {
		t.Fatalf("reinforcement kept a fact Alice asked to forget: %d", n)
	}
	db, _ := stateRead()
	var hist, doc string
	if err := db.QueryRow("SELECT history_json, doc FROM v3172_memory_doc WHERE scope='group' AND subject=?", v3214A).Scan(&hist, &doc); err != nil {
		t.Fatalf("group document row: %v", err)
	}
	if strings.Contains(hist, "猫咖") || strings.Contains(doc, "猫咖") {
		t.Fatalf("forgotten fact kept in the group document: doc=%s history=%s", doc, hist)
	}

	// With the setting off, the legacy group prompt skips her forgotten line.
	v3214Backfill(t, v3214A, v3214Alice, "我爱去猫咖", pyrt.Now())
	v3214Say(t, v3214A, v3214Bob, "今天天气不错", 0)
	t.Setenv("CW_V3214_MEMORY_ITEMS", "0")
	prompt, _, _, err := memoryDocBuildGroupPrompt(v3214A)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, "我爱去猫咖") || !strings.Contains(prompt, "今天天气不错") {
		t.Fatalf("legacy group prompt:\n%s", prompt)
	}
}

// Deployment review: lines a member asked to forget, and every line of a
// member who opted out, never reach the extraction model or group recall,
// with the setting on or off.
func TestV3214HiddenLinesStayOutOfInputs(t *testing.T) {
	stub := v3214Harness(t, true)
	const carol = "wxid_demo_carol"
	v3214Say(t, v3214A, v3214Alice, "我喜欢猫", 0)
	if _, err := v3214Forget(v3214Alice, v3214A, v3214ForgetTerms("我喜欢猫")); err != nil {
		t.Fatal(err)
	}
	if err := v3214SetOptout(carol, true); err != nil {
		t.Fatal(err)
	}
	v3214Say(t, v3214A, carol, "我在深圳上班", 0)
	v3214Say(t, v3214A, v3214Alice, "我周末去爬山", 0)
	v3214Say(t, v3214A, v3214Bob, "我喜欢打球", 0)

	stub.replies = []v3214Extracted{{}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	if p := stub.prompts[0]; strings.Contains(p, "喜欢猫") || !strings.Contains(p, "爬山") {
		t.Fatalf("member prompt:\n%s", p)
	}
	stub.replies = []v3214Extracted{{}}
	if _, err := memoryDocRebuildGroup(v3214A, false, ""); err != nil {
		t.Fatal(err)
	}
	if p := stub.prompts[1]; strings.Contains(p, "喜欢猫") || strings.Contains(p, "深圳") ||
		!strings.Contains(p, "爬山") || !strings.Contains(p, "打球") {
		t.Fatalf("group prompt:\n%s", p)
	}

	for i := 0; i < CONTEXT_MESSAGES+2; i++ {
		v3214Say(t, v3214A, v3214Bob, fmt.Sprintf("闲聊第%d句", i), 0)
	}
	for _, q := range []string{"上次谁说喜欢猫来着", "上次谁说在深圳上班来着"} {
		if got := v3214GroupRecallBlock(v3214A, nil, "dbwxid:"+v3214Bob, q); strings.Contains(got, "我喜欢猫") || strings.Contains(got, "我在深圳上班") {
			t.Fatalf("recall %q = %s", q, got)
		}
	}
	if got := v3214GroupRecallBlock(v3214A, nil, "dbwxid:"+v3214Alice, "上次谁说喜欢打球来着"); !strings.Contains(got, "我喜欢打球") {
		t.Fatalf("recall control = %s", got)
	}

	// The legacy group prompt skips the same lines with the setting off.
	t.Setenv("CW_V3214_MEMORY_ITEMS", "0")
	v3214Say(t, v3214A, carol, "我养了一只狗", 0)
	v3214Say(t, v3214A, v3214Alice, "我还是喜欢猫", 0)
	v3214Say(t, v3214A, v3214Bob, "周日去打球", 0)
	if err := stateTx(func(tx dbq) error {
		_, err := tx.Exec("UPDATE v3172_memory_doc SET cursor_id=0 WHERE scope='group'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	prompt, _, _, err := memoryDocBuildGroupPrompt(v3214A)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, "深圳") || strings.Contains(prompt, "养了一只狗") || strings.Contains(prompt, "喜欢猫") ||
		!strings.Contains(prompt, "周日去打球") {
		t.Fatalf("legacy group prompt:\n%s", prompt)
	}
}

// Second deployment review: withdrawn lines also stay out of the explicit
// "记住…" text, stored group items, a group rebuild that an opt-out
// overtakes, the v3.40 group snapshots, and recall of long messages.
func TestV3214WithdrawnLinesEverywhere(t *testing.T) {
	stub := v3214Harness(t, true)
	const carol, dave = "wxid_demo_carol", "wxid_demo_dave"
	v3214Say(t, v3214A, v3214Alice, "我喜欢猫", 0)
	stub.replies = []v3214Extracted{{Items: "新增|偏好|#1|喜欢猫"}}
	if _, _, err := memoryDocRebuildMember(v3214Alice, "", "", false, false, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := v3214Forget(v3214Alice, v3214A, v3214ForgetTerms("我喜欢猫")); err != nil {
		t.Fatal(err)
	}
	// Explicit text repeating a forgotten fact, or sent in the grace window
	// after opting back in, is never sent (nothing else is new: no call).
	calls := len(stub.prompts)
	memoryDocRebuildMember(v3214Alice, v3214A, "记住我喜欢猫", false, true, "explicit")
	if len(stub.prompts) != calls {
		t.Fatalf("forgotten explicit text sent:\n%s", stub.prompts[len(stub.prompts)-1])
	}
	if err := v3214SetOptout(v3214Bob, true); err != nil {
		t.Fatal(err)
	}
	if err := v3214SetOptout(v3214Bob, false); err != nil {
		t.Fatal(err)
	}
	memoryDocRebuildMember(v3214Bob, v3214A, "记住我在学吉他", false, true, "explicit")
	if len(stub.prompts) != calls {
		t.Fatalf("grace-window explicit text sent:\n%s", stub.prompts[len(stub.prompts)-1])
	}
	t.Setenv("CW_V3214_MEMORY_ITEMS", "0")
	if mp, err := memoryDocBuildMemberPrompt(v3214Alice, v3214A, "记住我喜欢猫", 0, false); err != nil || strings.Contains(mp.Prompt, "喜欢猫") {
		t.Fatalf("legacy explicit text: err=%v", err)
	}
	t.Setenv("CW_V3214_MEMORY_ITEMS", "1")
	v3214PassGrace(t, v3214Bob)

	// Opting out removes group items resting on the member's lines, and the
	// group document they appear in.
	v3214Say(t, v3214B, v3214Bob, "以后每周五都去爬山", 0)
	v3214Say(t, v3214B, carol, "好，每周五爬山", 0)
	stub.replies = []v3214Extracted{{Items: "新增|决定|#1,#2|每周五一起爬山"}}
	if _, err := memoryDocRebuildGroup(v3214B, false, ""); err != nil {
		t.Fatal(err)
	}
	if got := v3214Texts(v3214Items(t, "group", v3214B)); got != "每周五一起爬山" {
		t.Fatalf("group items = %s", got)
	}
	if err := v3214SetOptout(carol, true); err != nil {
		t.Fatal(err)
	}
	if n := len(v3214Items(t, "group", v3214B)); n != 0 {
		t.Fatalf("group item kept after a cited member opted out: %d", n)
	}
	if entry, _ := memoryDocGet("group", v3214B); entry != nil && strings.Contains(entry.Doc, "爬山") {
		t.Fatalf("group document kept it: %s", entry.Doc)
	}

	// An opt-out that commits while the group model runs drops ops citing
	// that member's lines.
	v3214Say(t, v3214B, v3214Bob, "周六一起去看电影吧", 0)
	v3214Say(t, v3214B, dave, "好，周六看电影", 0)
	stub.during = func() {
		if err := v3214SetOptout(dave, true); err != nil {
			t.Fatal(err)
		}
	}
	stub.replies = []v3214Extracted{{Items: "新增|约定|#1,#2|周六一起看电影"}}
	if _, err := memoryDocRebuildGroup(v3214B, false, ""); err != nil {
		t.Fatal(err)
	}
	if n := len(v3214Items(t, "group", v3214B)); n != 0 {
		t.Fatalf("op citing an opted-out member applied: %d", n)
	}

	// v3.40 snapshots: none triggered by an opted-out member, none holding
	// their lines, and an old snapshot holding one shows without it.
	db, _ := stateRead()
	snapshots := func() string {
		var raw sql.NullString
		db.QueryRow("SELECT memories_json FROM v340_group_memory WHERE chat=?", v3214B).Scan(&raw)
		return raw.String
	}
	v3214Say(t, v3214B, carol, "以后就这么定了，周日打球", 0)
	if strings.Contains(snapshots(), "周日打球") {
		t.Fatalf("snapshot of an opted-out member: %s", snapshots())
	}
	v3214Say(t, v3214B, carol, "我住在杭州西湖边", 0)
	v3214Say(t, v3214B, v3214Bob, "那就定了，下周一起聚餐", 0)
	if s := snapshots(); !strings.Contains(s, "下周一起聚餐") || strings.Contains(s, "杭州") {
		t.Fatalf("snapshot = %s", s)
	}
	old := GroupMemory{ID: "demo", At: pyrt.Now(), Anchor: "就这么定了，周日打球", Messages: []GroupMemoryMessage{
		{Sender: "dbwxid:" + carol, Text: "就这么定了，周日打球"}, {Sender: "dbwxid:" + v3214Bob, Text: "周日见"}}}
	if err := stateTx(func(tx dbq) error {
		_, err := tx.Exec("UPDATE v340_group_memory SET memories_json=? WHERE chat=?", dumpsMemories([]GroupMemory{old}), v3214B)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if block := groupMemoryContext(v3214B, nil, "随便聊聊", true); strings.Contains(block, "周日打球") || !strings.Contains(block, "周日见") {
		t.Fatalf("snapshot block = %s", block)
	}
	msgs, titleHidden := (&v3214State{since: map[string]float64{carol: 0}}).EpisodeView(old)
	if len(msgs) != 1 || !titleHidden {
		t.Fatalf("episode view = %+v %v", msgs, titleHidden)
	}

	// Recall decides on the whole message, not the shortened line.
	long := "周末去露营" + strings.Repeat("，然后", 45) + "，我喜欢猫"
	v3214Say(t, v3214A, v3214Alice, long, 0)
	for i := 0; i < CONTEXT_MESSAGES+2; i++ {
		v3214Say(t, v3214A, v3214Bob, fmt.Sprintf("闲聊第%d句", i), 0)
	}
	if got := v3214GroupRecallBlock(v3214A, nil, "dbwxid:"+v3214Bob, "上次说周末露营的是谁来着"); strings.Contains(got, "露营") {
		t.Fatalf("recall = %s", got)
	}
}

// Third deployment review: queued explicit text judged by its send time,
// stored v3.40 snapshots scrubbed on opt-out and forget (titles included),
// a legacy group rebuild voided by a request during its model call, and a
// partial or unreadable privacy state failing closed.
func TestV3214WithdrawalEdges(t *testing.T) {
	stub := v3214Harness(t, true)
	const carol = "wxid_demo_carol"

	// "记住…" sent inside the grace window but run after it ends.
	if err := v3214SetOptout(v3214Bob, true); err != nil {
		t.Fatal(err)
	}
	if err := v3214SetOptout(v3214Bob, false); err != nil {
		t.Fatal(err)
	}
	sentInGrace := pyrt.Now()
	v3214PassGrace(t, v3214Bob) // the job runs after the window
	memoryDocRebuildMemberAt(v3214Bob, v3214A, "记住我在学吉他", sentInGrace-5, false, true, "member_request")
	if len(stub.prompts) != 0 {
		t.Fatalf("queued grace-window text sent:\n%s", stub.prompts[0])
	}
	t.Setenv("CW_V3214_MEMORY_ITEMS", "0")
	if mp, err := memoryDocBuildMemberPrompt(v3214Bob, v3214A, "记住我在学吉他", sentInGrace-5, false); err != nil || strings.Contains(mp.Prompt, "吉他") {
		t.Fatalf("legacy queued grace-window text: err=%v", err)
	}
	t.Setenv("CW_V3214_MEMORY_ITEMS", "1")

	// Stored snapshots. s2: a title someone else wrote that matches Alice's
	// later forget request; s4: a title with no source line left (its author
	// cannot be checked); s5 (another group): Alice's own snapshot.
	snaps := []GroupMemory{
		{ID: "s1", At: pyrt.Now(), Anchor: "以后就这么定了，周日打球", Messages: []GroupMemoryMessage{
			{Sender: "dbwxid:" + carol, Text: "我住在杭州西湖边"}, {Sender: "dbwxid:" + v3214Bob, Text: "以后就这么定了，周日打球"}}},
		{ID: "s2", At: pyrt.Now(), Anchor: "就这么定了，爱丽丝喜欢猫", Messages: []GroupMemoryMessage{
			{Sender: "dbwxid:" + v3214Bob, Text: "就这么定了，爱丽丝喜欢猫"}}},
		{ID: "s4", At: pyrt.Now(), Anchor: "以后就这么定了，周六唱歌", Messages: []GroupMemoryMessage{
			{Sender: "dbwxid:" + v3214Bob, Text: "好的，就这样"}}},
		{ID: "s3", At: pyrt.Now(), Anchor: "主人设定", Manual: true, HasManual: true, Messages: []GroupMemoryMessage{
			{Sender: _V3171_GROUP_SETTING_SENDER, Text: "主人设定"}}},
	}
	own := []GroupMemory{{ID: "s5", At: pyrt.Now(), Anchor: "那就定了，我喜欢猫", Messages: []GroupMemoryMessage{
		{Sender: "dbwxid:" + v3214Alice, Text: "那就定了，我喜欢猫"}, {Sender: "dbwxid:" + v3214Bob, Text: "好"}}}}
	if err := stateTx(func(tx dbq) error {
		if _, err := tx.Exec("INSERT OR REPLACE INTO v340_group_memory (chat, memories_json, memory_count, updated_at) VALUES (?, ?, 4, ?)",
			v3214B, dumpsMemories(snaps), pyrt.Now()); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT OR REPLACE INTO v340_group_memory (chat, memories_json, memory_count, updated_at) VALUES (?, ?, 1, ?)",
			v3214A, dumpsMemories(own), pyrt.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	db, _ := stateRead()
	storedIn := func(chat string) string {
		var raw sql.NullString
		db.QueryRow("SELECT memories_json FROM v340_group_memory WHERE chat=?", chat).Scan(&raw)
		return raw.String
	}
	stored := func() string { return storedIn(v3214B) }
	// The legacy group prompt (no document yet) lists snapshot titles: one
	// matching a forget request, or with no source line, is left out.
	if err := stateTx(func(tx dbq) error {
		if err := v3214EnsureSchema(tx); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO v3214_memory_suppress (scope, subject, terms, created_at) VALUES ('member', ?, ?, ?)",
			v3214Alice, strings.Join(v3214ForgetTerms("我喜欢猫"), " "), pyrt.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	v3214ResetOptoutCache()
	t.Setenv("CW_V3214_MEMORY_ITEMS", "0")
	v3214Say(t, v3214B, v3214Bob, "今天天气不错", 0)
	prompt, _, _, err := memoryDocBuildGroupPrompt(v3214B)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, "喜欢猫") || strings.Contains(prompt, "周六唱歌") || !strings.Contains(prompt, "周日打球") {
		t.Fatalf("legacy group prompt:\n%s", prompt)
	}
	t.Setenv("CW_V3214_MEMORY_ITEMS", "1")
	if err := v3214SetOptout(carol, true); err != nil {
		t.Fatal(err)
	}
	if s := stored(); strings.Contains(s, "杭州") || !strings.Contains(s, "周日打球") || !strings.Contains(s, "主人设定") {
		t.Fatalf("after opt-out: %s", s)
	}
	// Forgetting removes only Alice's own lines, in any group: her snapshot
	// in group A goes; Bob's snapshots in group B stay stored.
	if _, err := v3214Forget(v3214Alice, v3214B, v3214ForgetTerms("我喜欢猫")); err != nil {
		t.Fatal(err)
	}
	if s := storedIn(v3214A); strings.Contains(s, "喜欢猫") {
		t.Fatalf("own snapshot kept: %s", s)
	}
	if s := stored(); !strings.Contains(s, "爱丽丝喜欢猫") || !strings.Contains(s, "周六唱歌") || !strings.Contains(s, "主人设定") {
		t.Fatalf("another member's snapshots deleted: %s", s)
	}

	// A legacy group rebuild overtaken by an opt-out stores nothing and
	// keeps its cursor.
	t.Setenv("CW_V3214_MEMORY_ITEMS", "0")
	v3214Say(t, v3214A, v3214Bob, "周五一起爬山吧", 0)
	before, _ := memoryDocGet("group", v3214A)
	oldMd := mdCallModel
	mdCallModel = func(string, bool) (string, error) {
		if err := v3214SetOptout(v3214Bob, true); err != nil {
			t.Fatal(err)
		}
		return "## 群概况\n## 常聊话题\n- 爬山\n## 群梗和黑话\n## 约定和近期大事\n- 周五一起爬山", nil
	}
	defer func() { mdCallModel = oldMd }()
	if _, err := memoryDocRebuildGroup(v3214A, false, ""); err == nil {
		t.Fatal("legacy group result stored after an opt-out during the call")
	}
	after, _ := memoryDocGet("group", v3214A)
	if after != nil && (strings.Contains(after.Doc, "爬山") || (before != nil && after.CursorID != before.CursorID)) {
		t.Fatalf("group document changed: %+v", after)
	}
	mdCallModel = oldMd
	t.Setenv("CW_V3214_MEMORY_ITEMS", "1")

	// A partial privacy schema is an error, not "never used", and the raw
	// notes then store nothing.
	if err := stateTx(func(tx dbq) error {
		_, err := tx.Exec("DROP TABLE v3214_memory_suppress")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	v3214SchemaMu.Lock()
	v3214SchemaReady = ""
	v3214SchemaMu.Unlock()
	v3214ResetOptoutCache()
	if _, err := v3214Privacy(nil); err == nil {
		t.Fatal("partial privacy tables read as empty")
	}
	if v3214RawAllowed(db, v3214Alice, pyrt.Now(), "我在学吉他") {
		t.Fatal("raw note allowed with an unreadable privacy state")
	}
}

// Fifth review: a short line inside someone else's title is not its source,
// so withdrawing that line never takes the other member's snapshot with it;
// a member's own long title is matched in full when scrubbed.
func TestV3214SnapshotTitleSource(t *testing.T) {
	v3214Harness(t, true)
	title := "那就定了，周六去好运公园"
	long := strings.Repeat("周", 190) + "我喜欢猫" + strings.Repeat("周", 40)
	for _, c := range []struct {
		title, text string
		want        bool
	}{
		{title, "好", false},
		{title, title, true},
		{title, title + " ↳ 回复 乙：在吗", true},
		{long, pystr.Head(long, _V340_MESSAGE_MAX_CHARS), true},
		{long, pystr.Head(long, 100), false},
	} {
		if got := v340TitleLine(c.title, c.text); got != c.want {
			t.Errorf("v340TitleLine(%q, %q) = %v", pystr.Head(c.title, 12), pystr.Head(c.text, 12), got)
		}
	}
	snaps := []GroupMemory{{ID: "b1", At: pyrt.Now(), Anchor: title, Messages: []GroupMemoryMessage{
		{Sender: "dbwxid:" + v3214Alice, Text: "好"}, {Sender: "dbwxid:" + v3214Bob, Text: title}}}}
	own := []GroupMemory{{ID: "a1", At: pyrt.Now(), Anchor: long, Messages: []GroupMemoryMessage{
		{Sender: "dbwxid:" + v3214Alice, Text: pystr.Head(long, _V340_MESSAGE_MAX_CHARS)}, {Sender: "dbwxid:" + v3214Bob, Text: "好的"}}}}
	if err := stateTx(func(tx dbq) error {
		if _, err := tx.Exec("INSERT OR REPLACE INTO v340_group_memory (chat, memories_json, memory_count, updated_at) VALUES (?, ?, 1, ?)",
			v3214B, dumpsMemories(snaps), pyrt.Now()); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT OR REPLACE INTO v340_group_memory (chat, memories_json, memory_count, updated_at) VALUES (?, ?, 1, ?)",
			v3214A, dumpsMemories(own), pyrt.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	db, _ := stateRead()
	storedIn := func(chat string) string {
		var raw sql.NullString
		db.QueryRow("SELECT memories_json FROM v340_group_memory WHERE chat=?", chat).Scan(&raw)
		return raw.String
	}
	// Alice's forget term appears only past the line cut of her own title.
	if _, err := v3214Forget(v3214Alice, v3214A, v3214ForgetTerms("我喜欢猫")); err != nil {
		t.Fatal(err)
	}
	// Her line does not hold the words and stays; the title (clearly hers)
	// is replaced, so the words are gone and nothing of Bob's is lost.
	if s := storedIn(v3214A); strings.Contains(s, "喜欢猫") || !strings.Contains(s, "好的") {
		t.Fatalf("own long-title snapshot: %s", pystr.Head(s, 80))
	}
	// Opting out removes Alice's "好" but keeps Bob's snapshot and title.
	if err := v3214SetOptout(v3214Alice, true); err != nil {
		t.Fatal(err)
	}
	s := storedIn(v3214B)
	if !strings.Contains(s, title) || !strings.Contains(s, v3214Bob) || strings.Contains(s, v3214Alice) {
		t.Fatalf("other member's snapshot after opt-out: %s", s)
	}
	// A title whose real source line is gone is not vouched for by a short
	// line that happens to appear inside it.
	st := &v3214State{since: map[string]float64{}, suppress: map[string][][]string{}}
	if _, hidden := st.EpisodeView(GroupMemory{Anchor: title, Messages: []GroupMemoryMessage{
		{Sender: "dbwxid:" + v3214Bob, Text: "好"}}}); !hidden {
		t.Fatal("title shown on a short line inside it")
	}
}

// Sixth review: through the real snapshot writer, a scrub never deletes or
// rewrites what another member said, even when two messages share their
// first 160 characters, and a withdrawn title whose 160th character was a
// space is not kept.
func TestV3214SnapshotScrubKeepsOthers(t *testing.T) {
	v3214Harness(t, true)
	db, _ := stateRead()
	snapshots := func(chat string) []GroupMemory {
		var raw sql.NullString
		db.QueryRow("SELECT memories_json FROM v340_group_memory WHERE chat=?", chat).Scan(&raw)
		return _v340_parse_memories(raw.String)
	}
	common := strings.Repeat("周", 160)
	v3214Say(t, v3214B, v3214Alice, common+"就这么定了，周日爬山", 0)
	bobTitle := common + "就这么定了，周六去银杏公园"
	v3214Say(t, v3214B, v3214Bob, bobTitle, 0)
	var bobSnap *GroupMemory
	for _, m := range snapshots(v3214B) {
		if m.Anchor == bobTitle {
			m := m
			bobSnap = &m
		}
	}
	if bobSnap == nil {
		t.Fatalf("no snapshot for Bob's title: %+v", snapshots(v3214B))
	}
	// Alice's request matches only the tail of Bob's title.
	if _, err := v3214Forget(v3214Alice, v3214B, v3214ForgetTerms("我说的银杏公园")); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range snapshots(v3214B) {
		if m.ID == bobSnap.ID {
			found = true
			if m.Anchor != bobTitle {
				t.Fatalf("Bob's title changed: %q", m.Anchor)
			}
			hasBob := false
			for _, x := range m.Messages {
				hasBob = hasBob || _v317_sender_wxid(x.Sender) == v3214Bob
			}
			if !hasBob {
				t.Fatalf("Bob's line lost: %+v", m.Messages)
			}
		}
	}
	if !found {
		t.Fatal("Bob's snapshot deleted by Alice's request")
	}

	// A title of Carol's whose 160th character is a space: stored lines lose
	// that space, yet her opting out still clears her text from the title.
	const carol = "wxid_demo_carol"
	v3214Say(t, v3214A, v3214Bob, "好", 0)
	carolTitle := strings.Repeat("周", 159) + " 就这么定了，周六去西湖"
	v3214Say(t, v3214A, carol, carolTitle, 0)
	if err := v3214SetOptout(carol, true); err != nil {
		t.Fatal(err)
	}
	for _, m := range snapshots(v3214A) {
		if strings.Contains(m.Anchor, "西湖") {
			t.Fatalf("withdrawn title kept: %q", pystr.Head(m.Anchor, 20))
		}
		for _, x := range m.Messages {
			if _v317_sender_wxid(x.Sender) == carol {
				t.Fatalf("withdrawn line kept: %+v", x)
			}
		}
	}
}

// Seventh review: snapshots written now record the title's author, so a
// withdrawal changes a title only when it is the member's own; for older
// snapshots whose author cannot be told, the title is only marked hidden.
func TestV3214SnapshotAuthorRules(t *testing.T) {
	v3214Harness(t, true)
	db, _ := stateRead()
	snapshots := func(chat string) []GroupMemory {
		var raw sql.NullString
		db.QueryRow("SELECT memories_json FROM v340_group_memory WHERE chat=?", chat).Scan(&raw)
		return _v340_parse_memories(raw.String)
	}
	byAuthor := func(chat, wxid string) *GroupMemory {
		for _, m := range snapshots(chat) {
			if _v317_sender_wxid(m.AnchorSender) == wxid {
				m := m
				return &m
			}
		}
		return nil
	}
	const carol, dave = "wxid_demo_carol", "wxid_demo_dave"

	// Alice's short line, then Bob's long title whose 160th character is a
	// space: Alice opting out leaves Bob's title whole.
	v3214Say(t, v3214A, v3214Alice, "周六", 0)
	bobTitle := "周六就这么定了" + strings.Repeat("嗯", 152) + " 去西湖边的银杏公园"
	v3214Say(t, v3214A, v3214Bob, bobTitle, 0)
	if b := byAuthor(v3214A, v3214Bob); b == nil || b.Anchor != bobTitle {
		t.Fatalf("Bob's snapshot not written with its author: %+v", b)
	}
	// Forgetting matches only Bob's title, not Alice's own line: she keeps it.
	if _, err := v3214Forget(v3214Alice, v3214A, v3214ForgetTerms("我说的银杏公园")); err != nil {
		t.Fatal(err)
	}
	if b := byAuthor(v3214A, v3214Bob); b == nil || b.Anchor != bobTitle || b.TitleHidden {
		t.Fatalf("Bob's title touched by Alice's forget: %+v", b)
	}
	aliceLine := false
	for _, x := range byAuthor(v3214A, v3214Bob).Messages {
		aliceLine = aliceLine || (_v317_sender_wxid(x.Sender) == v3214Alice && x.Text == "周六")
	}
	if !aliceLine {
		t.Fatal("Alice's unrelated line removed by her forget request")
	}
	if err := v3214SetOptout(v3214Alice, true); err != nil {
		t.Fatal(err)
	}
	if b := byAuthor(v3214A, v3214Bob); b == nil || b.Anchor != bobTitle || b.TitleHidden {
		t.Fatalf("Bob's title touched by Alice's opt-out: %+v", b)
	}

	// Carol's long line, then Dave's title sharing its first 160 characters:
	// Dave opting out replaces his own title with Carol's line, so his tail
	// is gone and her line is kept.
	common := strings.Repeat("周", 160)
	v3214Say(t, v3214B, carol, common+"随便说说", 0)
	v3214Say(t, v3214B, dave, common+"就这么定了，周日去银杏公园", 0)
	if byAuthor(v3214B, dave) == nil {
		t.Fatal("Dave's snapshot not written")
	}
	if err := v3214SetOptout(dave, true); err != nil {
		t.Fatal(err)
	}
	for _, m := range snapshots(v3214B) {
		if strings.Contains(m.Anchor, "银杏") || _v317_sender_wxid(m.AnchorSender) == dave {
			t.Fatalf("Dave's title kept: %q", pystr.Head(m.Anchor, 20))
		}
		for _, x := range m.Messages {
			if _v317_sender_wxid(x.Sender) == dave {
				t.Fatalf("Dave's line kept: %+v", x)
			}
		}
	}

	// An older snapshot without an author whose title both members' lines
	// could have produced: nothing is rewritten, the title is only hidden.
	old := GroupMemory{ID: "old", At: pyrt.Now(), Anchor: common + "就这么定了，去银杏公园", Messages: []GroupMemoryMessage{
		{Sender: "dbwxid:" + carol, Text: common}, {Sender: "dbwxid:" + v3214Bob, Text: common}}}
	got, keep, touched := v3214ScrubSnapshot(old, carol, nil, 0)
	if !keep || !touched || got.Anchor != old.Anchor || !got.TitleHidden || len(got.Messages) != 1 {
		t.Fatalf("ambiguous old title: %+v keep=%v touched=%v", got, keep, touched)
	}
	st := &v3214State{since: map[string]float64{}, suppress: map[string][][]string{}}
	if _, hidden := st.EpisodeView(got); !hidden {
		t.Fatal("hidden title shown")
	}
}
