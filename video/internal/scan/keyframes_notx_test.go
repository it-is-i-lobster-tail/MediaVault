package scan

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

// TestKeyframeIndexHoldsNoConnection: the database has one connection, so
// a scan that held a write transaction or any connection across the
// keyframes call would make a write issued from inside the worker's
// keyframes handler time out. Every such write must succeed, and the
// indexes must still be stored.
func TestKeyframeIndexHoldsNoConnection(t *testing.T) {
	d, st, _ := librarytest.Open(t)
	if db.DialectOf(d) == db.Postgres {
		d.SetMaxOpenConns(1) // a SQLite memory database has one already
	}
	if n := d.Stats().MaxOpenConnections; n != 1 {
		t.Fatalf("the test database allows %d connections; the check needs exactly 1", n)
	}
	fw := &fakeWorker{}
	var calls, violations atomic.Int64
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == worker.PathKeyframes {
			calls.Add(1)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, err := d.ExecContext(ctx, `UPDATE libraries SET name = name WHERE id = ''`)
			cancel()
			if err != nil {
				violations.Add(1)
			}
		}
		fw.ServeHTTP(w, r)
	}))
	t.Cleanup(hs.Close)
	e := &svcEnv{db: d, media: t.TempDir(), data: t.TempDir(), st: st, fw: fw, hs: hs}
	svc, err := New(Deps{Store: st, Worker: worker.NewClient(hs.URL, nil), Roots: map[string]string{"m": e.media},
		DataDir: e.data, Logger: slog.New(slog.DiscardHandler), RetryBase: time.Millisecond, Concurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close(context.Background()) })
	e.svc = svc
	for _, name := range []string{"Heat (1995)", "Ronin (1998)", "Alien (1979)", "Brazil (1985)"} {
		e.write(t, "films/"+name+"/"+name+".mkv", "video "+name)
	}
	ctx := context.Background()
	lib, err := librarytest.CreateLibrary(ctx, st, "Films", library.KindMovies, []library.Folder{{Root: "m", Path: "films"}})
	if err != nil {
		t.Fatal(err)
	}
	sc := e.scan(t, lib.ID)
	if sc.State != scanfw.Done {
		t.Fatalf("scan: %s %s", sc.State, sc.Error)
	}
	if n := calls.Load(); n != 4 {
		t.Fatalf("%d keyframe calls, want 4", n)
	}
	if n := violations.Load(); n != 0 {
		t.Fatalf("%d writes from inside the keyframes call timed out: the scan held the connection across it", n)
	}
	heat := mediaFileID(t, e, "Heat (1995)/Heat (1995).mkv")
	if _, ok, err := st.Keyframes(ctx, heat, 0); err != nil || !ok {
		t.Fatalf("keyframe index not stored: %v %v", ok, err)
	}
}
