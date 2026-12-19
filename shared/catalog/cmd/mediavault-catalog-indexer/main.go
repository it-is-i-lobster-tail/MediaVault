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
	"sort"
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

// config reads the indexer's members of the shared configuration: every
// library's primary root and media kind, additional (music) roots of mixed
// libraries, and the exchange directory. Unknown members are ignored.
type config struct {
	Libraries    map[string]string            `json:"libraries"`
	LibraryKinds map[string]string            `json:"library_kinds"`
	LibraryRoots map[string]map[string]string `json:"library_roots"`
	Exchange     string                       `json:"exchange_dir"`
}

// root is one scan root: a library ID, its media kind and path.
type root struct {
	library, kind, path string
	primary             bool
}

func (c config) roots() []root {
	var out []root
	for id, path := range c.Libraries {
		if path == "" {
			continue // podcast-only library
		}
		kind := c.LibraryKinds[id]
		if kind == "" {
			kind = "audiobook"
		}
		out = append(out, root{id, kind, path, true})
		for k, p := range c.LibraryRoots[id] {
			out = append(out, root{id, k, p, false})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].library != out[j].library {
			return out[i].library < out[j].library
		}
		return out[i].primary && !out[j].primary
	})
	return out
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
	if len(cfg.Libraries) == 0 || len(cfg.Libraries) > 128 || cfg.Exchange == "" {
		return cfg, errors.New("invalid library map or exchange directory")
	}
	for id := range cfg.Libraries {
		if !catalog.ValidLibraryID(id) {
			return cfg, errors.New("invalid library ID")
		}
	}
	for id, k := range cfg.LibraryKinds {
		if _, ok := cfg.Libraries[id]; !ok || (k != "audiobook" && k != "music") {
			return cfg, errors.New("invalid library media kind")
		}
	}
	for id, extra := range cfg.LibraryRoots {
		for k := range extra {
			if _, ok := cfg.Libraries[id]; !ok || k != "music" || cfg.LibraryKinds[id] == "music" {
				return cfg, errors.New("invalid additional library root")
			}
		}
	}
	return cfg, nil
}

func run(ctx context.Context, log *slog.Logger) int {
	library := flag.String("library", "", "single library ID; otherwise read MEDIAVAULT_AUDIO_CONFIG")
	root := flag.String("root", "", "absolute library root")
	exchange := flag.String("exchange", "", "absolute shared exchange directory")
	ffprobe := flag.String("ffprobe", "/usr/bin/ffprobe", "absolute path to pinned local-media ffprobe")
	ffmpeg := flag.String("ffmpeg", "/usr/bin/ffmpeg", "absolute path to local ffmpeg for embedded music artwork (optional)")
	kind := flag.String("kind", "audiobook", "media kind of -root: audiobook or music")
	flag.Parse()
	if flag.NArg() != 0 {
		return usage("unexpected indexer arguments")
	}
	var cfg config
	if *library != "" {
		if !catalog.ValidLibraryID(*library) {
			return usage("invalid library ID")
		}
		if *kind != "audiobook" && *kind != "music" {
			return usage("invalid media kind")
		}
		cfg = config{Libraries: map[string]string{*library: *root}, LibraryKinds: map[string]string{*library: *kind}, Exchange: *exchange}
	} else {
		if *root != "" || *exchange != "" {
			return usage("library, root and exchange must be used together")
		}
		var err error
		cfg, err = readConfig(os.Getenv("MEDIAVAULT_AUDIO_CONFIG"))
		if err != nil {
			return logging.Report(os.Stderr, prog, fmt.Errorf("MEDIAVAULT_AUDIO_CONFIG: %w", err))
		}
	}
	status := 0
	for _, r := range cfg.roots() {
		if ctx.Err() != nil {
			return 1
		}
		m, err := catalog.Scan(ctx, catalog.ScanOptions{LibraryID: r.library, Root: r.path, Exchange: cfg.Exchange, FFprobe: *ffprobe, FFmpeg: *ffmpeg, Kind: r.kind, Primary: r.primary})
		if err != nil {
			// Never leak raw paths or media properties through shared workload logs.
			log.Error("catalog scan failed; inspect mount marker, exchange state, scanner availability and limits", "library_id", r.library, "kind", r.kind)
			status = 1
			continue
		}
		log.Info("catalog scan finished", "library_id", r.library, "kind", r.kind, "generation", m.Generation,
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
