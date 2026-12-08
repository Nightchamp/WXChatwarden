"""Exercise both gateway binaries over HTTP with a scripted, local model."""
import concurrent.futures
import contextlib
import copy
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

BIN = os.environ.get("CW_TEST_GATEWAY_BIN")
ROOT = Path(__file__).resolve().parents[1]
KEY = "synthetic-gateway-token-0123456789"
TOKEN = "⟦cw-model-1234567890abcdef⟧"
MEDIA = {"mime_type": "image/png", "data_base64": "aW1hZ2U="}
AUDIO = {"mime_type": "audio/wav", "data_base64": "YXVkaW8="}
STRUCTURED = {
    "classifier": {"addressed": True},
    "owner_intent": {"task": False},
    "proactive": {"decision": "SILENT", "draft": "", "reason": "示例"},
    "history_metadata": {"mode": "window", "start": "10:00", "end": "11:00"},
    "personality": {"personality": "简洁"},
    "personality_random": {"personality": "简洁", "summary": "示例"},
    "welcome": {"text": "欢迎"},
    "history_summary": {"summary": "示例"},
    "settings_intent": {"commands": "", "reply": "示例"},
    "memory_extract": {"items": "新增|偏好|#1|示例", "summary": ""},
    "voice_transcript": {"speech_detected": True, "transcript": "示例"},
}


def call(url, path, data=None, *, key=KEY):
    headers = {"Authorization": "Bearer " + key}
    if data is not None:
        headers["Content-Type"] = "application/json"
    payload = data if isinstance(data, bytes) else json.dumps(data).encode() if data is not None else None
    req = urllib.request.Request(url + path, data=payload, headers=headers)
    try:
        response = urllib.request.urlopen(req, timeout=5)
    except urllib.error.HTTPError as error:
        response = error
    with response:
        return response.status, json.load(response)


@contextlib.contextmanager
def gateway(implementation, upstream):
    with tempfile.TemporaryDirectory() as workdir:
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        keyfile = Path(workdir) / "key"
        keyfile.write_text(KEY, encoding="utf-8")
        env = {name: value for name, value in os.environ.items() if not name.startswith("CW_")}
        env.update({
            "CW_GATEWAY_PORT": str(port), "CW_GATEWAY_KEY_FILE": str(keyfile),
            "CW_SESSION_TURNS": "2",
            "CW_LLM_BASE_URL": upstream, "CW_LLM_API_KEY": "synthetic-api-key",
            "CW_LLM_MODEL": "route/demo-chat@ignored", "CW_LLM_MODEL_FAST": "demo-fast",
            "CW_LLM_MODEL_VISION": "route/demo-vision@ignored", "CW_LLM_MODEL_AUDIO": "demo-audio",
        })
        url = f"http://127.0.0.1:{port}"
        with subprocess.Popen(implementation, cwd=ROOT, env=env) as process:
            try:
                for _ in range(100):
                    if process.poll() is not None:
                        raise AssertionError(f"gateway exited with {process.returncode}")
                    try:
                        if call(url, "/health")[0] == 200:
                            break
                    except urllib.error.URLError:
                        time.sleep(0.02)
                else:
                    raise AssertionError("gateway did not become ready")
                yield url
            finally:
                process.terminate()
                try:
                    process.wait(timeout=12)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()


@contextlib.contextmanager
def model(answer):
    calls = []

    class Model(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_POST(self):
            request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            calls.append((self.path, self.headers.get("Authorization"), copy.deepcopy(request)))
            status, reply = answer(request)
            body = json.dumps(reply).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

    with ThreadingHTTPServer(("127.0.0.1", 0), Model) as server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_address[1]}/v1", calls
        finally:
            server.shutdown()
            thread.join()


def completion(content):
    return 200, {"choices": [{"message": {"content": content}}]}


