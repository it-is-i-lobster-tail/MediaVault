package access

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

type fixture struct {
	t     *testing.T
	ctx   context.Context
	db    *sql.DB
	s     *Service
	keys  *fakeKeys
	clock atomic.Int64 // unix ms
}

// fakeKeys stands in for the library key store: it records what it was
// asked and fails when told to.
type fakeKeys struct {
	ensured, put       []string
	ensureErr, putErr  error
	sawLibraryInEnsure bool
}

func (k *fakeKeys) Ensure(ctx context.Context, tx *sql.Tx, id string) error {
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM libraries WHERE id = ?`, id).Scan(&n); err == nil && n == 1 {
		k.sawLibraryInEnsure = true
	}
	k.ensured = append(k.ensured, id)
	return k.ensureErr
}

func (k *fakeKeys) PutObject(_ context.Context, id string) error {
	k.put = append(k.put, id)
	return k.putErr
}

// newFixture opens a fresh database (Postgres when the tests use it) and
// a Service on a clock the test moves.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	d, err := db.OpenTest(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	f := &fixture{t: t, ctx: ctx, db: d}
	f.clock.Store(1_700_000_000_000)
	f.keys = &fakeKeys{}
	f.s = New(d, f.keys, func() time.Time { return time.UnixMilli(f.clock.Load()) })
	return f
}

func (f *fixture) exec(q string, args ...any) {
	f.t.Helper()
	if err := db.Tx(f.ctx, f.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(f.ctx, q, args...)
		return err
	}); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

func (f *fixture) user(name string) string {
	id := db.NewID()
	f.exec(`INSERT INTO users (id, display_name, created_at, updated_at) VALUES (?, ?, 1, 1)`, id, name)
	return id
}

func (f *fixture) library(owner string, kind string) string {
	id := db.NewID()
	f.exec(`INSERT INTO libraries (id, name, kind, created_at, updated_at, owner_id) VALUES (?, ?, ?, 1, 1, ?)`, id, id, kind, owner)
	return id
}

// movie adds a movie item, its own title.
func (f *fixture) movie(lib string) string {
	id := db.NewID()
	f.exec(`INSERT INTO items (id, library_id, kind, title_id, scan_key, title, sort_title, added_at, updated_at)
VALUES (?, ?, 'movie', ?, ?, 'M', 'm', 1, 1)`, id, lib, id, id)
	return id
}

// set reads the user's set at the current revision, as a request does.
func (f *fixture) set(user string) Set {
	f.t.Helper()
	rev, err := f.s.Revision(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	s, err := f.s.For(f.ctx, user, rev)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *fixture) share(actor Actor, in ShareInput) Share {
	f.t.Helper()
	sh, err := f.s.Share(f.ctx, actor, in)
	if err != nil {
		f.t.Fatalf("share %+v: %v", in, err)
	}
	return sh
}

// videoTitles registers a resolver over video items, as the video service
// will.
func (f *fixture) videoTitles() {
	f.s.RegisterTitles([]string{"movies", "shows", "youtube"}, func(ctx context.Context, id string) (string, error) {
		var lib string
		err := f.db.QueryRowContext(ctx, `SELECT library_id FROM items WHERE id = ? AND title_id = id`, id).Scan(&lib)
		return lib, err
	})
}

func TestOwnerViewerAndStranger(t *testing.T) {
	f := newFixture(t)
	owner, viewer, stranger := f.user("owner"), f.user("viewer"), f.user("stranger")
	lib := f.library(owner, "movies")
	m := f.movie(lib)
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: viewer, Action: View})

	in := Ref{LibraryID: lib, TitleID: m}
	for _, c := range []struct {
		user           string
		view, download bool
	}{{owner, true, true}, {viewer, true, false}, {stranger, false, false}} {
		s := f.set(c.user)
		if s.Can(View, in) != c.view || s.Can(Download, in) != c.download {
			t.Errorf("user %s: view %v download %v, want %v %v", c.user, s.Can(View, in), s.Can(Download, in), c.view, c.download)
		}
	}
	if libs, titles := f.set(viewer).View.Args(); libs != `["`+lib+`"]` || titles != "[]" {
		t.Errorf("viewer's args %s %s", libs, titles)
	}
	if id, ok := f.set(owner).View.Single(); !ok || id != lib {
		t.Errorf("owner's single library %q %v", id, ok)
	}
	if !f.set(stranger).View.Empty() {
		t.Error("a stranger sees something")
	}
}

func TestTitleShare(t *testing.T) {
	f := newFixture(t)
	f.videoTitles()
	owner, viewer := f.user("owner"), f.user("viewer")
	lib := f.library(owner, "movies")
	shared, other := f.movie(lib), f.movie(lib)
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindTitle, ResourceID: shared, GranteeID: viewer, Action: Download})

	s := f.set(viewer)
	if !s.Can(View, Ref{lib, shared}) || !s.Can(Download, Ref{lib, shared}) {
		t.Error("the shared title is not viewable and downloadable")
	}
	if s.Can(View, Ref{lib, other}) || s.Can(View, Ref{LibraryID: lib}) {
		t.Error("a title share opened the rest of the library")
	}
	if _, ok := s.View.Single(); ok || len(s.View.Libraries) != 0 || !slices.Equal(s.View.Titles, []string{shared}) {
		t.Errorf("title viewer's scope %+v", s.View)
	}
	// A title the products do not know, or a library id given as a
	// title, is not found.
	for _, id := range []string{db.NewID(), lib} {
		if _, err := f.s.Share(f.ctx, Actor{UserID: owner}, ShareInput{Kind: KindTitle, ResourceID: id, GranteeID: viewer, Action: View}); !errors.Is(err, ErrNotFound) {
			t.Errorf("share of unknown title: %v", err)
		}
	}
	// A title of a library of a kind the resolver does not serve is not
	// one of its titles.
	music := f.library(owner, "music")
	stray := f.movie(music)
	if _, err := f.s.Share(f.ctx, Actor{UserID: owner}, ShareInput{Kind: KindTitle, ResourceID: stray, GranteeID: viewer, Action: View}); !errors.Is(err, ErrNotFound) {
		t.Errorf("share of a title in a library of another kind: %v", err)
	}
}

func TestEveryoneShareReachesLaterUsers(t *testing.T) {
	f := newFixture(t)
	owner := f.user("owner")
	lib := f.library(owner, "shows")
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, Action: View})
	if _, err := f.s.Share(f.ctx, Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, Action: Download}); !errors.Is(err, ErrShareExists) {
		t.Errorf("a second everyone share: %v", err)
	}
	later := f.user("later")
	if s := f.set(later); !s.Can(View, Ref{LibraryID: lib}) || s.Can(Download, Ref{LibraryID: lib}) {
		t.Errorf("a user created after an everyone share: %+v", s)
	}
}

func TestDownloadNarrowedToView(t *testing.T) {
	f := newFixture(t)
	owner, u := f.user("owner"), f.user("u")
	lib := f.library(owner, "movies")
	sh := f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: Download})
	if !f.set(u).Can(Download, Ref{LibraryID: lib}) {
		t.Fatal("download share does not allow download")
	}
	view := View
	up, err := f.s.UpdateShare(f.ctx, Actor{UserID: owner}, sh.ID, sh.Revision, SharePatch{Action: &view})
	if err != nil || up.Revision != 2 || up.Action != View {
		t.Fatalf("narrow: %+v, %v", up, err)
	}
	if s := f.set(u); s.Can(Download, Ref{LibraryID: lib}) || !s.Can(View, Ref{LibraryID: lib}) {
		t.Errorf("after narrowing: %+v", s)
	}
	// An edit based on the old revision is refused.
	if _, err := f.s.UpdateShare(f.ctx, Actor{UserID: owner}, sh.ID, sh.Revision, SharePatch{Action: &view}); !errors.Is(err, ErrConflict) {
		t.Errorf("stale edit: %v", err)
	}
	if _, err := f.s.UpdateShare(f.ctx, Actor{UserID: u}, sh.ID, up.Revision, SharePatch{Action: &view}); !errors.Is(err, ErrNotOwner) {
		t.Errorf("grantee's edit: %v", err)
	}
}

// The cache never serves a share past its expiry, although nothing was
// written when it expired.
func TestExpiryWithoutAWrite(t *testing.T) {
	f := newFixture(t)
	owner, u := f.user("owner"), f.user("u")
	lib := f.library(owner, "movies")
	exp := f.clock.Load() + 1000
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View, ExpiresAt: exp})
	s := f.set(u)
	if !s.Can(View, Ref{LibraryID: lib}) || s.ValidUntil != exp {
		t.Fatalf("before expiry: %+v", s)
	}
	f.clock.Add(999)
	if !f.set(u).Can(View, Ref{LibraryID: lib}) {
		t.Error("expired early")
	}
	f.clock.Add(1)
	if s := f.set(u); s.Can(View, Ref{LibraryID: lib}) || s.ValidUntil != 0 {
		t.Errorf("at expiry the cache served %+v", s)
	}
	if _, err := f.s.Share(f.ctx, Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: f.user("x"), Action: View, ExpiresAt: f.clock.Load()}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a share expiring now: %v", err)
	}
}

func TestDisabledUserSeesNothing(t *testing.T) {
	f := newFixture(t)
	owner, u := f.user("owner"), f.user("u")
	lib := f.library(owner, "movies")
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View})
	if !f.set(u).Can(View, Ref{LibraryID: lib}) || !f.set(owner).Can(View, Ref{LibraryID: lib}) {
		t.Fatal("no access before disabling")
	}
	// What auth.UpdateUser does when it disables a user.
	for _, id := range []string{u, owner} {
		if err := db.Tx(f.ctx, f.db, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(f.ctx, `UPDATE users SET disabled = 1 WHERE id = ?`, id); err != nil {
				return err
			}
			_, err := Bump(f.ctx, tx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if !f.set(u).View.Empty() || !f.set(owner).View.Empty() {
		t.Error("a disabled grantee or owner still sees the library")
	}
}

func TestRevocationReachesTheNextRequest(t *testing.T) {
	f := newFixture(t)
	owner, u := f.user("owner"), f.user("u")
	lib := f.library(owner, "movies")
	sh := f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View})
	before := f.set(u)
	if !before.Can(View, Ref{LibraryID: lib}) {
		t.Fatal("no access")
	}
	var got []Change
	f.s.OnChange(func(_ context.Context, c Change) { got = append(got, c) })
	if err := f.s.Revoke(f.ctx, Actor{UserID: owner}, sh.ID); err != nil {
		t.Fatal(err)
	}
	after := f.set(u)
	if after.Can(View, Ref{LibraryID: lib}) || after.Revision != before.Revision+1 {
		t.Errorf("after revoking: %+v (before at %d)", after, before.Revision)
	}
	if len(got) != 1 || got[0].Revision != after.Revision || !slices.Equal(got[0].UserIDs, []string{u}) || got[0].LibraryID != lib {
		t.Errorf("changes %+v", got)
	}
	if err := f.s.Revoke(f.ctx, Actor{UserID: owner}, sh.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("second revoke: %v", err)
	}
}

func TestAdminOwnsNothingAndSharesNothing(t *testing.T) {
	f := newFixture(t)
	owner, admin, viewer, stranger := f.user("owner"), f.user("admin"), f.user("viewer"), f.user("stranger")
	lib := f.library(owner, "movies")
	sh := f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: viewer, Action: View})
	adm := Actor{UserID: admin, IsAdmin: true}

	if s := f.set(admin); !s.View.Empty() || s.Can(View, Ref{LibraryID: lib}) {
		t.Errorf("an admin who owns nothing sees %+v", s.View)
	}
	for _, c := range []struct {
		actor Actor
		want  error
	}{
		{adm, ErrNotOwner},
		{Actor{UserID: viewer}, ErrReshareNotAllowed},
		{Actor{UserID: stranger}, ErrNotFound},
	} {
		grantee := f.user("grantee")
		_, err := f.s.Share(f.ctx, c.actor, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: grantee, Action: View})
		if !errors.Is(err, c.want) {
			t.Errorf("share by %s: %v, want %v", c.actor.UserID, err, c.want)
		}
	}
	if err := f.s.Revoke(f.ctx, Actor{UserID: stranger}, sh.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("stranger's revoke: %v", err)
	}
	if err := f.s.Revoke(f.ctx, Actor{UserID: viewer}, sh.ID); !errors.Is(err, ErrNotOwner) {
		t.Errorf("grantee's revoke: %v", err)
	}
	if err := f.s.Revoke(f.ctx, adm, sh.ID); err != nil {
		t.Fatalf("admin's revoke: %v", err)
	}
	var n int
	if err := f.db.QueryRowContext(f.ctx, `SELECT COUNT(*) FROM audit WHERE actor = ? AND operation = 'revoke-share' AND target = ?`, admin, sh.ID).Scan(&n); err != nil || n != 1 {
		t.Errorf("audit rows for the admin's revoke: %d, %v", n, err)
	}
}

func TestTransferLibrary(t *testing.T) {
	f := newFixture(t)
	owner, next, admin := f.user("owner"), f.user("next"), f.user("admin")
	lib := f.library(owner, "movies")
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: next, Action: View})
	if err := f.s.TransferLibrary(f.ctx, Actor{UserID: owner}, lib, next); !errors.Is(err, ErrForbidden) {
		t.Errorf("owner's transfer: %v", err)
	}
	var got []Change
	f.s.OnChange(func(_ context.Context, c Change) { got = append(got, c) })
	if err := f.s.TransferLibrary(f.ctx, Actor{UserID: admin, IsAdmin: true}, lib, next); err != nil {
		t.Fatal(err)
	}
	if f.set(owner).Can(View, Ref{LibraryID: lib}) || !f.set(next).Can(Download, Ref{LibraryID: lib}) {
		t.Error("ownership did not move")
	}
	if len(got) != 1 || !slices.Equal(got[0].UserIDs, []string{next, owner}) {
		t.Errorf("changes %+v", got)
	}
	var shares, audits int
	if err := f.db.QueryRowContext(f.ctx, `SELECT (SELECT COUNT(*) FROM shares WHERE library_id = ?), (SELECT COUNT(*) FROM audit WHERE operation = 'transfer-library' AND actor = ?)`, lib, admin).Scan(&shares, &audits); err != nil || shares != 0 || audits != 1 {
		t.Errorf("after the transfer: %d shares (the new owner's own is redundant), %d audit rows, %v", shares, audits, err)
	}
	// The former owner is now a stranger to its library.
	if _, err := f.s.Share(f.ctx, Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: admin, Action: View}); !errors.Is(err, ErrNotFound) {
		t.Errorf("former owner's share: %v", err)
	}
	if err := f.s.TransferLibrary(f.ctx, Actor{UserID: admin, IsAdmin: true}, lib, db.NewID()); !errors.Is(err, ErrInvalid) {
		t.Errorf("transfer to nobody: %v", err)
	}
}

// Writers racing each other each move the revision on exactly once.
func TestConcurrentChangesBumpOnceEach(t *testing.T) {
	f := newFixture(t)
	owner := f.user("owner")
	lib := f.library(owner, "movies")
	const n = 8
	grantees := make([]string, n)
	for i := range grantees {
		grantees[i] = f.user("g")
	}
	start, err := f.s.Revision(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var revs []int64
	f.s.OnChange(func(_ context.Context, c Change) {
		mu.Lock()
		revs = append(revs, c.Revision)
		mu.Unlock()
	})
	var wg sync.WaitGroup
	for _, g := range grantees {
		wg.Go(func() {
			if _, err := f.s.Share(f.ctx, Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: g, Action: View}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	end, err := f.s.Revision(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(revs)
	want := make([]int64, n)
	for i := range want {
		want[i] = start + int64(i) + 1
	}
	if end != start+n || !slices.Equal(revs, want) {
		t.Errorf("revision %d -> %d, changes at %v; want each of %v once", start, end, revs, want)
	}
	for _, g := range grantees {
		if !f.set(g).Can(View, Ref{LibraryID: lib}) {
			t.Errorf("grantee %s has no access", g)
		}
	}
}

func TestSystemSeesEverything(t *testing.T) {
	if !System.Unrestricted() || !System.Can(Download, Ref{LibraryID: "x"}) {
		t.Error("System is restricted")
	}
	var zero Set
	if zero.Unrestricted() || zero.Can(View, Ref{}) || zero.Can(View, Ref{LibraryID: "", TitleID: ""}) {
		t.Error("the zero set allows something")
	}
}

// An expired share gives way to a new one for the same resource and
// grantee (everyone included) in one change; a live one still blocks.
func TestExpiredShareIsReplaced(t *testing.T) {
	f := newFixture(t)
	owner, u := f.user("owner"), f.user("u")
	lib := f.library(owner, "movies")
	for _, grantee := range []string{u, ""} {
		in := ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: grantee, Action: View, ExpiresAt: f.clock.Load() + 100}
		old := f.share(Actor{UserID: owner}, in)
		in.ExpiresAt = 0
		if _, err := f.s.Share(f.ctx, Actor{UserID: owner}, in); !errors.Is(err, ErrShareExists) {
			t.Errorf("grantee %q: a live duplicate: %v", grantee, err)
		}
		f.clock.Add(100)
		before, err := f.s.Revision(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		in.Action = Download
		repl := f.share(Actor{UserID: owner}, in)
		after, err := f.s.Revision(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if after != before+1 || repl.ID == old.ID {
			t.Errorf("grantee %q: replacement %s of %s moved the revision %d -> %d", grantee, repl.ID, old.ID, before, after)
		}
		var ids []string
		rows, err := f.db.QueryContext(f.ctx, `SELECT id FROM shares WHERE library_id = ? AND COALESCE(grantee_id, '') = ?`, lib, grantee)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		rows.Close()
		if !slices.Equal(ids, []string{repl.ID}) {
			t.Errorf("grantee %q: shares %v, want only %s", grantee, ids, repl.ID)
		}
		if !f.set(u).Can(Download, Ref{LibraryID: lib}) {
			t.Errorf("grantee %q: the replacement is not in effect", grantee)
		}
		if err := f.s.Revoke(f.ctx, Actor{UserID: owner}, repl.ID); err != nil {
			t.Fatal(err)
		}
	}
}
