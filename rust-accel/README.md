# Optional Rust acceleration trial

Build on Linux with Rust 1.94 or later, a C linker, and the SQLite development
package for the system's shared SQLite library (`libsqlite3-dev` on Debian/
Ubuntu). The Rust module uses Python's stable ABI for CPython 3.12 and later.

```sh
cargo build --release --locked --manifest-path rust-accel/Cargo.toml
mkdir -p /tmp/chatwarden-rust-trial
cp rust-accel/target/release/lib_rust_accel.so /tmp/chatwarden-rust-trial/_rust_accel.abi3.so
export PYTHONPATH="/tmp/chatwarden-rust-trial${PYTHONPATH:+:$PYTHONPATH}"
python3 -m unittest tests.test_rust_accel -v
python3 -m tools.bench_rust_accel
```

To try the paths in the Bot, start an offline demo or a test instance with the
extension on its `PYTHONPATH` and set `CW_RUST_ACCEL` to a comma-separated
subset of `type49,emoticon,sqlite,wal`. An empty setting uses the existing
Python paths.

| Feature | Trial scope |
| --- | --- |
| `type49` | Parse readable app-message XML into typed parts. Keep the existing Python renderer, item count, display limits and fallback for unsupported XML. Group/private app context can use type and detail from one parse. |
| `emoticon` | Build the four-frame contact sheet from already-readable GIF/animated WebP input with the default layout and a separate trial cache namespace. Other formats, custom JPEG settings, decoder errors, and images beyond the dimension/frame/memory budget use the existing path. JPEG encoders may produce different bytes. |
| `sqlite` | Fetch group and private cursor deltas only for the built-in plain SQLite backend. Use a read-only connection and the same shared SQLite library instance as Python. Other backends and Python installations with a different or statically linked SQLite use the existing reader. |
| `wal` | Own the Linux inotify descriptor and read its event batches. Python still maps filenames to shards, settles the wake-up, and performs the full-scan fallback. |

The tests use invented message bodies, a synthetic SQLite WAL, generated
animations and temporary directories. The benchmark reports component
medians; it does not simulate networking, media arrival, model execution or
chat sending.
