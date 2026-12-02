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


def timed(call, repeats, prepare=None):
    measurements = []
    for _ in range(repeats):
        if prepare is not None:
            prepare()
        start = perf_counter_ns()
        call()
        measurements.append((perf_counter_ns() - start) / 1_000_000)
    return median(measurements)


def compare(label, feature, call, repeats):
    with enabled():
        baseline = timed(call, repeats)
    with enabled(feature):
        if rust_accel.accelerator(feature) is None:
            print(f"{label}: Rust unavailable for this Python runtime")
            return
        native = timed(call, repeats)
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

        def measure_watcher(feature):
            with enabled(*feature):
                watcher = WalChangeWatcher(root, settle_seconds=0)
            if not watcher.available or (feature and watcher._native is None):
                watcher.close()
                return None

            def prepare():
                for i in range(500):
                    (msg / f"message_{i}.db").write_bytes(b"synthetic")

            try:
                def read_batch():
                    changed = watcher._drain()
                    if len(changed) != 500:
                        raise RuntimeError("unexpected inotify benchmark event count")
                return timed(read_batch, 30, prepare)
            finally:
                watcher.close()

        baseline, native = measure_watcher(()), measure_watcher(("wal",))
        if baseline is not None and native is not None:
            print(f"WAL event drain (500 changed files): Python {baseline:.3f} ms | Rust {native:.3f} ms")
    print("Medians on generated inputs. WAL timing excludes intentional debounce; media excludes file retrieval and model calls.")


if __name__ == "__main__":
    main()
