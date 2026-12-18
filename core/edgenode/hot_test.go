package edgenode

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

func newID(t testing.TB) string {
	t.Helper()
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// blob returns n bytes and their SHA-384.
func blob(n int) ([]byte, []byte) {
	b := make([]byte, n)
	rand.Read(b)
	d := sha512.Sum384(b)
	return b, d[:]
}

// policy serves the services named, with hot limits: global, then per
// service when given.
func policy(global int64, caps map[edge.Service]int64, serve ...edge.Service) edge.Policy {
	p := edge.Default()
	p.Hot.MaxBytes = global
	for _, s := range serve {
		sp := &edge.ServicePolicy{Mode: edge.ModeServe, HotMaxBytes: caps[s]}
		switch s {
		case edge.Video:
			p.Services.Video = sp
		case edge.Music:
			p.Services.Music = sp
		case edge.Audiobooks:
			p.Services.Audiobooks = sp
		case edge.Podcasts:
			p.Services.Podcasts = sp
		}
	}
	return p
}

type hotT struct {
	t   *testing.T
	h   *Hot
	dir string
	now time.Time
}

func openHot(t *testing.T, dir string, p edge.Policy) *hotT {
	t.Helper()
	h, err := NewHot(context.Background(), dir, 1<<40, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	ht := &hotT{t: t, h: h, dir: dir, now: time.Unix(1_800_000_000, 0)}
	h.now = func() time.Time { return ht.now }
	if err := h.SetPolicy(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	return ht
}

func (ht *hotT) fill(svc edge.Service, n int) string {
	ht.t.Helper()
	id := newID(ht.t)
	b, d := blob(n)
	if err := ht.h.Fill(context.Background(), svc, id, bytes.NewReader(b), int64(n), d); err != nil {
		ht.t.Fatalf("fill %s: %v", svc, err)
	}
	return id
}

func (ht *hotT) has(svc edge.Service, id string) bool {
	ht.t.Helper()
	rc, err := ht.h.Open(context.Background(), svc, id, 0, -1)
	if errors.Is(err, objectstore.ErrNotFound) {
		return false
	}
	if err != nil {
		ht.t.Fatal(err)
	}
	rc.Close()
	return true
}

// held reports without marking anything used.
func (ht *hotT) held(svc edge.Service, id string) bool {
	ht.h.mu.Lock()
	defer ht.h.mu.Unlock()
	return ht.h.entries[ref{svc, id}] != nil
}

// files lists the regular files under dir, by path relative to it.
func files(t *testing.T, dir string) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			st, err := d.Info()
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(dir, p)
			out[filepath.ToSlash(rel)] = st.Size()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestHotLRUOrder(t *testing.T) {
	ht := openHot(t, t.TempDir(), policy(300, nil, edge.Video))
	a := ht.fill(edge.Video, 100)
	b := ht.fill(edge.Video, 100)
	c := ht.fill(edge.Video, 100)
	if !ht.has(edge.Video, a) { // a is now the most recent
		t.Fatal("a missing")
	}
	d := ht.fill(edge.Video, 100)
	if ht.held(edge.Video, b) {
		t.Fatal("b, the least recently used, was kept")
	}
	for _, id := range []string{a, c, d} {
		if !ht.held(edge.Video, id) {
			t.Fatal("a recently used blob was evicted")
		}
	}
	if got := ht.h.Bytes()[edge.Video]; got != 300 {
		t.Fatalf("bytes %d, want 300", got)
	}
	if len(files(t, ht.dir)) != 3 {
		t.Fatalf("files on disk: %v", files(t, ht.dir))
	}
}

func TestHotPinsKeptUnderPressure(t *testing.T) {
	ctx := context.Background()
	ht := openHot(t, t.TempDir(), policy(300, nil, edge.Video))
	a := ht.fill(edge.Video, 100)
	b := ht.fill(edge.Video, 100)
	if err := ht.h.SetPins(ctx, []string{a, b}); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		ht.fill(edge.Video, 100)
	}
	if !ht.held(edge.Video, a) || !ht.held(edge.Video, b) {
		t.Fatal("a pinned blob was evicted")
	}
	// Only 100 bytes are not pinned: a larger fill does not fit and evicts
	// nothing.
	before := ht.h.Bytes()[edge.Video]
	big, d := blob(150)
	err := ht.h.Fill(ctx, edge.Video, newID(t), bytes.NewReader(big), 150, d)
	if !errors.Is(err, ErrNoRoom) {
		t.Fatalf("fill past the pins: %v, want ErrNoRoom", err)
	}
	if ht.h.Bytes()[edge.Video] != before {
		t.Fatal("a refused fill evicted something")
	}
	// Unpinned, they are evictable again.
	if err := ht.h.SetPins(ctx, nil); err != nil {
		t.Fatal(err)
	}
	ht.fill(edge.Video, 300)
	if ht.held(edge.Video, a) || ht.held(edge.Video, b) {
		t.Fatal("unpinned blobs were kept past the limit")
	}
}

func TestHotPerServiceLimits(t *testing.T) {
	ctx := context.Background()
	ht := openHot(t, t.TempDir(), policy(400, map[edge.Service]int64{edge.Video: 200}, edge.Video, edge.Music))
	m1 := ht.fill(edge.Music, 100)
	v1 := ht.fill(edge.Video, 100)
	ht.fill(edge.Video, 100)
	ht.fill(edge.Video, 100) // video over its 200: its own oldest goes
	if ht.held(edge.Video, v1) || !ht.held(edge.Music, m1) {
		t.Fatal("a service over its limit evicted another's blob, or kept its own")
	}
	if got := ht.h.Bytes(); got[edge.Video] != 200 || got[edge.Music] != 100 {
		t.Fatalf("bytes %v", got)
	}

	// Music, uncapped, fills the rest and more: its own oldest goes, video
	// (within its share) is left alone.
	ht.fill(edge.Music, 100)
	ht.fill(edge.Music, 100)
	if ht.held(edge.Music, m1) {
		t.Fatal("music over the global limit kept its oldest")
	}
	if ht.h.Bytes()[edge.Video] != 200 {
		t.Fatal("music evicted video within its share")
	}

	// A service that is not served holds nothing, and refuses fills.
	if err := ht.h.SetPolicy(ctx, policy(400, map[edge.Service]int64{edge.Video: 200}, edge.Video)); err != nil {
		t.Fatal(err)
	}
	if ht.h.Bytes()[edge.Music] != 0 {
		t.Fatal("music still held after it stopped being served")
	}
	b, d := blob(10)
	if err := ht.h.Fill(ctx, edge.Music, newID(t), bytes.NewReader(b), 10, d); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("fill of an unserved service: %v", err)
	}

	// The local ceiling caps the policy.
	h2, err := NewHot(ctx, t.TempDir(), 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	if err := h2.SetPolicy(ctx, policy(400, nil, edge.Video)); err != nil {
		t.Fatal(err)
	}
	b, d = blob(60)
	if err := h2.Fill(ctx, edge.Video, newID(t), bytes.NewReader(b), 60, d); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("fill past the ceiling: %v", err)
	}
}

func TestHotFillTakesFromServicesOverTheirShare(t *testing.T) {
	ht := openHot(t, t.TempDir(), policy(400, nil, edge.Video, edge.Music))
	var music []string
	for range 4 {
		music = append(music, ht.fill(edge.Music, 100))
	}
	// Video has nothing of its own: music, over its half, gives way from
	// its oldest.
	ht.fill(edge.Video, 100)
	ht.fill(edge.Video, 100)
	if ht.held(edge.Music, music[0]) || ht.held(edge.Music, music[1]) || !ht.held(edge.Music, music[2]) {
		t.Fatal("music did not give way from its oldest")
	}
	// Video at its share now evicts its own oldest first.
	v := ht.fill(edge.Video, 100)
	if !ht.held(edge.Video, v) || ht.h.Bytes()[edge.Video] != 200 || ht.h.Bytes()[edge.Music] != 200 {
		t.Fatalf("bytes %v", ht.h.Bytes())
	}
}

func TestHotPurge(t *testing.T) {
	ctx := context.Background()
	p := policy(1000, nil, edge.Video, edge.Music)
	ht := openHot(t, t.TempDir(), p)
	pinned := ht.fill(edge.Video, 100)
	other := ht.fill(edge.Video, 100)
	m := ht.fill(edge.Music, 100)
	if err := ht.h.SetPins(ctx, []string{pinned}); err != nil {
		t.Fatal(err)
	}
	// The same counter again purges nothing.
	if err := ht.h.SetPolicy(ctx, p); err != nil {
		t.Fatal(err)
	}
	if !ht.held(edge.Video, other) {
		t.Fatal("an unchanged purge counter purged")
	}
	p.PurgeSeq = 1
	if err := ht.h.SetPolicy(ctx, p); err != nil {
		t.Fatal(err)
	}
	if ht.held(edge.Video, other) || ht.held(edge.Music, m) || !ht.held(edge.Video, pinned) {
		t.Fatal("purge did not drop exactly the unpinned blobs")
	}
	if ht.h.PurgeSeq() != 1 {
		t.Fatal("purge counter not recorded")
	}
	if got := files(t, ht.dir); len(got) != 1 {
		t.Fatalf("files after purge: %v", got)
	}
	// A cache opened with the applied counter does not purge again.
	ht.fill(edge.Video, 100)
	ht.h.Close()
	h2, err := NewHot(ctx, ht.dir, 1<<40, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	if err := h2.SetPolicy(ctx, p); err != nil {
		t.Fatal(err)
	}
	if h2.Bytes()[edge.Video] != 200 {
		t.Fatal("an applied purge ran again after a restart")
	}
}

// failingReader yields n bytes and then fails.
type failingReader struct {
	r io.Reader
	n int
}

func (f *failingReader) Read(p []byte) (int, error) {
	if f.n == 0 {
		return 0, errors.New("connection reset")
	}
	if len(p) > f.n {
		p = p[:f.n]
	}
	m, err := f.r.Read(p)
	f.n -= m
	return m, err
}

func TestHotFillIsVerified(t *testing.T) {
	ctx := context.Background()
	ht := openHot(t, t.TempDir(), policy(1000, nil, edge.Video))
	b, _ := blob(200)
	_, wrong := blob(200)
	id := newID(t)
	if err := ht.h.Fill(ctx, edge.Video, id, bytes.NewReader(b), 200, wrong); !errors.Is(err, objectstore.ErrDigestMismatch) {
		t.Fatalf("wrong digest: %v", err)
	}
	if ht.has(edge.Video, id) {
		t.Fatal("a blob with the wrong digest is servable")
	}
	d := sha512.Sum384(b)
	right := d[:]
	if err := ht.h.Fill(ctx, edge.Video, id, &failingReader{r: bytes.NewReader(b), n: 100}, 200, right); err == nil {
		t.Fatal("a fill whose reader failed succeeded")
	}
	if err := ht.h.Fill(ctx, edge.Video, id, bytes.NewReader(b), 200, nil); err == nil {
		t.Fatal("a fill without a digest succeeded")
	}
	if ht.has(edge.Video, id) || len(files(t, ht.dir)) != 0 || ht.h.Bytes()[edge.Video] != 0 {
		t.Fatalf("failed fills left something: %v", files(t, ht.dir))
	}
	// The same blob, right this time.
	if err := ht.h.Fill(ctx, edge.Video, id, bytes.NewReader(b), 200, right); err != nil {
		t.Fatal(err)
	}
	rc, err := ht.h.Open(ctx, edge.Video, id, 50, 10)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, b[50:60]) {
		t.Fatal("ranged read returned the wrong bytes")
	}
}

func TestHotRefusesWhatIsNotABlob(t *testing.T) {
	ctx := context.Background()
	ht := openHot(t, t.TempDir(), policy(1000, nil, edge.Video))
	b, d := blob(10)
	for _, c := range []struct {
		svc edge.Service
		id  string
	}{
		{edge.Web, newID(t)},
		{"other", newID(t)},
		{edge.Video, "../../etc/passwd"},
		{edge.Video, strings.ToUpper(newID(t))},
		{edge.Video, ""},
	} {
		if err := ht.h.Fill(ctx, c.svc, c.id, bytes.NewReader(b), 10, d); !errors.Is(err, ErrInvalid) {
			t.Errorf("fill %q %q: %v", c.svc, c.id, err)
		}
		if _, err := ht.h.Open(ctx, c.svc, c.id, 0, -1); !errors.Is(err, ErrInvalid) {
			t.Errorf("open %q %q: %v", c.svc, c.id, err)
		}
	}
}

func TestHotRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	p := policy(1000, nil, edge.Video, edge.Music, edge.Podcasts)
	ht := openHot(t, dir, p)
	a := ht.fill(edge.Video, 100)
	b := ht.fill(edge.Video, 120)
	c := ht.fill(edge.Music, 130)
	ht.fill(edge.Podcasts, 7)
	// Fills share one clock reading here; spread their mtimes so the
	// order is the fill order, then use a after a minute: its mtime moves.
	for i, id := range []string{a, b} {
		at := ht.now.Add(time.Duration(i) * time.Second)
		if err := os.Chtimes(filepath.Join(dir, "video", id[:2], id), at, at); err != nil {
			t.Fatal(err)
		}
	}
	ht.now = ht.now.Add(2 * touchEvery)
	ht.has(edge.Video, a)
	before := ht.h.Bytes()

	// A crash during a fill leaves its temporary file, which the restart
	// discards.
	if err := os.WriteFile(filepath.Join(dir, ".tmp", "partial"), []byte("half a blob"), 0o600); err != nil {
		t.Fatal(err)
	}
	ht.h.Close()

	h2 := openHot(t, dir, p)
	if got := h2.h.Bytes(); fmt.Sprint(got) != fmt.Sprint(before) {
		t.Fatalf("bytes after restart %v, before %v", got, before)
	}
	for f := range files(t, dir) {
		if strings.HasPrefix(f, ".tmp/") {
			t.Errorf("leftover %s survived the restart", f)
		}
	}
	if !h2.held(edge.Music, c) {
		t.Fatal("a blob was lost in the restart")
	}
	// The LRU came back from the mtimes: b, not a, is the oldest video.
	if err := h2.h.SetPolicy(ctx, policy(1000, map[edge.Service]int64{edge.Video: 220}, edge.Video, edge.Music, edge.Podcasts)); err != nil {
		t.Fatal(err)
	}
	h2.fill(edge.Video, 100)
	if h2.held(edge.Video, b) || !h2.held(edge.Video, a) {
		t.Fatal("the LRU order did not survive the restart")
	}
}

