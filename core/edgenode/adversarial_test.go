package edgenode

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

// Symlinks and junk placed in the hot directory before start must stay
// inside the directory's accounting: nothing outside is read, counted or
// deleted, and nothing linked is served.
func TestHotStartWithSymlinksAndJunk(t *testing.T) {
	ctx := context.Background()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("do not touch"), 0o600); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(outside, "dir")
	os.MkdirAll(outDir, 0o700)
	inner := newID(t)
	os.WriteFile(filepath.Join(outDir, inner), []byte("outside blob"), 0o600)

	dir := t.TempDir()
	linkedID, shardID := newID(t), newID(t)
	os.MkdirAll(filepath.Join(dir, "video", linkedID[:2]), 0o700)
	if err := os.Symlink(secret, filepath.Join(dir, "video", linkedID[:2], linkedID)); err != nil {
		t.Fatal(err)
	}
	// A shard directory that is a link to a directory holding a well-named file.
	os.WriteFile(filepath.Join(outDir, shardID), []byte("x"), 0o600)
	if err := os.Symlink(outDir, filepath.Join(dir, "music")); err != nil {
		t.Fatal(err)
	}
	os.Symlink(secret, filepath.Join(dir, "stray-link"))

	h, err := NewHot(ctx, dir, 1<<30, 0)
	if err != nil {
		t.Fatalf("start with links in the directory: %v", err)
	}
	defer h.Close()
	if err := h.SetPolicy(ctx, policy(1000, nil, edge.Video, edge.Music)); err != nil {
		t.Fatal(err)
	}
	for _, svc := range []edge.Service{edge.Video, edge.Music} {
		for _, id := range []string{linkedID, shardID, inner} {
			if rc, err := h.Open(ctx, svc, id, 0, -1); err == nil {
				rc.Close()
				t.Fatalf("served %s/%s through a link", svc, id)
			}
		}
	}
	if b := h.Bytes(); b[edge.Video] != 0 || b[edge.Music] != 0 {
		t.Fatalf("links counted: %v", b)
	}
	// Filling a blob whose name is taken by a link must not write through it.
	data := []byte("replacement")
	d := digest(data)
	err = h.Fill(ctx, edge.Video, linkedID, bytes.NewReader(data), int64(len(data)), d)
	_ = err
	if got, _ := os.ReadFile(secret); string(got) != "do not touch" {
		t.Fatalf("outside file changed: %q", got)
	}
	if _, err := os.Stat(filepath.Join(outDir, inner)); err != nil {
		t.Fatalf("outside file deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, shardID)); err != nil {
		t.Fatalf("outside file deleted: %v", err)
	}
}

