package server

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/scan"
)

// lockedBuffer is a log sink the test reads while the watcher writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  []byte
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b = append(l.b, p...)
	return len(p), nil
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return string(l.b)
}

// TestWatchNeverDestroysAnUnmountedLibrary wires the store, the scan
// service (with the configured missing grace) and the watcher as serve
// does, and checks that the watcher on its own never costs a library its
// items when its storage goes away: an emptied folder is
// folder_unavailable and nothing changes; a partial unmount (under the 20
// files of the mass_missing brake) marks the files missing, and every
// later watch scan keeps them through the grace.
func TestWatchNeverDestroysAnUnmountedLibrary(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: polls the file system")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	data, media := t.TempDir(), t.TempDir()
	const films = 10
	for i := range films {
		name := fmt.Sprintf("Film %d (%d)", i, 2000+i)
		p := filepath.Join(media, "films", name, name+".mkv")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.LoadServer(func(k string) string {
		return map[string]string{
			"MEDIAVAULT_DATA_DIR":                  data,
			"MEDIAVAULT_STORE":                     "fs",
			"MEDIAVAULT_STORE_DIR":                 t.TempDir(),
			"MEDIAVAULT_MEDIA_ROOTS":               "m=" + media,
			"MEDIAVAULT_VIDEO_WATCH":               "poll",
			"MEDIAVAULT_VIDEO_WATCH_POLL_INTERVAL": "1s",
			"MEDIAVAULT_VIDEO_WATCH_QUIET":         "200ms",
			"MEDIAVAULT_VIDEO_SCAN_INTERVAL":       "0",
		}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Watch.MissingGrace != config.DefaultScanMissingGrace {
		t.Fatalf("missing grace %v", cfg.Watch.MissingGrace)
	}
	var logs lockedBuffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	d, err := db.Open(ctx, cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	store := librarytest.NewStore(d, nil)
	scans, err := scan.New(scan.Deps{Store: store, Roots: cfg.RootMap(), DataDir: cfg.DataDir, Logger: log, MissingGrace: cfg.Watch.MissingGrace})
	if err != nil {
		t.Fatal(err)
	}
	lib, err := librarytest.CreateLibrary(ctx, store, "Films", library.KindMovies, []library.Folder{{Root: "m", Path: "films"}})
	if err != nil {
		t.Fatal(err)
	}
	first, err := scans.Start(ctx, lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := scans.Wait(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	items := countRows(t, d, `SELECT count(*) FROM items WHERE library_id=?`, lib.ID)
	if items != films || countRows(t, d, `SELECT count(*) FROM media_files`) != films {
		t.Fatalf("first scan: %d items", items)
	}
	var filmItems []string
	rows, err := d.Query(`SELECT id FROM items WHERE library_id=?`, lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		filmItems = append(filmItems, id)
	}
	rows.Close()
	waitWatch, err := startWatching(ctx, cfg, store, scans, log)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		waitWatch()
		cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer ccancel()
		scans.Close(cctx)
	}()

	// The watcher logs "watching library" once its first listing is taken.
	// A change made before that is judged by file times against the first
	// scan's start, and the kernel's coarse clock can date a change made
	// within a few milliseconds of it at or before it; so move the films
	// only once the baseline exists, and the polling sees the change.
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(logs.String(), "watch: watching library"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the watcher took no baseline within 10s; log:\n%s", logs.String())
		}
	}

	seen := map[string]bool{first.ID: true}
	// nextWatchScan waits for a watch scan not seen before to end.
	nextWatchScan := func(what string) scanfw.Scan {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			page, err := store.ListScans(ctx, lib.ID, library.Page{})
			if err != nil {
				t.Fatal(err)
			}
			for _, sc := range page.Scans {
				if seen[sc.ID] || sc.State == scanfw.Queued || sc.State == scanfw.Running {
					continue
				}
				seen[sc.ID] = true
				if sc.Trigger != scanfw.TriggerWatch {
					t.Fatalf("%s: a %s scan ran", what, sc.Trigger)
				}
				return sc
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s: no watch scan within 30s; log:\n%s", what, logs.String())
		return scanfw.Scan{}
	}
	codes := func(sc scanfw.Scan) map[string]int {
		page, err := store.ListScanEntries(ctx, sc.ID, "", library.Page{Limit: 200})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]int{}
		for _, e := range page.Entries {
			out[e.Code]++
		}
		return out
	}
	wantKept := func(what string, missing int) {
		t.Helper()
		for _, id := range filmItems {
			if countRows(t, d, `SELECT count(*) FROM items WHERE id=?`, id) != 1 {
				t.Fatalf("%s: item %s of a film is gone", what, id)
			}
		}
		if n := countRows(t, d, `SELECT count(*) FROM media_files WHERE rel_path LIKE 'Film %'`); n != films {
			t.Fatalf("%s: %d media files, want %d", what, n, films)
		}
		if n := countRows(t, d, `SELECT count(*) FROM media_files WHERE missing_since IS NOT NULL`); n != missing {
			t.Fatalf("%s: %d files missing, want %d", what, n, missing)
		}
	}
	mv := func(from, to string) {
		t.Helper()
		if err := os.Rename(filepath.Join(media, from), filepath.Join(media, to)); err != nil {
			t.Fatal(err)
		}
	}

	// The folder emptied (an unmounted share shows its empty mount point).
	if err := os.Mkdir(filepath.Join(media, "stash"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range films {
		name := fmt.Sprintf("Film %d (%d)", i, 2000+i)
		mv("films/"+name, "stash/"+name)
	}
	for pass := range 2 {
		sc := nextWatchScan("emptied folder")
		if codes(sc)[scanfw.CodeFolderUnavailable] == 0 {
			t.Fatalf("emptied folder: no folder_unavailable entry: %v", codes(sc))
		}
		wantKept("emptied folder", 0)
		if pass == 0 {
			// Another change in the emptied folder: still nothing changes.
			if err := os.Mkdir(filepath.Join(media, "films", "Incoming"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Remounted, then a partial unmount: 3 of 10 files go away.
	if err := os.Remove(filepath.Join(media, "films", "Incoming")); err != nil {
		t.Fatal(err)
	}
	for i := range films {
		name := fmt.Sprintf("Film %d (%d)", i, 2000+i)
		mv("stash/"+name, "films/"+name)
	}
	nextWatchScan("remounted")
	wantKept("remounted", 0)
	for i := range 3 {
		name := fmt.Sprintf("Film %d (%d)", i, 2000+i)
		mv("films/"+name, "stash/"+name)
	}
	nextWatchScan("partial unmount")
	wantKept("partial unmount", 3)
	// Every later watch scan keeps them: they have not been missing for
	// the grace.
	for i := range 3 {
		if err := os.WriteFile(filepath.Join(media, "films", fmt.Sprintf("Extra %d (2020).mkv", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		sc := nextWatchScan("within the grace")
		if sc.FilesRemoved != 0 || sc.ItemsRemoved != 0 {
			t.Fatalf("watch scan %d within the grace removed: %+v", i, sc.Counters)
		}
		if codes(sc)[scanfw.CodeMissingGrace] != 3 {
			t.Fatalf("watch scan %d: missing_grace entries %v", i, codes(sc))
		}
		wantKept("within the grace", 3)
	}
	// Back: the same items, nothing missing.
	for i := range 3 {
		name := fmt.Sprintf("Film %d (%d)", i, 2000+i)
		mv("stash/"+name, "films/"+name)
	}
	nextWatchScan("back")
	wantKept("back", 0)
}

func countRows(t *testing.T, d *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := d.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}
