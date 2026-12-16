package downloads

import (
	"database/sql"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode"
	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode/transcodetest"
)

// Keep the shared catalog, swap only the local worker and cache. This tests
// replica behavior independently of the optional PostgreSQL driver.
func TestReplicaDownload(t *testing.T) {
	f := newFx(t, nil, nil)
	book, _ := f.addBook("Book", mp3(128, 60_000))
	open := func(worker *transcodetest.Fake) {
		t.Helper()
		f.mod.Close()
		// Only the module opens in replica mode. Core remains the SQLite test harness.
		f.app.C.Storage.ActiveActive = true
		defer func() { f.app.C.Storage.ActiveActive = false }()
		f.app.C.Transcode.CacheDir = t.TempDir()
		f.mod.newRunner = func() audiotranscode.Runner { return worker }
		if err := f.mod.Open(f.app); err != nil {
			t.Fatal(err)
		}
	}
	slow := &transcodetest.Fake{Started: make(chan string, 1), Gate: make(chan struct{})}
	open(slow)
	d := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "24"), nil), 201))
	select {
	case <-slow.Started:
	case <-time.After(5 * time.Second):
		t.Fatal("first worker did not start")
	}
	var jobs int
	if err := f.app.Read().QueryRow("SELECT count(*) FROM transcode_jobs").Scan(&jobs); err != nil || jobs != 0 {
		t.Fatalf("private work leaked into shared journal: %d, %v", jobs, err)
	}
	open(&transcodetest.Fake{})
	var ready Download
	f.eventually("resumed by peer", func() bool {
		ready = f.dl(d.ID)
		return ready.State == "ready"
	})
	file := ready.Files[0]
	if f.svc().Cache.Stats().Pinned != 0 {
		t.Fatal("local pin would leak on remote confirmation")
	}
	for _, size := range []int{4096, 8192} {
		worker := &transcodetest.Fake{Size: size}
		open(worker)
		if got := f.dl(d.ID); got.Revision != ready.Revision || got.State != "ready" || len(worker.Calls()) != 0 {
			t.Fatal("reading metadata on a cold replica changed the manifest or enqueued work")
		}
		w := f.mustStatus(f.as("GET", file.URL, "", nil), 409)
		if w.Header().Get("Retry-After") == "" {
			t.Fatal("cold cache did not request retry")
		}
		f.eventually("private fill", func() bool { return f.svc().Cache.Stats().Entries == 1 })
		w = f.as("GET", file.URL, "", map[string]string{"Range": "bytes=0-9"})
		if size == 4096 {
			f.mustStatus(w, 206)
			if w.Header().Get("ETag") != core.RevETag(str(file.SHA256)) || w.Body.Len() != 10 {
				t.Fatal("wrong peer range response")
			}
		} else {
			f.problem(w, 409, "media_revision_changed")
		}
		if got := f.dl(d.ID); got.Revision != ready.Revision {
			t.Fatal("private fill changed shared revision")
		}
	}
	// Simulate a peer commit without a local notification.
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		result <- f.as("GET", "/v1/me/downloads/"+d.ID+"?wait=5", "", map[string]string{"If-None-Match": ready.ETag()})
	}()
	time.Sleep(50 * time.Millisecond)
	revision := core.NewID()
	if err := f.app.Write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE downloads SET revision=? WHERE id=?", revision, d.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case w := <-result:
		if got := decode[Download](t, f.mustStatus(w, 200)); got.Revision != revision {
			t.Fatal("wrong revision after peer update")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("poll missed remote revision")
	}
}

func TestReplicaCacheLock(t *testing.T) {
	f := newFx(t, nil, nil)
	f.app.C.Storage.ActiveActive = true
	settings := audiotranscode.SettingsFrom(f.app.C.Transcode)
	settings.CacheDir = t.TempDir()
	start := func() (*audiotranscode.Service, error) {
		return audiotranscode.New(f.app, settings, &transcodetest.Fake{})
	}
	first, err := start()
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	tmp := filepath.Join(settings.CacheDir, "tmp", "busy")
	if err := os.WriteFile(tmp, []byte("encoding"), 0600); err != nil {
		t.Fatal(err)
	}
	if second, err := start(); err == nil {
		second.Close()
		t.Fatal("shared cache accepted")
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Fatal("startup touched a peer's work", err)
	}
	first.Close()
	next, err := start()
	if err != nil {
		t.Fatal(err)
	}
	next.Close()
}
