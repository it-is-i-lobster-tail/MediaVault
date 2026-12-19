package blobs

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/librarykeys"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

// expire moves a row's expiry into the past without touching its state.
func (f *fixture) expire(t *testing.T, id string) {
	t.Helper()
	ctx := context.Background()
	err := db.Tx(ctx, f.d, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE blobs SET expires_at = 1 WHERE id = ?`, id)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestSweepCommitRacesStagingExpiry: many commits against many sweeps at
// the moment a staging row expires. A commit that returns nil leaves a
// committed row with its object; a commit that loses is ErrState and the
// row and the object go. There is never a committed row without an object.
func TestSweepCommitRacesStagingExpiry(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	ctx := context.Background()
	rounds, per := 6, 16
	if testing.Short() {
		rounds = 2
	}
	for range rounds {
		ids := make([]string, per)
		for i := range ids {
			ids[i] = f.publish(t, lib).ID
			f.expire(t, ids[i])
		}
		start := make(chan struct{})
		stop := make(chan struct{})
		results := make([]error, per)
		var commits, sweeps sync.WaitGroup
		for i, id := range ids {
			commits.Add(1)
			go func() {
				defer commits.Done()
				<-start
				results[i] = f.commit(t, id, lib)
			}()
		}
		for range 4 {
			sweeps.Add(1)
			go func() {
				defer sweeps.Done()
				<-start
				for {
					if _, err := f.s.Sweep(ctx, time.Now()); err != nil {
						t.Error(err)
						return
					}
					select {
					case <-stop:
						return
					default:
					}
				}
			}()
		}
		close(start)
		commits.Wait()
		close(stop)
		sweeps.Wait()
		f.sweep(t, time.Now())
		for i, id := range ids {
			switch err := results[i]; {
			case err == nil:
				got, gerr := f.s.Get(ctx, id)
				if gerr != nil || got.State != Committed || !f.has(t, Key(id)) {
					t.Fatalf("a commit that won lost its blob: %+v %v", got, gerr)
				}
				r, oerr := f.s.Open(ctx, id)
				if oerr != nil {
					t.Fatalf("a committed blob does not open: %v", oerr)
				}
				_, _ = io.Copy(io.Discard, r)
				r.Close()
			case errors.Is(err, ErrState):
				if f.row(t, id) || f.has(t, Key(id)) {
					t.Fatalf("a commit that lost left its blob")
				}
			default:
				t.Fatalf("commit: %v", err)
			}
		}
	}
	if got := f.states(t); got[Staging] != 0 || got[Retired] != 0 {
		t.Fatalf("rows left: %v", got)
	}
}

// slowReader gives its first part, then waits for release.
type slowReader struct {
	first   int
	r       io.Reader
	read    int
	release chan struct{}
	waiting chan struct{}
	once    sync.Once
}

func (s *slowReader) Read(p []byte) (int, error) {
	if s.read >= s.first {
		s.once.Do(func() { close(s.waiting) })
		<-s.release
	}
	n, err := s.r.Read(p)
	s.read += n
	return n, err
}

func slow(b []byte) *slowReader {
	return &slowReader{first: len(b) / 2, r: bytes.NewReader(b), release: make(chan struct{}), waiting: make(chan struct{})}
}

// TestSweepDuringPublish: a publish that keeps renewing survives sweeps
// on the real clock; one whose row the sweep retired fails, never commits,
// and what it left is a stray the daily pass removes.
func TestSweepDuringPublish(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for staging renewals")
	}
	f := setup(t)
	lib := f.library(t)
	ctx := context.Background()
	publish := func(b []byte, sr *slowReader) chan error {
		out := make(chan error, 1)
		go func() {
			r := req(lib, b)
			r.Reader = sr
			r.StagingTTL = 1500 * time.Millisecond
			bl, err := f.s.Publish(ctx, r)
			if err == nil {
				err = f.commit(t, bl.ID, lib)
			}
			out <- err
		}()
		return out
	}

	b := plain(t, 1<<20)
	sr := slow(b)
	done := publish(b, sr)
	<-sr.waiting
	for end := time.Now().Add(2500 * time.Millisecond); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		f.sweep(t, time.Now())
	}
	close(sr.release)
	if err := <-done; err != nil {
		t.Fatalf("a renewing publish lost to the sweep: %v", err)
	}
	if got := f.states(t); got[Committed] != 1 || len(got) != 1 {
		t.Fatalf("rows %v", got)
	}

	b = plain(t, 1<<20)
	sr = slow(b)
	done = publish(b, sr)
	<-sr.waiting
	if c := f.sweep(t, time.Now().Add(time.Hour)); c.Expired != 1 {
		t.Fatalf("the sweep did not retire the live staging row: %+v", c)
	}
	close(sr.release)
	if err := <-done; err == nil {
		t.Fatal("a publish whose row was swept committed")
	}
	if got := f.states(t); got[Committed] != 1 || len(got) != 1 {
		t.Fatalf("rows %v", got)
	}
	f.strays(t, time.Now().Add(48*time.Hour))
	if got := f.listed(t, "b/"); len(got) != 1 {
		t.Fatalf("b/ holds %q, want only the committed blob", got)
	}
}

// TestSweepOddKeysAndLiveRows: a committed blob stays;
// an object that carries a live row's name under the wrong directory, with
// extra segments or in no directory is a stray and goes, while the row's
// own object stays and opens.
func TestSweepOddKeysAndLiveRows(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	ctx := context.Background()
	live := f.committed(t, lib)
	odd := []string{
		"b/zz/" + live.ID,
		"b/" + live.ID,
		"b/zz/yy/" + live.ID,
		Key(live.ID) + ".bak",
		"b/" + live.ID[:2] + "/" + strings.ToLower(live.ID[2:]) + "-x",
	}
	for _, k := range odd {
		f.put(t, k)
	}
	far := time.Now().Add(100 * 365 * 24 * time.Hour)
	f.sweep(t, far)
	c := f.strays(t, far)
	if c.Blobs != len(odd) || c.Failed != 0 {
		t.Fatalf("%+v, listed %q", c, f.listed(t, "b/"))
	}
	if got := f.listed(t, "b/"); len(got) != 1 || got[0] != Key(live.ID) {
		t.Fatalf("b/ holds %q", got)
	}
	r, err := f.s.Open(ctx, live.ID)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
}

// pageFail lists fine until its nth List of prefix, which fails with a
// text that names a path.
type pageFail struct {
	objectstore.Store
	prefix string
	nth    int
	calls  int
}

func (p *pageFail) List(ctx context.Context, prefix, after string, limit int) ([]objectstore.Entry, string, error) {
	if prefix == p.prefix {
		p.calls++
		if p.calls == p.nth {
			return nil, "", errors.New("list /srv/secret-store/b: input/output error")
		}
	}
	return p.Store.List(ctx, prefix, after, limit)
}

// TestSweepStraysListFailsPartway: a listing that fails on its second
// page ends the pass with an error that names no path, after the first
// page's strays went; a committed blob is untouched, and the next pass
// finishes the work.
func TestSweepStraysListFailsPartway(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	keep := f.committed(t, lib)
	n := sweepPage + 40
	for range n {
		f.put(t, Key(db.NewID()))
	}
	gone := db.NewID()
	f.put(t, "k/"+gone+"/1")
	far := time.Now().Add(48 * time.Hour)
	c, err := f.with(&pageFail{Store: f.fs, prefix: "b/", nth: 2}).SweepStrays(context.Background(), far)
	if err == nil || strings.Contains(err.Error(), "secret-store") {
		t.Fatalf("error %v", err)
	}
	// The first page holds the committed blob's object too, if it sorts there.
	if c.Blobs < sweepPage-1 || c.Blobs > sweepPage || !f.has(t, "k/"+gone+"/1") || !f.has(t, Key(keep.ID)) {
		t.Fatalf("%+v", c)
	}
	first := c.Blobs
	c = f.strays(t, far)
	if c.Blobs != n-first || c.Keys != 1 {
		t.Fatalf("the next pass: %+v", c)
	}
	if got := f.listed(t, "b/"); len(got) != 1 {
		t.Fatalf("b/ holds %d objects", len(got))
	}
	// A failing k/ listing leaves the b/ work done and the keys for later.
	f.put(t, "k/"+gone+"/1")
	f.put(t, Key(db.NewID()))
	c, err = f.with(&pageFail{Store: f.fs, prefix: "k/", nth: 1}).SweepStrays(context.Background(), far)
	if err == nil || strings.Contains(err.Error(), "secret-store") || c.Blobs != 1 || !f.has(t, "k/"+gone+"/1") {
		t.Fatalf("%+v %v", c, err)
	}
}

// TestSweepHolderSlowButTrue: a holder that answers true after a delay
// under the timeout holds; one that answers false after the same delay
// does not; a holder that gives up on its context and says false is
// still a hold.
func TestSweepHolderSlowButTrue(t *testing.T) {
	saved := holdTimeout
	holdTimeout = 300 * time.Millisecond
	t.Cleanup(func() { holdTimeout = saved })
	f := setup(t)
	lib := f.library(t)
	ctx := context.Background()
	slowTrue, slowFalse, giveUp := f.committed(t, lib), f.committed(t, lib), f.committed(t, lib)
	for _, b := range []Blob{slowTrue, slowFalse, giveUp} {
		f.retire(t, b.ID, time.Minute)
	}
	f.s.RegisterHold(func(ctx context.Context, id string) bool {
		switch id {
		case slowTrue.ID:
			time.Sleep(50 * time.Millisecond)
			return true
		case slowFalse.ID:
			time.Sleep(50 * time.Millisecond)
			return false
		case giveUp.ID:
			<-ctx.Done()
			return false
		}
		return false
	})
	for range 3 {
		c, err := f.s.Sweep(ctx, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if !f.has(t, Key(slowTrue.ID)) || !f.has(t, Key(giveUp.ID)) {
			t.Fatalf("a held object went: %+v", c)
		}
	}
	if f.has(t, Key(slowFalse.ID)) || f.row(t, slowFalse.ID) {
		t.Fatal("a released blob is still there")
	}
}

// TestSweepLibraryWithManyBlobs: a library with more blobs than a page,
// all with one expiry, is retired in one statement; nothing of it opens
// (a warm key cache included), every b/ object is gone once the holds
// are released and the grace has passed, and its k/ objects go.
func TestSweepLibraryWithManyBlobs(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	lib, other := f.library(t), f.library(t)
	for _, l := range []string{lib, other} {
		if err := f.keys.PutObject(ctx, l); err != nil {
			t.Fatal(err)
		}
	}
	warm := f.committed(t, lib)
	if r, err := f.s.Open(ctx, warm.ID); err != nil {
		t.Fatal(err)
	} else {
		r.Close()
	}
	keep := f.committed(t, other)
	n := 3*sweepPage + 7
	sum := bytes.Repeat([]byte{1}, 48)
	wrapped := bytes.Repeat([]byte{2}, 60)
	ids := make([]string, n)
	err := db.Tx(ctx, f.d, func(tx *sql.Tx) error {
		for i := range ids {
			ids[i] = db.NewID()
			state, exp := "committed", "NULL"
			if i%10 == 0 {
				state, exp = "staging", "9999999999999"
			}
			q := fmt.Sprintf(`INSERT INTO blobs (id, library_id, kind, state, plain_size, plain_sha384, cipher_size, cipher_sha384,
				kek_generation, wrapped_dek, created_at, expires_at) VALUES (?, ?, 'original', '%s', 1, ?, 2, ?, 1, ?, 0, %s)`, state, exp)
			if _, err := tx.ExecContext(ctx, q, ids[i], lib, sum, sum, wrapped); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		f.put(t, Key(id))
	}
	held := []string{ids[1], ids[2], warm.ID}
	for _, id := range held {
		if err := f.s.Hold(ctx, id, "dl", time.Now().Add(72*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	err = db.Tx(ctx, f.d, func(tx *sql.Tx) error {
		if err := f.s.RetireLibrary(ctx, tx, lib, time.Hour); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM libraries WHERE id = ?`, lib)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range append(ids[:3:3], warm.ID) {
		if _, err := f.s.Open(ctx, id); !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrState) {
			t.Fatalf("open after the library went: %v", err)
		}
		if _, _, err := f.s.OpenCipher(ctx, id, 0, -1); !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrState) {
			t.Fatalf("cipher open after the library went: %v", err)
		}
	}
	now := time.Now()
	if c := f.sweep(t, now.Add(30*time.Minute)); c.Deleted != 0 {
		t.Fatalf("inside the grace: %+v", c)
	}
	c := f.sweep(t, now.Add(2*time.Hour))
	if c.Held != len(held) || c.Deleted != n+1-len(held) || c.Failed != 0 {
		t.Fatalf("%+v, want %d held and %d deleted", c, len(held), n+1-len(held))
	}
	if s := f.strays(t, now); s.Keys != 1 {
		t.Fatalf("%+v", s)
	}
	for _, id := range held {
		if err := f.s.Release(ctx, id, "dl"); err != nil {
			t.Fatal(err)
		}
	}
	if c := f.sweep(t, now.Add(2*time.Hour)); c.Deleted != len(held) {
		t.Fatalf("%+v", c)
	}
	if got := f.listed(t, "b/"); len(got) != 1 || got[0] != Key(keep.ID) {
		t.Fatalf("b/ holds %d objects, want only the other library's", len(got))
	}
	if got := f.listed(t, "k/"+lib+"/"); len(got) != 0 {
		t.Fatalf("k/ left: %q", got)
	}
	if got := f.states(t); got[Retired] != 0 || got[Staging] != 0 {
		t.Fatalf("rows left: %v", got)
	}
	if _, err := f.s.Publish(ctx, req(lib, plain(t, 8))); !errors.Is(err, librarykeys.ErrNoKey) {
		t.Fatalf("publish to a deleted library: %v", err)
	}
}

