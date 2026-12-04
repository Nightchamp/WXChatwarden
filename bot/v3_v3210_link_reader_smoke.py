#!/usr/bin/env python3
"""v3.210 link reader: with CW_LLM_REFERENCE_URLS=1 the bot names current-message
links in ``urls``; no cloud or sends."""
import json
import os
import re
import tempfile
import urllib.error
from pathlib import Path

os.environ['CW_DECISION_SHADOW'] = '0'
os.environ['CW_LLM_REFERENCE_URLS'] = '1'

from chatwarden import core, llm_client, reach


GROUPS = {
    'version': 1,
    'groups': [
        {'name': 'A群', 'enabled': True, 'session_key': 'wechat:group:a',
         'chat_username': '111@chatroom', 'personality': '人格A', 'member_labels': {}},
    ],
}
SNAPSHOT = {
    'context': '[uid:00000001 | not-owner | 小明] 看这个仓库 https://code.example.com/old/history-link',
    'style_bot_texts': [],
    'current_sender': 'uid:00000001 | not-owner | 小明',
    'memory_context': '',
    'history_context': '',
    'history_route': 'none',
}
# The request check a link-reading gateway applies to each url.
GATEWAY_URL_RE = re.compile(r"https?://[^\s\x00-\x1f\x7f]{1,2040}")


def sent_payload(call):
    """The exact JSON body _execute would POST; the transport is stubbed to fail."""
    captured = {}

    class Opener:
        def open(self, request, timeout=None):
            captured['body'] = json.loads(request.data.decode('utf-8'))
            raise urllib.error.URLError('offline smoke')

    saved = (llm_client._read_key, llm_client.urllib.request.build_opener)
    llm_client._read_key = lambda *a, **k: 'k' * 40
    llm_client.urllib.request.build_opener = lambda *a, **k: Opener()
    try:
        try:
            call()
        except llm_client.LLMExecutionError:
            pass
    finally:
        llm_client._read_key, llm_client.urllib.request.build_opener = saved
    return captured['body']


def extraction():
    urls = llm_client.reference_urls
    quote = '介绍一下这个\n  ↳ 回复 Owner: https://code.example.com/demo-user/demo-assistant-G'
    assert urls(quote) == ['https://code.example.com/demo-user/demo-assistant-G']
    text = '看看https://example.com/a?b=1&c=2。还有（https://x.example/y）和 https://example.com/a?b=1&c=2'
    assert urls(text) == ['https://example.com/a?b=1&c=2', 'https://x.example/y'], urls(text)
    assert urls('三个 https://a.example/1 https://b.example/2 https://c.example/3') == [
        'https://a.example/1', 'https://b.example/2']
    assert urls('[链接]\n标题：x\nURL：https://mp.example.org/s/abc_DEF-1\n摘要：..') == [
        'https://mp.example.org/s/abc_DEF-1']
    assert urls('见 https://a.example/c. 和 "https://d.example/f"') == ['https://a.example/c', 'https://d.example/f']
    assert urls('HTTPS://UPPER.EXAMPLE http://localhost:8080 没有链接 code.example.com/x/y') == []
    assert urls('') == [] and urls(None) == []
    assert urls('https://a.example/' + 'x' * 2100) == []
    for sample in (quote, text, '中文路径 https://wiki.example.org/wiki/微信 结束'):
        found = urls(sample)
        assert found and len(found) <= 2 and len(set(found)) == len(found)
        assert all(GATEWAY_URL_RE.fullmatch(u) and len(u) <= 2000 for u in found), found
    saved = llm_client.REFERENCE_URLS
    llm_client.REFERENCE_URLS = False
    try:
        assert urls(text) == []
        assert llm_client.links_log_field({'links': '1/1'}) == ''
    finally:
        llm_client.REFERENCE_URLS = saved
    assert llm_client.links_log_field({'links': '1/1'}) == ' links=1/1'
    assert llm_client.links_log_field({}) == ' links=-'


def payloads():
    group = {'name': 'A群', 'chat_username': '111@chatroom'}
    body = sent_payload(lambda: llm_client.execute_formal(group, 'p', urls=['https://a.example/x']))
    assert body['urls'] == ['https://a.example/x'] and body['task_kind'] == 'formal'
    body = sent_payload(lambda: llm_client.execute_formal(group, 'p'))
    assert 'urls' not in body
    body = sent_payload(lambda: llm_client.execute_formal(group, 'p', urls=[]))
    assert 'urls' not in body
    private = {'name': 'private:wxid_demo_alice', 'chat_username': 'wxid_demo_alice'}
    body = sent_payload(lambda: llm_client.execute_private(private, 'p', urls=['https://b.example']))
    assert body['urls'] == ['https://b.example'] and body['task_kind'] == 'private'
    body = sent_payload(lambda: llm_client.execute_research('p', urls=['https://c.example/1']))
    assert body['urls'] == ['https://c.example/1'] and body['task_kind'] == 'research'
    body = sent_payload(lambda: llm_client.execute_auxiliary('classifier', 'https://a.example'))
    assert 'urls' not in body


def formal_route():
    """call_formal_reply sends only the current message's links, not history links."""
    calls = []

    def fake_formal(group_cfg, prompt, *, explicit=True, urls=()):
        calls.append(list(urls))
        return {'request_id': 'bot-x', 'session_turn': 1, 'text': '好的', 'links': '1/1'}

    group = next(g for g in core.load_groups_config() if g['name'] == 'A群')
    saved = llm_client.execute_formal
    llm_client.execute_formal = fake_formal
    try:
        question = '介绍一下这个\n  ↳ 回复 Owner: https://code.example.com/a/b'
        reply = core.call_formal_reply(group, question, 'wxid_demo_alice', {},
                                       raw_question=question, context_snapshot=SNAPSHOT)
        assert reply and calls[-1] == ['https://code.example.com/a/b'], calls
        core.call_formal_reply(group, '今天吃什么', 'wxid_demo_alice', {},
                               raw_question='今天吃什么', context_snapshot=SNAPSHOT)
        assert calls[-1] == [], calls
    finally:
        llm_client.execute_formal = saved


def research_route():
    seen = []

    def fake_research(prompt, urls=()):
        seen.append(list(urls))
        return {'request_id': 'bot-r', 'text': '结论', 'links': '1/1'}

    group = next(g for g in core.load_groups_config() if g['name'] == 'A群')
    saved = core.llm_client.execute_research
    core.llm_client.execute_research = fake_research
    try:
        out = reach.call_agent_reach(group, '深度调查 https://example.org/report 的口碑',
                                     'wxid_demo_alice', {}, context_snapshot=SNAPSHOT)
        assert out == '结论' and seen[-1] == ['https://example.org/report'], seen
    finally:
        core.llm_client.execute_research = saved


def main():
    original = (core.GROUPS_FILE, core.log)
    core.log = lambda *args, **kwargs: None
    with tempfile.TemporaryDirectory() as tmp:
        path = Path(tmp) / 'groups.json'
        path.write_text(json.dumps(GROUPS, ensure_ascii=False), encoding='utf-8')
        os.chmod(path, 0o644)
        core.GROUPS_FILE = path
        core._V3170_SETTINGS_CACHE['mtime'] = None
        core._V3170_SETTINGS_CACHE['raw'] = None
        try:
            extraction()
            payloads()
            formal_route()
            research_route()
        finally:
            core.GROUPS_FILE, core.log = original
            core._V3170_SETTINGS_CACHE['mtime'] = None
            core._V3170_SETTINGS_CACHE['raw'] = None
    print('V3210_LINK_READER=PASS')


if __name__ == '__main__':
    main()
