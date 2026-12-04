"""Record what the Python bot does for each scenario in testdata/scenarios.json.

Run from the repository root:

    python bot/go/tools/golden/gen_scenarios.py

Every scenario runs in a fresh Python process against a temp groups.json and
state database, with time frozen and the model gateway replaced by a scripted
fake HTTP server. The recorded replies, log lines, gateway requests, final
groups.json text and database rows go to testdata/golden_scenarios.json.gz;
TestScenarios replays the same scenarios against the Go port.
"""
import contextlib
import gzip
import io
import json
import os
import re
import sqlite3
import subprocess
import sys
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path

ROOT = Path(__file__).resolve().parents[4]
TESTDATA = ROOT / "bot" / "go" / "internal" / "cw" / "testdata"
FROZEN_TIME = 1796200000.0
MONO_START = 1000.0
OWNER = "wxid_demo_owner"
BOT = "wxid_demo_bot"
SCENARIO_IMAGEGEN_KEY = "/nonexistent/chatwarden-scenario/imagegen_gateway.key"
GATEWAY_KEY = "k" * 40


def scenario_env():
    env = dict(os.environ)
    env.update({
        "CW_OWNER_WXID": OWNER, "CW_BOT_WXID": BOT, "CW_DECISION_SHADOW": "0",
        "CW_MEMORY_DOCS_SCHEDULER": "0", "TZ": "CST-8", "PYTHONIOENCODING": "utf-8",
        "PYTHONHASHSEED": "0",
    })
    env.pop("CW_IGNORE_LIVE_OWNER_SETTINGS", None)
    return env


class FakeGateway:
    """Scripted stand-in for the model gateway (execute + admin endpoints)."""

    def __init__(self, scenario):
        self.llm = {k: list(v) for k, v in (scenario.get("llm") or {}).items()}
        admin = scenario.get("admin") or {}
        self.models = admin.get("models") or []
        self.policy = admin.get("policy") or {}
        self.set_model = list(admin.get("set_model") or [])
        self.requests = []
        gateway = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                return

            def _send(self, status, body):
                raw = json.dumps(body, ensure_ascii=False).encode("utf-8")
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def do_GET(self):
                gateway.requests.append({"method": "GET", "path": self.path, "body": None})
                if self.path.startswith("/v1/admin/models"):
                    self._send(200, {"ok": True, "items": gateway.models})
                elif self.path == "/v1/admin/model-policy":
                    self._send(200, {"ok": True, "models": gateway.policy})
                else:
                    self._send(404, {"error": {"kind": "not_found"}})

            def do_POST(self):
                length = int(self.headers.get("Content-Length") or 0)
                body = json.loads(self.rfile.read(length) or b"null")
                record = json.loads(json.dumps(body))
                if isinstance(record, dict) and "request_id" in record:
                    record["request_id"] = "<rid>"
                gateway.requests.append({"method": "POST", "path": self.path, "body": record})
                if self.path == "/v1/admin/model-policy":
                    entry = gateway.set_model.pop(0) if gateway.set_model else {"committed": True}
                    self._send(200, dict({"ok": True}, **entry))
                    return
                if self.path != "/v1/execute":
                    self._send(404, {"error": {"kind": "not_found"}})
                    return
                queue = gateway.llm.get(body.get("task_kind")) or []
                if not queue:
                    self._send(503, {"error": {"kind": "unavailable"}})
                    return
                entry = queue.pop(0)
                if "status" in entry:
                    self._send(entry["status"], {"error": {"kind": entry.get("kind", "upstream")}})
                    return
                reply = {
                    "ok": True, "request_id": body.get("request_id"), "task_kind": body.get("task_kind"),
                    "session_turn": entry.get("session_turn", 1), "text": entry.get("text", ""),
                }
                if "structured" in entry:
                    reply["structured"] = entry["structured"]
                reply.update(entry.get("extra") or {})
                self._send(200, reply)

        self.server = HTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    @property
    def base(self):
        return f"http://127.0.0.1:{self.server.server_address[1]}"


def dump_db(path):
    if not Path(path).exists():
        return {}
    conn = sqlite3.connect(path)
    try:
        tables = [r[0] for r in conn.execute(
            "SELECT name FROM sqlite_master WHERE type='table' ORDER BY name")]
        out = {}
        for table in tables:
            cur = conn.execute(f'SELECT * FROM "{table}" ORDER BY rowid')
            cols = [d[0] for d in cur.description]
            rows = []
            for row in cur.fetchall():
                rows.append({c: (v.hex() if isinstance(v, bytes) else v) for c, v in zip(cols, row)})
            out[table] = rows
        return out
    finally:
        conn.close()


