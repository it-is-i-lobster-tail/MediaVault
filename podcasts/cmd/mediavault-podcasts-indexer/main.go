// The podcast indexer only inspects local staging files; it has no network client.
package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"syscall"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/podcasts/feed"
)

const prog = "mediavault-podcasts-indexer"

func main() {
	stage := flag.String("staging", "/staging", "read-only batch volume")
	reports := flag.String("reports", "/reports", "writable report volume")
	requests := flag.String("requests", "", "optional read-only online acknowledgment volume")
	ffprobe := flag.String("ffprobe", "/usr/bin/ffprobe", "pinned, file-only ffprobe")
	flag.Parse()
	level, format, err := logging.Settings(os.Getenv)
	if err != nil {
		os.Exit(logging.Report(os.Stderr, prog, err))
	}
	log := logging.New(os.Stderr, level, format, prog)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if e := podfeed.PruneReports(*stage, *reports, *requests); e != nil {
		log.Error("podcast report pruning failed", "error", e)
		cancel()
		os.Exit(1)
	}
	if e := podfeed.Inspect(ctx, *stage, *reports, *ffprobe); e != nil {
		log.Error("podcast inspection failed", "error", e)
		cancel()
		os.Exit(1)
	}
}
