package server

import (
	"context"
	"log/slog"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/watch"
)

// startWatching runs the file watcher and the scan schedule until ctx
// ends. It must start after the api server is built, so the scans it
// starts reach the event stream through the store's scan hook like an
// admin's. The returned wait blocks until the watcher has stopped; call it
// after ctx ends and before the scan service is closed.
func startWatching(ctx context.Context, cfg config.Server, store *library.Store, scans *scan.Service, log *slog.Logger) (wait func(), err error) {
	w, err := watch.New(watch.Deps{
		Libraries: store, Scans: scans, Roots: cfg.RootMap(),
		Options: watch.FromConfig(cfg.Watch), Logger: log,
	})
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := w.Run(ctx); err != nil {
			log.Error("watch: stopped", "err", err)
		}
	}()
	return func() { <-done }, nil
}
