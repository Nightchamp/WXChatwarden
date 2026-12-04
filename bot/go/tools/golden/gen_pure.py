"""Generate golden results of the pure (no I/O) Python helpers for the Go port.

Run from the repository root:

    python bot/go/tools/golden/gen_pure.py

It imports bot/chatwarden, runs every helper listed in CASES over a fixed
corpus and writes bot/go/internal/cw/testdata/golden_pure.json.gz. The Go test
TestGoldenPure replays the same calls and requires identical results.
"""
import gzip
import json
import os
import sys
from datetime import datetime
from pathlib import Path

ROOT = Path(__file__).resolve().parents[4]
sys.path.insert(0, str(ROOT / "bot"))
os.environ["TZ"] = "CST-8"  # UTC+8; understood on Windows and POSIX
if hasattr(__import__("time"), "tzset"):
    __import__("time").tzset()

from chatwarden import (  # noqa: E402
    chat_memory, core, history_summary, human_style, imagegen, llm_client,
    memory_docs, msgfmt, owner_jobs, private_thread, reach,
)

TEXTS = [
    "", "   ", "你好", "在吗？", "哈哈哈哈", "[图片]", "[表情]", "收到。", "好的.", "OK..",
    "今天天气怎么样", "帮我查一下明天上海的天气", "你是什么模型？", "你用的是哪个AI", "你是谁开发的",
    "你是GPT吗", "你背后是哪家公司的模型", "介绍一下你自己",
    "总结一下今天的聊天", "总结一下群里今天聊了什么", "帮我总结下昨天群里的聊天记录",
    "总结一下最近2小时大家聊了啥", "总结最近3个小时群聊", "帮我看看从下午3点到现在群里说了什么，总结一下",
    "总结一下上午10点半到12点的群聊", "总结今天下午的群聊", "总结一下昨晚群里聊了啥", "总结一下今天早上大家聊了什么",
    "总结一下凌晨群里聊了什么", "我有99条未读，帮我总结一下群聊", "999条未读消息总结下", "我刚才不在，大家聊了什么？总结一下",
    "我离开了一会儿，群里说了啥，帮我总结", "总结一下前面的聊天", "再往前总结一下群聊", "总结全部聊天记录",
    "帮我总结一下 ↳ 回复 张三：今天的群聊", "总结一下这篇文章", "总结一下你刚才说的",
    "画一只猫", "生成图片：一只在月球上的柴犬", "生成图片：", "@小助手 生成图片：16:9 的赛博朋克城市夜景",
    "＠小助手 生成图片：竖版海报 9:16", "帮我画一张横版的风景画", "生成一张头像", "画个图",
    "把这张图改成黑白", "背景换成蓝色", "把图片里的人去掉", "不对，我要的是红色的", "再改一下，亮一点",
    "还是不对，重新改", "把上一张图改成卡通风格", "P一下这张图", "这张图里有什么",
    "帮我搜一下最新的AI新闻", "上网查一下这个链接 https://example.com/a?b=1", "联网搜索：2026年世界杯",
    "去小红书看看大家怎么评价这款手机", "查一下B站上这个视频的评论", "帮我看看这个网页说了啥 http://example.org",
    "停止任务", "停止任务 #a1b2c3", "@机器人 取消管理员任务 #ABCDEF。", "终止任务#123456!", "结束管理员任务",
    "停止", "帮我停止这个任务吧谢谢",
    "管理员任务：检查一下服务器磁盘", "任务：重启一下服务", "/task 清理日志", "帮我在服务器上执行 df -h",
    "我的手机号是13800138000", "身份证 110101199001011234", "我的银行卡号 6222020200112233445",
    "密码是 abc123456", "我家住在北京市朝阳区某某路1号", "我喜欢喝咖啡", "我是程序员", "我叫小明，以后叫我明哥",
    "我不吃辣", "我下周要去日本出差", "记住：我生日是5月20日", "我们群下周六聚餐", "群规：不许发广告",
    "**重点**：明天开会", "这是**加粗**和`代码`", "```python\nprint(1)\n\n\nprint(2)\n```\n\n结束。",
    "第一段\n\n\n第二段\n\n第三段。", "行尾句号。。", "3.。", "a\r\nb\r\n\r\nc",
    "↳ 回复 机器人：你刚才说的不对", "哈哈\n↳ 回复 机器人：这是我的回答", "👍\n↳ 回复 机器人：好的",
    "wxid_abcdefg 你好", "群聊 20000000001@chatroom 的消息", "/home/user/secret.txt", "<think>内部</think>",
    "之前我们聊过的那个Python项目怎么样了", "你还记得上次说的咖啡店吗", "前几天我说过要去杭州",
    "以前提过的API key问题解决了吗", "上回讲过的React和Vue对比", "记得吗？那个deploy-v2.1脚本",
    "OpenAI的gpt-4o和claude-3.5哪个好", "用 Go 1.26 重写", "价格多少钱", "推荐几本书",
    "为什么天空是蓝色的", "这个怎么做", "能不能帮我写一首诗", "讲个笑话", "早上好呀", "晚安",
    "x" * 30, "很长" * 900, ("第%d行内容比较长需要切分。" % 1) * 120,
]

