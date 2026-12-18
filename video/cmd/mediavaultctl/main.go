// Command mediavaultctl is the MediaVault command-line client: admin commands and the
// scripted end-to-end checks. See internal/ctl.
package main

import (
	"context"
	"os"
	"os/signal"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/ctl"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := ctl.Run(ctx, os.Args[1:], ctl.Env{})
	stop()
	os.Exit(code)
}