// Size 0, and readers that give more or fewer bytes than the size.
func TestHotAndColdWrongReaderLengths(t *testing.T) {
	ctx := context.Background()
	ht := openHot(t, t.TempDir(), policy(1000, nil, edge.Video))
	c, _, cdir := newCold(t, 1000)

	// Size 0 with the empty digest works.
	empty := digest(nil)
	zh, zc := newID(t), newID(t)
	if err := ht.h.Fill(ctx, edge.Video, zh, bytes.NewReader(nil), 0, empty); err != nil {
		t.Fatalf("empty fill: %v", err)
	}
	if err := c.Put(ctx, edge.Video, zc, bytes.NewReader(nil), 0, empty); err != nil {
		t.Fatalf("empty put: %v", err)
	}
	rc, err := ht.h.Open(ctx, edge.Video, zh, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(rc); len(got) != 0 {
		t.Fatal("empty blob not empty")
	}
	rc.Close()
	// Size 0 with a reader that has bytes is refused, nothing left.
	b, d := blob(5)
	for name, fn := range map[string]func(id string, r io.Reader, size int64, dg []byte) error{
		"hot": func(id string, r io.Reader, size int64, dg []byte) error {
			return ht.h.Fill(ctx, edge.Video, id, r, size, dg)
		},
		"cold": func(id string, r io.Reader, size int64, dg []byte) error {
			return c.Put(ctx, edge.Video, id, r, size, dg)
		},
	} {
		for _, tc := range []struct {
			label string
			r     io.Reader
			size  int64
			dg    []byte
		}{
			{"long reader, size 0", bytes.NewReader(b), 0, empty},
			{"long reader, size 3", bytes.NewReader(b), 3, digest(b[:3])},
			{"short reader", bytes.NewReader(b[:3]), 5, d},
			{"short reader, digest of short", bytes.NewReader(b[:3]), 5, digest(b[:3])},
			{"error reader", io.MultiReader(bytes.NewReader(b[:2]), errReader{}), 5, d},
		} {
			id := newID(t)
			if err := fn(id, tc.r, tc.size, tc.dg); err == nil {
				t.Errorf("%s %s: accepted", name, tc.label)
			}
			if name == "hot" {
				if ht.held(edge.Video, id) {
					t.Errorf("hot %s: held", tc.label)
				}
			} else if _, err := c.Get(ctx, edge.Video, id, 0, -1); !errors.Is(err, objectstore.ErrNotFound) {
				t.Errorf("cold %s: readable (%v)", tc.label, err)
			}
		}
	}
	if got := ht.h.Bytes()[edge.Video]; got != 0 {
		t.Errorf("hot bytes %d after refused fills", got)
	}
	if got := c.Bytes()[edge.Video]; got != 0 {
		t.Errorf("cold bytes %d after refused puts", got)
	}
	if n := len(files(t, ht.dir)); n != 1 { // only the empty blob
		t.Errorf("hot files left: %d", n)
	}
	if n := len(files(t, cdir)); n != 1 {
		t.Errorf("cold files left: %d", n)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func digest(b []byte) []byte {
	d := sha512.Sum384(b)
	return d[:]
}

// A SetPolicy that shrinks the limits under existing data evicts down to
// the new limits, oldest first, and keeps pins; service off drops its
// unpinned blobs.
func TestHotPolicyShrinksUnderData(t *testing.T) {
	ctx := context.Background()
	ht := openHot(t, t.TempDir(), policy(1000, nil, edge.Video, edge.Music))
	v1 := ht.fill(edge.Video, 100)
	ht.now = ht.now.Add(time.Second)
	m1 := ht.fill(edge.Music, 100)
	v2 := ht.fill(edge.Video, 100)
	v3 := ht.fill(edge.Video, 100)
	if err := ht.h.SetPins(ctx, []string{v1}); err != nil {
		t.Fatal(err)
	}
	// Global 150: only the pin and one more fit... pin 100 leaves 50: nothing else.
	if err := ht.h.SetPolicy(ctx, policy(150, nil, edge.Video, edge.Music)); err != nil {
		t.Fatal(err)
	}
	if !ht.held(edge.Video, v1) {
		t.Fatal("pin evicted")
	}
	for _, x := range []struct {
		s  edge.Service
		id string
	}{{edge.Music, m1}, {edge.Video, v2}, {edge.Video, v3}} {
		if ht.held(x.s, x.id) {
			t.Errorf("%s/%s survived the shrink", x.s, x.id)
		}
	}
	// Global 0: pins still kept (they are placements, not cache).
	if err := ht.h.SetPolicy(ctx, policy(0, nil, edge.Video)); err != nil {
		t.Fatal(err)
	}
	if !ht.held(edge.Video, v1) {
		t.Fatal("pin evicted at limit 0")
	}
	var sum int64
	for _, n := range files(t, ht.dir) {
		sum += n
	}
	if sum != ht.h.Bytes()[edge.Video] {
		t.Fatalf("disk %d, accounts %v", sum, ht.h.Bytes())
	}
	// A service switched off holds nothing unpinned.
	ht.h.SetPins(ctx, nil)
	ht.h.SetPolicy(ctx, policy(1000, nil, edge.Video))
	a := ht.fill(edge.Video, 50)
	ht.h.SetPolicy(ctx, policy(1000, nil, edge.Music))
	if ht.held(edge.Video, a) {
		t.Fatal("blob of a service not in serve mode kept")
	}
}

// The uncapped share is the global limit divided among uncapped serving
// services: a service over that share is evicted from before one under it.
func TestHotUncappedShare(t *testing.T) {
	ctx := context.Background()
	ht := openHot(t, t.TempDir(), policy(300, nil, edge.Video, edge.Music, edge.Podcasts))
	// shares are 100 each.
	m1 := ht.fill(edge.Music, 60)
	ht.now = ht.now.Add(time.Second)
	v1 := ht.fill(edge.Video, 100)
	v2 := ht.fill(edge.Video, 100) // video over its share, music under
	// Music (oldest) is under share, so a podcast fill that needs room takes video's oldest.
	p1 := ht.fill(edge.Podcasts, 100)
	if !ht.held(edge.Music, m1) || ht.held(edge.Video, v1) || !ht.held(edge.Video, v2) || !ht.held(edge.Podcasts, p1) {
		t.Fatalf("eviction ignored shares: m1=%v v1=%v v2=%v p1=%v",
			ht.held(edge.Music, m1), ht.held(edge.Video, v1), ht.held(edge.Video, v2), ht.held(edge.Podcasts, p1))
	}
	_ = ctx
}

// A fill, a remove, a purge and an open of the same blob, run many times.
func TestHotSameBlobRace(t *testing.T) {
	ctx := context.Background()
	p := policy(1000, nil, edge.Video)
	ht := openHot(t, t.TempDir(), p)
	id := newID(t)
	b, d := blob(200)
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			for i := range 300 {
				switch (i + w) % 6 {
				case 0, 1:
					err := ht.h.Fill(ctx, edge.Video, id, bytes.NewReader(b), 200, d)
					if err != nil && !errors.Is(err, ErrBusy) && !errors.Is(err, ErrRemoved) {
						t.Error(err)
					}
				case 2:
					ht.h.Remove(ctx, edge.Video, id)
				case 3:
					q := p
					q.PurgeSeq = int64(w*1000 + i)
					ht.h.SetPolicy(ctx, q)
				case 4:
					if rc, err := ht.h.Open(ctx, edge.Video, id, 0, -1); err == nil {
						got, rerr := io.ReadAll(rc)
						rc.Close()
						// A concurrent remove may cut a read; what is read must be a prefix.
						if rerr == nil && !bytes.Equal(got, b) {
							t.Error("wrong bytes")
						}
					}
				case 5:
					ht.h.SetPins(ctx, []string{id})
					ht.h.SetPins(ctx, nil)
				}
			}
		})
	}
	wg.Wait()
	disk := files(t, ht.dir)
	got := ht.h.Bytes()[edge.Video]
	var sum int64
	for _, n := range disk {
		sum += n
	}
	if sum != got {
		t.Fatalf("disk %d, accounts %d", sum, got)
	}
	ht.h.mu.Lock()
	defer ht.h.mu.Unlock()
	if len(ht.h.acc.busy) != 0 || ht.h.acc.reserved[edge.Video] != 0 || ht.h.loose[edge.Video] < 0 {
		t.Fatalf("leaked state: busy=%d reserved=%d loose=%d", len(ht.h.acc.busy), ht.h.acc.reserved[edge.Video], ht.h.loose[edge.Video])
	}
	if ht.h.loose[edge.Video] != ht.h.looseRecount(edge.Video) {
		t.Fatal("loose bytes out of step with the list")
	}
}

