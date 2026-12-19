// Package logging builds the one logger every MediaVault binary writes
// with, so that every line has the same shape whatever process wrote it:
// JSON (or text, for a person at a terminal) at the configured level,
// carrying service and version, with durations in milliseconds.
package logging

import (
	"io"
	"log/slog"
	"runtime/debug"
	"strings"
)

// Version is set with -ldflags "-X <this package>.Version=v0.1.0";
// otherwise the module version or VCS revision from the build info is used.
var Version = ""

// BuildVersion is the version the binary reports and every line carries.
func BuildVersion() string {
	if Version != "" {
		return Version
	}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	rev, dirty := "", false
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		return "dev"
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if dirty {
		rev += "-dirty"
	}
	return "dev-" + rev
}

// New is the logger of the process named service: format "text" writes
// slog's text lines, anything else JSON lines.
func New(w io.Writer, level slog.Level, format, service string) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level, ReplaceAttr: durationMS}
	var h slog.Handler
	if format == "text" {
		h = slog.NewTextHandler(w, opts)
	} else {
		h = slog.NewJSONHandler(w, opts)
	}
	return slog.New(h).With("service", service, "version", BuildVersion())
}

// Discard is a logger that writes nothing, for callers given none.
func Discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

// durationMS writes every time.Duration as whole milliseconds under a
// key ending in _ms, so that no reader has to guess between slog's
// nanoseconds in JSON and Go's "1.5s" in text.
func durationMS(_ []string, a slog.Attr) slog.Attr {
	if a.Value.Kind() != slog.KindDuration {
		return a
	}
	key := strings.TrimSuffix(a.Key, "_ms")
	if key == "" {
		key = "duration"
	}
	return slog.Int64(key+"_ms", a.Value.Duration().Milliseconds())
}
