#!/usr/bin/env python3
"""v3.211 same-sender image burst; offline, no cloud or sends.

Shape: a member posts an image, adds two comments, then "@bot 怎么说"
without quoting. The old adjacency was cleared by the first comment, so the
bot answered without the image. v3.211 keeps only the image's local_id for
the sender's next explicit @ and re-decodes it from the store.
"""
import time

from chatwarden import core
from chatwarden.worker import GroupWorker, _v3211_burst_image_ask

ENV = "CW_V3211_BURST_IMAGE_MAX_AGE"
SENDER = "wxid_demo_alice"
OTHER = "wxid_demo_bob"
BOT = "wxid_demo_bot"
BOT_NAME = "DemoBot"


class _DB:
    def __init__(self, events):
        self.events = events
        self.calls = []

    def event_by_local_id(self, group_cfg, local_id):
        self.calls.append(local_id)
        return dict(self.events[local_id])


class _Pipeline:
    def __init__(self, events, fail=False):
        self.db = _DB(events)
        self.decoded = []
        self.fail = fail

    def decode_event(self, event, require_vision_quality=False):
        if self.fail:
            raise RuntimeError("resource missing")
        self.decoded.append(event["local_id"])
        return f"/tmp/demo-{event['local_id']}.jpg"

    def cleanup(self, path):
        pass


def _image(local_id, sender=SENDER):
    return {
        "local_id": local_id, "sender_username": sender,
        "sender_display": sender, "local_type": 3, "msg_type": "图片",
        "text": "[图片]", "raw_content": "<msg><img/></msg>",
    }


def _text(local_id, text, sender=SENDER):
    return {
        "local_id": local_id, "sender_username": sender,
        "sender_display": sender, "local_type": 1, "msg_type": "文本",
        "text": text, "raw_content": text,
        "bot_display_name": BOT_NAME,
    }


def _sticker(local_id, sender=SENDER):
    event = _text(local_id, "[表情]", sender)
    event["local_type"] = 47
    return event


def _quote(local_id, text):
    event = _text(local_id, text)
    event["local_type"] = (57 << 32) | 49
    event["raw_content"] = (
        "<msg><appmsg>"
        f"<title>{text}</title>"
        "<refermsg><type>1</type><svrid>9</svrid>"
        f"<fromusr>{OTHER}</fromusr><chatusr>{OTHER}</chatusr>"
        "<displayname>Bob</displayname><content>hello</content>"
        "</refermsg></appmsg></msg>"
    )
    return event


def _worker(events, explicit_ids, fail=False):
    worker = object.__new__(GroupWorker)
    worker.chat_name = "demo-group"
    worker.bot_wxid = BOT
    worker.group_cfg = {"chat_username": "demo@chatroom"}
    worker.image_pipeline = _Pipeline(events, fail=fail)
    worker.pending_image_edit = {}
    worker.pending = {}
    worker.recent = {}
    worker.recent_text = {}
    worker.recent_app = {}
    worker.answers = []
    worker.image_max_age = 120.0
    worker.adjacent_quote_max_age = 15.0
    worker.pending_wait = 8.0
    worker.profiles = {}

    worker._v313_true_mention = lambda event: event["local_id"] in explicit_ids
    worker._v37_quote_metadata = lambda event: (None, None)
    worker._cleanup_image_ref = lambda ref: None
    worker._v396_previous_vision_image_ref = lambda event: None
    worker._v3118_match_adjacent_history_request = lambda event: False
    worker._match_adjacent_app_context = lambda event: None
    worker._match_adjacent_quoted_image = lambda event: None
    worker._consume_queued_forward_image = lambda event: None
    worker._v3109_handle_personality_command = lambda *a, **k: False
    worker._v3172_handle_profile_request = lambda *a, **k: False
    worker._followup_state = lambda sender: None
    worker._v39_note_ordinary_human = lambda event: None
    worker._v3144_note_sender_activity = lambda sender: None
    worker._v3144_submit_followup_gate = lambda event: None
    worker._followup_prune = lambda now: None
    worker._v396_prune_last_vision = lambda now: None
    worker._send_fixed = lambda *a, **k: None

    def answer(event, image_ref=None):
        worker.answers.append((
            event["local_id"],
            image_ref.local_id if image_ref else None,
            dict(event.get("_v3211_burst_image") or {}),
        ))
    worker._answer = answer
    return worker


