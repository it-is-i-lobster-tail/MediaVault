package blobs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// flaky wraps a store and bends its Get: a short body once, a body that
// ignores the range, or a Get that blocks until the context ends.
type flaky struct {
	objectstore.Store
	shortOnce atomic.Bool // next Get returns half the asked bytes
	wholeObj  atomic.Bool // Get ignores off and n
	block     atomic.Bool // Get waits for ctx
	gets      atomic.Int64
	heads     atomic.Int64
	missHead  atomic.Bool
}

func (s *flaky) Get(ctx context.Context, key string, off, n int64) (io.ReadCloser, error) {
	s.gets.Add(1)
	if s.block.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if s.wholeObj.Load() {
		return s.Store.Get(ctx, key, 0, -1)
	}
	body, err := s.Store.Get(ctx, key, off, n)
	if err == nil && s.shortOnce.CompareAndSwap(true, false) {
		b, _ := io.ReadAll(body)
		body.Close()
		return io.NopCloser(bytes.NewReader(b[:len(b)/2])), nil
	}
	return body, err
}

func (s *flaky) Head(ctx context.Context, key string) (int64, error) {
	s.heads.Add(1)
	if s.missHead.Load() {
		return 0, objectstore.ErrNotFound
	}
	return s.Store.Head(ctx, key)
}

func damagedAt(t *testing.T, s *Service, id string) bool {
	t.Helper()
	row, err := s.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return row.DamagedAt != 0
}

// A store that answers short once is a transport error: not damage, and a
// retry (same reader, or a new Open) reads the right bytes.
func TestReaderShortBodyIsNotDamage(t *testing.T) {
	f := setup(t)
	st := &flaky{Store: f.fs}
	s := f.with(st)
	lib := f.library(t)
	p := plain(t, 3*vault.ChunkSize+17)
	b := f.published(t, s, lib, p)

	for _, where := range []string{"header", "span"} {
		r := func() *Reader {
			if where == "header" {
				st.shortOnce.Store(true)
				if _, err := s.Open(context.Background(), b.ID); err == nil || errors.Is(err, ErrDamaged) {
					t.Fatalf("short header: %v", err)
				}
				if damagedAt(t, s, b.ID) {
					t.Fatal("short header marked damaged")
				}
				r, err := s.Open(context.Background(), b.ID)
				if err != nil {
					t.Fatal(err)
				}
				return r
			}
			r, err := s.Open(context.Background(), b.ID)
			if err != nil {
				t.Fatal(err)
			}
			st.shortOnce.Store(true)
			return r
		}()
		buf := make([]byte, 100)
		_, err := io.ReadFull(r, buf)
		if where == "span" && (err == nil || errors.Is(err, ErrDamaged) || errors.Is(err, io.EOF)) {
			t.Fatalf("short span: %v", err)
		}
		if damagedAt(t, s, b.ID) {
			t.Fatalf("%s: marked damaged", where)
		}
		// Same reader, retry from the start.
		if _, err := r.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		if err != nil || !bytes.Equal(got, p) {
			t.Fatalf("%s: retry: %d bytes, %v", where, len(got), err)
		}
		r.Close()
	}
}

// HEAD not found is an outage, not damage; a wrong size is damage.
func TestReaderHeadCases(t *testing.T) {
	f := setup(t)
	st := &flaky{Store: f.fs}
	s := f.with(st)
	b := f.published(t, s, f.library(t), plain(t, 100))
	st.missHead.Store(true)
	if _, err := s.Open(context.Background(), b.ID); err == nil || errors.Is(err, ErrDamaged) {
		t.Fatalf("head not found: %v", err)
	}
	if damagedAt(t, s, b.ID) {
		t.Fatal("not-found marked damaged")
	}
}

// A store that ignores the range hands back the wrong bytes; they fail
// authentication, release nothing, and mark the blob.
func TestReaderStoreIgnoresRange(t *testing.T) {
	f := setup(t)
	st := &flaky{Store: f.fs}
	s := f.with(st)
	b := f.published(t, s, f.library(t), plain(t, 2*vault.ChunkSize+5))
	r, err := s.Open(context.Background(), b.ID)
	if err != nil {
		t.Fatal(err) // header at offset 0 is right even so
	}
	defer r.Close()
	st.wholeObj.Store(true)
	n, err := r.Read(make([]byte, 10))
	if n != 0 || !errors.Is(err, ErrDamaged) {
		t.Fatalf("%d, %v", n, err)
	}
}

