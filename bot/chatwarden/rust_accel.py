"""Feature gates and compatibility checks for the optional Rust extension."""
from __future__ import annotations

import ctypes
import os
import warnings
from functools import lru_cache

_FEATURES = frozenset(
    part.strip() for part in os.getenv("CW_RUST_ACCEL", "").split(",") if part.strip()
)


@lru_cache(maxsize=1)
def _load():
    try:
        import _rust_accel
    except ImportError:
        warnings.warn("Rust acceleration requested but the extension could not be loaded",
                      RuntimeWarning, stacklevel=2)
        return None
    return _rust_accel


@lru_cache(maxsize=1)
def _sqlite_compatible():
    # A separately linked SQLite library would not share Python's lock
    # bookkeeping. The symbol must resolve to the exact same address.
    import _sqlite3

    try:
        library = ctypes.CDLL(getattr(_sqlite3, "__file__", None))
        address = ctypes.cast(library.sqlite3_open_v2, ctypes.c_void_p).value
        return address == _load().sqlite_identity()
    except (AttributeError, OSError):
        return False


def accelerator(feature):
    if feature not in _FEATURES:
        return None
    extension = _load()
    if extension is None:
        return None
    if feature == "sqlite" and not _sqlite_compatible():
        return None
    if feature == "wal" and not hasattr(extension, "Inotify"):
        return None
    return extension
