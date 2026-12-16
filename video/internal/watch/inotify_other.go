//go:build !linux

package watch

import (
	"errors"
	"log/slog"
	"sync/atomic"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// inotifyAvailable reports whether this platform has an inotify backend.
const inotifyAvailable = false

// startInotify is Linux only; elsewhere every library is polled.
func startInotify(*slog.Logger, map[string]string, []library.Folder, *budget, func()) (inotifier, error) {
	return nil, errors.New("inotify is Linux only")
}

// budget is the inotify watch cap; nothing here takes from it.
type budget struct{ left atomic.Int64 }
