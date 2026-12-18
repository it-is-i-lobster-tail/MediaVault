package edgenode

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

// The cold store is tested over the FS adapter: objectstore's fake S3 is
// test code of that package. The S3 adapter keeps the same Store
// contract (verified, never partial Put), which objectstore's own tests
// prove against the fake and Garage.

func coldPolicy(max int64) edge.Policy {
	p := edge.Default()
	p.Cold.MaxBytes = max
	return p
}

func newCold(t *testing.T, max int64) (*Cold, *objectstore.FS, string) {
	t.Helper()
	dir := t.TempDir()
	fs, err := objectstore.NewFS(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })
	c, err := NewCold(context.Background(), fs)
	if err != nil {
		t.Fatal(err)
	}
	c.SetPolicy(coldPolicy(max))
	return c, fs, dir
}

func TestColdWrongDigestLeavesNoObject(t *testing.T) {
	ctx := context.Background()
	c, fs, dir := newCold(t, 1000)
	b, _ := blob(300)
	_, wrong := blob(300)
	id := newID(t)
	if err := c.Put(ctx, edge.Video, id, bytes.NewReader(b), 300, wrong); !errors.Is(err, objectstore.ErrDigestMismatch) {
		t.Fatalf("wrong digest: %v", err)
	}
	if _, err := fs.Head(ctx, "video/"+id); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("an object with the wrong digest exists: %v", err)
	}
	if _, err := c.Get(ctx, edge.Video, id, 0, -1); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("get after a refused put: %v", err)
	}
	if len(files(t, dir)) != 0 || c.Bytes()[edge.Video] != 0 {
		t.Fatal("a refused put left bytes")
	}
	if err := c.Put(ctx, edge.Video, id, bytes.NewReader(b), 300, nil); err == nil {
		t.Fatal("a put without a digest succeeded")
	}
}

func TestColdRangedReads(t *testing.T) {
	ctx := context.Background()
	c, _, _ := newCold(t, 1<<20)
	b, d := blob(100_000)
	id := newID(t)
	if err := c.Put(ctx, edge.Music, id, bytes.NewReader(b), int64(len(b)), d); err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct{ off, n int64 }{{0, -1}, {0, 1}, {65_536, 100}, {99_990, -1}, {99_990, 500}} {
		rc, err := c.Get(ctx, edge.Music, id, r.off, r.n)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		end := int64(len(b))
		if r.n > 0 {
			end = min(end, r.off+r.n)
		}
		if !bytes.Equal(got, b[r.off:end]) {
			t.Fatalf("range %d+%d: wrong bytes", r.off, r.n)
		}
	}
	if _, err := c.Get(ctx, edge.Video, id, 0, -1); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("a blob read under another service: %v", err)
	}
}

// countingReader records whether anything was read.
type countingReader struct {
	r    io.Reader
	read int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += n
	return n, err
}

func TestColdLimit(t *testing.T) {
	ctx := context.Background()
	c, _, _ := newCold(t, 500)
	b, d := blob(300)
	if err := c.Put(ctx, edge.Video, newID(t), bytes.NewReader(b), 300, d); err != nil {
		t.Fatal(err)
	}
	b2, d2 := blob(201)
	src := &countingReader{r: bytes.NewReader(b2)}
	if err := c.Put(ctx, edge.Podcasts, newID(t), src, 201, d2); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("a put over cold.max_bytes: %v", err)
	}
	if src.read != 0 {
		t.Fatal("a put over the limit read its source")
	}
	b3, d3 := blob(200)
	if err := c.Put(ctx, edge.Podcasts, newID(t), bytes.NewReader(b3), 200, d3); err != nil {
		t.Fatalf("a put that fits exactly: %v", err)
	}
	// A policy that holds nothing (a new edge's) refuses every put.
	c.SetPolicy(edge.Default())
	if err := c.Put(ctx, edge.Video, newID(t), bytes.NewReader(b[:1]), 1, d); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("a put under a zero limit: %v", err)
	}
}

