// The podcast indexer only inspects local staging files; it has no network client.
package main

import (
	"context"
	"flag"
	"github.com/it-is-i-lobster-tail/mediavault/podcasts/feed"
	"log"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	stage := flag.String("staging", "/staging", "read-only batch volume")
	reports := flag.String("reports", "/reports", "writable report volume")
	requests := flag.String("requests", "", "optional read-only online acknowledgment volume")
	ffprobe := flag.String("ffprobe", "/usr/bin/ffprobe", "pinned, file-only ffprobe")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if e := podfeed.PruneReports(*stage, *reports, *requests); e != nil {
		log.Fatal(e)
	}
	if e := podfeed.Inspect(ctx, *stage, *reports, *ffprobe); e != nil {
		log.Fatal(e)
	}
}