def _feed(worker, event):
    """Mirror GroupWorker._handle for the parts v3.211 depends on."""
    worker._v3211_note_message(event)
    if event["local_type"] == 3:
        worker._v3211_note_image(event)
        return
    if event["local_type"] == 47:
        return
    worker._handle_text(event)


def main():
    logs = []
    original_log = core.log
    core.log = lambda *a, **k: logs.append(" ".join(str(x) for x in a))
    try:
        for value in ("", "？", "怎么说", "你怎么看", "你觉得呢", "分析一下",
                      "帮我分析分析", "这个怎么说", "评价一下", "真的假的",
                      "靠谱吗", "啥意思", "看看", "怎么样"):
            assert _v3211_burst_image_ask(value), value
        for value in ("你是什么模型", "今天天气怎么样啊我要出门", "帮我写个脚本",
                      "一碗排骨萝卜汤热量多少", "你还记得我吗", "继续说刚才那个"):
            assert not _v3211_burst_image_ask(value), value
        print("V3211_VAGUE_ASK_GATE=PASS")

        # Image, two own comments, then @bot 怎么说.
        events = {10: _image(10)}
        worker = _worker(events, {13, 14})
        for event in (_image(10), _text(11, "这件外套刚到"),
                      _text(12, "颜色比图里深一点"),
                      _text(13, f"@{BOT_NAME} 怎么说")):
            _feed(worker, event)
        assert worker.answers and worker.answers[-1][:2] == (13, 10), worker.answers
        assert worker.answers[-1][2] == {"age": 0, "own_texts": 2, "bare": False}
        assert worker.image_pipeline.db.calls == [10]
        assert any("[v3.211-burst-image]" in line and "image=yes" in line
                   for line in logs), logs
        print("V3211_COMMENTED_IMAGE_ATTACHED=PASS")

        # The image is used once: a second @ does not revive it.
        _feed(worker, _text(14, f"@{BOT_NAME} 那你觉得呢"))
        assert worker.answers[-1][:2] == (14, None), worker.answers
        print("V3211_SINGLE_USE=PASS")

        # Bare @ right after the image (old gate dropped it) attaches it.
        worker = _worker({20: _image(20)}, {21})
        _feed(worker, _image(20))
        _feed(worker, _text(21, f"@{BOT_NAME}"))
        assert worker.answers[-1][:2] == (21, 20), worker.answers
        assert worker.answers[-1][2]["bare"] is True
        print("V3211_BARE_MENTION=PASS")

        # Unrelated concrete question stays text, and consumes the chance.
        logs.clear()
        worker = _worker({30: _image(30)}, {32, 33})
        for event in (_image(30), _text(31, "随手拍的"),
                      _text(32, f"@{BOT_NAME} 你是什么模型"),
                      _text(33, f"@{BOT_NAME} 怎么说")):
            _feed(worker, event)
        assert [a[:2] for a in worker.answers] == [(32, None), (33, None)], worker.answers
        assert any("reason=not-vague-ask" in line for line in logs), logs
        print("V3211_UNRELATED_QUESTION_TEXT=PASS")

        # Too many own comments.
        worker = _worker({40: _image(40)}, {45})
        _feed(worker, _image(40))
        for local_id in (41, 42, 43, 44):
            _feed(worker, _text(local_id, f"补充{local_id}"))
        _feed(worker, _text(45, f"@{BOT_NAME} 怎么说"))
        assert worker.answers[-1][:2] == (45, None), worker.answers
        # Exactly three own comments is still fine.
        worker = _worker({40: _image(40)}, {44})
        _feed(worker, _image(40))
        for local_id in (41, 42, 43):
            _feed(worker, _text(local_id, f"补充{local_id}"))
        _feed(worker, _text(44, f"@{BOT_NAME} 怎么说"))
        assert worker.answers[-1][:2] == (44, 40), worker.answers
        print("V3211_OWN_TEXT_LIMIT=PASS")

        # Others chatting in between: two is fine, three is not.
        worker = _worker({50: _image(50)}, {53})
        _feed(worker, _image(50))
        _feed(worker, _text(51, "哈哈", sender=OTHER))
        _feed(worker, _text(52, "确实", sender=OTHER))
        _feed(worker, _text(53, f"@{BOT_NAME} 怎么说"))
        assert worker.answers[-1][:2] == (53, 50), worker.answers
        worker = _worker({50: _image(50)}, {54})
        _feed(worker, _image(50))
        for local_id in (51, 52, 53):
            _feed(worker, _text(local_id, "哈哈", sender=OTHER))
        _feed(worker, _text(54, f"@{BOT_NAME} 怎么说"))
        assert worker.answers[-1][:2] == (54, None), worker.answers
        print("V3211_OTHERS_LIMIT=PASS")

        # Own sticker in between breaks the burst; a newer image replaces it.
        worker = _worker({60: _image(60)}, {62})
        _feed(worker, _image(60))
        _feed(worker, _sticker(61))
        _feed(worker, _text(62, f"@{BOT_NAME} 怎么说"))
        assert worker.answers[-1][:2] == (62, None), worker.answers
        worker = _worker({60: _image(60), 61: _image(61)}, {63})
        _feed(worker, _image(60))
        _feed(worker, _image(61))
        _feed(worker, _text(62, "这张更清楚"))
        _feed(worker, _text(63, f"@{BOT_NAME} 怎么说"))
        assert worker.answers[-1][:2] == (63, 61), worker.answers
        print("V3211_MEDIA_BOUNDARY=PASS")

        # Expiry (age and prune).
        worker = _worker({70: _image(70)}, {72})
        _feed(worker, _image(70))
        worker._v3211_burst[SENDER]["created"] -= 181
        _feed(worker, _text(71, "刚看到"))
        _feed(worker, _text(72, f"@{BOT_NAME} 怎么说"))
        assert worker.answers[-1][:2] == (72, None), worker.answers
        worker = _worker({70: _image(70)}, set())
        _feed(worker, _image(70))
        worker._v3211_burst[SENDER]["created"] -= 181
        worker._expire()
        assert worker._v3211_burst == {}, worker._v3211_burst
        print("V3211_EXPIRY=PASS")

        # Max age 0 turns the feature off entirely.
        import os
        os.environ[ENV] = "0"
        try:
            worker = _worker({110: _image(110)}, {112})
            _feed(worker, _image(110))
            _feed(worker, _text(111, "看这个"))
            _feed(worker, _text(112, f"@{BOT_NAME} 怎么说"))
            assert worker.answers[-1][:2] == (112, None), worker.answers
        finally:
            os.environ.pop(ENV, None)
        print("V3211_DISABLED_BY_ZERO=PASS")

        # A quoting @ uses the quote path, never the burst image.
        logs.clear()
        worker = _worker({80: _image(80)}, {81})
        _feed(worker, _image(80))
        _feed(worker, _quote(81, f"@{BOT_NAME} 怎么说"))
        assert all(a[1] is None for a in worker.answers), worker.answers
        print("V3211_QUOTE_PRECEDENCE=PASS")

        # Decode failure falls back to text silently.
        logs.clear()
        worker = _worker({90: _image(90)}, {91}, fail=True)
        _feed(worker, _image(90))
        _feed(worker, _text(91, f"@{BOT_NAME} 怎么说"))
        assert worker.answers[-1][:2] == (91, None), worker.answers
        assert any("reason=decode-failed" in line for line in logs), logs
        print("V3211_DECODE_FAILURE_TEXT=PASS")

        # Other sender's image is never used.
        worker = _worker({100: _image(100, sender=OTHER)}, {101})
        _feed(worker, _image(100, sender=OTHER))
        _feed(worker, _text(101, f"@{BOT_NAME} 怎么说"))
        assert worker.answers[-1][:2] == (101, None), worker.answers
        print("V3211_SENDER_SCOPED=PASS")

        # Prompt note.
        worker = _worker({}, set())
        note = worker._v3211_burst_prompt_note(
            {"_v3211_burst_image": {"age": 46, "own_texts": 2, "bare": False}})
        assert "46 秒前" in note and "补充了 2 条" in note, note
        assert worker._v3211_burst_prompt_note({}) == ""
        print("V3211_PROMPT_NOTE=PASS")
    finally:
        core.log = original_log
    print("V3211_BURST_IMAGE_SMOKE=PASS")


if __name__ == "__main__":
    main()
