// Owner settings: natural-language requests, translated into /设置 commands (owner_settings.py).
package cw

import (
	"fmt"
	"strings"

	"wxchatwarden/bot/internal/pyrt"

	"wxchatwarden/bot/internal/pyre"
	"wxchatwarden/bot/internal/pystr"
)

type osMemberRef struct {
	kind, value string // kind "name" or "ref"; "" means none
}

type osShape struct {
	line, parse, group string
	member             osMemberRef
	readOnly           bool
}

func osNLShape(line string) (string, string, osMemberRef) {
	if m := osNLMemberRe.Match(line); m != nil {
		return m.Group(1) + "#1" + m.Group(4), m.Group(2), osMemberRef{"name", pystr.Strip(m.Group(3))}
	}
	var tokens []string
	if ownerSettingsIsCommand(line) {
		tokens = osTokens(line)
	}
	if len(tokens) >= 3 && tokens[1] == "成员" && osMemberRefRe.Match(tokens[2]) != nil {
		parse := osNLRefSubRe.SubN(`\g<1>#1`, line, 1)
		return parse, tokens[0], osMemberRef{"ref", tokens[2]}
	}
	group := ""
	if len(tokens) > 0 {
		group = tokens[0]
	}
	return line, group, osMemberRef{}
}

func osNLValidate(lines []string) ([]osShape, string) {
	if len(lines) > OS_NL_MAX_COMMANDS {
		return nil, fmt.Sprintf("一次最多 %d 条设置", OS_NL_MAX_COMMANDS)
	}
	var shapes []osShape
	for _, line := range lines {
		line = osStrip(line)
		parse, group, member := osNLShape(line)
		var tokens []string
		if ownerSettingsIsCommand(parse) {
			tokens = osTokens(parse)
		}
		if len(tokens) == 0 || tokens[0] == "确认" || tokens[0] == "取消" || !osIsStructured(tokens) ||
			pystr.Len(line) > 600 || (member.kind == "" && tokens[0] != "私聊" && osHashDigitRe.Has(line)) {
			return nil, "翻译出的命令不符合格式，没有执行"
		}
		shapes = append(shapes, osShape{line, parse, group, member, osIsReadOnly(tokens)})
	}
	return shapes, ""
}

func (o *OwnerSettings) nlContextText() string {
	var lines []string
	t := o.clock()
	o.mu.Lock()
	last, sel, psel := o.nlLast, o.selection, o.privateSel
	o.mu.Unlock()
	if last != nil && t-last.created <= OS_NL_CONTEXT_TTL {
		lines = append(lines, "主人上一条设置要求："+last.request)
	}
	if sel != nil && t-sel.created <= OS_SELECTION_TTL {
		index := 0
		for i, cfg := range o.groups() {
			if osIdentityOf(cfg) == sel.identity {
				index = i + 1
				break
			}
		}
		var cfg pyrt.GroupCfg
		if index > 0 {
			cfg = o.groupAt(fmt.Sprint(index))
		}
		if cfg != nil {
			cands := groupMemberCandidates(pyrt.CfgString(cfg, "name"), cfg)
			lines = append(lines, fmt.Sprintf("最近的成员候选（%d 群 %s，可用 #编号 指代）：", index, pyrt.CfgString(cfg, "name")))
			for n, wxid := range sel.wxids {
				if info, ok := cands[wxid]; ok {
					lines = append(lines, fmt.Sprintf("#%d %s", n+1, osMemberName(info)))
				}
			}
		}
	}
	if psel != nil && t-psel.created <= OS_SELECTION_TTL {
		cands := privateContactCandidates(true)
		var rows []string
		for n, w := range psel.wxids {
			if info, ok := cands[w]; ok {
				rows = append(rows, fmt.Sprintf("#%d %s", n+1, osPrivateName(w, info)))
			}
		}
		if len(rows) > 0 {
			lines = append(lines, "最近列出的私聊联系人（可用“/设置 私聊 #编号 开|关|默认”指代）：")
			lines = append(lines, rows...)
		}
	}
	return strings.Join(lines, "\n")
}