func TestColdRestartAccountsFromListing(t *testing.T) {
	ctx := context.Background()
	c, fs, _ := newCold(t, 1<<20)
	want := map[edge.Service]int64{}
	var ids []string
	for i, svc := range []edge.Service{edge.Video, edge.Video, edge.Music, edge.Audiobooks, edge.Podcasts} {
		b, d := blob(1000 + i*37)
		id := newID(t)
		if err := c.Put(ctx, svc, id, bytes.NewReader(b), int64(len(b)), d); err != nil {
			t.Fatal(err)
		}
		want[svc] += int64(len(b))
		ids = append(ids, id)
	}
	if err := c.Delete(ctx, edge.Video, ids[0]); err != nil {
		t.Fatal(err)
	}
	want[edge.Video] -= 1000
	// A key that is not the edge's is neither counted nor deleted.
	if err := fs.Put(ctx, "b/foreign", bytes.NewReader([]byte("x")), 1, nil); err != nil {
		t.Fatal(err)
	}
	if got := c.Bytes(); !sameBytes(got, want) {
		t.Fatalf("bytes %v, want %v", got, want)
	}
	c2, err := NewCold(ctx, fs)
	if err != nil {
		t.Fatal(err)
	}
	if got := c2.Bytes(); !sameBytes(got, want) {
		t.Fatalf("bytes after restart %v, want %v", got, want)
	}
	if _, err := fs.Head(ctx, "b/foreign"); err != nil {
		t.Fatalf("a key that is not the edge's was touched: %v", err)
	}
}

func sameBytes(a, b map[edge.Service]int64) bool {
	for _, s := range held {
		if a[s] != b[s] {
			return false
		}
	}
	return true
}

func TestColdDeleteDuringPut(t *testing.T) {
	ctx := context.Background()
	c, _, dir := newCold(t, 1000)
	id := newID(t)
	b, d := blob(100)
	pr, pw := io.Pipe()
	done := make(chan error)
	go func() { done <- c.Put(ctx, edge.Video, id, pr, 100, d) }()
	pw.Write(b[:10])
	if err := c.Put(ctx, edge.Video, id, bytes.NewReader(b), 100, d); !errors.Is(err, ErrBusy) {
		t.Fatalf("a second put of a blob being put: %v", err)
	}
	if err := c.Delete(ctx, edge.Video, id); err != nil {
		t.Fatal(err)
	}
	pw.Write(b[10:])
	pw.Close()
	if err := <-done; !errors.Is(err, ErrRemoved) {
		t.Fatalf("put deleted while running: %v", err)
	}
	if len(files(t, dir)) != 0 || c.Bytes()[edge.Video] != 0 {
		t.Fatal("a blob deleted during its put was kept")
	}
}

func TestColdConcurrent(t *testing.T) {
	ctx := context.Background()
	c, fs, dir := newCold(t, 5000)
	type obj struct {
		id   string
		b, d []byte
	}
	var objs []obj
	for i := range 30 {
		b, d := blob(100 + i*10)
		objs = append(objs, obj{newID(t), b, d})
	}
	var wg sync.WaitGroup
	for w := range 6 {
		wg.Go(func() {
			for i := range 150 {
				o := objs[(i*7+w*11)%len(objs)]
				switch (i + w) % 3 {
				case 0:
					err := c.Put(ctx, edge.Music, o.id, bytes.NewReader(o.b), int64(len(o.b)), o.d)
					if err != nil && !errors.Is(err, ErrBusy) && !errors.Is(err, ErrRemoved) && !errors.Is(err, ErrNoRoom) {
						t.Error(err)
					}
				case 1:
					if rc, err := c.Get(ctx, edge.Music, o.id, 0, -1); err == nil {
						got, err := io.ReadAll(rc)
						rc.Close()
						if err == nil && !bytes.Equal(got, o.b) {
							t.Error("read the wrong bytes")
						}
					}
				case 2:
					if err := c.Delete(ctx, edge.Music, o.id); err != nil {
						t.Error(err)
					}
				}
			}
		})
	}
	wg.Wait()
	var sum int64
	for _, n := range files(t, dir) {
		sum += n
	}
	if got := c.Bytes()[edge.Music]; got != sum || got > 5000 {
		t.Fatalf("accounts %d, disk %d", got, sum)
	}
	c2, err := NewCold(ctx, fs)
	if err != nil {
		t.Fatal(err)
	}
	if c2.Bytes()[edge.Music] != sum {
		t.Fatal("a restart counts other bytes")
	}
}