// A hot directory holding anything the cache did not write is refused,
// without naming or touching any of it: the setting may point at
// someone's files.
func TestHotRefusesForeignEntries(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ht := openHot(t, dir, policy(1000, nil, edge.Video))
	ht.fill(edge.Video, 100)
	ht.h.Close()
	junk := []string{"video/zz/" + newID(t), "video/not-a-blob", "stray", ".hidden", "Upper", "web/" + newID(t)[:2] + "/x"}
	for _, j := range junk {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, j)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, j), []byte("someone's"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	os.Chmod(dir, 0o755)
	before := files(t, dir)
	h, err := NewHot(ctx, dir, 1<<30, 0)
	if err == nil {
		h.Close()
		t.Fatal("a hot directory with foreign entries was opened")
	}
	if !strings.Contains(err.Error(), "MEDIAVAULT_EDGE_HOT_DIR") || !strings.Contains(err.Error(), " 6 entries") {
		t.Fatalf("error %q does not name the setting and the count", err)
	}
	for _, j := range append(junk, "zz", "not-a-blob", "hidden") {
		if strings.Contains(err.Error(), filepath.Base(j)) {
			t.Fatalf("error %q names a file", err)
		}
	}
	if got := files(t, dir); fmt.Sprint(got) != fmt.Sprint(before) {
		t.Fatalf("a refused start changed the directory: %v, was %v", got, before)
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o755 {
		t.Fatalf("a refused start changed the directory's mode: %v", st.Mode())
	}
}

func TestHotFileModes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "hot")
	ht := openHot(t, dir, policy(1000, nil, edge.Video))
	id := ht.fill(edge.Video, 10)
	for p, want := range map[string]os.FileMode{
		dir:                                     0o700 | os.ModeDir,
		filepath.Join(dir, "video"):             0o700 | os.ModeDir,
		filepath.Join(dir, "video", id[:2]):     0o700 | os.ModeDir,
		filepath.Join(dir, "video", id[:2], id): 0o600,
	} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode() != want {
			t.Errorf("%s: mode %v, want %v", p, st.Mode(), want)
		}
	}
}

