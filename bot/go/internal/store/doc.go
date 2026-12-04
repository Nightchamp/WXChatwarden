// Package store is the message store layer of the bot: the database
// backends (plain files or a Python backend reached through
// internal/pybridge), the reader that turns message rows into events, the
// message-format helpers and the WAL watcher. It follows the Python modules
// db_backend.py, db_reader.py, msgfmt.py and wal_watcher.py. The reader
// reports the names it learns through the NameSink given to NewMessageDb, so
// this package does not depend on the bot.
package store
