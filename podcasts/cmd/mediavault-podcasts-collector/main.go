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

const prog = "mediavault-podcasts-collector"

func main() {
	stage := flag.String("staging", "/staging", "writable batch volume")
	state := flag.String("state", "/collector-state", "private writable checkpoint volume")
	registry := flag.String("registry", "/config/podcast-origins.json", "read-only private origin registry")
	requests := flag.String("requests", "/requests", "read-only requests and acknowledgments volume")
	flag.Parse()
	level, format, err := logging.Settings(os.Getenv)
	if err != nil {
		os.Exit(logging.Report(os.Stderr, prog, err))
	}
	log := logging.New(os.Stderr, level, format, prog)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	// The collector's errors are codes and origin ids, never URLs.
	if e := podfeed.Collect(ctx, *registry, *stage, *state, *requests); e != nil {
		log.Error("podcast collection failed", "error", e)
		cancel()
		os.Exit(1)
	}
}
