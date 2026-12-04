// Package cw is the Go implementation of the bot. Its files follow the
// modules of the Python package bot/chatwarden (a large module is split
// into several files named after it); names of module-level constants and
// helpers are kept from the Python source so the two can be read side by
// side. Lower layers live in their own packages: internal/pyrt (runtime
// helpers), internal/pybridge (the Python helper process) and
// internal/store (the message store).
package cw
