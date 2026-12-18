// Package scan holds the video kinds' classifiers (movies, shows, YouTube)
// for the shared scan framework (shared/scan), and what they do beyond it:
// write items and media files through the library store, probe files and
// index their keyframes through the media worker, and make artwork. It is
// the only writer of items and media files.
//
// The classifiers are pure functions of a folder tree and small sidecar
// texts (movies.go, shows.go, youtube.go); apply.go writes a plan in one
// short transaction per top-level item, probe.go and artwork.go run after
// it. No transaction is ever held across a worker call or file read.
package scan

import (
	"errors"
	"log/slog"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// Deps is everything the video scans need.
type Deps struct {
	Store  *library.Store
	Worker *worker.Client
	// Roots maps a media root name to its absolute directory, the same
	// names the worker is configured with.
	Roots map[string]string
	// DataDir is MediaVault's data directory; artwork is written below it.
	DataDir string
	Logger  *slog.Logger

	// Concurrency caps simultaneous worker requests per scan; 0 means 3.
	Concurrency int
	// RetryBase is the first back-off delay after a busy or failed worker
	// request; 0 means 250ms. Tests make it small.
	RetryBase time.Duration
	// MissingGrace is the framework's grace for unattended scans
	// (scanfw.Deps.MissingGrace).
	MissingGrace time.Duration
}

// New returns the scan service of the video libraries: the shared
// framework with the movie, show and YouTube classifiers.
func New(deps Deps) (*scanfw.Service, error) {
	if deps.Store == nil {
		return nil, errors.New("scan: a store is required")
	}
	if deps.Concurrency <= 0 {
		deps.Concurrency = 3
	}
	if deps.RetryBase <= 0 {
		deps.RetryBase = 250 * time.Millisecond
	}
	d := &deps
	return scanfw.New(scanfw.Deps{
		Store: deps.Store,
		Classifiers: map[string]scanfw.Classifier{
			library.KindMovies:  &classifier{deps: d, classify: ClassifyMovies},
			library.KindShows:   &classifier{deps: d, classify: ClassifyShows},
			library.KindYouTube: &classifier{deps: d, classify: ClassifyYouTube},
		},
		Roots: deps.Roots, Logger: deps.Logger, MissingGrace: deps.MissingGrace,
	})
}

// testHook, when set (by tests only), runs at fixed points of a scan with
// the phase and a path: "classify" with each folder's report path in the
// scan's goroutine, "probe" and "image" with a file's report path in the
// worker goroutines before each request. It lets tests inject panics.
var testHook func(phase, path string)

func hook(phase, path string) {
	if testHook != nil {
		testHook(phase, path)
	}
}

// ArtworkRelPath is where an artwork size lives relative to the data
// directory: artwork/<first two characters of id>/<id>-<s|m|l>.jpg.
// size is "small", "medium" or "large"; ok is false for anything else or
// for an id that is not a plain UUID.
func ArtworkRelPath(artworkID, size string) (rel string, ok bool) {
	suffix, ok := ArtworkFileSuffix(size)
	if !ok {
		return "", false
	}
	if len(artworkID) != 36 {
		return "", false
	}
	for i := 0; i < len(artworkID); i++ {
		c := artworkID[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c == '-') {
			return "", false
		}
	}
	return "artwork/" + artworkID[:2] + "/" + artworkID + suffix, true
}

// ArtworkFileSuffix is how the file name of an artwork size ends ("-s.jpg"
// for "small"); ok is false for an unknown size. The warm-up selects the
// grid sizes by it.
func ArtworkFileSuffix(size string) (suffix string, ok bool) {
	switch size {
	case "small":
		return "-s.jpg", true
	case "medium":
		return "-m.jpg", true
	case "large":
		return "-l.jpg", true
	}
	return "", false
}