func (o *OwnerSettings) naturalLanguage(raw string) error {
	request := osStrip(pystr.From(osStrip(raw), pystr.Len(OS_COMMAND)))
	if pystr.Len(request) > OS_NL_MAX_TEXT {
		o.reply(fmt.Sprintf("描述太长了（超过%d字），请拆开说", OS_NL_MAX_TEXT))
		return nil
	}
	o.reply("正在理解……")
	context := o.nlContextText()
	ctxText := ""
	if context != "" {
		ctxText = "\n\n" + context
	}
	prompt := "你是一个微信机器人的设置助手。把主人用自然语言提出的要求，翻译成下面“命令语法”里的 /设置 命令，" +
		"程序会直接执行，主人不需要再手动输入命令。\n" +
		"规则：\n" +
		fmt.Sprintf("1. commands 字段：每行一条完整的 /设置 命令，最多 %d 条，只能使用语法里存在的写法；", OS_NL_MAX_COMMANDS) +
		"群一律用“当前状态”里的群编号，群名有错别字或简称时按最接近的群理解。\n" +
		"2. 涉及具体成员时，用“【成员名】”代替编号，例如“/设置 2 成员 【张三】 画像”、" +
		"“/设置 2 成员 【张三】 称呼 老张”；成员名照主人说的写，有错别字也没关系，程序会模糊匹配。" +
		"如果下方“最近的成员候选”里已有对应的人（例如主人说“第2个”“刚才那个”），可以直接用 #编号。\n" +
		"3. 查看某成员的画像用“/设置 <群号> 成员 【名】 画像”；只看成员信息用“/设置 <群号> 成员 【名】”。\n" +
		"3b. 单独开关某个人的私聊回复用“/设置 私聊 【名字】 开|关|默认”（不需要群号，默认=跟随总的私聊默认开关）；" +
		"改所有人的默认用“/设置 私聊 开|关”。\n" +
		"4. 不要输出“确认”“取消”。切换模型只能用主人明确给出的完整模型名；不确定时输出“/设置 模型 列表 <关键词>”。\n" +
		"5. 要求含糊、做不到或语法里没有对应命令时，commands 留空，在 reply 里简短说明或追问。\n" +
		"6. reply：一句简短的中文，说明要做什么（会显示给主人）。\n\n" +
		"命令语法：\n" + v3224Help(ownerSettingsHelp()) + "\n\n当前状态：\n" + o.statusText() +
		ctxText + "\n\n主人的要求：\n" + request
	o.mu.Lock()
	o.nlLast = &struct {
		request string
		created float64
	}{request, o.clock()}
	o.mu.Unlock()
	result, err := executeAuxiliary("settings_intent", prompt, true, "")
	if err != nil {
		if e, ok := asLLMError(err); ok {
			pyrt.Log("[v3.178-owner-nl] translated=no error=" + e.Kind + " changed=no")
			o.reply("暂时没能理解（模型不可用），请稍后再试或用标准命令（/设置 帮助）")
			return nil
		}
		return err
	}
	data := result.Structured()
	reply := pystr.Strip(pyStrOr(data["reply"]))
	var lines []string
	for _, x := range pystr.SplitLines(pyStrOr(data["commands"])) {
		if x = pystr.Strip(x); x != "" {
			lines = append(lines, x)
		}
	}
	shapes, problem := osNLValidate(lines)
	var items []osNLItem
	ambiguous := false
	if problem == "" {
		items, problem, ambiguous = o.nlResolve(shapes)
	}
	readOnly := len(items) > 0
	members := 0
	for _, it := range items {
		readOnly = readOnly && it.readOnly
		if it.wxid != "" {
			members++
		}
	}
	// Python logs `'no' if problem else 'yes'`; an ambiguity (None) logs yes.
	valid := "yes"
	if problem != "" {
		valid = "no"
	}
	pyrt.Log("[v3.179-owner-nl] " + fmt.Sprintf("translated=yes commands=%d valid=%s ", len(lines), valid) +
		fmt.Sprintf("members=%d read_only=%s", members, pyrt.YesNo(readOnly)))
	if ambiguous {
		return nil
	}
	if problem != "" {
		prefix := ""
		if reply != "" {
			prefix = reply + "\n"
		}
		o.reply(prefix + problem + "。可以换个说法，或用标准命令（/设置 帮助）")
		return nil
	}
	if len(items) == 0 {
		o.reply(pyrt.OrStr(reply, "没理解要改什么，可以说得具体些，或发 /设置 帮助"))
		return nil
	}
	if readOnly {
		o.runBatch(items)
		return nil
	}
	var listing []string
	for n, it := range items {
		listing = append(listing, fmt.Sprintf("%d. %s", n+1, it.display))
	}
	summary := strings.Join(listing, "\n")
	if reply != "" {
		summary = reply + "\n" + summary
	}
	o.setPending(osNLIdentity, "nl_batch", summary, nil, items, "", "")
	return nil
}

