#!/usr/bin/env python3
"""JSON-lines bridge from the Go bot to the parts that stay in Python.

The Go bot starts this helper once and sends one JSON object per line:
``{"id": N, "op": "...", "args": {...}}``. Every request is answered with
``{"id": N, "ok": true, "result": ...}`` or ``{"id": N, "ok": false,
"error": {"type": ..., "message": ...}}``. Requests may overlap, so each one
runs on a worker thread and replies can come back out of order.

Only these stay in Python: a deployment's own message-store backend and
hooks (``*_local.py``), custom sinks, SILK voice decoding, and the desktop
UI send path. Anything the Python code prints goes to stdout as whole
lines; the Go side passes non-JSON lines through to its own log.
"""
from __future__ import annotations

import base64
import importlib
import io
import json
import os
import sys
import threading
from concurrent.futures import ThreadPoolExecutor

_REAL_STDOUT = sys.stdout
_OUT_LOCK = threading.Lock()


class _LineWriter(io.TextIOBase):
    """Whole-line stdout so printed log lines never split a JSON reply."""

    def __init__(self):
        self._local = threading.local()

    def writable(self):
        return True

    def write(self, text):
        buf = getattr(self._local, "buf", "") + str(text)
        *lines, rest = buf.split("\n")
        self._local.buf = rest
        if lines:
            with _OUT_LOCK:
                for line in lines:
                    _REAL_STDOUT.write(line + "\n")
                _REAL_STDOUT.flush()
        return len(text)

    def flush(self):
        rest = getattr(self._local, "buf", "")
        if rest:
            self._local.buf = ""
            with _OUT_LOCK:
                _REAL_STDOUT.write(rest + "\n")
                _REAL_STDOUT.flush()


sys.stdout = _LineWriter()

from chatwarden import core, db_backend, sinks  # noqa: E402

# The Go bot owns sink selection; inside the bridge the core UI functions
# must always take the built-in desktop path.
core._SINK = None

_BACKEND = None
_SINKS = {}
_PIPELINES = {}
_PIPELINE_LOCK = threading.Lock()
_UI_LOCK = threading.Lock()


class BridgeFailure(Exception):
    def __init__(self, exc, extra=None):
        super().__init__(str(exc))
        self.exc = exc
        self.extra = extra or {}


def _b64(data):
    return base64.b64encode(bytes(data)).decode("ascii")


def _unb64(text):
    return base64.b64decode(str(text or ""))


def _jsonable(value):
    if isinstance(value, (bytes, bytearray, memoryview)):
        return {"$b64": _b64(value)}
    if isinstance(value, dict):
        return {str(k): _jsonable(v) for k, v in value.items()}
    if isinstance(value, (list, tuple)):
        return [_jsonable(v) for v in value]
    if isinstance(value, (set, frozenset)):
        return [_jsonable(v) for v in sorted(value, key=str)]
    if isinstance(value, os.PathLike):
        return os.fspath(value)
    return value


# --------------------------------------------------------------- backend

def _attr(obj, name, default=None):
    value = getattr(obj, name, default)
    return value() if callable(value) else value


def _backend_info(backend):
    return {
        "name": str(getattr(backend, "name", "custom")),
        "direct_query_enabled": bool(getattr(backend, "direct_query_enabled", False)),
        "db_dir": str(getattr(backend, "db_dir", "") or ""),
        "account_root": str(getattr(backend, "account_root", "") or ""),
        "account_id": str(_attr(backend, "account_id", "") or ""),
        "has_contact_db_path": hasattr(backend, "contact_db_path"),
    }


def op_backend_load(args):
    global _BACKEND
    spec = str(args.get("spec") or "").strip()
    if not spec:
        backend = db_backend.load_backend()
    else:
        module_name, _, class_name = spec.partition(":")
        backend = getattr(importlib.import_module(module_name), class_name)()
    _BACKEND = backend
    return _backend_info(backend)


def op_backend_call(args):
    backend = _BACKEND
    if backend is None:
        raise RuntimeError("backend not loaded")
    method = str(args.get("method") or "")
    if method == "info":
        info = _backend_info(backend)
        return {"db_dir": info["db_dir"], "account_root": info["account_root"]}
    if method == "account_id":
        return str(_attr(backend, "account_id", "") or "")
    if method in {"reload", "maybe_refresh", "rel_keys", "message_shards",
                  "unreadable_message_shards", "media_shards", "discard",
                  "contact_db_path"}:
        result = _attr(backend, method)
        if method in {"rel_keys", "message_shards", "unreadable_message_shards", "media_shards"}:
            return [str(item) for item in (result or ())]
        if method == "contact_db_path":
            return None if result is None else str(result)
        if method == "maybe_refresh":
            return bool(result)
        return _jsonable(result)
    if method == "find_rel_key":
        result = backend.find_rel_key(args.get("suffix"))
        return None if result is None else str(result)
    if method == "path_with_status":
        path, changed, mode = backend.path_with_status(args.get("rel_key"))
        return [None if path is None else str(path), bool(changed), str(mode or "")]
    if method == "path":
        result = backend.path(args.get("rel_key"))
        return None if result is None else str(result)
    if method == "has_wal_tail":
        return bool(backend.has_wal_tail(args.get("rel_key")))
    if method == "direct_query":
        rows = backend.direct_query(
            args.get("rel_key"), args.get("sql"), timeout=float(args.get("timeout") or 5.0)
        )
        return [_jsonable(dict(row)) for row in (rows or [])]
    raise ValueError(f"unknown backend method {method!r}")