@unittest.skipUnless(BIN, "set CW_TEST_GATEWAY_BIN to the built Go gateway")
class Contract(unittest.TestCase):
    def exercise(self, implementation):
        def answer(req):
            user = next(message["content"] for message in req["messages"] if message["role"] == "user")
            if isinstance(user, list):
                user = user[0]["text"]
            label = user.split()[0]
            if label == "auth-failure":
                return 403, {}
            if label == "unavailable":
                return 429, {}
            if label == "bad-upstream":
                return 200, {"choices": []}
            if label == "empty":
                return completion("<think>private</think> ")
            if label == "always-invalid":
                return completion('{"addressed":"yes"}')
            if label in STRUCTURED:
                if label == "classifier" and len(req["messages"]) == 2:
                    return completion('{"addressed":"yes"}')
                return completion(" ```json\n" + json.dumps(STRUCTURED[label]) + "\n``` ")
            return completion([{"text": "<think>private</think>"}, {"text": " 示例答案 "}])

        responses = {}
        with model(answer) as (upstream, calls), gateway(implementation, upstream) as url:
            def submit(name, kind, prompt=None, *, expected_status=200, **extra):
                data = {"task_kind": kind, "request_id": name, "prompt": prompt or kind, **extra}
                status, result = call(url, "/v1/execute", data)
                self.assertEqual(status, expected_status, (name, result))
                result.pop("duration_ms", None)
                responses[name] = result
                return result

            self.assertEqual(call(url, "/health", key="wrong")[0], 401)
            self.assertEqual(call(url, "/health?x=1")[0], 404)
            self.assertEqual(call(url, "/v1/admin/models", {})[0], 404)
            self.assertEqual(call(url, "/v1/execute", b'{"bad":')[0], 400)
            for i, kind in enumerate(("formal", "private", "formal"), 1):
                result = submit(f"turn-{i}", kind, f"{kind} {TOKEN}", session_key="demo", model_token=TOKEN)
                self.assertEqual(result["text"], "示例答案")
                self.assertEqual(result["session_turn"], 2 if i == 2 else 1)
            submit("other-session", "formal", session_key="another")
            self.assertEqual(submit("vision", "vision", f"vision {TOKEN}", media=MEDIA,
                                    model_token=TOKEN)["image_viewed"], True)
            submit("proactive-with-image", "proactive", media=MEDIA)
            for kind, expected in STRUCTURED.items():
                media = {"media": AUDIO} if kind == "voice_transcript" else {}
                result = submit(kind, kind, **media)
                self.assertEqual(result["structured"], expected)
                if media:
                    self.assertTrue(result["audio_viewed"])
            for kind in ("search", "research"):
                submit(kind, kind)

            for prompt, status, error in (
                ("auth-failure", 502, "upstream_auth"), ("unavailable", 503, "upstream_unavailable"),
                ("bad-upstream", 502, "upstream_shape"), ("empty", 502, "empty_response"),
                ("always-invalid", 502, "invalid_structured_output"),
            ):
                kind = "classifier" if prompt == "always-invalid" else "search"
                self.assertEqual(submit(prompt, kind, prompt, expected_status=status)["error"]["kind"], error)
            self.assertEqual(submit("unavailable", "search", expected_status=409)["error"]["kind"],
                             "duplicate_request")
            submit("bad-token", "search", model_token=TOKEN, expected_status=400)
            submit("bad-media", "vision", media={**MEDIA, "data_base64": "aW1h\nZ2U="}, expected_status=400)
            submit("no-session", "formal", expected_status=400)
            submit("unexpected-media", "formal", media=MEDIA, session_key="demo", expected_status=400)
            status, health = call(url, "/health")
            self.assertEqual(status, 200)
            health.pop("uptime_seconds")
        self.assertIn("demo-chat", calls[0][2]["messages"][-1]["content"])
        self.assertNotIn("@ignored", calls[0][2]["messages"][-1]["content"])
        self.assertEqual(len(calls[1][2]["messages"]), 4)
        self.assertEqual(len(calls[2][2]["messages"]), 2)
        vision = calls[4][2]
        self.assertEqual(vision["model"], "route/demo-vision@ignored")
        self.assertEqual(vision["messages"][-1]["content"][0]["text"], "vision demo-vision")
        self.assertEqual(health["failed"], 5)
        return responses, health, calls

    def test_native_contract_matches_python_reference(self):
        self.assertEqual(self.exercise([sys.executable, "gateway/server.py"]), self.exercise([BIN]))

    def test_concurrent_session_uses_one_history(self):
        def answer(_):
            time.sleep(0.025)
            return completion("示例")

        with model(answer) as (upstream, calls), gateway([BIN], upstream) as url:
            def send(number):
                return call(url, "/v1/execute", {
                    "task_kind": "formal", "request_id": f"parallel-{number}",
                    "prompt": "示例", "session_key": "same-session",
                })

            with concurrent.futures.ThreadPoolExecutor(max_workers=8) as pool:
                results = list(pool.map(send, range(8)))
            self.assertTrue(all(status == 200 for status, _ in results))
            self.assertEqual(sorted(body["session_turn"] for _, body in results), [1] * 4 + [2] * 4)
            self.assertEqual([len(payload["messages"]) for _, _, payload in calls], [2, 4] * 4)


if __name__ == "__main__":
    unittest.main()
