package scan

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestNativeLibraryChangesNothing: a native library fails the scan before
// any file is recorded, marked missing or deleted, forced or not.
func TestNativeLibraryChangesNothing(t *testing.T) {
	e := newEnv(t, 0, "f")
	e.put("f", "a.mkv", "b.mkv")
	e.scan(manual)
	e.st.lib.Mode = ModeNative
	e.rm("f", "a.mkv", "b.mkv")
	e.put("f", "c.mkv")
	for _, opts := range []StartOptions{manual, {Force: true}, manual} {
		if sc, _ := e.scan(opts); sc.State != Failed {
			t.Fatalf("native scan %s, want failed", sc.State)
		}
	}
	e.want("f", "a.mkv,b.mkv")
}

// blockSource waits in Tree until released or cancelled.
type blockSource struct {
	fakeSource
	in      chan struct{}
	release chan struct{}
}

func (b *blockSource) Tree(ctx context.Context, n Names, r Reporter) (*Dir, WalkStats, error) {
	select {
	case b.in <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
		return b.fakeSource.Tree(ctx, n, r)
	case <-ctx.Done():
		return nil, WalkStats{}, ctx.Err()
	}
}

// TestSourceCancelledMidWalkDeletesNothing: a scan cancelled while a
// folder's Source is still listing records nothing and deletes nothing.
func TestSourceCancelledMidWalkDeletesNothing(t *testing.T) {
	e := newEnv(t, 0, "f", "g")
	e.put("f", "a.mkv")
	e.put("g", "b.mkv")
	e.scan(manual)
	e.rm("f", "a.mkv")
	e.rm("g", "b.mkv")
	bs := &blockSource{fakeSource: *e.sources["g"], in: make(chan struct{}, 1), release: make(chan struct{})}
	e.svc.open = func(f Folder) Source {
		if f.ID == "g" {
			return bs
		}
		return e.sources[f.ID]
	}
	sc, err := e.svc.StartWith(context.Background(), "lib", manual)
	if err != nil {
		t.Fatal(err)
	}
	<-bs.in
	if err := e.svc.Cancel(context.Background(), sc.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Wait(context.Background(), sc.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.st.GetScan(context.Background(), sc.ID); got.State != Cancelled {
		t.Errorf("state %s, want cancelled", got.State)
	}
	e.want("f", "a.mkv")
	e.want("g", "b.mkv")
}

// TestConcurrentStartOneWins: of many Starts of one library at once exactly
// one runs; the rest are conflicts, and the library can be scanned again.
func TestConcurrentStartOneWins(t *testing.T) {
	e := newEnv(t, 0, "f")
	bs := &blockSource{fakeSource: *e.sources["f"], in: make(chan struct{}, 1), release: make(chan struct{})}
	e.svc.open = func(Folder) Source { return bs }
	var ok, conflict, other atomic.Int64
	var first Scan
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sc, err := e.svc.Start(context.Background(), "lib")
			switch {
			case err == nil:
				ok.Add(1)
				mu.Lock()
				first = sc
				mu.Unlock()
			case errors.Is(err, ErrConflict):
				conflict.Add(1)
			default:
				other.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || conflict.Load() != 15 || other.Load() != 0 {
		t.Fatalf("ok=%d conflict=%d other=%d", ok.Load(), conflict.Load(), other.Load())
	}
	close(bs.release)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := e.svc.Wait(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if sc, _ := e.scan(manual); sc.State != Done {
		t.Errorf("rescan %s", sc.State)
	}
}
