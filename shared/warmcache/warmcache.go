// Package warmcache reads small files that every grid asks for once after
// start-up, so that the OS page cache holds them before the first client
// does. A restart otherwise leaves every thumbnail cold, and the first
// scroll through a library waits on the disk for each one.
//
// It reads through an *os.Root, one file at a time across the whole
// process, pausing between files, within a byte budget, and stops when
// its context ends. It never fails: whatever it could not read is merely
// left cold.
package warmcache

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
)

// DefaultBudget is the byte budget when the setting is left unset: enough
// for the grid sizes of a large library, small next to the RAM the server
// is expected to have.
const DefaultBudget int64 = 2 << 30

// DefaultDelay is how long after start-up a warm-up begins: the server
// opens its listener and answers its first requests first.
const DefaultDelay = 10 * time.Second

// DefaultPause is the pause between two files. Requests that need the
// disk meanwhile get it; at about a millisecond a file a large library is
// still warm within minutes.
const DefaultPause = time.Millisecond

// Options describe one warm-up.
type Options struct {
	// Label names the warm-up in its log line ("video artwork").
	Label string
	// Dir is the directory below the root to walk, slash-separated
	// ("artwork").
	Dir string
	// Suffixes select the files to read by the end of their name, in
	// priority order: every file of the first suffix is read before any
	// of the second, so a budget that runs out leaves the larger sizes
	// cold, not the smaller ones.
	Suffixes []string
	// Budget is the most bytes read; 0 turns the warm-up off.
	Budget int64
	// Delay is waited before the first file; Pause between files. Zero
	// means none (tests); callers pass DefaultDelay and DefaultPause.
	Delay time.Duration
	Pause time.Duration
	// Logger takes the one line said when done; nil logs nothing.
	Logger *slog.Logger
}

// Result is what a warm-up did.
type Result struct {
	Files    int
	Bytes    int64
	Duration time.Duration
	// Full reports that the budget stopped it; Stopped that its context
	// did.
	Full    bool
	Stopped bool
}

// turn lets one file be read at a time in the whole process, whichever
// warm-up it belongs to: the warm-ups of two products share one disk.
var turn = make(chan struct{}, 1)

// errFull ends a walk once the budget is spent.
var errFull = errors.New("budget spent")

// Warm reads the files Options select below root, logs one line and
// returns what it did. With a zero budget it returns at once and logs
// nothing.
func Warm(ctx context.Context, root *os.Root, o Options) Result {
	var r Result
	if o.Budget <= 0 || root == nil {
		return r
	}
	log := o.Logger
	if log == nil {
		log = logging.Discard()
	}
	if !sleep(ctx, o.Delay) {
		return r
	}
	start := time.Now()
	fsys := root.FS()
	buf := make([]byte, 64<<10)
	dir := o.Dir
	if dir == "" {
		dir = "."
	}
	for _, suffix := range o.Suffixes {
		err := fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				// An unreadable directory is skipped, not the warm-up.
				if d != nil && d.IsDir() && p != dir {
					return fs.SkipDir
				}
				return err
			}
			// Only regular files: a link is never followed, whether it
			// points inside the root or (refused by the root anyway)
			// out of it.
			if d.IsDir() || !d.Type().IsRegular() || !strings.HasSuffix(path.Base(p), suffix) {
				return nil
			}
			n, err := readOne(ctx, root, p, o.Budget-r.Bytes, buf)
			r.Bytes += n
			switch {
			case errors.Is(err, errFull):
				return errFull
			case err != nil:
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return nil
			}
			r.Files++
			if !sleep(ctx, o.Pause) {
				return ctx.Err()
			}
			return nil
		})
		if errors.Is(err, errFull) {
			r.Full = true
			break
		}
		if ctx.Err() != nil {
			r.Stopped = true
			break
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn("warm-up: walk", "warmup", o.Label, "error", logging.Pathless(err))
		}
	}
	r.Duration = time.Since(start)
	log.Info("warm-up done", "warmup", o.Label, "files", r.Files, "bytes", r.Bytes,
		"duration_ms", r.Duration.Milliseconds(), "budget_reached", r.Full, "stopped", r.Stopped)
	return r
}

// readOne reads the file at p once, if it fits in the budget left. It
// returns the bytes read and errFull when the file does not fit.
func readOne(ctx context.Context, root *os.Root, p string, left int64, buf []byte) (int64, error) {
	select {
	case turn <- struct{}{}:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	defer func() { <-turn }()
	f, err := root.Open(p)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	// The entry was listed as a regular file; a link put in its place
	// since is opened only if it stays in the root, and is not read.
	if !st.Mode().IsRegular() {
		return 0, errors.New("not a regular file")
	}
	if st.Size() > left {
		return 0, errFull
	}
	// The limit holds even for a file that grew since its stat.
	lr := io.LimitReader(f, left)
	var n int64
	for {
		m, err := lr.Read(buf)
		n += int64(m)
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return n, err
		}
	}
}

// sleep waits d unless ctx ends first; it reports whether ctx is still
// live.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// Start runs Warm on root in the background and closes root when done.
// wait blocks until it has finished; it finishes soon after ctx ends.
func Start(ctx context.Context, root *os.Root, o Options) (wait func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer root.Close()
		Warm(ctx, root, o)
	}()
	return func() { <-done }
}
