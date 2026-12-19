package library_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

func fileWorld(t testing.TB) *world {
	d, s, clock := xOpenFile(t)
	return buildWorld(t, d, s, clock)
}

func TestConcurrencyReadersDuringLongWrite(t *testing.T) {
	ctx := context.Background()
	w := fileWorld(t)
	w.seedUserData(t)
	acc := library.Access{UserID: w.UAll, AllLibraries: true}
	before := xCount(t, w.D, `SELECT COUNT(*) FROM items`)
	inTx := make(chan struct{})
	release := make(chan struct{})
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- w.S.Write(ctx, func(wr *library.Writer) error {
			for i := 0; i < 50; i++ {
				if _, _, err := wr.UpsertItem(ctx, library.ItemInput{LibraryID: w.A.Lib.ID, Kind: "movie", ScanKey: fmt.Sprintf("new%d", i), Title: fmt.Sprintf("Brand New %d", i)}); err != nil {
					return err
				}
			}
			close(inTx)
			<-release
			return nil
		})
	}()
	<-inTx
	var reads atomic.Int64
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				var err error
				switch g % 4 {
				case 0:
					var pg library.ItemsPage
					pg, err = w.S.ListItems(ctx, acc, library.ItemFilter{Kinds: []string{"movie"}}, library.Page{Limit: 200})
					for _, it := range pg.Items {
						if strings.HasPrefix(it.Title, "Brand New") {
							t.Errorf("reader saw an uncommitted item")
						}
					}
				case 1:
					_, err = w.S.Home(ctx, acc)
				case 2:
					var res library.SearchResult
					res, err = w.S.Search(ctx, acc, "brand new", "", 10)
					if len(res.Items) != 0 {
						t.Errorf("search saw uncommitted items")
					}
				case 3:
					_, err = w.S.GetItem(ctx, acc, w.A.Movie)
				}
				if err != nil {
					t.Errorf("reader %d during write: %v", g, err)
					return
				}
				reads.Add(1)
			}
		}()
	}
	time.Sleep(300 * time.Millisecond)
	close(stop)
	wg.Wait()
	if reads.Load() == 0 {
		t.Errorf("no read completed while the write transaction was open")
	}
	if n := xCount(t, w.D, `SELECT COUNT(*) FROM items`); n != before {
		t.Errorf("uncommitted rows visible: %d vs %d", n, before)
	}
	close(release)
	xMust(t, <-writeDone)
	if n := xCount(t, w.D, `SELECT COUNT(*) FROM items`); n != before+50 {
		t.Errorf("after commit %d items", n)
	}
	t.Logf("%d reads completed during the open write transaction", reads.Load())
	checkSearchIndex(t, w.D)
}

func TestConcurrencyWritersQueue(t *testing.T) {
	ctx := context.Background()
	d, s, _ := xOpenFile(t)
	lib, err := librarytest.CreateLibrary(ctx, s, "L", library.KindMovies, []library.Folder{{Root: "r", Path: "."}})
	xMust(t, err)
	const hold = 250 * time.Millisecond
	start := time.Now()
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = s.Write(ctx, func(wr *library.Writer) error {
				_, _, err := wr.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: fmt.Sprint(i), Title: fmt.Sprint("T", i)})
				time.Sleep(hold)
				return err
			})
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	for i, err := range errs {
		if err != nil {
			t.Errorf("writer %d failed instead of queuing: %v", i, err)
		}
	}
	if elapsed < 4*hold {
		t.Errorf("4 writers holding %v finished in %v: they overlapped", hold, elapsed)
	}
	if n := xCount(t, d, `SELECT COUNT(*) FROM items`); n != 4 {
		t.Errorf("%d items", n)
	}
	// Store methods that write (SetFavourite, CreateScan, ...) queue behind a Write too.
	started := make(chan struct{})
	done := make(chan error, 1)
	librarytest.CreateUser(t, d, "u", "u", true)
	var item string
	xMust(t, d.QueryRow(`SELECT id FROM items LIMIT 1`).Scan(&item))
	go func() {
		done <- s.Write(ctx, func(wr *library.Writer) error {
			close(started)
			time.Sleep(hold)
			return nil
		})
	}()
	<-started
	st := time.Now()
	if _, err := s.SetFavourite(ctx, library.Access{UserID: "u", AllLibraries: true}, item, true); err != nil {
		t.Errorf("SetFavourite during a Write: %v", err)
	}
	if time.Since(st) < hold/2 {
		t.Errorf("SetFavourite did not wait for the writer (%v)", time.Since(st))
	}
	xMust(t, <-done)
}