// leakyStore fails deletes and listings with texts naming keys and paths.
type leakyStore struct{ objectstore.Store }

func (s leakyStore) Delete(_ context.Context, key string) error {
	return errors.New("remove /srv/secret-store/" + key + ": permission denied")
}

func (s leakyStore) List(context.Context, string, string, int) ([]objectstore.Entry, string, error) {
	return nil, "", errors.New("list /srv/secret-store: input/output error")
}

// TestRunSweepLogsCountsOnlyOnFailure: failed deletes, a failed listing
// and a panicking holder log counts, never an id, a key, a path or the
// text of the error.
func TestRunSweepLogsCountsOnlyOnFailure(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	b := f.committed(t, lib)
	f.retire(t, b.ID, time.Minute)
	held := f.committed(t, lib)
	f.retire(t, held.ID, time.Minute)
	f.s.RegisterHold(func(_ context.Context, id string) bool {
		if id == held.ID {
			panic("holder broke on " + id)
		}
		return false
	})
	var buf syncBuffer
	s := f.with(leakyStore{f.fs})
	s.holders = f.s.holders
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.RunSweep(ctx, SweepOptions{
			Every: 2 * time.Millisecond, StrayEvery: 3 * time.Millisecond,
			Now:    func() time.Time { return time.Now().Add(48 * time.Hour) },
			Logger: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
		})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(buf.String(), "blob stray sweep") || !strings.Contains(buf.String(), "failed=1") {
		if time.Now().After(deadline) {
			t.Fatalf("no failure logged: %s", buf.String())
		}
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	<-done
	out := buf.String()
	for _, secret := range []string{b.ID, held.ID, lib, "secret-store", "permission denied", "input/output", "holder broke", Key(b.ID), "b/"} {
		if strings.Contains(out, secret) {
			t.Fatalf("the log carries %q: %s", secret, out)
		}
	}
}
