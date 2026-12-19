package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/librarykeys"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/events"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/scan"
)

// TestWatchWiring wires the services as serve does and checks the plan's
// promise end to end inside one process: a new file in a watched library
// folder starts a scan with trigger "watch", without a manual scan, and
// the library.changed event reaches a subscriber of the event stream.
func TestWatchWiring(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: polls the file system")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	data, media := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(media, "films"), 0o755); err != nil {
		t.Fatal(err)
	}
	keyFile := testKeyFile(t)
	cfg, err := config.LoadServer(func(k string) string {
		return map[string]string{
			"MEDIAVAULT_DATA_DIR":                  data,
			"MEDIAVAULT_STORE":                     "fs",
			"MEDIAVAULT_STORE_DIR":                 t.TempDir(),
			"MEDIAVAULT_KEY_FILE":                  keyFile,
			"MEDIAVAULT_MEDIA_ROOTS":               "m=" + media,
			"MEDIAVAULT_VIDEO_WATCH":               "auto",
			"MEDIAVAULT_VIDEO_WATCH_POLL_INTERVAL": "1s",
			"MEDIAVAULT_VIDEO_WATCH_QUIET":         "300ms",
			"MEDIAVAULT_VIDEO_SCAN_INTERVAL":       "0",
		}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	d, err := db.Open(ctx, cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	store := librarytest.NewStore(d, nil)
	authSvc, err := auth.New(d, AuthConfig(cfg), nil, log)
	if err != nil {
		t.Fatal(err)
	}
	wc := worker.NewClient("http://127.0.0.1:1", nil)
	// No worker for the scans: files are recorded, not probed.
	scans, err := scan.New(scan.Deps{Store: store, Roots: cfg.RootMap(), DataDir: cfg.DataDir, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	urlKey, err := cfg.Keyring.URLSigningKey()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := playback.NewSigner(urlKey)
	if err != nil {
		t.Fatal(err)
	}
	objects, err := OpenStore(cfg.Store)
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore(objects)
	keys := librarykeys.New(d, cfg.Keyring, objects)
	blobSvc := blobs.New(d, keys, objects, log)
	acc := newAccess(d, keys, blobSvc, cfg.Store.RetireGrace)
	pb, err := playback.New(playback.Deps{DB: d, Access: acc, Library: store, Worker: wc, Signer: signer, Roots: cfg.RootMap(), DataDir: cfg.DataDir, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	hub := events.New(events.Options{})
	if _, err := api.New(api.Deps{
		Auth: authSvc, Access: acc, Library: store, Scans: scans, Worker: wc, Playback: pb, Events: hub,
		Roots: cfg.Roots, DataDir: cfg.DataDir, ServerName: "t", Version: "t", Logger: log,
		Services: []coregen.ServiceName{coregen.ServiceNameVideo},
	}); err != nil {
		t.Fatal(err)
	}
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
		pb.Close(cctx)
	}()

	u, err := authSvc.CreateUser(ctx, auth.CreateUserParams{DisplayName: "Ada"})
	if err != nil {
		t.Fatal(err)
	}
	sub := hub.Subscribe(u.ID, "auth-session", "device")
	defer sub.Close()

	// A library created while the server runs, scanned once by an admin.
	lib, err := librarytest.CreateLibrary(ctx, store, "Films", library.KindMovies, []library.Folder{{Root: "m", Path: "films"}})
	if err != nil {
		t.Fatal(err)
	}
	librarytest.Grant(t, d, u.ID, lib.ID)
	first, err := scans.Start(ctx, lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := scans.Wait(ctx, first.ID); err != nil {
		t.Fatal(err)
	}

	time.Sleep(20 * time.Millisecond) // a later mtime than the scan's start
	if err := os.WriteFile(filepath.Join(media, "films", "New Film (2024).mkv"), []byte("not really a film"), 0o644); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(30 * time.Second)
	for {
		select {
		case ev := <-sub.Events():
			if ev.Type != events.TypeLibraryChanged {
				continue
			}
			var p struct {
				LibraryID string `json:"library_id"`
			}
			if err := json.Unmarshal(ev.Data, &p); err != nil || p.LibraryID != lib.ID {
				t.Fatalf("library.changed = %s (%v)", ev.Data, err)
			}
			page, err := store.ListScans(ctx, lib.ID, library.Page{})
			if err != nil {
				t.Fatal(err)
			}
			sc := page.Scans[0]
			if sc.ID == first.ID || sc.Trigger != scanfw.TriggerWatch || sc.State != scanfw.Done || sc.FilesAdded != 1 {
				t.Fatalf("newest scan = %+v", sc)
			}
			if first, err := store.GetScan(ctx, first.ID); err != nil || first.Trigger != scanfw.TriggerManual {
				t.Fatalf("manual scan = %+v, %v", first, err)
			}
			return
		case <-deadline:
			t.Fatalf("no library.changed event within 30s; log:\n%s", logs.String())
		}
	}
}
