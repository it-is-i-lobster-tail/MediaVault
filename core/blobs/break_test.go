package blobs

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

// gate is a store whose Put reads its first byte and then blocks until
// release is closed or the context ends.
type gate struct {
	objectstore.Store
	started chan struct{}
	release chan struct{}
}

func (g *gate) Put(ctx context.Context, key string, r io.Reader, size int64, sha384 []byte) error {
	var one [1]byte
	if _, err := io.ReadFull(r, one[:]); err != nil {
		return err
	}
	close(g.started)
	select {
	case <-g.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return errors.New("gate: not stored")
}

func settled(t *testing.T, base int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > base {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			t.Fatalf("goroutines %d, want at most %d:\n%s", runtime.NumGoroutine(), base, buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCommitConcurrentOneWinner(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	b, err := f.s.Publish(context.Background(), req(lib, plain(t, 3000)))
	if err != nil {
		t.Fatal(err)
	}
	const n = 8
	var wins, states atomic.Int32
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			err := f.commit(t, b.ID, lib)
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, ErrState):
				states.Add(1)
			default:
				t.Errorf("commit: %v", err)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 || states.Load() != n-1 {
		t.Fatalf("%d commits won and %d got ErrState, want 1 and %d", wins.Load(), states.Load(), n-1)
	}
}

func TestCommitRetireRace(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	ctx := context.Background()
	for range 10 {
		b, err := f.s.Publish(ctx, req(lib, plain(t, 100)))
		if err != nil {
			t.Fatal(err)
		}
		var cerr, rerr error
		var wg sync.WaitGroup
		wg.Go(func() { cerr = f.commit(t, b.ID, lib) })
		wg.Go(func() {
			rerr = db.Tx(ctx, f.d, func(tx *sql.Tx) error { return f.s.Retire(ctx, tx, b.ID, time.Hour) })
		})
		wg.Wait()
		got, err := f.s.Get(ctx, b.ID)
		if err != nil {
			t.Fatal(err)
		}
		// Retire changes staging and committed alike, so it always wins
		// or follows; Commit after Retire must be refused.
		if rerr != nil {
			t.Fatalf("retire: %v", rerr)
		}
		if got.State != Retired {
			t.Fatalf("state %s after commit (%v) and retire", got.State, cerr)
		}
		if cerr != nil && !errors.Is(cerr, ErrState) {
			t.Fatalf("commit: %v", cerr)
		}
	}
}

func TestCancelMidPublishLeavesNothingRunning(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	runtime.GC()
	base := runtime.NumGoroutine()
	for range 3 {
		g := &gate{Store: f.fs, started: make(chan struct{}), release: make(chan struct{})}
		ctx, cancel := context.WithCancel(context.Background())
		r := req(lib, plain(t, 3*1024*1024))
		r.StagingTTL = 150 * time.Millisecond
		done := make(chan error, 1)
		go func() { _, err := f.with(g).Publish(ctx, r); done <- err }()
		<-g.started
		cancel()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("a cancelled publish succeeded")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("publish did not return after cancel")
		}
	}
	f.onlyStaging(t, 3)
	f.noObjects(t)
	settled(t, base)
}

func TestHugeSizeShortReader(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	r := req(lib, plain(t, 1000))
	r.Size = 1 << 40
	if _, err := f.s.Publish(context.Background(), r); !errors.Is(err, ErrSize) {
		t.Fatalf("%v, want ErrSize", err)
	}
	f.onlyStaging(t, 1)
	f.noObjects(t)
}

func TestReaderDataWithEOF(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	p := plain(t, 70000)
	r := req(lib, p)
	r.Reader = iotest.DataErrReader(iotest.OneByteReader(r.Reader))
	b, err := f.s.Publish(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.commit(t, b.ID, lib); err != nil {
		t.Fatal(err)
	}
}