class SyncThread:
    """threading.Thread stand-in that runs its target on start()."""

    def __init__(self, target=None, args=(), kwargs=None, name=None, daemon=None):
        self._target, self._args, self._kwargs = target, args, kwargs or {}

    def start(self):
        if self._target is not None:
            self._target(*self._args, **self._kwargs)


class FakeTimer:
    """threading.Timer stand-in: recorded, fired only by a "fire" step."""

    pending = []

    def __init__(self, interval, function, args=None, kwargs=None):
        self.function, self.args, self.kwargs = function, args or (), kwargs or {}
        self.cancelled = False
        self.daemon = True

    def start(self):
        FakeTimer.pending.append(self)

    def cancel(self):
        self.cancelled = True


_LOOP_TARGETS = {"_run", "_reach_run", "_v3144_followup_gate_run"}


class WorkerThread(SyncThread):
    """Runs one-shot job threads inline; never starts the worker loops."""

    def __init__(self, target=None, args=(), kwargs=None, name=None, daemon=None):
        super().__init__(target, args, kwargs, name, daemon)
        self._skip = getattr(target, "__name__", "") in _LOOP_TARGETS

    def start(self):
        if not self._skip:
            super().start()


class SyncDispatcher:
    """ReplyDispatcher stand-in that runs each job inline on submit."""

    def __init__(self, name, clock, log):
        self.name, self._clock, self._log = name, clock, log

    def submit(self, job):
        wait = max(0.0, self._clock["mono"] - job.queued_at)
        self._log(
            f"[v3.35-reply-dispatch] name={self.name!r} "
            f"local_id={job.local_id} lane={job.lane} "
            f"job_wait={wait:.2f}s started=yes"
        )
        try:
            job.run(lambda: True)
        except Exception as exc:
            self._log(
                f"[v3.35-reply-dispatch] name={self.name!r} "
                f"local_id={job.local_id} lane={job.lane} "
                f"uncaught={type(exc).__name__}: {exc}"
            )
        finally:
            try:
                job.cleanup()
            except Exception as exc:
                self._log(
                    f"[v3.35-reply-dispatch] name={self.name!r} "
                    f"local_id={job.local_id} cleanup_error={type(exc).__name__}: {exc}"
                )
        return True

    def stop(self):
        return []


def make_event(core, cfg, partial, clock):
    event = {
        "chat_name": cfg["name"], "chat_username": str(cfg.get("chat_username") or ""),
        "chat_display_name": cfg["name"], "table_name": "Msg_demo", "source_db": "message/message_0.db",
        "server_id": 0, "local_type": 1, "msg_type": "", "timestamp": int(clock["t"]),
        "sender_username": "", "_db_sender_wxid": "", "sender_display": "", "bot_display_name": "机器人",
        "text": "", "raw_content": None, "mentioned_wxids": [],
    }
    event.update(partial)
    if event["raw_content"] is None:
        event["raw_content"] = event["text"]
    if not event["server_id"]:
        event["server_id"] = 7000000000 + int(event["local_id"])
    return event


def pump(worker):
    """Run what the worker's threads would run, until nothing is queued."""
    while True:
        busy = False
        gate = worker._followup_gate_queue
        if gate.qsize():
            busy = True
            with gate.mutex:
                gate.queue.append(None)
                gate.unfinished_tasks += 1
            worker._v3144_followup_gate_run()
        reach = worker._reach_queue
        if reach.qsize():
            busy = True
            with reach.mutex:
                reach.queue.append(None)
                reach.unfinished_tasks += 1
            worker._reach_run()
        while worker.q.qsize():
            busy = True
            dispatch(worker, worker.q.get_nowait())
        if not busy:
            return


def dispatch(worker, event):
    from chatwarden import core
    try:
        if isinstance(event, dict) and event.get("_v3144_control") == "followup_gate_result":
            worker._v3144_resume_followup_gate(event)
        elif isinstance(event, dict) and event.get("_v3205_control") == "voice_result":
            worker._v3205_resume_voice(event)
        elif isinstance(event, dict) and event.get("_v335_control") == "resume_sender":
            worker._v335_resume_sender(str(event.get("sender_key") or ""))
        else:
            worker._handle(event)
    except core.VisionGenerationError as exc:
        core.log(f"[v3.14-vision-retry] group={worker.chat_name!r} exhausted_notice=yes error={type(exc).__name__}")
        try:
            worker._send_fixed("这次识图链路失败了，你可以稍后再试一次。")
        except Exception as send_exc:
            core.log(f"[v3.14-vision-retry] group={worker.chat_name!r} exhausted_notice=failed "
                     f"error={type(send_exc).__name__}: {send_exc}")
    except Exception as exc:
        core.log(f"group={worker.chat_name!r} worker error: {type(exc).__name__}: {exc}")