func (h *Hot) looseRecount(s edge.Service) int64 {
	var n int64
	for el := h.lru[s].Front(); el != nil; el = el.Next() {
		n += el.Value.(*hotEntry).size
	}
	return n
}

// The mtime moves at most once a minute of reads, and a read within the
// minute leaves it alone.
func TestHotMtimeBumpOncePerMinute(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ht := openHot(t, dir, policy(1000, nil, edge.Video))
	id := ht.fill(edge.Video, 10)
	path := filepath.Join(dir, "video", id[:2], id)
	mt := func() time.Time {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return st.ModTime()
	}
	read := func() {
		rc, err := ht.h.Open(ctx, edge.Video, id, 0, -1)
		if err != nil {
			t.Fatal(err)
		}
		rc.Close()
	}
	read() // within a minute of the fill: no bump
	m0 := mt()
	ht.now = ht.now.Add(30 * time.Second)
	read()
	if !mt().Equal(m0) {
		t.Fatal("bumped within a minute")
	}
	ht.now = ht.now.Add(40 * time.Second)
	read()
	m1 := mt()
	if !m1.Equal(ht.now) {
		t.Fatalf("not bumped after a minute: %v vs %v", m1, ht.now)
	}
	ht.now = ht.now.Add(10 * time.Second)
	read()
	if !mt().Equal(m1) {
		t.Fatal("bumped twice within a minute")
	}
}