func TestConcurrencyMixedStress(t *testing.T) {
	ctx := context.Background()
	w := fileWorld(t)
	acc := library.Access{UserID: w.UAll, AllLibraries: true}
	workers := 8
	iters := 15
	if raceOn {
		iters = 6
	}
	var wg sync.WaitGroup
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				var err error
				switch (g + i) % 6 {
				case 0:
					_, err = w.S.SetPlayed(ctx, acc, w.A.Series, i%2 == 0)
				case 1:
					_, err = w.S.SetFavourite(ctx, acc, w.B.Movie, i%2 == 0)
				case 2:
					err = w.S.Write(ctx, func(wr *library.Writer) error {
						_, _, err := wr.UpsertItem(ctx, library.ItemInput{LibraryID: w.A.Lib.ID, Kind: "movie", ScanKey: fmt.Sprintf("s%d-%d", g, i), Title: fmt.Sprintf("Stress %d %d", g, i)})
						return err
					})
				case 3:
					_, err = w.S.Home(ctx, acc)
				case 4:
					_, err = w.S.Search(ctx, acc, "stress", "", 10)
				case 5:
					_, err = w.S.ListItems(ctx, acc, library.ItemFilter{Kinds: []string{"movie", "episode"}, Sort: library.SortByYear}, library.Page{Limit: 5})
				}
				if err != nil {
					t.Errorf("worker %d iter %d op %d: %v", g, i, (g+i)%6, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	checkSearchIndex(t, w.D)
}

// TestHazardStoreMethodInsideWrite documents what happens when code calls a
// Store method from inside the function given to Write.
func TestHazardStoreMethodInsideWrite(t *testing.T) {
	t.Run("memory database (one connection)", func(t *testing.T) {
		if db.TestPostgresURL() != "" {
			t.Skip("a SQLite memory database's one connection; the tests are running on Postgres")
		}
		w := newWorld(t)
		err := w.S.Write(context.Background(), func(wr *library.Writer) error {
			ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
			defer cancel()
			st := time.Now()
			_, err := w.S.GetItem(ctx, library.SystemAccess, w.A.Movie)
			t.Logf("Store.GetItem inside Write on the memory database: err=%v after %v", err, time.Since(st).Round(10*time.Millisecond))
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("expected a hang until the context expired, got %v", err)
			}
			return nil
		})
		xMust(t, err)
	})
	t.Run("file database", func(t *testing.T) {
		w := fileWorld(t)
		librarytest.CreateUser(t, w.D, "u", "u", true)
		err := w.S.Write(context.Background(), func(wr *library.Writer) error {
			if _, _, err := wr.UpsertItem(context.Background(), library.ItemInput{LibraryID: w.A.Lib.ID, Kind: "movie", ScanKey: "inner", Title: "Inner"}); err != nil {
				return err
			}
			// A read does not deadlock (WAL, second connection) but cannot see the open transaction's rows.
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			st := time.Now()
			pg, err := w.S.ListItems(ctx, library.SystemAccess, library.ItemFilter{LibraryID: w.A.Lib.ID, Kinds: []string{"movie"}}, library.Page{})
			saw := false
			for _, it := range pg.Items {
				saw = saw || it.Title == "Inner"
			}
			t.Logf("read inside Write on a file database: err=%v saw-own-uncommitted-row=%v after %v", err, saw, time.Since(st).Round(time.Millisecond))
			if err != nil || saw {
				t.Errorf("read inside Write: err=%v saw=%v", err, saw)
			}
			// A write method waits for the lock held by the enclosing transaction.
			wctx, wcancel := context.WithTimeout(context.Background(), 7*time.Second)
			defer wcancel()
			st = time.Now()
			_, err = w.S.SetFavourite(wctx, library.Access{UserID: "u", AllLibraries: true}, w.A.Movie, true)
			t.Logf("write inside Write on a file database: err=%v after %v", err, time.Since(st).Round(10*time.Millisecond))
			if err == nil {
				t.Errorf("a nested write succeeded: it cannot, the outer transaction holds the write lock")
			}
			return nil
		})
		xMust(t, err)
		// The store is usable afterwards.
		if _, err := w.S.SetFavourite(context.Background(), library.Access{UserID: "u", AllLibraries: true}, w.A.Movie, true); err != nil {
			t.Errorf("store unusable after the hazard: %v", err)
		}
	})
}
