#!/bin/sh
# Runtime parity: replay one scripted transcript through the Python bot and
# through a second bot command (the Go port), then compare what each sent
# and what each logged. No network; needs write access to
# /etc/chatwarden/secrets and /var/lib/chatwarden (run in the container).
#
#   CW_TEST_BOT_BIN=/path/to/chatwarden-bot sh tests/e2e_parity.sh
set -e
cd "$(dirname "$0")/.."
: "${CW_TEST_BOT_BIN:?set CW_TEST_BOT_BIN to the bot binary under test}"
WORK=$(mktemp -d)
PIDS=
trap 'kill $PIDS 2>/dev/null || :; wait $PIDS 2>/dev/null || :' EXIT
mkdir -p /etc/chatwarden/secrets /var/lib/chatwarden
python3 -c "import secrets; print(secrets.token_urlsafe(32), end='')" > /etc/chatwarden/secrets/gateway.key
python3 tools/fake_llm.py > "$WORK/fake.log" 2>&1 &
PIDS=$!
if [ -n "${CW_TEST_GATEWAY_BIN:-}" ]; then
  set -- "$CW_TEST_GATEWAY_BIN"
else
  set -- python3 gateway/server.py
fi
CW_LLM_BASE_URL=http://127.0.0.1:8650/v1 CW_LLM_API_KEY=demo CW_LLM_MODEL=fake \
  "$@" > "$WORK/gateway.log" 2>&1 &
PIDS="$PIDS $!"
sleep 1