PAIRS = [
    ("把这张图改成黑白", "[图片]"), ("背景换成蓝色", "上一张图是一只猫"), ("再改一下", ""),
    ("**加粗**内容", "用markdown格式回答"), ("**加粗**内容", "普通问题"), ("**a** and **b**", "原样输出"),
]

NOWS = [
    "2026-12-02T15:37:00+08:00", "2026-12-02T09:05:00+08:00", "2026-12-02T00:20:00+08:00",
    "2026-12-02T23:59:00+08:00", "2026-12-01T12:00:00+08:00",
]

MEMBER_DOCS = [
    "## 身份背景\n- 程序员\n## 兴趣偏好\n- 喜欢咖啡\n## 说话风格\n- 简短\n## 群内关系和梗\n- [G1] 常和小王互怼\n- [G2] 外号老板",
    "```markdown\n## 身份背景\n- 学生\n## 兴趣偏好\n## 说话风格\n- 爱用表情\n## 群内关系和梗\n- [G1] 群主\n```",
    "## 身份背景\n- 程序员\n## 兴趣偏好\n- 喜欢咖啡",
    "## 身份背景\n- 手机号13800138000\n- wxid_abc\n## 兴趣偏好\n- 跑步\n## 说话风格\n## 群内关系和梗\n- 没有群代号\n- [G9] 未知群",
    "### 身份背景：\n* 设计师\n### 兴趣偏好\n• 摄影\n### 说话风格\n- 温和\n### 群内关系和梗",
    "## 身份背景\n## 兴趣偏好\n## 说话风格\n## 群内关系和梗",
    "前言\n## 身份背景\n- a",
    "## 身份背景\n- " + "很长的描述" * 80 + "\n## 兴趣偏好\n## 说话风格\n## 群内关系和梗",
    "## 身份背景\n- 老师@@摘要@@你是一位老师",
]

STORED_MEMBER_DOCS = [
    "## 身份背景\n- 程序员\n## 兴趣偏好\n- 喜欢咖啡\n## 说话风格\n- 简短\n## 群内关系和梗\n- [群:测试群A] 常和小王互怼\n- [群:测试群B] 外号老板",
    "## 身份背景\n## 兴趣偏好\n## 说话风格\n## 群内关系和梗\n- [群:测试群A] 群主",
    "坏文档",
]

GROUP_DOCS = [
    "## 群概况\n- 技术交流群\n## 常聊话题\n- Go\n- Python\n## 群梗和黑话\n- 摸鱼\n## 约定和近期大事\n- 12-06 聚餐",
    "## 群概况\n## 常聊话题\n## 群梗和黑话\n## 约定和近期大事",
    "## 常聊话题\n- Go\n## 群概况\n## 群梗和黑话\n## 约定和近期大事",
    "```\n## 群概况\n- 联系 13800138000\n## 常聊话题\n- 读书\n## 群梗和黑话\n## 约定和近期大事\n```",
]

TASKS = [
    {"state": "failed", "error": "stalled", "tool_count": 12},
    {"state": "failed", "error": "cancelled", "tool_count": 3, "partial": "已检查 3 台机器。"},
    {"state": "failed", "error": "tool_budget"},
    {"state": "failed", "error": "some very long custom error message that goes on and on beyond the limit", "tool_count": True},
    {"state": "failed", "partial": '{"toolAction": 1}'},
    {"state": "failed", "error": "", "tool_count": 0, "partial": "  "},
]


def smoke_strings():
    """CJK string literals of the bot smoke scripts: real-world phrasing."""
    import ast
    import re
    found = set()
    for path in sorted((ROOT / "bot").glob("*smoke*.py")):
        try:
            tree = ast.parse(path.read_text(encoding="utf-8"))
        except SyntaxError:
            continue
        for node in ast.walk(tree):
            if (isinstance(node, ast.Constant) and isinstance(node.value, str)
                    and re.search(r"[一-鿿]", node.value) and len(node.value) <= 400):
                found.add(node.value)
    return sorted(found)