def private_dispatch(worker, event):
    from chatwarden import core
    try:
        worker._handle(event)
    except core.VisionGenerationError:
        core.log(f"[v3.14-vision-retry-private] chat={worker.chat_name!r} exhausted_notice=skipped")
    except Exception as exc:
        core.log(f"[v3.10-private] chat={worker.chat_name!r} worker_error={type(exc).__name__}: {exc}")


def run_one(scenario, workdir):
    sys.path.insert(0, str(ROOT / "bot"))
    import time

    clock = {"t": FROZEN_TIME, "mono": MONO_START}
    time.time = lambda: clock["t"]
    # Local time is UTC+8 (the Go test sets Asia/Shanghai); Python on Windows
    # ignores TZ, so pin it here.
    gmtime = time.gmtime
    time.localtime = lambda secs=None: gmtime((clock["t"] if secs is None else secs) + 8 * 3600)

    from chatwarden import core, llm_client, memory_docs, owner_settings  # noqa: E402
    import types

    shim = types.SimpleNamespace(**{k: getattr(threading, k) for k in dir(threading) if not k.startswith("__")})
    shim.Thread = SyncThread
    owner_settings.threading = shim
    memory_docs.threading = shim

    workdir = Path(workdir)
    groups_path = workdir / "groups.json"
    groups_path.write_text(json.dumps(scenario["groups"], ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    key_path = workdir / "gateway.key"
    key_path.write_text(GATEWAY_KEY, encoding="utf-8")
    core.GROUPS_FILE = groups_path
    core.DB_FILE = workdir / "bot.sqlite3"
    core._V3170_SETTINGS_CACHE["mtime"] = None
    core._V3170_SETTINGS_CACHE["raw"] = None

    # File mtimes are millisecond-granular, so Python's mtime-keyed settings
    # cache can serve a stale copy right after its own write. The Go port
    # drops the cache after every write; do the same here so both runs see
    # the written config.
    original_write = core._write_groups_file_atomic

    def write_and_invalidate(*args, **kwargs):
        try:
            return original_write(*args, **kwargs)
        finally:
            with core._V3170_SETTINGS_CACHE_LOCK:
                core._V3170_SETTINGS_CACHE["mtime"] = None

    core._write_groups_file_atomic = write_and_invalidate

    gateway = FakeGateway(scenario)
    llm_client.ENDPOINT = gateway.base + "/v1/execute"
    llm_client.ADMIN_BASE = gateway.base
    llm_client.KEY_FILE = key_path
    # Per-process random tokens, pinned so both runs build identical payloads.
    llm_client._EPOCH = "e" * 16
    llm_client.MODEL_TOKEN = "⟦cw-model-" + "m" * 16 + "⟧"

    # The image key path shows up in failure logs; pin a missing path with
    # forward slashes on every platform so Go and Python log the same text.
    class _PosixKeyPath(str):
        def exists(self):
            return os.path.exists(self)

        def read_text(self, encoding=None):
            with open(self, encoding=encoding) as fh:
                return fh.read()

    core.IMAGE_GEN_KEY_FILE = _PosixKeyPath(SCENARIO_IMAGEGEN_KEY)

    workers = set(scenario.get("workers") or [])
    worker_mode = bool(scenario.get("worker_mode"))
    group_workers, private_workers = {}, {}
    if worker_mode:
        time.monotonic = lambda: clock["mono"]
        os.environ["CW_V392_STATE_DB"] = str(core.DB_FILE)
        from chatwarden import (worker as worker_mod, worker_jobs, worker_media, worker_proactive,
                                private_worker, reply_dispatch, slow_ack)
        wshim = types.SimpleNamespace(**{k: getattr(threading, k) for k in dir(threading) if not k.startswith("__")})
        wshim.Thread = WorkerThread
        wshim.Timer = FakeTimer
        for module in (worker_mod, worker_jobs, worker_media, worker_proactive, private_worker,
                       reply_dispatch, slow_ack):
            module.threading = wshim
        from chatwarden import worker_commands

        class OsShim:
            def __getattr__(self, name):
                return getattr(os, name)

            @staticmethod
            def urandom(n):
                return b"" * n

        worker_commands.os = OsShim()

    def group_worker(name):
        if name not in group_workers:
            cfg = next(c for c in core.load_groups() if c["name"] == name)
            resolved = {"chat_name": name, "chat_username": str(cfg.get("chat_username") or ""),
                        "table_name": "Msg_demo", "group_cfg": cfg}
            w = worker_mod.GroupWorker(resolved, None, {}, BOT, OWNER)
            w._reply_dispatcher = SyncDispatcher("wechat-v335-reply-" + name, clock, core.log)
            group_workers[name] = w
        return group_workers[name]

    def private_worker_for(peer, display):
        if peer not in private_workers:
            resolved = {"chat_name": display, "chat_username": peer, "table_name": "Msg_private",
                        "send_safe": True, "send_safe_reason": ""}
            private_workers[peer] = private_worker.PrivateWorker(resolved, None, {}, BOT)
        return private_workers[peer]

    class FakeWorker:
        def _v3110_random_personality(self):
            return "随机人格全文", "一个随机的人格"

        def _v3109_optimize_personality(self, raw):
            return "整理后：" + raw

    replies = []
    settings = owner_settings.OwnerSettings(
        replies.append,
        group_worker_lookup=lambda name: FakeWorker() if name in workers else None,
        clock=lambda: clock["mono"],
    )
    out = io.StringIO()
    steps = []
    with contextlib.redirect_stdout(out):
        for step in scenario["steps"]:
            op = step["op"]
            before = len(replies)
            record = {"op": op}
            if op == "owner":
                record["handled"] = bool(settings.handle(step["text"]))
            elif op == "advance":
                clock["t"] += step["seconds"]
                clock["mono"] += step["seconds"]
            elif op == "names":
                core.update_name_map(step["names"])
            elif op == "members":
                core.update_group_member_name_map(step["chat"], step.get("names") or {})
                core.update_group_member_ids(step["chat"], step.get("ids") or [])
            elif op == "save":
                core.save_message(step["chat"], step["sender"], step["content"])
            elif op == "group":
                w = group_worker(step["chat"])
                cfg = w.group_cfg
                dispatch(w, make_event(core, cfg, step["event"], clock))
                pump(w)
            elif op == "private":
                peer = step["event"]["sender_username"]
                w = private_worker_for(peer, step.get("display") or peer)
                cfg = {"name": w.chat_name, "chat_username": peer}
                private_dispatch(w, make_event(core, cfg, step["event"], clock))
            elif op == "fire":
                timers, FakeTimer.pending[:] = list(FakeTimer.pending), []
                for timer in timers:
                    if not timer.cancelled:
                        timer.function(*timer.args, **timer.kwargs)
                for w in group_workers.values():
                    pump(w)
            else:
                raise SystemExit("unknown op " + op)
            record["replies"] = replies[before:]
            steps.append(record)
    gateway.server.shutdown()
    return {
        "steps": steps,
        "logs": [re.sub(r"request_id=bot-[0-9a-f]{32}", "request_id=<rid>", line)
                 for line in out.getvalue().splitlines()],
        "requests": gateway.requests,
        "groups_json": groups_path.read_text(encoding="utf-8"),
        "db": dump_db(core.DB_FILE),
    }


def main():
    scenarios = json.loads((TESTDATA / "scenarios.json").read_text(encoding="utf-8"))
    if len(sys.argv) == 4 and sys.argv[1] == "--one":
        result = run_one(scenarios[int(sys.argv[2])], sys.argv[3])
        sys.stdout.buffer.write(json.dumps(result, ensure_ascii=False).encode("utf-8"))
        return
    results = {}
    for index, scenario in enumerate(scenarios):
        with tempfile.TemporaryDirectory() as tmp:
            proc = subprocess.run(
                [sys.executable, "-B", __file__, "--one", str(index), tmp],
                env=scenario_env(), capture_output=True,
            )
        if proc.returncode != 0:
            sys.stderr.write(proc.stderr.decode("utf-8", "replace"))
            raise SystemExit(f"scenario {scenario['name']} failed")
        results[scenario["name"]] = json.loads(proc.stdout.decode("utf-8"))
        print(f"{scenario['name']}: {len(scenario['steps'])} steps")
    data = json.dumps(results, ensure_ascii=False, indent=1).encode("utf-8")
    (TESTDATA / "golden_scenarios.json.gz").write_bytes(gzip.compress(data, compresslevel=9, mtime=0))


if __name__ == "__main__":
    main()