# --------------------------------------------------------------- sinks

def op_sink_default_name(args):
    return sinks._default_name()


def op_sink_load(args):
    spec = str(args.get("spec") or "")
    module_name, _, class_name = spec.partition(":")
    if not module_name or not class_name:
        raise RuntimeError("CW_SINK must be console, jsonl, agent_wechat or 'package.module:ClassName'")
    sink = getattr(importlib.import_module(module_name), class_name)()
    _SINKS["custom"] = sink
    return {"name": str(getattr(sink, "name", "custom"))}


def _custom_sink():
    sink = _SINKS.get("custom")
    if sink is None:
        raise RuntimeError("custom sink not loaded")
    return sink


def op_sink_send_text(args):
    _custom_sink().send_text(args["chat"], args["value"], private=bool(args.get("private")))
    return None


def op_sink_send_image(args):
    _custom_sink().send_image(args["chat"], args["value"], private=bool(args.get("private")))
    return None


def op_sink_send_file(args):
    return _jsonable(_custom_sink().send_file(args["chat"], args["value"], private=bool(args.get("private"))))


# --------------------------------------------------------------- desktop UI

def _group_call(args, fn):
    """Run one group UI send with the title state the Go bot computed.

    Go owns the title maps; they travel with each call. The exact-route
    provider answer is precomputed in Go for the current title. The updated
    previous-title state goes back even when the send fails, because
    resolve_group_send_title may already have changed it.
    """
    chat = str(args.get("chat") or "").strip()
    titles = [str(t) for t in (args.get("titles") or []) if str(t)]
    route = args.get("route")
    with _UI_LOCK:
        with core._GROUP_UI_TITLES_LOCK:
            if titles:
                core._GROUP_UI_TITLES[chat] = titles[0]
            else:
                core._GROUP_UI_TITLES.pop(chat, None)
            if len(titles) > 1:
                core._GROUP_UI_PREVIOUS_TITLES[chat] = titles[1]
            else:
                core._GROUP_UI_PREVIOUS_TITLES.pop(chat, None)
        core.set_group_exact_route_provider(
            (lambda _logical, _title: route) if args.get("route_provider") else None
        )
        try:
            result = fn(chat)
        except Exception as exc:
            raise BridgeFailure(exc, {"previous": _previous(chat)}) from exc
        return {"result": _jsonable(result), "previous": _previous(chat)}


def _previous(chat):
    with core._GROUP_UI_TITLES_LOCK:
        value = core._GROUP_UI_PREVIOUS_TITLES.get(chat)
    return None if value is None else str(value)


def op_ui_group_text(args):
    return _group_call(args, lambda chat: core._focus_and_send_unlocked(chat, args["text"]))


def op_ui_group_image(args):
    return _group_call(args, lambda chat: core._focus_and_send_image_unlocked(chat, args["path"]))


def op_ui_group_file(args):
    return _group_call(args, lambda chat: core.focus_and_send_file(chat, args["path"]))


def op_ui_private_text(args):
    with _UI_LOCK:
        return core._private_focus_and_send_unlocked(args["chat"], args["text"])


def op_ui_private_image(args):
    with _UI_LOCK:
        return core._private_focus_and_send_image_unlocked(args["chat"], args["path"])


def op_ui_private_file(args):
    with _UI_LOCK:
        return _jsonable(core.private_focus_and_send_file(args["chat"], args["path"]))


def op_ui_stage_file(args):
    return core.stage_send_file(args["source"], args["batch"])


def op_ui_unstage_file(args):
    core.unstage_send_file(args["staged"])
    return None


def op_ui_clear_group(args):
    core.clear_group_ui_title(args.get("chat"))
    return None


def op_ui_main_file_exists(args):
    return bool(core.wechat_ui_main_file().exists())


# --------------------------------------------------------------- media

def op_silk_decode(args):
    import pysilk

    out = io.BytesIO()
    pysilk.decode(io.BytesIO(_unb64(args.get("data"))), out, int(args.get("sample_rate") or 24000))
    return _b64(out.getvalue())