def image_blobs():
    """Synthetic image headers, JPEG marker walks and WXGF containers."""
    import random
    rng = random.Random(7)
    png = b"\x89PNG\r\n\x1a\n" + b"\x00\x00\x00\rIHDR"
    blobs = [
        b"", b"\xff\xd8", b"\xff\xd8\xff\xe0", b"GIF89a....", b"GIF87a", b"RIFF\x00\x00\x00\x00WEBPVP8 ",
        b"wxgf", b"\x00\x00\x00\x18ftypavif....", b"\x00\x00\x00\x18ftypheic", b"\x00\x00\x00\x18ftypmp42",
        png + (640).to_bytes(4, "big") + (480).to_bytes(4, "big"),
        png + (0).to_bytes(4, "big") + (480).to_bytes(4, "big"),
        png + (100).to_bytes(4, "big") + (100).to_bytes(4, "big"),
        png[:20],
    ]
    for sof in (0xC0, 0xC2, 0xC4, 0xCC, 0xDB):
        for w, h in ((1920, 1080), (120, 90), (0, 10), (159, 80)):
            app0 = b"\xff\xe0" + (16).to_bytes(2, "big") + b"JFIF\x00" + b"\x00" * 9
            sofseg = bytes([0xFF, sof]) + (17).to_bytes(2, "big") + b"\x08" + h.to_bytes(2, "big") + w.to_bytes(2, "big") + b"\x03" + b"\x00" * 9
            blobs.append(b"\xff\xd8" + app0 + b"\xff\xff" + sofseg + b"\xff\xd9")
            blobs.append(b"\xff\xd8\x00\x00" + b"\xff\x01" + sofseg[:6])
    for _ in range(40):
        header = rng.randint(5, 30)
        body = bytearray(b"wxgf" + bytes([header]) + bytes(rng.randrange(256) for _ in range(header - 5)))
        for _ in range(rng.randint(0, 4)):
            payload = bytes(rng.randrange(256) for _ in range(rng.randint(0, 40)))
            start = rng.choice([b"\x00\x00\x00\x01", b"\x00\x00\x01"])
            length = rng.choice([len(payload) + len(start), rng.randint(0, 200), 0])
            body += length.to_bytes(4, "big") + start + payload
        blobs.append(bytes(body))
    for _ in range(30):
        blobs.append(bytes(rng.randrange(256) for _ in range(rng.randint(0, 64))))
    return blobs


EMOTICON_URLS = [
    "http://emoji.qpic.cn/a?m=abc", "https://vweixinf.tc.qq.com/x", "https://QQ.COM./", "https://evilqq.com/",
    "https://a.weixin.qq.com.", "ftp://qq.com/", "https://user@qq.com:443/x", "https://[::1]/", "//qq.com/x",
    "https://wechat.com", "https://qq.com.evil.org/", "https:qq.com", "HTTPS://mmbiz.qpic.cn/x?y=1#frag", "",
]


def emoticon_events():
    import base64 as b64
    md5 = "0123456789abcdef0123456789abcdef"
    events = []
    for attrs in [
        f'md5="{md5}" cdnurl="http://emoji.qpic.cn/x?m={md5}" aeskey="ABCDEF0123456789abcdef0123456789" width="120" height="120" desc="笑" productid="p"',
        f'md5="{md5.upper()}" aeskey="short"',
        'md5="nothex"',
        f'md5=" {md5} " cdnurl=" http://x " encrypturl="http://enc"',
    ]:
        events.append((47, f'<msg><emoji fromusername="wxid_demo_alice" {attrs}/></msg>'))
    events.append((47, "<msg><img/></msg>"))
    events.append((47, "no xml here"))
    events.append((47, "<msg><emoji md5='x'>"))
    events.append((47 + (1 << 32), f'<msg><emoji md5="{md5}"/></msg>'))
    events.append((3, f'<msg><emoji md5="{md5}"/></msg>'))
    for urls, app_type, total in [
        ([f"http://vweixinf.tc.qq.com/110/20402/stodownload?m={md5}&filekey=x"], "8", "1234"),
        ([f"http://a.qq.com/x?m={md5.upper()}", f"http://b.qq.com/y?m={md5}"], " 8 ", "-5"),
        ([f"http://a.qq.com/x?m=%3{md5[1:]}&m={md5}"], "8", "abc"),
        ([f"http://a.qq.com/x?n={md5}"], "8", ""),
        ([f"http://a.qq.com/x?m={md5}"], "5", "1"),
        ([f"http://a.qq.com/x?a=1&m={md5}#frag"], "8", "99"),
    ]:
        blob = b"\x00\x01" + b"\x02".join(u.encode() for u in urls) + b"\xff"
        info = b64.b64encode(blob).decode()
        for variant in (info, info.rstrip("="), info[:-3], " " + info + " !"):
            xml = (f"<msg><appmsg><type>{app_type}</type><appattach><totallen>{total}</totallen>"
                   f"<emoticonmd5>{md5}</emoticonmd5><cdnthumbwidth> 200 </cdnthumbwidth>"
                   f"<cdnthumbheight>100</cdnthumbheight><emojiinfo>{variant}</emojiinfo></appattach></appmsg></msg>")
            events.append((49, xml))
    events.append((49, "<msg><appmsg><type>8</type></appmsg></msg>"))
    events.append((49, "<msg><other/></msg>"))
    events.append((49, f"<msg><appmsg><type>8</type><appattach><emoticonmd5>{md5}</emoticonmd5><emojiinfo>中文</emojiinfo></appattach></appmsg></msg>"))
    return events


