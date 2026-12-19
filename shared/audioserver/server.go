// Package server composes music, audiobooks and podcasts over the shared
// audio core for the MediaVault server.
package audioserver

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audiobooks"
	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/music"
	"github.com/it-is-i-lobster-tail/mediavault/podcasts"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/downloads"
)

type (
	Config          = audiocore.Config
	PodcastConfig   = audiocore.PodcastConfig
	PodcastSource   = audiocore.PodcastSource
	TranscodeConfig = audiocore.TranscodeConfig
)

// App is the core with the registered modules. Handler, Healthy, Close and
// the other core methods are promoted.
type App struct {
	*audiocore.App
	Audiobooks *audiobook.Module
	Podcasts   *podcast.Module
	Music      *music.Module
	Downloads  *downloads.Module
}

type modules struct {
	audiobooks *audiobook.Module
	podcasts   *podcast.Module
	music      *music.Module
	downloads  *downloads.Module
}

func newModules() modules {
	return modules{audiobook.New(), podcast.New(), music.New(), downloads.New()}
}

// list is the registration order: the order in which shared providers
// (continue, bookmarks) are consulted. Downloads comes after the media
// modules: it depends on them only through core's dispatch.
func (m modules) list() []audiocore.Module {
	return []audiocore.Module{m.audiobooks, m.podcasts, m.music, m.downloads}
}

// Modules returns fresh instances of every module in registration order.
func Modules() []audiocore.Module { return newModules().list() }

// LoadConfig reads and validates the configuration file.
func LoadConfig(path string) (Config, error) { return audiocore.LoadConfig(path) }

// Open attaches music, audiobooks and podcasts to d, the server's
// database, logging to log. The caller closes the App before d.
func Open(c Config, d *sql.DB, acc *access.Service, log *slog.Logger) (*App, error) {
	m := newModules()
	a, e := audiocore.Open(c, d, acc, log, m.list()...)
	if e != nil {
		return nil, e
	}
	return &App{a, m.audiobooks, m.podcasts, m.music, m.downloads}, nil
}

// ImportPodcasts runs podcast report ingestion (a no-op without podcasts).
func (a *App) ImportPodcasts(ctx context.Context) error { return a.Podcasts.ImportPodcasts(ctx) }

// Run imports published library manifests and podcast reports once a
// minute until ctx ends; the artwork warm-up runs beside it and is waited
// for on the way out.
func (a *App) Run(ctx context.Context) {
	warmed := make(chan struct{})
	go func() { defer close(warmed); a.WarmArtwork(ctx) }()
	defer func() { <-warmed }()
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		a.RefreshInventory(ctx)
		a.SweepAccess(ctx)
		for lib, folder := range a.Folders() {
			if folder.Root == "" {
				continue
			}
			if ctx.Err() != nil {
				return
			}
			scanCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
			e := a.Import(scanCtx, lib)
			cancel()
			if e != nil && !errors.Is(e, os.ErrNotExist) {
				a.Log.Warn("catalog_import_failed", "library_id", lib)
			}
		}
		if a.C.Podcasts != nil {
			pctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
			if e := a.ImportPodcasts(pctx); e != nil && ctx.Err() == nil {
				a.Log.Warn("podcast_import_failed")
			}
			cancel()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
