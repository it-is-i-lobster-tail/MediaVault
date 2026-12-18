package config

import (
	"fmt"
	"log/slog"
	"strconv"
	"time"
)

// Watch modes (MEDIAVAULT_VIDEO_WATCH).
const (
	// WatchAuto uses inotify on Linux, with a slow poll of every library as
	// a net for changes inotify cannot see (an NFS server changed by other
	// clients, a watch limit reached); elsewhere it polls.
	WatchAuto = "auto"
	// WatchPoll only polls.
	WatchPoll = "poll"
	// WatchOff does not watch; scheduled and manual scans still run.
	WatchOff = "off"
)

// Watch configures the file watcher and the scan schedule.
type Watch struct {
	// Mode is WatchAuto, WatchPoll or WatchOff.
	Mode string
	// PollInterval is how often a polled library folder is listed.
	PollInterval time.Duration
	// Quiet is how long a library must see no change before the watcher
	// starts its scan.
	Quiet time.Duration
	// MaxDirs caps the directories watched with inotify, over all
	// libraries; folders beyond it are polled.
	MaxDirs int
	// ScanInterval is the period of scheduled scans; 0 turns them off.
	ScanInterval time.Duration
	// MissingGrace is how long a file must have been missing before a scan
	// nobody asked for (trigger watch or schedule) deletes it; 0 deletes on
	// the second scan that cannot find it, as a manual scan does.
	MissingGrace time.Duration
}

// Watch defaults and limits.
const (
	DefaultWatchPollInterval = 60 * time.Second
	DefaultWatchQuiet        = 30 * time.Second
	DefaultWatchMaxDirs      = 100_000
	DefaultScanInterval      = 24 * time.Hour
	DefaultScanMissingGrace  = 24 * time.Hour

	// MinWatchPollInterval keeps a poll from listing large trees back to
	// back.
	MinWatchPollInterval = time.Second
	// MinScanInterval keeps scheduled scans from running back to back.
	MinScanInterval = time.Minute
	// MaxWatchQuiet bounds how long a change may wait for its scan.
	MaxWatchQuiet = time.Hour
	// MaxScanMissingGrace bounds how long a vanished file may be kept by
	// unattended scans.
	MaxScanMissingGrace = 30 * 24 * time.Hour
	// MaxWatchMaxDirs bounds the watch cap (a watch costs about 1 KiB of
	// kernel memory).
	MaxWatchMaxDirs = 10_000_000
)

// loadWatch reads the watch and schedule variables, reporting every problem
// through add.
func loadWatch(get func(string) string, add func(error)) Watch {
	w := Watch{
		Mode:         WatchAuto,
		PollInterval: DefaultWatchPollInterval,
		Quiet:        DefaultWatchQuiet,
		MaxDirs:      DefaultWatchMaxDirs,
		ScanInterval: DefaultScanInterval,
		MissingGrace: DefaultScanMissingGrace,
	}
	switch v := get("MEDIAVAULT_VIDEO_WATCH"); v {
	case "":
	case WatchAuto, WatchPoll, WatchOff:
		w.Mode = v
	default:
		add(errf("MEDIAVAULT_VIDEO_WATCH", "want auto, poll or off, got %q", v))
	}
	duration := func(name string, dst *time.Duration, min, max time.Duration, zeroOK bool) {
		v := get(name)
		if v == "" {
			return
		}
		d, err := time.ParseDuration(v)
		switch {
		case err != nil:
			add(errf(name, "want a duration such as 30s, 10m or 24h, got %q", v))
		case d == 0 && zeroOK:
			*dst = 0
		case d < min || (max > 0 && d > max):
			if max > 0 {
				add(errf(name, "want a duration from %s to %s, got %q", min, max, v))
			} else if zeroOK {
				add(errf(name, "want 0 (off) or a duration of at least %s, got %q", min, v))
			} else {
				add(errf(name, "want a duration of at least %s, got %q", min, v))
			}
		default:
			*dst = d
		}
	}
	duration("MEDIAVAULT_VIDEO_WATCH_POLL_INTERVAL", &w.PollInterval, MinWatchPollInterval, 0, false)
	duration("MEDIAVAULT_VIDEO_WATCH_QUIET", &w.Quiet, 0, MaxWatchQuiet, true)
	duration("MEDIAVAULT_VIDEO_SCAN_INTERVAL", &w.ScanInterval, MinScanInterval, 0, true)
	duration("MEDIAVAULT_VIDEO_SCAN_MISSING_GRACE", &w.MissingGrace, 0, MaxScanMissingGrace, true)
	if v := get("MEDIAVAULT_VIDEO_WATCH_MAX_DIRS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > MaxWatchMaxDirs {
			add(errf("MEDIAVAULT_VIDEO_WATCH_MAX_DIRS", "want an integer from 0 to %d, got %q", MaxWatchMaxDirs, v))
		} else {
			w.MaxDirs = n
		}
	}
	return w
}

// LogValue prints the watch settings.
func (w Watch) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("mode", w.Mode),
		slog.String("poll_interval", w.PollInterval.String()),
		slog.String("quiet", w.Quiet.String()),
		slog.Int("max_dirs", w.MaxDirs),
		slog.String("scan_interval", w.ScanInterval.String()),
		slog.String("missing_grace", w.MissingGrace.String()),
	)
}

// String prints the watch settings on one line.
func (w Watch) String() string {
	return fmt.Sprintf("mode=%s poll_interval=%s quiet=%s max_dirs=%d scan_interval=%s missing_grace=%s",
		w.Mode, w.PollInterval, w.Quiet, w.MaxDirs, w.ScanInterval, w.MissingGrace)
}