def plain(value):
    if isinstance(value, tuple):
        return [plain(v) for v in value]
    if isinstance(value, list):
        return [plain(v) for v in value]
    if isinstance(value, dict):
        return {str(k): plain(v) for k, v in value.items()}
    if isinstance(value, datetime):
        return value.isoformat()
    return value


def run(fn, *args):
    try:
        return {"out": plain(fn(*args))}
    except Exception as exc:  # noqa: BLE001
        kind = getattr(exc, "kind", None)
        return {"err": type(exc).__name__ + (":" + str(kind) if kind else "")}


def main():
    cases = []

    def add(name, fn, *args):
        result = run(fn, *args)
        result.update({"fn": name, "args": plain(list(args))})
        cases.append(result)

    text_fns = {
        "explicit_agent_reach_intent": reach.explicit_agent_reach_intent,
        "external_feedback_agent_reach_intent": reach.external_feedback_agent_reach_intent,
        "is_agent_reach_marker": reach.is_agent_reach_marker,
        "vision_agent_reach_context": reach.vision_agent_reach_context,
        "split_agent_reach_reply": reach.split_agent_reach_reply,
        "is_runtime_identity_query": core.is_runtime_identity_query,
        "owner_explicit_task_request": core.owner_explicit_task_request,
        "split_formal_reply": core.split_formal_reply,
        "_normalize_outgoing_bot_text": core._normalize_outgoing_bot_text,
        "_collapse_outgoing_blank_lines": core._collapse_outgoing_blank_lines,
        "_quoted_bot_current_text": core._quoted_bot_current_text,
        "_quoted_bot_reaction_only": core._quoted_bot_reaction_only,
        "is_image_gen_marker": imagegen.is_image_gen_marker,
        "is_internal_image_gen_marker_like": imagegen.is_internal_image_gen_marker_like,
        "image_gen_aspect_ratio": imagegen.image_gen_aspect_ratio,
        "image_gen_explicit_prompt": imagegen.image_gen_explicit_prompt,
        "image_gen_prompt": imagegen.image_gen_prompt,
        "image_edit_prompt": imagegen.image_edit_prompt,
        "image_edit_intent": imagegen.image_edit_intent,
        "_image_edit_correction_intent": imagegen._image_edit_correction_intent,
        "image_edit_followup_intent": imagegen.image_edit_followup_intent,
        "image_edit_needs_recent_context": imagegen.image_edit_needs_recent_context,
        "_group_history_semantic_candidate": history_summary._group_history_semantic_candidate,
        "_group_history_unread_count": history_summary._group_history_unread_count,
        "_group_history_absence_request": history_summary._group_history_absence_request,
        "_history_intent_shadow_candidate": history_summary._history_intent_shadow_candidate,
        "_group_history_sanitize_message": history_summary._group_history_sanitize_message,
        "_normalize_wechat_history_summary": history_summary._normalize_wechat_history_summary,
        "owner_group_history_request": history_summary.owner_group_history_request,
        "_wechat_human_feel_turn_block": human_style._wechat_human_feel_turn_block,
        "_v317_is_sensitive_text": chat_memory._v317_is_sensitive_text,
        "_v317_fact_candidate": chat_memory._v317_fact_candidate,
        "_v340_group_memory_candidate": chat_memory._v340_group_memory_candidate,
        "_v317_sender_wxid": chat_memory._v317_sender_wxid,
        "_v317_clean_text": core._v317_clean_text,
        "is_owner_task_request": llm_client.is_owner_task_request,
        "pt.recall_terms": private_thread.recall_terms,
        "pt.validate_summary": private_thread.validate_summary,
        "md.validate_summary": memory_docs.validate_summary,
        "md._strip_fence": memory_docs._strip_fence,
        "oj.is_stop_command": owner_jobs.is_stop_command,
    }
    corpus = TEXTS + [t for t in smoke_strings() if t not in TEXTS]
    from chatwarden import worker_text as wt
    text_fns.update({
        "wt._wants_next_image": wt._wants_next_image,
        "wt._v3168_explicit_deictic_image_question": wt._v3168_explicit_deictic_image_question,
        "wt._v3192_sticker_make_target": wt._v3192_sticker_make_target,
        "wt._v3172_profile_request": wt._v3172_profile_request,
        "wt._v3109_personality_command_arg": lambda t: wt._v3109_personality_command_arg(t, "小助手"),
        "wt._adjacent_media_reference_intent": wt._adjacent_media_reference_intent,
        "wt._v3211_burst_image_ask": wt._v3211_burst_image_ask,
        "wt._v3100_newcomers_from_system_text": wt._v3100_newcomers_from_system_text,
        "wt._TEXT_TO_IMAGE_CREATE_INTENT": lambda t: bool(wt._TEXT_TO_IMAGE_CREATE_INTENT.search(t)),
    })
    corpus_extra = [
        '"张三"邀请"李四"、"王五"加入了群聊', '你邀请"小明"加入了群聊', '"张三"邀请你加入了群聊，群聊参与人还有：李四',
        '[系统]"小红"通过扫描"张三"分享的二维码加入群聊', '"阿强"加入了群聊', '"阿强"已加入群聊', '"A"邀请"B"、"B"、"你"加入群聊',
        '"x"邀请你和"y"加入了群聊', "/人格", "/人格 温柔一点", "@小助手 /人格 傲娇", "@小助手/人格", "@小助手 /人格",
        "记住我喜欢猫", "@小助手 记住：我是老师", "请更新我的画像", "重新认识一下我！", "记住我们周五见",
        "这图是什么", "看看这个图", "这图书怎么样", "@bot 看看这张", "这件衣服怎么样", "你看不到吗？", "评价一下",
        "真的假的", "怎么说呢？", "这个是什么意思啊", "接下来我会发一张截图", "我给你发张图", "帮我识图",
        "把这段话做成表情包", "生成一组贴纸", "来张壁纸",
    ]
    corpus = corpus + [t for t in corpus_extra if t not in corpus]
    for name, fn in text_fns.items():
        for text in corpus:
            add(name, fn, text)
    for text in corpus:
        add("image_gen_explicit_prompt/bot", imagegen.image_gen_explicit_prompt, text, "小助手", "机器人")
        add("_v317_sender_wxid/db", chat_memory._v317_sender_wxid, "dbwxid:" + text)
        add("split_formal_reply/200", core.split_formal_reply, text, 200)
        add("split_agent_reach_reply/300", reach.split_agent_reach_reply, text, 300)
    for a, b in PAIRS:
        add("_normalize_wechat_chat_reply", core._normalize_wechat_chat_reply, a, b)
        add("image_edit_contextual_prompt", imagegen.image_edit_contextual_prompt, a, b)
        add("image_gen_routed_prompt", imagegen.image_gen_routed_prompt, a, b)
    def parse_at(text, now):
        return history_summary.parse_group_history_summary_request(text, datetime.fromisoformat(now))

    for now in NOWS:
        for text in corpus:
            add("parse_group_history_summary_request", parse_at, text, now)
    for value in ["2026-12-02 10:00", "2026-12-02T10:00:00", "2026-12-02 10:00:00+00:00", "bad", "", "2026-13-01 00:00"]:
        add("_group_history_parse_classifier_datetime", history_summary._group_history_parse_classifier_datetime, value)
    for value in list(range(0, 70)) + [10000, 21474836529, 4294967345, 8589934641]:
        add("format_msg_type", msgfmt.format_msg_type, value)
        add("split_type", msgfmt.split_type, value)
    for seconds in [3600 * 3, 3600 * 5.5, 3600 * 2.5, 86400, 86400 * 1.9, 86400 * 2, 86400 * 9.99, 3600 * 0.4]:
        add("pt._gap_text", private_thread._gap_text, seconds)
    for doc in MEMBER_DOCS:
        add("md.parse_doc/member", memory_docs.parse_doc, doc, list(memory_docs.MEMBER_SECTIONS))
        for n in (1, 2, 3):
            add("md.validate_member_output", memory_docs.validate_member_output, doc, {"G1": "测试群A", "G2": "测试群B"}, n)
    for doc in STORED_MEMBER_DOCS:
        add("md.render_member_for_chat", memory_docs.render_member_for_chat, doc, "测试群A")
        add("md.render_member_for_owner", memory_docs.render_member_for_owner, doc)
        add("md._to_prompt_tags", memory_docs._to_prompt_tags, doc, {"测试群A": "G1"})
        add("md.fallback_summary", memory_docs.fallback_summary, doc, "测试群A")
    for doc in GROUP_DOCS:
        add("md.parse_doc/group", memory_docs.parse_doc, doc, list(memory_docs.GROUP_SECTIONS))
        add("md.validate_group_output", memory_docs.validate_group_output, doc)
        add("md.render_group", memory_docs.render_group, doc)
    for n, limit in [(5, 10), (10, 10), (11, 10), (400, 150), (151, 150), (1000, 7)]:
        add("md._sample", memory_docs._sample, [str(i) for i in range(n)], limit)
    for size in [0, 1, 1023, 1024, 1536, 1048575, 1048576, 20 * 1024 * 1024]:
        add("oj._human_size", owner_jobs._human_size, size)
    for task in TASKS:
        add("oj._failure_text", owner_jobs._failure_text, "owner-" + "0" * 26 + "abcdef", task)

    # Byte-level image helpers; blobs travel as hex.
    from chatwarden.image_pipeline import ImagePipeline
    pipe = ImagePipeline.__new__(ImagePipeline)
    for blob in image_blobs():
        add("img._format", lambda h: pipe._format(bytes.fromhex(h)), blob.hex())
        add("img._vision_dimensions", lambda h: pipe._vision_dimensions(bytes.fromhex(h)), blob.hex())
        add("img._wxgf_partition", lambda h: pipe._wxgf_partition(bytes.fromhex(h)).hex(), blob.hex())
    for thresholds in [("160", "12000"), ("10", "1")]:
        os.environ["CW_V396_THUMB_MIN_LONG_EDGE"], os.environ["CW_V396_THUMB_MIN_PIXELS"] = thresholds
        for blob in image_blobs():
            add("img._vision_bytes_are_tiny/" + "/".join(thresholds),
                lambda h: pipe._vision_bytes_are_tiny(bytes.fromhex(h)), blob.hex())
    os.environ.pop("CW_V396_THUMB_MIN_LONG_EDGE")
    os.environ.pop("CW_V396_THUMB_MIN_PIXELS")

    from chatwarden.emoticon_pipeline import EmoticonPipeline
    for local_type, raw in emoticon_events():
        add("emo._parse_meta", lambda t, r: EmoticonPipeline._parse_meta({"local_type": t, "raw_content": r}),
            local_type, raw)
    emo = EmoticonPipeline.__new__(EmoticonPipeline)
    emo.allowed_suffixes = ("qq.com", "qpic.cn", "weixin.qq.com", "wechat.com")
    for url in EMOTICON_URLS:
        add("emo._host_allowed", emo._host_allowed, url)
    import base64 as b64
    for text in ["", "YQ", "YWI", "YWJj", "Y", "YW Jj!!", "YWJjZA", "YWJj====ZGVm", "YQ==YQ==", "中文", "aGVsbG8gd29ybGQ"]:
        add("emo.b64loose", lambda s: b64.b64decode(s + "===", validate=False).hex(), text)

    out = ROOT / "bot" / "go" / "internal" / "cw" / "testdata" / "golden_pure.json.gz"
    out.parent.mkdir(parents=True, exist_ok=True)
    lines = [json.dumps(case, ensure_ascii=False, separators=(",", ":")) for case in cases]
    data = ("[\n" + ",\n".join(lines) + "\n]\n").encode("utf-8")
    # mtime=0 keeps the archive byte-identical across regenerations.
    out.write_bytes(gzip.compress(data, compresslevel=9, mtime=0))
    print(f"wrote {len(cases)} cases to {out.relative_to(ROOT)}")


if __name__ == "__main__":
    main()