def _image_pipeline():
    with _PIPELINE_LOCK:
        pipeline = _PIPELINES.get("image")
        if pipeline is None:
            from chatwarden.db_reader import MessageDb
            from chatwarden.image_pipeline import ImagePipeline

            pipeline = ImagePipeline(MessageDb())
            _PIPELINES["image"] = pipeline
        return pipeline


def op_image_codec_decode(args):
    from chatwarden.image_codec import ImageNotReadable, load_codec

    pipeline = _image_pipeline()
    codec = _PIPELINES.get("codec")
    if codec is None:
        codec = load_codec(pipeline)
        _PIPELINES["codec"] = codec
    try:
        data, fmt, mode = codec.decode(_unb64(args.get("data")))
    except ImageNotReadable as exc:
        raise BridgeFailure(exc) from exc
    return {"data": _b64(data), "format": str(fmt or ""), "mode": str(mode or "")}


def _emoticon_pipeline():
    with _PIPELINE_LOCK:
        pipeline = _PIPELINES.get("emoticon")
        if pipeline is None:
            from chatwarden.emoticon_pipeline import EmoticonPipeline

            pipeline = EmoticonPipeline()
            _PIPELINES["emoticon"] = pipeline
        return pipeline


def op_emoticon_local_recover(args):
    from chatwarden import emoticon_pipeline

    recover = emoticon_pipeline._local_recover()
    if recover is None:
        return None
    result = recover(_emoticon_pipeline(), dict(args.get("meta") or {}),
                     int(args.get("budget") or 0), str(args.get("expected") or ""))
    if not result:
        return None
    data, fmt, source = result
    return {"data": _b64(data), "format": str(fmt or ""), "source": str(source or "")}


def op_emoticon_accel_available(args):
    from chatwarden.rust_accel import accelerator

    return accelerator("emoticon") is not None


def op_emoticon_animation_sheet(args):
    from chatwarden.rust_accel import accelerator

    native = accelerator("emoticon")
    if native is None:
        return None
    sheet = native.animation_sheet(_unb64(args.get("data")))
    if sheet is None:
        return None
    data, frames, samples = sheet
    return {"data": _b64(data), "frames": int(frames), "samples": int(samples)}


OPS = {
    "backend.load": op_backend_load,
    "backend.call": op_backend_call,
    "sink.default_name": op_sink_default_name,
    "sink.load": op_sink_load,
    "sink.send_text": op_sink_send_text,
    "sink.send_image": op_sink_send_image,
    "sink.send_file": op_sink_send_file,
    "ui.group_text": op_ui_group_text,
    "ui.group_image": op_ui_group_image,
    "ui.group_file": op_ui_group_file,
    "ui.private_text": op_ui_private_text,
    "ui.private_image": op_ui_private_image,
    "ui.private_file": op_ui_private_file,
    "ui.stage_file": op_ui_stage_file,
    "ui.unstage_file": op_ui_unstage_file,
    "ui.clear_group": op_ui_clear_group,
    "ui.main_file_exists": op_ui_main_file_exists,
    "silk.decode": op_silk_decode,
    "image_codec.decode": op_image_codec_decode,
    "emoticon.local_recover": op_emoticon_local_recover,
    "emoticon.accel_available": op_emoticon_accel_available,
    "emoticon.animation_sheet": op_emoticon_animation_sheet,
}


# Starts every reply line, so the Go side never mistakes a printed line
# (even a JSON one) for a reply.
_REPLY_MARK = "\x1e"


def _reply(payload):
    line = _REPLY_MARK + json.dumps(payload, ensure_ascii=False, allow_nan=False)
    with _OUT_LOCK:
        _REAL_STDOUT.write(line + "\n")
        _REAL_STDOUT.flush()


def _handle(request):
    rid = request.get("id")
    op = str(request.get("op") or "")
    try:
        fn = OPS.get(op)
        if fn is None:
            raise ValueError(f"unknown bridge op {op!r}")
        result = fn(dict(request.get("args") or {}))
        _reply({"id": rid, "ok": True, "result": result})
    except BaseException as exc:  # noqa: BLE001 - every failure is reported
        extra = {}
        if isinstance(exc, BridgeFailure):
            extra = exc.extra
            exc = exc.exc
        error = {"type": type(exc).__name__, "message": str(exc)}
        error.update(extra)
        _reply({"id": rid, "ok": False, "error": error})
        if isinstance(exc, (KeyboardInterrupt, SystemExit)):
            raise


def main():
    workers = max(4, int(os.environ.get("CW_BRIDGE_THREADS", "16")))
    with ThreadPoolExecutor(max_workers=workers, thread_name_prefix="cw-bridge") as pool:
        for raw in sys.stdin:
            raw = raw.strip()
            if not raw:
                continue
            try:
                request = json.loads(raw)
            except json.JSONDecodeError:
                continue
            pool.submit(_handle, request)


if __name__ == "__main__":
    main()
