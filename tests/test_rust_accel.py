"""Offline differential checks for the four optional Rust paths."""
from __future__ import annotations

import contextlib
import html
import os
from pathlib import Path
import shutil
import sqlite3
import subprocess
import tempfile
import unittest
from unittest import mock

from bot.chatwarden import rust_accel
from bot.chatwarden.db_backend import PlainBackend
from bot.chatwarden.db_reader import MessageDb
from bot.chatwarden.emoticon_pipeline import EmoticonPipeline
from bot.chatwarden.wal_watcher import WalChangeWatcher, _IN_Q_OVERFLOW

try:
    import _rust_accel as native
except ImportError:
    native = None

TABLE = "Msg_" + "a" * 32
COLORS = [(250, 10, 15), (12, 245, 20), (15, 20, 245), (237, 242, 11), (235, 16, 224), (13, 238, 226)]


@contextlib.contextmanager
def enabled(*features):
    with mock.patch.object(rust_accel, "_FEATURES", frozenset(features)):
        yield


def app_record(count, *, escaped=True):
    item = (
        '<dataitem datatype="1"><sourcename>示例成员 🧪</sourcename>'
        '<sourcetime>12:34</sourcetime><datadesc>'
        + "一条用于离线测试的合成消息。" * 6
        + '</datadesc><nested><thumburl>https://example.com/thumb</thumburl>'
        '<customurl>https://example.com/item</customurl></nested></dataitem>'
    )
    record = "<recordinfo><title>记录 🧪</title><datalist>" + item * count + "</datalist></recordinfo>"
    return (
        '<msg><appmsg><title>示例</title><type>19</type><recorditem>'
        + (html.escape(record) if escaped else record)
        + '</recorditem></appmsg></msg>'
    )


def animation_fixture(directory, format, *, repeats=1):
    output = Path(directory) / ("fixture." + format)
    width, height = 96, 64
    frames = b"".join(bytes(color) * (width * height) for color in COLORS * repeats)
    options = ["-c:v", "libwebp_anim", "-lossless", "1"] if format == "webp" else []
    subprocess.run(
        ["ffmpeg", "-v", "error", "-y", "-f", "rawvideo", "-pixel_format", "rgb24",
         "-video_size", f"{width}x{height}", "-framerate", "12", "-i", "pipe:0",
         *options, str(output)],
        input=frames,
        check=True,
        capture_output=True,
    )
    return output.read_bytes()


def init_db(conn, rows):
    conn.execute("PRAGMA journal_mode=WAL")
    conn.execute(
        f"""CREATE TABLE {TABLE}(
            local_id INTEGER PRIMARY KEY, server_id, local_type, create_time,
            real_sender_id, message_content, WCDB_CT_message_content, source, WCDB_CT_source
        )"""
    )
    conn.executemany(f"INSERT INTO {TABLE} VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)", rows)
    conn.commit()


@unittest.skipUnless(native, "build the optional Rust extension first")
class Type49Tests(unittest.TestCase):
    def test_fields_match_python(self):
        db = MessageDb.__new__(MessageDb)
        for label, local_type, body, uses_native in (
            ("link", 49, '<msg><appmsg><type>5</type><title>合成 🧪 &amp; 文本</title>'
             '<lowurl>https://example.com/</lowurl><des> A   B </des></appmsg>'
             '<appinfo/><appinfo><appname>示例应用</appname></appinfo></msg>', True),
            ("subtype", (4 << 32) | 49,
             '<appmsg><title>示例</title><url>https://example.com/</url></appmsg>', True),
            ("escaped", 49, app_record(83), True),
            ("nested", 49, app_record(3, escaped=False), True),
            ("bad xml", 49, '<msg><appmsg><type>19</type>', False),
            ("namespace fallback", 49, '<msg xmlns:t="urn:test"><appmsg><type>5</type>'
             '<url>https://example.com/</url></appmsg></msg>', False),
            ("unicode digit fallback", 49,
             '<msg><appmsg><type>５</type><url>https://example.com/</url></appmsg></msg>', False),
            ("DTD guard", 49, '<!DOCTYPE msg><msg><appmsg><type>5</type>'
             '<url>https://example.com/</url></appmsg></msg>', False),
            ("other card", 49, '<msg><appmsg><type>57</type><title>引用</title></appmsg></msg>', True),
            ("type1", 1, "合成消息", False),
        ):
            with self.subTest(label=label):
                with enabled():
                    baseline = db.app_message_type(body, local_type), db.format_app_message_detail(body, local_type)
                with enabled("type49"):
                    result = db.rust_app_message_info(body, local_type)
                    self.assertEqual(result is not None, uses_native)
                    if uses_native:
                        self.assertEqual(result, baseline)
                    self.assertEqual(db.format_app_message_detail(body, local_type), baseline[1])


