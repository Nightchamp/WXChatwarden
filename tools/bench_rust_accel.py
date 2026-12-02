"""Synthetic microbenchmarks. Run via python -m tools.bench_rust_accel."""
from __future__ import annotations

import contextlib
from pathlib import Path
import sqlite3
from statistics import median
import tempfile
from time import perf_counter_ns

from bot.chatwarden import rust_accel
from bot.chatwarden.db_backend import PlainBackend
from bot.chatwarden.db_reader import MessageDb
from bot.chatwarden.emoticon_pipeline import EmoticonPipeline
from bot.chatwarden.wal_watcher import WalChangeWatcher
from tests.test_rust_accel import TABLE, animation_fixture, app_record, enabled, init_db


def paired(python_call, rust_call, repeats, prepare=None):
    calls = (python_call, rust_call)
    measured = ([], [])
    for repeat in range(repeats):
        if prepare is not None:
            prepare()
        order = (0, 1) if repeat % 2 == 0 else (1, 0)
        for index in order:
            measured[index].append(calls[index]())
    return tuple(map(median, measured))


def elapsed(call):
    start = perf_counter_ns()
    call()
    return (perf_counter_ns() - start) / 1_000_000


def compare(label, feature, call, repeats):
    with enabled(feature):
        if rust_accel.accelerator(feature) is None:
            print(f"{label}: Rust unavailable for this Python runtime")
            return

    def sample(*features):
        with enabled(*features):
            return elapsed(call)

    baseline, native = paired(sample, lambda: sample(feature), repeats)
    print(f"{label}: Python {baseline:.3f} ms | Rust {native:.3f} ms")


def main():
    db = MessageDb.__new__(MessageDb)
    db.backend = PlainBackend.__new__(PlainBackend)
    for count, repeats in ((40, 200), (1000, 60), (3000, 25)):
        body = app_record(count)
        with enabled():
            assert f"消息数：{count}" in db.format_app_message_detail(body, 49)
        compare(f"Type49 ({count:,} items)", "type49",
                lambda: db.format_app_message_detail(body, 49), repeats)
    with tempfile.TemporaryDirectory(prefix="wx-rust-bench-") as tmp:
        root = Path(tmp)
        pipeline = EmoticonPipeline(cache_dir=root / "cache", runtime_dir=root / "runtime")
        data = animation_fixture(tmp, "gif", repeats=4)
        compare("24-frame GIF (cold conversion)", "emoticon",
                lambda: pipeline._animated_contact_sheet_jpeg(data), 20)
        path = root / "readable.db"
        rows = [(i, i, 1, i // 3, 7, "合成消息", 0, None, 0) for i in range(1, 5001)]
        with contextlib.closing(sqlite3.connect(path)) as writer:
            init_db(writer, rows)
            for count in (200, 3000):
                compare(f"SQLite ({count:,} rows)", "sqlite",
                        lambda: db._read_delta_rows(path, TABLE, 0, count, group=True), 100)
        msg = root / "message"
        msg.mkdir()

        with enabled():
            python_watch = WalChangeWatcher(root, settle_seconds=0)
        with enabled("wal"):
            rust_watch = WalChangeWatcher(root, settle_seconds=0)

        def prepare():
            for i in range(500):
                (msg / f"message_{i}.db").write_bytes(b"synthetic")

        def read_batch(watcher):
            changed = watcher._drain()
            if len(changed) != 500:
                raise RuntimeError("unexpected inotify benchmark event count")

        try:
            if python_watch.available and rust_watch._native is not None:
                baseline, native = paired(
                    lambda: elapsed(lambda: read_batch(python_watch)),
                    lambda: elapsed(lambda: read_batch(rust_watch)),
                    30, prepare,
                )
                print(f"WAL event drain (500 changed files): Python {baseline:.3f} ms | Rust {native:.3f} ms")
        finally:
            python_watch.close()
            rust_watch.close()
    print("Medians on generated inputs. WAL timing excludes intentional debounce; media excludes file retrieval and model calls.")


if __name__ == "__main__":
    main()
