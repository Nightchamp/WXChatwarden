// Command chatwarden-bot is the Go port of bot/bot.py: it runs the
// DB-native ingest runtime until a fatal error, then exits non-zero so the
// container supervisor restarts the bot child.
package main

import (
	"fmt"
	"os"

	"wxchatwarden/bot/internal/cw"
)

func main() {
	if err := cw.Main(); err != nil {
		fmt.Fprintf(os.Stderr, "[bot] fatal: %s: %v\n", cw.ErrName(err), err)
		os.Exit(1)
	}
}