@unittest.skipUnless(native and shutil.which("ffmpeg"), "requires Rust extension and FFmpeg")
class AnimationTests(unittest.TestCase):
    def check_pixels(self, sheet):
        # Decode only the JPEG output, using raw pixels to test the chosen
        # frames and ordering without requiring bit-identical encoders.
        width, height = 1220, 308
        pixels = subprocess.run(
            ["ffmpeg", "-v", "error", "-i", "pipe:0", "-f", "rawvideo", "-pix_fmt", "rgb24", "pipe:1"],
            input=sheet,
            capture_output=True,
            check=True,
        ).stdout
        self.assertEqual(len(pixels), width * height * 3)
        for index, color in enumerate([COLORS[i] for i in (0, 2, 3, 5)]):
            offset = ((height // 2) * width + 154 + 304 * index) * 3
            self.assertTrue(all(abs(a - b) <= 45 for a, b in zip(pixels[offset:offset + 3], color)),
                            (index, tuple(pixels[offset:offset + 3]), color))

    def test_gif_and_webp_contact_sheet(self):
        with tempfile.TemporaryDirectory() as tmp, enabled("emoticon"):
            pipeline = EmoticonPipeline(cache_dir=Path(tmp) / "cache", runtime_dir=Path(tmp) / "runtime")
            for format in ("gif", "webp"):
                with self.subTest(format=format):
                    raw = animation_fixture(tmp, format)
                    with mock.patch.object(pipeline, "_probe_animation", side_effect=AssertionError("FFmpeg fallback")):
                        sheet, count, samples = pipeline._animated_contact_sheet_jpeg(raw)
                    self.assertEqual((count, samples), (6, 4))
                    self.check_pixels(sheet)
                    if format == "gif":
                        with enabled():
                            baseline, base_count, base_samples = pipeline._animated_contact_sheet_jpeg(raw)
                        self.assertEqual((base_count, base_samples), (count, samples))
                        self.check_pixels(baseline)

    def test_invalid_or_nondefault_input_keeps_fallback(self):
        with tempfile.TemporaryDirectory() as tmp:
            pipeline = EmoticonPipeline(cache_dir=Path(tmp) / "cache", runtime_dir=Path(tmp) / "runtime")
            with enabled("emoticon"):
                native_cache = pipeline._cache_path("fixture", "dynamic")
                with mock.patch.object(pipeline, "_probe_animation", return_value=None) as fallback:
                    self.assertIsNone(pipeline._animated_contact_sheet_jpeg(b"GIF89a"))
                    fallback.assert_called_once()
                with mock.patch.dict(os.environ, {"CW_V312_EMOTICON_JPEG_QSCALE": "5"}):
                    self.assertIsNone(pipeline._animation_accelerator())
            with enabled():
                self.assertNotEqual(native_cache, pipeline._cache_path("fixture", "dynamic"))


@unittest.skipUnless(native, "build the optional Rust extension first")
class SqliteTests(unittest.TestCase):
    def test_plain_delta_rows_match_committed_wal(self):
        if not rust_accel._sqlite_compatible():
            self.skipTest("Python and the Rust extension use different SQLite libraries")
        rows = [
            (1, 100, 1, 8, 2, "合成消息", 0, None, 0),
            (2, 101, 49, 9, 3, b"\x00test", 4, b"source", 4),
            (3, 102, 1, 9, 2, None, 0, "test", None),
            (4, 103, 1, 12, 2, "其它文本", 0, None, 0),
        ]
        db = MessageDb.__new__(MessageDb)
        db.backend = PlainBackend.__new__(PlainBackend)
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "readable.db"
            with contextlib.closing(sqlite3.connect(path)) as writer:
                init_db(writer, rows[:3])
                writer.execute(f"INSERT INTO {TABLE} VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)", rows[3])
                before = 3
                for committed in (False, True):
                    if committed:
                        writer.commit()
                        before = 4
                    for group, cursor, limit in ((True, 0, 4), (True, 1, 2), (False, 8, 3), (False, 8, 0)):
                        with enabled():
                            baseline = db._read_delta_rows(path, TABLE, cursor, limit, group=group)
                        with enabled("sqlite"), mock.patch.object(native, "read_delta_rows", wraps=native.read_delta_rows) as spy:
                            result = db._read_delta_rows(path, TABLE, cursor, limit, group=group)
                            spy.assert_called_once()
                        self.assertEqual(result, baseline)
                        self.assertTrue(all(row[0] <= before for row in result))
                with self.assertRaises(ValueError):
                    native.read_delta_rows(str(path), "invalid]", 0, 1, True)

    def test_different_engine_bypasses_native(self):
        with enabled("sqlite"), mock.patch.object(rust_accel, "_sqlite_compatible", return_value=False):
            self.assertIsNone(rust_accel.accelerator("sqlite"))


@unittest.skipUnless(native and hasattr(native, "Inotify"), "requires Linux Rust extension")
class WatcherTests(unittest.TestCase):
    def test_wal_rename_new_shard_and_rescan(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            msg = root / "message"
            msg.mkdir()
            key = "message/message_0.db"
            (root / key).touch()
            with enabled():
                python = WalChangeWatcher(root, [key], settle_seconds=0)
            with enabled("wal"):
                rust = WalChangeWatcher(root, [key], settle_seconds=0)
            try:
                self.assertTrue(python.available and rust.available)
                self.assertIsNotNone(rust._native)
                with (msg / "message_0.db-wal").open("wb") as writer:
                    writer.write(b"synthetic wal event")
                self.assertEqual(python.wait(.5), {key})
                self.assertEqual(rust.wait(.5), {key})
                staged = msg / "staged"
                staged.touch()
                staged.rename(msg / "message_1.db")
                self.assertEqual(python.wait(.5), {"message/message_1.db"})
                self.assertEqual(rust.wait(.5), {"message/message_1.db"})
                for watcher in (python, rust):
                    with mock.patch.object(watcher, "_read_events", side_effect=[
                        [(-1, _IN_Q_OVERFLOW, b"")], [],
                    ]):
                        self.assertEqual(watcher._drain(), set())
                    self.assertTrue(watcher.consume_force_full_scan())
                    self.assertFalse(watcher.consume_force_full_scan())
            finally:
                py_fd, rust_fd = python._fd, rust._fd
                python.close()
                rust.close()
                for fd in (py_fd, rust_fd):
                    with self.assertRaises(OSError):
                        os.fstat(fd)
