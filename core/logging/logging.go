// Package logging builds the one logger every MediaVault binary writes
// with, so that every line has the same shape whatever process wrote it:
// JSON (or text, for a person at a terminal) at the configured level,
// carrying service and version, with durations in milliseconds.
package logging

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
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
	opts := &slog.HandlerOptions{Level: level, ReplaceAttr: replaceAttr}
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

// replaceAttr keeps every key to one JSON type whoever logs it: a
// time.Duration is whole milliseconds under a key ending in _ms (not
// slog's nanoseconds in JSON or Go's "1.5s" in text), and a nil slice is
// an empty array, not null.
func replaceAttr(_ []string, a slog.Attr) slog.Attr {
	switch a.Value.Kind() {
	case slog.KindDuration:
		key := strings.TrimSuffix(a.Key, "_ms")
		if key == "" {
			key = "duration"
		}
		return slog.Int64(key+"_ms", a.Value.Duration().Milliseconds())
	case slog.KindAny:
		if v := reflect.ValueOf(a.Value.Any()); v.Kind() == reflect.Slice && v.IsNil() && v.Type().Elem().Kind() != reflect.Uint8 {
			return slog.Any(a.Key, []any{})
		}
	}
	return a
}

// Settings reads MEDIAVAULT_LOG_LEVEL (debug, info, warn or error; info
// when unset) and MEDIAVAULT_LOG_FORMAT (json or text; json when unset),
// the two settings every binary shares. A bad one is an error naming its
// variable; its default is returned with it.
func Settings(getenv func(string) string) (slog.Level, string, error) {
	var errs []error
	level := slog.LevelInfo
	switch v := strings.TrimSpace(getenv("MEDIAVAULT_LOG_LEVEL")); strings.ToLower(v) {
	case "", "info":
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		errs = append(errs, fmt.Errorf("MEDIAVAULT_LOG_LEVEL: want debug, info, warn or error, got %q", v))
	}
	format := "json"
	switch v := strings.ToLower(strings.TrimSpace(getenv("MEDIAVAULT_LOG_FORMAT"))); v {
	case "", "json":
	case "text":
		format = v
	default:
		errs = append(errs, fmt.Errorf("MEDIAVAULT_LOG_FORMAT: want json or text, got %q", v))
	}
	return level, format, errors.Join(errs...)
}

// Report prints a configuration error one line per problem, each prefixed
// with prog, and returns the exit code of a configuration error, 2. Every
// binary reports bad settings this way.
func Report(w io.Writer, prog string, err error) int {
	for _, l := range Lines(err) {
		fmt.Fprintf(w, "%s: %s\n", prog, l)
	}
	return 2
}

// Lines flattens a joined error into one line per problem.
func Lines(err error) []string {
	if err == nil {
		return nil
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		var out []string
		for _, e := range j.Unwrap() {
			out = append(out, Lines(e)...)
		}
		return out
	}
	return []string{strings.ReplaceAll(err.Error(), "\n", " ")}
}
