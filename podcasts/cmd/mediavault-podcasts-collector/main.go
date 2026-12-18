package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/it-is-i-lobster-tail/mediavault/podcasts/feed"
)

func main() {
	stage := flag.String("staging", "/staging", "writable batch volume")
	state := flag.String("state", "/collector-state", "private writable checkpoint volume")
	registry := flag.String("registry", "/config/podcast-origins.json", "read-only private origin registry")
	requests := flag.String("requests", "/requests", "read-only requests and acknowledgments volume")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if e := podfeed.Collect(ctx, *registry, *stage, *state, *requests); e != nil {
		log.Fatal(e)
	}
}
