package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"

	"syscall"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

const prog = "mediavault-catalog-indexer"

// usage prints a command-line mistake the way every binary does: one
// prefixed line, exit 2.
func usage(msg string) int {
	fmt.Fprintf(os.Stderr, "%s: %s\n", prog, msg)
	return 2
}

type config struct {
	MediaRoots map[string]string `json:"media_roots"`
	Exchange   string            `json:"exchange_dir"`
}

func readConfig(path string) (config, error) {
	var cfg config
	f, err := os.Open(path)
	if err != nil {
		return cfg, errors.New("cannot read indexer configuration")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if err != nil || len(data) > 1<<20 || json.Unmarshal(data, &cfg) != nil {
		return cfg, errors.New("invalid indexer configuration")
	}
	return cfg, nil
}
func run(ctx context.Context, log *slog.Logger) int {
	ffprobe := flag.String("ffprobe", "/usr/bin/ffprobe", "absolute path to pinned local-media ffprobe")
	ffmpeg := flag.String("ffmpeg", "/usr/bin/ffmpeg", "absolute path to local ffmpeg for embedded music artwork (optional)")
	flag.Parse()
	if flag.NArg() != 0 {
		return usage("unexpected indexer arguments")
	}
	cfg, err := readConfig(os.Getenv("MEDIAVAULT_AUDIO_CONFIG"))
	if err != nil {
		return usage("invalid indexer configuration")
	}
	entries, err := catalog.ReadInventory(cfg.Exchange)
	if err != nil {
		return usage("invalid scan inventory")
	}
	status := 0
	for _, r := range entries {
		dir, err := r.Resolve(cfg.MediaRoots)
		if err != nil {
			status = 1
			continue
		}
		if ctx.Err() != nil {
			return 1
		}
		m, err := catalog.Scan(ctx, catalog.ScanOptions{LibraryID: r.ID, Root: dir, Exchange: cfg.Exchange, FFprobe: *ffprobe, FFmpeg: *ffmpeg, Kind: r.Kind, Primary: true, Marker: r.Marker})
		if err != nil {
			// Never leak raw paths or media properties through shared workload logs.
			log.Error("catalog scan failed; inspect mount marker, exchange state, scanner availability and limits", "library_id", r.ID, "kind", r.Kind)
			status = 1
			continue
		}
		log.Info("catalog scan finished", "library_id", r.ID, "kind", r.Kind, "generation", m.Generation,
			"books", len(m.Books), "tracks", len(m.Tracks), "file_errors", len(m.Errors))
	}
	return status
}

func main() {
	level, format, err := logging.Settings(os.Getenv)
	if err != nil {
		os.Exit(logging.Report(os.Stderr, prog, err))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, logging.New(os.Stderr, level, format, prog))
	stop()
	os.Exit(code)
}