func TestHotRemoveDuringFill(t *testing.T) {
	ctx := context.Background()
	ht := openHot(t, t.TempDir(), policy(1000, nil, edge.Video))
	id := newID(t)
	b, d := blob(100)
	pr, pw := io.Pipe()
	done := make(chan error)
	go func() { done <- ht.h.Fill(ctx, edge.Video, id, pr, 100, d) }()
	pw.Write(b[:10])
	if err := ht.h.Fill(ctx, edge.Video, id, bytes.NewReader(b), 100, d); !errors.Is(err, ErrBusy) {
		t.Fatalf("a second fill of a blob being filled: %v", err)
	}
	if err := ht.h.Remove(ctx, edge.Video, id); err != nil {
		t.Fatal(err)
	}
	pw.Write(b[10:])
	pw.Close()
	if err := <-done; !errors.Is(err, ErrRemoved) {
		t.Fatalf("fill removed while running: %v", err)
	}
	if ht.has(edge.Video, id) || len(files(t, ht.dir)) != 0 || ht.h.Bytes()[edge.Video] != 0 {
		t.Fatal("a blob removed during its fill was kept")
	}
}

// TestHotConcurrent runs fills, reads, removals, pins and purges at once
// (run it with -race) and then checks that the accounts match the disk.
func TestHotConcurrent(t *testing.T) {
	ctx := context.Background()
	p := policy(2000, map[edge.Service]int64{edge.Music: 800}, edge.Video, edge.Music)
	ht := openHot(t, t.TempDir(), p)
	type obj struct {
		svc edge.Service
		id  string
		b   []byte
		d   []byte
	}
	var objs []obj
	for i := range 40 {
		svc := edge.Video
		if i%3 == 0 {
			svc = edge.Music
		}
		b, d := blob(50 + i*5)
		objs = append(objs, obj{svc, newID(t), b, d})
	}
	var wg sync.WaitGroup
	for w := range 6 {
		wg.Go(func() {
			for i := range 200 {
				o := objs[(i*7+w*13)%len(objs)]
				switch (i + w) % 5 {
				case 0, 1:
					err := ht.h.Fill(ctx, o.svc, o.id, bytes.NewReader(o.b), int64(len(o.b)), o.d)
					if err != nil && !errors.Is(err, ErrBusy) && !errors.Is(err, ErrRemoved) && !errors.Is(err, ErrNoRoom) {
						t.Error(err)
					}
				case 2:
					rc, err := ht.h.Open(ctx, o.svc, o.id, 0, -1)
					if err == nil {
						got, err := io.ReadAll(rc)
						rc.Close()
						if err == nil && !bytes.Equal(got, o.b) {
							t.Error("read the wrong bytes")
						}
					}
				case 3:
					if err := ht.h.Remove(ctx, o.svc, o.id); err != nil {
						t.Error(err)
					}
				case 4:
					if i%40 == 4 {
						q := p
						q.PurgeSeq = int64(i)
						ht.h.SetPolicy(ctx, q)
					} else {
						ht.h.SetPins(ctx, []string{objs[i%len(objs)].id})
					}
				}
			}
		})
	}
	wg.Wait()
	var sum int64
	for _, n := range files(t, ht.dir) {
		sum += n
	}
	got := ht.h.Bytes()
	if got[edge.Video]+got[edge.Music] != sum {
		t.Fatalf("accounts %v, disk %d", got, sum)
	}
	if got[edge.Music] > 800 {
		t.Fatalf("music over its limit: %v", got)
	}
	ht.h.mu.Lock()
	defer ht.h.mu.Unlock()
	if len(ht.h.acc.busy) != 0 || ht.h.acc.reserved[edge.Video] != 0 || ht.h.acc.reserved[edge.Music] != 0 {
		t.Fatal("a reservation outlived its fill")
	}
}