// A process killed in the middle of a fill leaves nothing servable.
func TestHotKilledDuringFill(t *testing.T) {
	if dir := os.Getenv("EDGENODE_KILL_DIR"); dir != "" {
		h, err := NewHot(context.Background(), dir, 1<<30, 0)
		if err != nil {
			os.Exit(2)
		}
		h.SetPolicy(context.Background(), policy(1<<20, nil, edge.Video))
		b, d := blob(1000)
		pr, pw := io.Pipe()
		go func() {
			pw.Write(b[:500])
			os.WriteFile(filepath.Join(dir, "ready"), nil, 0o600)
			select {}
		}()
		h.Fill(context.Background(), edge.Video, os.Getenv("EDGENODE_KILL_ID"), pr, 1000, d)
		os.Exit(3)
	}
	dir := t.TempDir()
	id := newID(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestHotKilledDuringFill$")
	cmd.Env = append(os.Environ(), "EDGENODE_KILL_DIR="+dir, "EDGENODE_KILL_ID="+id)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		if i > 500 {
			cmd.Process.Kill()
			t.Fatal("child never reached the fill")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cmd.Process.Kill()
	cmd.Wait()
	os.Remove(filepath.Join(dir, "ready"))
	h, err := NewHot(context.Background(), dir, 1<<30, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	h.SetPolicy(context.Background(), policy(1<<20, nil, edge.Video))
	if rc, err := h.Open(context.Background(), edge.Video, id, 0, -1); err == nil {
		rc.Close()
		t.Fatal("a half-written blob is servable after restart")
	}
	for f := range files(t, dir) {
		if strings.Contains(f, id) || strings.HasPrefix(f, ".tmp/") {
			t.Errorf("leftover %s", f)
		}
	}
	if h.Bytes()[edge.Video] != 0 {
		t.Fatalf("bytes %v", h.Bytes())
	}
}

// Cold ignores and never deletes keys that are not the edge's, even when
// the inventory asks for the blob ids of other keys, and a Delete of a
// blob that is not held deletes nothing else.
func TestColdForeignKeysUntouched(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	fsx, err := objectstore.NewFS(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer fsx.Close()
	data, d := blob(5)
	id := newID(t)
	foreign := []string{"video/" + id + ".bak", "other/" + id, "video/sub/" + id, "video/not-a-uuid", "web/" + id, "b/" + id}
	for _, k := range foreign {
		if err := fsx.Put(ctx, k, bytes.NewReader(data), 5, d); err != nil {
			t.Fatalf("%s: %v", k, err)
		}
	}
	c, err := NewCold(ctx, fsx)
	if err != nil {
		t.Fatal(err)
	}
	c.SetPolicy(coldPolicy(100))
	if b := c.Bytes(); b[edge.Video] != 0 {
		t.Fatalf("foreign keys counted: %v", b)
	}
	c.Delete(ctx, edge.Video, id)
	c.Delete(ctx, edge.Music, id)
	if err := c.Delete(ctx, edge.Video, "../"+id); err == nil {
		t.Error("a path as an id was accepted")
	}
	for _, k := range foreign {
		if _, err := fsx.Head(ctx, k); err != nil {
			t.Errorf("%s was touched: %v", k, err)
		}
	}
}
