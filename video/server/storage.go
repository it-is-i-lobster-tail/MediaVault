package server

import (
	"context"
	"log/slog"
	"os"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/shared/storagelayout"
	"github.com/it-is-i-lobster-tail/mediavault/shared/warmcache"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/scan"
)

// LayoutDirs are the directories the video server is configured with and
// the storage tier each belongs on (core/docs/storage-layout.md). The
// data directory holds the SQLite database, the keys, artwork and the
// subtitle cache, all fast-tier; an fs object store holds the encrypted
// objects, read in long runs, cold-tier.
func LayoutDirs(cfg Config) []storagelayout.Dir {
	dirs := []storagelayout.Dir{{Setting: "MEDIAVAULT_DATA_DIR", Path: cfg.DataDir, Tier: storagelayout.Fast}}
	if cfg.Store.Kind == config.StoreFS {
		dirs = append(dirs, storagelayout.Dir{Setting: "MEDIAVAULT_STORE_DIR", Path: cfg.Store.Dir, Tier: storagelayout.Cold})
	}
	for _, r := range cfg.Roots {
		dirs = append(dirs, storagelayout.Dir{Setting: "MEDIAVAULT_MEDIA_ROOTS " + r.Name, Path: r.Path, Tier: storagelayout.Cold, Media: true})
	}
	return dirs
}

// grid are the artwork sizes the apps' grids and rows show, smallest
// first, so a budget that runs out leaves the medium size cold rather
// than the small one.
var grid = []string{"small", "medium"}

// startArtworkWarm reads the grid sizes of artwork once in the
// background (MEDIAVAULT_VIDEO_ARTWORK_WARM_BYTES) and returns a wait for it.
func startArtworkWarm(ctx context.Context, cfg config.Server, log *slog.Logger) (wait func()) {
	if cfg.ArtworkWarm.Bytes <= 0 {
		return func() {}
	}
	root, err := os.OpenRoot(cfg.DataDir)
	if err != nil {
		log.Warn("artwork warm-up: open the data directory", "error", logging.Pathless(err))
		return func() {}
	}
	suffixes := make([]string, 0, len(grid))
	for _, size := range grid {
		s, _ := scan.ArtworkFileSuffix(size)
		suffixes = append(suffixes, s)
	}
	return warmcache.Start(ctx, root, warmcache.Options{
		Label: "video artwork", Dir: "artwork", Suffixes: suffixes, Budget: cfg.ArtworkWarm.Bytes,
		Delay: warmcache.DefaultDelay, Pause: warmcache.DefaultPause, Logger: log,
	})
}