// nlResolve binds member references; ambiguous=true means candidates were
// shown to the owner (Python returns problem=None).
func (o *OwnerSettings) nlResolve(shapes []osShape) ([]osNLItem, string, bool) {
	var items []osNLItem
	for _, shape := range shapes {
		item := osNLItem{line: shape.line, display: shape.line, readOnly: shape.readOnly}
		ptokens := osTokens(shape.parse)
		if len(ptokens) >= 3 && ptokens[0] == "私聊" {
			wxid, info, action, problem, ambiguous := o.nlPrivateTarget(shape.line, ptokens)
			if ambiguous {
				return nil, "", true
			}
			if problem != "" {
				return nil, problem, false
			}
			item.privateWxid = wxid
			item.line = "/设置 私聊 #1 " + action
			item.display = "/设置 私聊 【" + osPrivateName(wxid, info) + "】 " + action
			items = append(items, item)
			continue
		}
		if shape.member.kind != "" {
			cfg := o.groupAt(shape.group)
			if cfg == nil {
				return nil, "翻译出的群编号不存在", false
			}
			var wxid string
			var info MemberCandidate
			if shape.member.kind == "ref" {
				w, i, ok := o.selectedMember(cfg, shape.member.value)
				if !ok {
					return nil, "成员编号已失效，请直接说成员名字", false
				}
				wxid, info = w, i
			} else {
				cands := groupMemberCandidates(pyrt.CfgString(cfg, "name"), cfg)
				hits := fuzzyMembers(memberFuzzyCands(cands), shape.member.value)
				if len(hits) == 0 {
					return nil, pyrt.CfgString(cfg, "name") + " 里没找到像“" + shape.member.value + "”的成员", false
				}
				if !(len(hits) == 1 || hits[0].Score-hits[1].Score >= OS_FUZZY_MARGIN) {
					o.nlShowCandidates(cfg, shape.member.value, hits)
					return nil, "", true
				}
				wxid, info = hits[0].Wxid, cands[hits[0].Wxid]
			}
			item.wxid = wxid
			item.identity = osIdentityOf(cfg)
			item.line = shape.parse
			name := osMemberName(info)
			item.display = osNLDisplayRe.SubFuncN(func(m *pyre.Match) string { return m.Group(1) + "【" + name + "】" }, shape.line, 1)
		}
		items = append(items, item)
	}
	return items, "", false
}

func (o *OwnerSettings) nlShowCandidates(cfg pyrt.GroupCfg, query string, hits []osFuzzyHit) {
	shown := hits[:pyrt.MinI(5, len(hits))]
	var wx []string
	for _, h := range shown {
		wx = append(wx, h.Wxid)
	}
	o.mu.Lock()
	o.selection = &osSelection{identity: osIdentityOf(cfg), wxids: wx, created: o.clock()}
	o.mu.Unlock()
	cands := groupMemberCandidates(pyrt.CfgString(cfg, "name"), cfg)
	lines := []string{pyrt.CfgString(cfg, "name") + " 里有几位像“" + query + "”，你指的是哪位？"}
	for n, h := range shown {
		lines = append(lines, fmt.Sprintf("#%d %s", n+1, osMemberLine(h.Wxid, cands[h.Wxid])))
	}
	lines = append(lines, "直接回复如“/设置 第1个”即可")
	o.reply(strings.Join(lines, "\n"))
}

func (o *OwnerSettings) nlPrivateTarget(line string, tokens []string) (string, PrivateCandidate, string, string, bool) {
	action := tokens[len(tokens)-1]
	if !osPrivateActions[action] {
		return "", PrivateCandidate{}, "", "翻译出的命令不符合格式", false
	}
	if osMemberRefRe.Match(tokens[1]) != nil && len(tokens) == 3 {
		wxid, info, ok := o.privateSelected(tokens[1])
		if !ok {
			return "", PrivateCandidate{}, "", "联系人编号已失效，请直接说名字", false
		}
		return wxid, info, action, "", false
	}
	named := osPrivateNameRe.Match(osStrip(line))
	if named == nil {
		return "", PrivateCandidate{}, "", "翻译出的命令不符合格式", false
	}
	query := pystr.Strip(named.Group(1))
	cands := privateContactCandidates(true)
	hits := fuzzyMembers(privateFuzzyCands(cands), query)
	if len(hits) == 0 {
		return "", PrivateCandidate{}, "", "联系人里没找到像“" + query + "”的人", false
	}
	if len(hits) > 1 && hits[0].Score-hits[1].Score < OS_FUZZY_MARGIN {
		o.privateShowCandidates(query, hits, action)
		return "", PrivateCandidate{}, "", "", true
	}
	return hits[0].Wxid, cands[hits[0].Wxid], action, "", false
}

func (o *OwnerSettings) runBatch(items []osNLItem) {
	o.nlAuto.Store(true)
	defer func() { o.nlAuto.Store(false); o.nlStop.Store(false) }()
	for n, item := range items {
		o.nlStop.Store(false)
		if item.wxid != "" {
			o.mu.Lock()
			o.selection = &osSelection{identity: item.identity, wxids: []string{item.wxid}, created: o.clock()}
			o.mu.Unlock()
		}
		if item.privateWxid != "" {
			o.privateSelect([]string{item.privateWxid})
		}
		if err := osCatch(func() error { return o.dispatch(osTokens(item.line), item.line) }); err != nil {
			pyrt.Log(fmt.Sprintf("[v3.179-owner-nl] step=%d failed=yes error=%s", n+1, pyrt.ErrName(err)))
			o.reply(fmt.Sprintf("第 %d 条执行失败：%s", n+1, item.display))
		}
		rest := items[n+1:]
		if o.nlStop.Load() && len(rest) > 0 {
			var ds []string
			for _, r := range rest {
				ds = append(ds, r.display)
			}
			o.reply("这一步需要你先看预览并确认，后面这些还没执行，确认后再说一次即可：\n" + strings.Join(ds, "\n"))
			break
		}
	}
}