G=20000000001@chatroom
NEW=20000000002@chatroom
say() { python3 tools/replay_jsonl.py say "$STORE/db" "$@" > /dev/null; }
raw() { printf '%s
' "$1" | python3 tools/replay_jsonl.py append "$STORE/db" - > /dev/null; }

# Wait until the bot log has been quiet for two seconds (at most 30s).
settle() {
  last=-1; quiet=0; i=0
  while [ $i -lt 60 ]; do
    size=$(wc -c < "$1/bot.log")
    if [ "$size" = "$last" ]; then quiet=$((quiet+1)); else quiet=0; last=$size; fi
    [ $quiet -ge 4 ] && return 0
    i=$((i+1)); sleep 0.5
  done
}

run_one() {
  label=$1; shift
  STORE=$WORK/$label
  mkdir -p "$STORE"
  rm -rf /var/lib/chatwarden/*
  cp examples/groups.example.json /var/lib/chatwarden/groups.json
  python3 tools/replay_jsonl.py init "$STORE/db" --self wxid_demo_bot --self-name 小卫 > /dev/null
  # Register every contact up front: the replay tool commits message.db
  # before contact.db, so a sender first seen mid-run would race the
  # reader's name refresh and make the display name timing-dependent.
  python3 - "$STORE/db" <<'PY'
import sys
sys.path.insert(0, "tools")
from replay_jsonl import Store
store = Store(sys.argv[1])
for wxid, name in [("wxid_demo_alice", "Alice"), ("wxid_demo_bob", "Bob"),
                   ("wxid_demo_carol", "Carol"), ("wxid_demo_dave", "Dave"),
                   ("wxid_demo_owner", "主人")]:
    store.contact_id(wxid, name)
store.close()
PY
  say --chat $G --chat-name 演示群 --sender wxid_demo_alice --sender-name Alice "今天天气不错"
  say --chat wxid_demo_owner --sender wxid_demo_owner --sender-name 主人 "早"
  # Append mode, so the step markers written below are not overwritten.
  : > "$STORE/bot.log"
  # CW_BOT_WXID is empty as in .env.example: the bot falls back to the
  # store's account id.
  CW_PLAIN_DB_DIR="$STORE/db" CW_ACCOUNT_ID=wxid_demo_bot CW_BOT_WXID= \
  CW_OWNER_WXID=wxid_demo_owner CW_SINK=jsonl CW_SINK_JSONL="$STORE/outbox.jsonl" \
  CW_DECISION_SHADOW=0 CW_MEMORY_DOCS_SCHEDULER=0 \
    "$@" >> "$STORE/bot.log" 2>&1 &
  pid=$!
  i=0
  until grep -q 'all groups ready' "$STORE/bot.log" 2>/dev/null; do
    i=$((i+1)); [ $i -gt 60 ] && break; sleep 0.5
  done
  settle "$STORE"
  step() { echo "=== step $1" >> "$STORE/bot.log"; }
  step nickname;  say --chat $G --sender wxid_demo_bob --sender-name Bob "@小卫 你好，介绍一下你自己"; settle "$STORE"
  step followup;  say --chat $G --sender wxid_demo_bob --sender-name Bob "那你平时都做什么"; settle "$STORE"
  step chatter;   say --chat $G --sender wxid_demo_alice --sender-name Alice "我们晚上吃什么"; settle "$STORE"
  step private;   say --chat wxid_demo_carol --sender wxid_demo_carol --sender-name Carol "你好，在吗"; settle "$STORE"
  step owner;     say --chat wxid_demo_owner --sender wxid_demo_owner --sender-name 主人 "/设置"; settle "$STORE"
  step newgroup;  say --chat $NEW --chat-name 新群 --sender wxid_demo_dave --sender-name Dave "@小卫 这是新群"; settle "$STORE"
  step command;   say --chat $G --sender wxid_demo_owner --sender-name 主人 "@小卫 /人格"; settle "$STORE"
  step quote;     raw '{"chat":"'$G'","sender":"wxid_demo_alice","sender_name":"Alice","type":49,"text":"<?xml version=\"1.0\"?><msg><appmsg appid=\"\" sdkver=\"0\"><title>@小卫 这句话什么意思</title><type>57</type><refermsg><type>1</type><svrid>1234567890123</svrid><fromusr>'$G'</fromusr><chatusr>wxid_demo_bob</chatusr><displayname>Bob</displayname><content>那你平时都做什么</content></refermsg></appmsg></msg>"}'; settle "$STORE"
  step link;      raw '{"chat":"'$G'","sender":"wxid_demo_bob","sender_name":"Bob","type":49,"text":"<?xml version=\"1.0\"?><msg><appmsg appid=\"\" sdkver=\"0\"><title>示例文章标题</title><des>一段示例摘要</des><type>5</type><url>https://example.com/a</url></appmsg></msg>"}'; settle "$STORE"
  step newcomer;  raw '{"chat":"'$G'","sender":"'$G'","type":10000,"text":"\"Alice\"邀请\"Erin\"加入了群聊"}'; settle "$STORE"
  step image;     raw '{"chat":"'$G'","sender":"wxid_demo_bob","sender_name":"Bob","type":3,"text":"<?xml version=\"1.0\"?><msg><img aeskey=\"\" md5=\"0123456789abcdef0123456789abcdef\" length=\"1024\" cdnthumblength=\"0\"/></msg>"}'; settle "$STORE"
  step askimage;  say --chat $G --sender wxid_demo_bob --sender-name Bob "@小卫 这张图里是什么"; settle "$STORE"
  step voice;     raw '{"chat":"wxid_demo_carol","sender":"wxid_demo_carol","sender_name":"Carol","type":34,"text":"<msg><voicemsg endflag=\"1\" length=\"2048\" voicelength=\"2000\" clientmsgid=\"demo\" fromusername=\"wxid_demo_carol\"/></msg>"}'; settle "$STORE"
  step done
  kill $pid 2>/dev/null || :
  wait $pid 2>/dev/null || :
  cp /var/lib/chatwarden/groups.json "$STORE/groups.after.json"
}

run_one python python3 bot/bot.py
run_one go "$CW_TEST_BOT_BIN"
if [ -n "${CW_PARITY_SHOW:-}" ]; then
  for label in python go; do
    echo "--- $label step $CW_PARITY_SHOW"
    sed -n "/^=== step $CW_PARITY_SHOW\$/,/^=== step /p" "$WORK/$label/bot.log"
  done
fi
python3 tests/e2e_parity_compare.py "$WORK/python" "$WORK/go"