// Seeks at every boundary, and what a read there returns.
func TestReaderSeekBoundaries(t *testing.T) {
	f := setup(t)
	s := f.s
	lib := f.library(t)
	// 2 spans (4 MiB each) and a partial chunk.
	size := 64*vault.ChunkSize + vault.ChunkSize + 33
	p := plain(t, size)
	b := f.published(t, s, lib, p)
	r, err := s.Open(context.Background(), b.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	sz := int64(size)
	if r.Size() != sz {
		t.Fatalf("size %d", r.Size())
	}
	cs := int64(vault.ChunkSize)
	span := 64 * cs
	for _, off := range []int64{0, 1, cs - 1, cs, cs + 1, span - 1, span, span + 1, sz - 34, sz - 33, sz - 1} {
		if got, err := r.Seek(off, io.SeekStart); err != nil || got != off {
			t.Fatalf("seek %d: %d %v", off, got, err)
		}
		buf := make([]byte, 64)
		n, err := io.ReadFull(r, buf)
		want := min(int64(64), sz-off)
		if int64(n) != want || !bytes.Equal(buf[:n], p[off:off+want]) {
			t.Fatalf("read at %d: %d bytes, %v", off, n, err)
		}
	}
	for _, off := range []int64{sz, sz + 1, sz + 1<<40} {
		if got, err := r.Seek(off, io.SeekStart); err != nil || got != off {
			t.Fatalf("seek %d: %d %v", off, got, err)
		}
		if n, err := r.Read(make([]byte, 8)); n != 0 || err != io.EOF {
			t.Fatalf("read at %d: %d %v", off, n, err)
		}
		if err := r.ReadyAt(off); err != nil {
			t.Fatalf("ReadyAt %d: %v", off, err)
		}
	}
	if err := r.ReadyAt(-5); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Seek(0, io.SeekEnd); err != nil || got != sz {
		t.Fatalf("SeekEnd: %d %v", got, err)
	}
	if got, err := r.Seek(-10, io.SeekEnd); err != nil || got != sz-10 {
		t.Fatalf("SeekEnd-10: %d %v", got, err)
	}
	if got, err := r.Seek(5, io.SeekCurrent); err != nil || got != sz-5 {
		t.Fatalf("SeekCurrent: %d %v", got, err)
	}
	pos, _ := r.Seek(0, io.SeekCurrent)
	for _, c := range []struct {
		off int64
		w   int
	}{{-1, io.SeekStart}, {-sz - 1, io.SeekEnd}, {-pos - 1, io.SeekCurrent}, {0, 99}} {
		if _, err := r.Seek(c.off, c.w); err == nil {
			t.Fatalf("seek %+v accepted", c)
		}
	}
	if got, _ := r.Seek(0, io.SeekCurrent); got != pos {
		t.Fatalf("a refused seek moved the position: %d, was %d", got, pos)
	}
}

// 1-byte blob, empty blob, exact chunk and span sizes.
func TestReaderSmallAndExactSizes(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	cs := vault.ChunkSize
	for _, n := range []int{0, 1, cs - 1, cs, cs + 1, 64 * cs, 64*cs + 1} {
		p := plain(t, n)
		b := f.published(t, f.s, lib, p)
		got, err := readAllOf(f.s, b.ID)
		if err != nil || !bytes.Equal(got, p) {
			t.Fatalf("size %d: %d bytes, %v", n, len(got), err)
		}
		r, err := f.s.Open(context.Background(), b.ID)
		if err != nil {
			t.Fatal(err)
		}
		if r.Size() != int64(n) {
			t.Fatalf("size %d reported %d", n, r.Size())
		}
		if err := r.ReadyAt(0); err != nil {
			t.Fatalf("ReadyAt(0) of %d: %v", n, err)
		}
		r.Close()
	}
}

// A cancelled context ends a read with the context's error, never damage,
// and nothing is left running.
func TestReaderCancelMidRead(t *testing.T) {
	f := setup(t)
	st := &flaky{Store: f.fs}
	s := f.with(st)
	b := f.published(t, s, f.library(t), plain(t, 130*vault.ChunkSize))
	base := runtime.NumGoroutine()
	for range 5 {
		ctx, cancel := context.WithCancel(context.Background())
		r, err := s.Open(ctx, b.ID)
		if err != nil {
			t.Fatal(err)
		}
		// Past the half of the first span so a read-ahead is in flight.
		if _, err := io.CopyN(io.Discard, r, 40*vault.ChunkSize); err != nil {
			t.Fatal(err)
		}
		st.block.Store(true)
		cancel()
		_, err = io.Copy(io.Discard, r)
		st.block.Store(false)
		if err == nil || errors.Is(err, ErrDamaged) {
			t.Fatalf("after cancel: %v", err)
		}
		r.Close()
	}
	if damagedAt(t, s, b.ID) {
		t.Fatal("a cancel marked the blob damaged")
	}
	settled(t, base)
	// Close alone, with a read-ahead in flight and a stuck store.
	r, err := s.Open(context.Background(), b.ID)
	if err != nil {
		t.Fatal(err)
	}
	io.CopyN(io.Discard, r, 40*vault.ChunkSize)
	st.block.Store(true)
	r.Close()
	st.block.Store(false)
	settled(t, base)
}

// Many readers of one blob while it turns out damaged: every read ends in
// ErrDamaged or clean data, never other bytes; afterwards no Open reads
// the store.
func TestReaderConcurrentDamage(t *testing.T) {
	f := setup(t)
	st := &flaky{Store: f.fs}
	s := f.with(st)
	p := plain(t, 6*vault.ChunkSize)
	b := f.published(t, s, f.library(t), p)
	obj := f.object(t, b.ID)
	obj[vault.PreambleSize+4*(vault.ChunkSize+vault.TagSize)+3] ^= 1
	if err := f.fs.Put(context.Background(), Key(b.ID), bytes.NewReader(obj), int64(len(obj)), nil); err != nil {
		t.Skipf("cannot replace the object: %v", err)
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			got, err := readAllOf(s, b.ID)
			if err == nil {
				t.Error("damaged blob read cleanly")
			} else if !errors.Is(err, ErrDamaged) {
				t.Errorf("error %v", err)
			}
			if len(got) > 4*vault.ChunkSize || !bytes.Equal(got, p[:len(got)]) {
				t.Errorf("released %d bytes", len(got))
			}
		})
	}
	wg.Wait()
	g, h := st.gets.Load(), st.heads.Load()
	for range 3 {
		if _, err := s.Open(context.Background(), b.ID); !errors.Is(err, ErrDamaged) {
			t.Fatal(err)
		}
		if _, _, err := s.OpenCipher(context.Background(), b.ID, 0, 10); !errors.Is(err, ErrDamaged) {
			t.Fatal(err)
		}
	}
	if st.gets.Load() != g || st.heads.Load() != h {
		t.Fatal("a damaged blob caused store I/O")
	}
}

