package blobs

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/librarykeys"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

func (f *fixture) publish(t *testing.T, lib string) Blob {
	t.Helper()
	b, err := f.s.Publish(context.Background(), req(lib, plain(t, 2048)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (f *fixture) committed(t *testing.T, lib string) Blob {
	t.Helper()
	b := f.publish(t, lib)
	if err := f.commit(t, b.ID, lib); err != nil {
		t.Fatal(err)
	}
	return b
}

func (f *fixture) sweep(t *testing.T, now time.Time) SweepCounts {
	t.Helper()
	c, err := f.s.Sweep(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (f *fixture) strays(t *testing.T, now time.Time) StrayCounts {
	t.Helper()
	c, err := f.s.SweepStrays(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (f *fixture) has(t *testing.T, key string) bool {
	t.Helper()
	_, err := f.fs.Head(context.Background(), key)
	if errors.Is(err, objectstore.ErrNotFound) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

func (f *fixture) row(t *testing.T, id string) bool {
	t.Helper()
	_, err := f.s.Get(context.Background(), id)
	if errors.Is(err, ErrNotFound) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

func (f *fixture) put(t *testing.T, key string) {
	t.Helper()
	if err := f.fs.Put(context.Background(), key, strings.NewReader("x"), 1, nil); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) retire(t *testing.T, id string, grace time.Duration) {
	t.Helper()
	ctx := context.Background()
	if err := db.Tx(ctx, f.d, func(tx *sql.Tx) error { return f.s.Retire(ctx, tx, id, grace) }); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) listed(t *testing.T, prefix string) []string {
	t.Helper()
	ents, _, err := f.fs.List(context.Background(), prefix, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Key)
	}
	return out
}

// TestSweepStagingLeftByACrash: a publish whose process died before the
// commit leaves a staging row and its object; the first sweep after the
// staging expiry removes both, and none before it does.
func TestSweepStagingLeftByACrash(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	b := f.publish(t, lib)
	now := time.Now()
	if c := f.sweep(t, now); c != (SweepCounts{}) {
		t.Fatalf("before expiry: %+v", c)
	}
	if !f.row(t, b.ID) || !f.has(t, Key(b.ID)) {
		t.Fatal("a live staging blob went")
	}
	c := f.sweep(t, now.Add(DefaultStagingTTL+time.Second))
	if c.Expired != 1 || c.Deleted != 1 {
		t.Fatalf("after expiry: %+v", c)
	}
	if f.row(t, b.ID) || f.has(t, Key(b.ID)) {
		t.Fatal("the expired staging blob is still there")
	}
}

// TestSweepStagingConditional (18.8): the expired staging row is retired
// by a conditional update before its key goes, so the late commit fails;
// a row committed before the sweep is not touched.
func TestSweepStagingConditional(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	late := f.publish(t, lib)
	early := f.publish(t, lib)
	if err := f.commit(t, early.ID, lib); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	at := time.Now().Add(2 * DefaultStagingTTL)
	err := db.Tx(ctx, f.d, func(tx *sql.Tx) error {
		n, err := f.s.q.WithTx(tx).RetireExpiredStaging(ctx, at.UnixMilli())
		if err == nil && n != 1 {
			t.Errorf("retired %d rows, want 1", n)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := f.s.Get(ctx, late.ID); got.State != Retired || !f.has(t, Key(late.ID)) {
		t.Fatalf("after the conditional update: state %s; the object must still be there", got.State)
	}
	if err := f.commit(t, late.ID, lib); !errors.Is(err, ErrState) {
		t.Fatalf("commit after the retire: %v", err)
	}
	f.sweep(t, at)
	if got, _ := f.s.Get(ctx, early.ID); got.State != Committed || !f.has(t, Key(early.ID)) {
		t.Fatal("the committed blob was touched")
	}
	if f.row(t, late.ID) || f.has(t, Key(late.ID)) {
		t.Fatal("the retired blob is still there")
	}
}

// TestSweepRetiredGraceAndHolds: a retired blob waits out its grace,
// then is kept while a hold row (Hold) or a registered holder holds it,
// and goes once released.
func TestSweepRetiredGraceAndHolds(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	ctx := context.Background()
	b := f.committed(t, lib)
	now := time.Now()
	if err := f.s.Hold(ctx, b.ID, "reader-1", now.Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.retire(t, b.ID, time.Hour)
	if c := f.sweep(t, now.Add(30*time.Minute)); c.Deleted != 0 || !f.has(t, Key(b.ID)) {
		t.Fatalf("inside the grace: %+v", c)
	}
	for _, after := range []time.Duration{2 * time.Hour, 24 * time.Hour} {
		if c := f.sweep(t, now.Add(after)); c.Held != 1 || c.Deleted != 0 || !f.has(t, Key(b.ID)) || !f.row(t, b.ID) {
			t.Fatalf("held, %s on: %+v", after, c)
		}
	}
	var registered atomic.Bool
	registered.Store(true)
	f.s.RegisterHold(func(_ context.Context, id string) bool { return id == b.ID && registered.Load() })
	if err := f.s.Release(ctx, b.ID, "reader-1"); err != nil {
		t.Fatal(err)
	}
	if c := f.sweep(t, now.Add(2*time.Hour)); c.Held != 1 || !f.has(t, Key(b.ID)) {
		t.Fatalf("held by a registered holder: %+v", c)
	}
	registered.Store(false)
	if c := f.sweep(t, now.Add(2*time.Hour)); c.Deleted != 1 || c.Held != 0 {
		t.Fatalf("released: %+v", c)
	}
	if f.row(t, b.ID) || f.has(t, Key(b.ID)) {
		t.Fatal("the released blob is still there")
	}
}

// TestSweepHoldExpires: a hold whose time has passed holds nothing.
func TestSweepHoldExpires(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	b := f.committed(t, lib)
	now := time.Now()
	if err := f.s.Hold(context.Background(), b.ID, "transfer", now.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.retire(t, b.ID, time.Hour)
	if c := f.sweep(t, now.Add(2*time.Hour)); c.Held != 1 {
		t.Fatalf("%+v", c)
	}
	if c := f.sweep(t, now.Add(4*time.Hour)); c.Deleted != 1 {
		t.Fatalf("%+v", c)
	}
}

// failDelete fails every Delete of the keys it names.
type failDelete struct {
	objectstore.Store
	key string
}

func (s failDelete) Delete(ctx context.Context, key string) error {
	if key == s.key {
		return errors.New("store down")
	}
	return s.Store.Delete(ctx, key)
}

// TestSweepFailedStoreDeleteKeepsRow: the row goes only after its object.
func TestSweepFailedStoreDeleteKeepsRow(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	b := f.committed(t, lib)
	f.retire(t, b.ID, time.Minute)
	later := time.Now().Add(time.Hour)
	c, err := f.with(failDelete{f.fs, Key(b.ID)}).Sweep(context.Background(), later)
	if err != nil || c.Failed != 1 || c.Deleted != 0 || !f.row(t, b.ID) {
		t.Fatalf("%+v %v", c, err)
	}
	if c := f.sweep(t, later); c.Deleted != 1 || f.row(t, b.ID) || f.has(t, Key(b.ID)) {
		t.Fatalf("the next pass: %+v", c)
	}
}

// TestSweepNeverCommitted: whatever the clock says (far past, far
// future), committed blobs stay: a real one, a damaged one (18.3) and a
// crafted row with its object, in both passes.
func TestSweepNeverCommitted(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	ctx := context.Background()
	plainB := f.committed(t, lib)
	damaged := f.committed(t, lib)
	if err := f.s.MarkDamaged(ctx, damaged.ID); err != nil {
		t.Fatal(err)
	}
	crafted := db.NewID()
	sum := bytes.Repeat([]byte{1}, 48)
	err := db.Tx(ctx, f.d, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO blobs (id, library_id, kind, state, plain_size, plain_sha384, cipher_size, cipher_sha384,
			kek_generation, wrapped_dek, created_at, expires_at, damaged_at) VALUES (?, ?, 'original', 'committed', 1, ?, 2, ?, 1, ?, 0, NULL, 1)`,
			crafted, lib, sum, sum, bytes.Repeat([]byte{2}, 60))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	f.put(t, Key(crafted))
	for _, now := range []time.Time{time.Unix(0, 0), time.Now(), time.Now().Add(100 * 365 * 24 * time.Hour), time.UnixMilli(1 << 60)} {
		f.sweep(t, now)
		f.strays(t, now)
	}
	for _, id := range []string{plainB.ID, damaged.ID, crafted} {
		got, err := f.s.Get(ctx, id)
		if err != nil || got.State != Committed || !f.has(t, Key(id)) {
			t.Fatalf("committed blob changed: %+v %v", got, err)
		}
	}
	if got, _ := f.s.Get(ctx, damaged.ID); got.DamagedAt == 0 {
		t.Fatal("the damage mark went")
	}
}

// TestSweepStrayBlobs: an object under b/ with no row goes once it is a
// day old, not before.
func TestSweepStrayBlobs(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	kept := f.committed(t, lib)
	stray := Key(db.NewID())
	odd := "b/zz/not-an-id"
	f.put(t, stray)
	f.put(t, odd)
	now := time.Now()
	if c := f.strays(t, now.Add(23*time.Hour)); c.Blobs != 0 || !f.has(t, stray) || !f.has(t, odd) {
		t.Fatalf("a young stray went: %+v", c)
	}
	if c := f.strays(t, now.Add(25*time.Hour)); c.Blobs != 2 || c.Failed != 0 {
		t.Fatalf("%+v", c)
	}
	if f.has(t, stray) || f.has(t, odd) {
		t.Fatal("an old stray is still there")
	}
	if !f.has(t, Key(kept.ID)) {
		t.Fatal("the committed blob's object went")
	}
}

// TestSweepStraysLeaveUploadsAndLiveKeys: u/ is never touched, nor any
// k/ object of a library that has a row (whether or not a key row names
// it); only a deleted library's k/ objects go.
func TestSweepStraysLeaveUploadsAndLiveKeys(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	if err := f.keys.PutObject(context.Background(), lib); err != nil {
		t.Fatal(err)
	}
	gone := db.NewID()
	keep := []string{"u/" + db.NewID() + "/1", "u/x", "k/" + lib + "/1", "k/" + lib + "/99", "k/loose"}
	for _, k := range keep {
		if k != "k/"+lib+"/1" {
			f.put(t, k)
		}
	}
	f.put(t, "k/"+gone+"/1")
	f.put(t, "k/"+gone+"/2")
	c := f.strays(t, time.Now().Add(30*24*time.Hour))
	if c.Keys != 2 || c.Blobs != 0 || c.Failed != 0 {
		t.Fatalf("%+v", c)
	}
	for _, k := range keep {
		if !f.has(t, k) {
			t.Errorf("%s went", k)
		}
	}
	if got := f.listed(t, "k/"+gone+"/"); len(got) != 0 {
		t.Fatalf("the deleted library's key objects are left: %q", got)
	}
}

// aborter counts the stale upload aborts the daily pass asks for.
type aborter struct {
	objectstore.Store
	n atomic.Int32
}

func (a *aborter) AbortStaleUploads(context.Context) (int, error) { a.n.Add(1); return 3, nil }

func TestSweepStraysAbortsStaleUploads(t *testing.T) {
	f := setup(t)
	a := &aborter{Store: f.fs}
	c, err := f.with(a).SweepStrays(context.Background(), time.Now())
	if err != nil || c.Uploads != 3 || a.n.Load() != 1 {
		t.Fatalf("%+v %v, aborts %d", c, err, a.n.Load())
	}
}

// TestRetireLibrary: deleting a library with committed, staging and held
// blobs retires all of them in the delete's transaction; nothing of it
// opens afterwards, no new blob can be published to it, its b/ objects
// go once the holds are released, and its k/ objects go once its row is
// gone. Another library is untouched.
func TestRetireLibrary(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	lib, other := f.library(t), f.library(t)
	for _, l := range []string{lib, other} {
		if err := f.keys.PutObject(ctx, l); err != nil {
			t.Fatal(err)
		}
	}
	committed := f.committed(t, lib)
	staging := f.publish(t, lib)
	held := f.committed(t, lib)
	otherB := f.committed(t, other)
	// Warm the key cache, as a server that served the library has.
	if r, err := f.s.Open(ctx, held.ID); err != nil {
		t.Fatal(err)
	} else {
		r.Close()
	}
	if err := f.s.Hold(ctx, held.ID, "download-1", time.Now().Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	err := db.Tx(ctx, f.d, func(tx *sql.Tx) error {
		if err := f.s.RetireLibrary(ctx, tx, lib, time.Hour); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM libraries WHERE id = ?`, lib)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []Blob{committed, staging, held} {
		got, err := f.s.Get(ctx, b.ID)
		if err != nil || got.State != Retired {
			t.Fatalf("after the delete: %+v %v", got, err)
		}
		if _, err := f.s.Open(ctx, b.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("open of a deleted library's blob: %v", err)
		}
		if _, _, err := f.s.OpenCipher(ctx, b.ID, 0, -1); !errors.Is(err, ErrNotFound) {
			t.Fatalf("cipher open of a deleted library's blob: %v", err)
		}
	}
	if _, err := f.s.Publish(ctx, req(lib, plain(t, 10))); !errors.Is(err, librarykeys.ErrNoKey) {
		t.Fatalf("publish to a deleted library: %v", err)
	}

	now := time.Now()
	if c := f.sweep(t, now.Add(2*time.Hour)); c.Deleted != 2 || c.Held != 1 {
		t.Fatalf("%+v", c)
	}
	if c := f.strays(t, now); c.Keys != 1 {
		t.Fatalf("%+v", c)
	}
	if got := f.listed(t, "k/"+lib+"/"); len(got) != 0 {
		t.Fatalf("k/ objects left: %q", got)
	}
	if _, err := f.s.Open(ctx, held.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("open of the held blob: %v", err)
	}
	if err := f.s.Release(ctx, held.ID, "download-1"); err != nil {
		t.Fatal(err)
	}
	if c := f.sweep(t, now.Add(2*time.Hour)); c.Deleted != 1 {
		t.Fatalf("%+v", c)
	}
	if got := f.listed(t, "b/"); len(got) != 1 || got[0] != Key(otherB.ID) {
		t.Fatalf("b/ holds %q, want only the other library's blob", got)
	}
	if got := f.listed(t, "k/"); len(got) != 1 || got[0] != "k/"+other+"/1" {
		t.Fatalf("k/ holds %q, want only the other library's key", got)
	}
	r, err := f.s.Open(ctx, otherB.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.Copy(io.Discard, r); err != nil {
		t.Fatal(err)
	}
}

// TestRunSweep: the loop runs both passes on its clock and intervals and
// stops with its context, logging counts without ids or keys.
func TestRunSweep(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	b := f.committed(t, lib)
	stray := Key(db.NewID())
	f.put(t, stray)
	var buf syncBuffer
	var future atomic.Bool
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.s.RunSweep(ctx, SweepOptions{
			Every: 2 * time.Millisecond, StrayEvery: 3 * time.Millisecond,
			Now: func() time.Time {
				if future.Load() {
					return time.Now().Add(48 * time.Hour)
				}
				return time.Now()
			},
			Logger: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		})
	}()
	f.retire(t, b.ID, time.Hour)
	future.Store(true)
	deadline := time.Now().Add(5 * time.Second)
	for f.has(t, Key(b.ID)) || f.has(t, stray) {
		if time.Now().After(deadline) {
			t.Fatal("the loop did not sweep")
		}
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not stop with its context")
	}
	out := buf.String()
	if !strings.Contains(out, "blob sweep") || !strings.Contains(out, "blob stray sweep") {
		t.Fatalf("log: %s", out)
	}
	if strings.Contains(out, b.ID) || strings.Contains(out, stray) || strings.Contains(out, lib) {
		t.Fatalf("the log names an id or key: %s", out)
	}
}

// syncBuffer is a log sink the sweep goroutine and the test share.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestSweepHolderFailsSafe: a registered holder that does not answer in
// time, or panics, holds the blob; it waits for a later pass.
func TestSweepHolderFailsSafe(t *testing.T) {
	saved := holdTimeout
	holdTimeout = 20 * time.Millisecond
	t.Cleanup(func() { holdTimeout = saved })
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	for name, holder := range map[string]func(context.Context, string) bool{
		"ignores its context": func(context.Context, string) bool { <-stuck; return false },
		"times out":           func(ctx context.Context, _ string) bool { <-ctx.Done(); time.Sleep(time.Millisecond); return false },
		"panics":              func(context.Context, string) bool { panic("holder broke") },
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			lib := f.library(t)
			b := f.committed(t, lib)
			f.retire(t, b.ID, time.Minute)
			f.s.RegisterHold(holder)
			if c := f.sweep(t, time.Now().Add(time.Hour)); c.Held != 1 || c.Deleted != 0 || !f.row(t, b.ID) || !f.has(t, Key(b.ID)) {
				t.Fatalf("%+v", c)
			}
		})
	}
}

// pagedStore lists one object a page and runs between once after the
// first k/ page.
type pagedStore struct {
	objectstore.Store
	between func()
	ran     bool
}

func (p *pagedStore) List(ctx context.Context, prefix, after string, _ int) ([]objectstore.Entry, string, error) {
	es, next, err := p.Store.List(ctx, prefix, after, 1)
	if prefix == "k/" && !p.ran {
		p.ran = true
		p.between()
	}
	return es, next, err
}

// TestSweepKeysOrder: a library created while the k/ pass runs, between
// a page's listing and its row read and before a later page lists it,
// keeps its key object.
func TestSweepKeysOrder(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	first := f.library(t)
	if err := f.keys.PutObject(ctx, first); err != nil {
		t.Fatal(err)
	}
	gone := db.NewID()
	f.put(t, "k/"+gone+"/1")
	var created []string
	p := &pagedStore{Store: f.fs, between: func() {
		// Until one sorts after every key listed so far, so a later
		// page lists it.
		for range 64 {
			lib := f.library(t)
			if err := f.keys.PutObject(ctx, lib); err != nil {
				t.Error(err)
			}
			created = append(created, lib)
			if lib > first && lib > gone {
				return
			}
		}
		t.Error("no library id sorted last")
	}}
	c, err := f.with(p).SweepStrays(ctx, time.Now())
	if err != nil || c.Keys != 1 || c.Failed != 0 {
		t.Fatalf("%+v %v", c, err)
	}
	for _, lib := range append(created, first) {
		if !f.has(t, "k/"+lib+"/1") {
			t.Errorf("a live library's key object went")
		}
	}
	if f.has(t, "k/"+gone+"/1") {
		t.Fatal("the deleted library's key object is left")
	}
}

// holdingStore takes a hold on the blob just before deleting its
// object: the window between the sweep's hold check and its delete.
type holdingStore struct {
	objectstore.Store
	s     *Service
	id    string
	holdE error
}

func (h *holdingStore) Delete(ctx context.Context, key string) error {
	if key == Key(h.id) {
		h.holdE = h.s.Hold(ctx, h.id, "late", time.Now().Add(48*time.Hour))
	}
	return h.Store.Delete(ctx, key)
}

// TestSweepLateHoldRefused: a hold that would land between the sweep's
// check and its delete is refused, because the blob is retired; a hold
// taken before the retire keeps the blob.
func TestSweepLateHoldRefused(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	ctx := context.Background()
	late, early := f.committed(t, lib), f.committed(t, lib)
	if err := f.s.Hold(ctx, early.ID, "early", time.Now().Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	f.retire(t, late.ID, time.Minute)
	f.retire(t, early.ID, time.Minute)
	hs := &holdingStore{Store: f.fs, id: late.ID}
	svc := f.with(hs)
	hs.s = svc
	c, err := svc.Sweep(ctx, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(hs.holdE, ErrState) {
		t.Fatalf("the late hold: %v, want ErrState", hs.holdE)
	}
	if c.Deleted != 1 || c.Held != 1 || f.row(t, late.ID) || f.has(t, Key(late.ID)) {
		t.Fatalf("%+v: the late-held blob must go", c)
	}
	if !f.row(t, early.ID) || !f.has(t, Key(early.ID)) {
		t.Fatal("the blob held before its retire went")
	}
}

// TestSweepStuckHolderBounded: a holder that never returns costs one
// goroutine and one timeout in all, not one per blob or per pass.
func TestSweepStuckHolderBounded(t *testing.T) {
	saved := holdTimeout
	holdTimeout = 20 * time.Millisecond
	t.Cleanup(func() { holdTimeout = saved })
	f := setup(t)
	lib := f.library(t)
	for range 3 {
		f.retire(t, f.committed(t, lib).ID, time.Minute)
	}
	stuck := make(chan struct{})
	var calls atomic.Int32
	f.s.RegisterHold(func(context.Context, string) bool { calls.Add(1); <-stuck; return false })
	base := runtime.NumGoroutine()
	start := time.Now()
	for range 20 {
		if c := f.sweep(t, time.Now().Add(time.Hour)); c.Held != 3 || c.Deleted != 0 {
			t.Fatalf("%+v", c)
		}
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("20 passes took %s", d)
	}
	if n := runtime.NumGoroutine(); n > base+1 {
		t.Fatalf("%d goroutines, %d before the passes", n, base)
	}
	if calls.Load() != 1 {
		t.Fatalf("the stuck holder was called %d times", calls.Load())
	}
	close(stuck)
}