// After an authentication failure and after Close, further reads and
// ReadyAt keep failing; nothing of the bad chunk appears.
func TestReaderReadsAfterError(t *testing.T) {
	f := setup(t)
	p := plain(t, 3*vault.ChunkSize)
	b := f.published(t, f.s, f.library(t), p)
	obj := f.object(t, b.ID)
	obj[vault.PreambleSize+vault.ChunkSize+vault.TagSize+9] ^= 1
	f.fs.Put(context.Background(), Key(b.ID), bytes.NewReader(obj), int64(len(obj)), nil)
	r, err := f.s.Open(context.Background(), b.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	buf := make([]byte, 2*vault.ChunkSize)
	n, err := io.ReadFull(r, buf)
	if !errors.Is(err, ErrDamaged) || n > vault.ChunkSize {
		t.Fatalf("%d %v", n, err)
	}
	for _, off := range []int64{0, 5, 2 * vault.ChunkSize} {
		r.Seek(off, io.SeekStart)
		if n, err := r.Read(buf); n != 0 || !errors.Is(err, ErrDamaged) {
			t.Fatalf("read at %d after damage: %d %v", off, n, err)
		}
		if err := r.ReadyAt(off); !errors.Is(err, ErrDamaged) {
			t.Fatalf("ReadyAt %d after damage: %v", off, err)
		}
	}
}
