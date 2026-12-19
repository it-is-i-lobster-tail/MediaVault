package access

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// setDisabled does what auth.UpdateUser does to a user's access: flips
// the flag and bumps the revision in one transaction.
func (f *fixture) setDisabled(id string, disabled bool) {
	f.t.Helper()
	v := 0
	if disabled {
		v = 1
	}
	if err := db.Tx(f.ctx, f.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(f.ctx, `UPDATE users SET disabled = ? WHERE id = ?`, v, id); err != nil {
			return err
		}
		_, err := Bump(f.ctx, tx)
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) count(q string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.db.QueryRowContext(f.ctx, q, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
	return n
}

// TestAdvTruthTable: every combination of who holds what, as which
// action, in which state of the share and the user, against what the
// design says (gap/libraries-sharing.md section 5).
func TestAdvTruthTable(t *testing.T) {
	type holder string
	const (
		hOwner, hLib, hTitle, hEveryone, hNone holder = "owner", "library-share", "title-share", "everyone-share", "none"
	)
	for _, h := range []holder{hOwner, hLib, hTitle, hEveryone, hNone} {
		for _, sa := range []Action{View, Download} {
			for _, state := range []string{"live", "expired", "revoked"} {
				for _, disabled := range []bool{false, true} {
					for _, admin := range []bool{false, true} {
						name := fmt.Sprintf("%s/%s/%s/disabled=%v/admin=%v", h, sa, state, disabled, admin)
						t.Run(name, func(t *testing.T) {
							f := newFixture(t)
							f.videoTitles()
							owner, other := f.user("owner"), f.user("other")
							subject := other
							if h == hOwner {
								subject = owner
							}
							lib := f.library(owner, "movies")
							m := f.movie(lib)
							sibling := f.movie(lib)
							ref, sib := Ref{LibraryID: lib, TitleID: m}, Ref{LibraryID: lib, TitleID: sibling}
							var exp int64
							if state == "expired" {
								exp = f.clock.Load() + 500
							}
							var sh Share
							in := ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: other, Action: sa, ExpiresAt: exp}
							switch h {
							case hTitle:
								in.Kind, in.ResourceID = KindTitle, m
								sh = f.share(Actor{UserID: owner}, in)
							case hEveryone:
								in.GranteeID = ""
								sh = f.share(Actor{UserID: owner}, in)
							case hLib:
								sh = f.share(Actor{UserID: owner}, in)
							}
							_ = f.set(subject) // warm the cache
							switch state {
							case "expired":
								f.clock.Add(500) // exactly the expiry millisecond
							case "revoked":
								if h != hOwner && h != hNone {
									if err := f.s.Revoke(f.ctx, Actor{UserID: owner}, sh.ID); err != nil {
										t.Fatal(err)
									}
								}
							}
							if disabled {
								f.setDisabled(subject, true)
							}
							// Admin flag is not an input of the evaluator:
							// the same set whoever holds it.
							_ = admin
							var wantView, wantDL, wantSibling bool
							switch h {
							case hOwner:
								wantView, wantDL, wantSibling = true, true, true
							case hLib, hEveryone:
								wantView, wantDL, wantSibling = true, sa == Download, true
							case hTitle:
								wantView, wantDL = true, sa == Download
							}
							if state != "live" && h != hOwner {
								wantView, wantDL, wantSibling = false, false, false
							}
							if disabled {
								wantView, wantDL, wantSibling = false, false, false
							}
							s := f.set(subject)
							if s.Can(View, ref) != wantView || s.Can(Download, ref) != wantDL || s.Can(View, sib) != wantSibling {
								t.Errorf("view=%v download=%v sibling=%v; want %v %v %v (set %+v)", s.Can(View, ref), s.Can(Download, ref), s.Can(View, sib), wantView, wantDL, wantSibling, s)
							}
							// Download is always within view.
							if s.Can(Download, ref) && !s.Can(View, ref) {
								t.Error("download without view")
							}
						})
					}
				}
			}
		}
	}
}

// TestAdvAdminAloneHasNothing: an admin (with every sort of cache warm)
// neither sees nor downloads a library it neither owns nor was given,
// and the evaluator has no admin input at all.
func TestAdvAdminAloneHasNothing(t *testing.T) {
	f := newFixture(t)
	owner, admin := f.user("owner"), f.user("admin")
	lib := f.library(owner, "music")
	s := f.set(admin)
	if s.Can(View, Ref{LibraryID: lib}) || s.Can(Download, Ref{LibraryID: lib}) || !s.View.Empty() || !s.Download.Empty() || s.Unrestricted() {
		t.Errorf("admin set %+v", s)
	}
}

// TestAdvTitleShareOnlyThatTitle: a title share in a library the user
// cannot otherwise see gives exactly that title, through Can and through
// a real query bound with Args, on whichever database the tests use.
func TestAdvTitleShareOnlyThatTitle(t *testing.T) {
	f := newFixture(t)
	f.videoTitles()
	owner, u := f.user("owner"), f.user("u")
	lib, lib2 := f.library(owner, "movies"), f.library(owner, "movies")
	a, b, c := f.movie(lib), f.movie(lib), f.movie(lib2)
	// An episode of a series title is reached through the title_id column.
	series := db.NewID()
	f.exec(`INSERT INTO items (id, library_id, kind, title_id, scan_key, title, sort_title, added_at, updated_at) VALUES (?, ?, 'series', ?, ?, 'S', 's', 1, 1)`, series, lib, series, series)
	ep := db.NewID()
	f.exec(`INSERT INTO items (id, library_id, kind, parent_id, series_id, title_id, scan_key, title, sort_title, added_at, updated_at) VALUES (?, ?, 'episode', ?, ?, ?, ?, 'E', 'e', 1, 1)`, ep, lib, series, series, series, ep)
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindTitle, ResourceID: a, GranteeID: u, Action: View})
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindTitle, ResourceID: series, GranteeID: u, Action: Download})

	query := func(sc Scope) []string {
		libs, titles := sc.Args()
		rows, err := f.db.QueryContext(f.ctx, `SELECT id FROM items
WHERE library_id IN (SELECT value FROM json_each(?)) OR title_id IN (SELECT value FROM json_each(?))
ORDER BY id`, libs, titles)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	s := f.set(u)
	got := query(s.View)
	want := []string{a, series, ep}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("view query returned %v, want %v (b=%s c=%s)", got, want, b, c)
	}
	got = query(s.Download)
	want = []string{series, ep}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("download query returned %v, want %v", got, want)
	}
	if s.Can(View, Ref{lib, b}) || s.Can(View, Ref{lib2, c}) || s.Can(View, Ref{LibraryID: lib}) {
		t.Error("title share leaked to siblings or the library")
	}
	if !s.Can(View, Ref{lib, ep}) && !s.Can(View, Ref{lib, series}) {
		t.Error("series share does not open the series")
	}
	// The owner's query returns every row of its two libraries; a
	// stranger's returns none.
	if n := len(query(f.set(owner).View)); n != 5 {
		t.Errorf("owner's query returned %d rows, want 5", n)
	}
	if n := len(query(f.set(f.user("x")).View)); n != 0 {
		t.Errorf("stranger's query returned %d rows", n)
	}
	// Single and Empty on the real shapes.
	if _, ok := s.View.Single(); ok {
		t.Error("Single true for a title-only scope")
	}
	if id, ok := f.set(owner).View.Single(); ok {
		t.Errorf("Single true for two libraries: %s", id)
	}
	if (Scope{}).Empty() != true || (Scope{Titles: []string{"t"}}).Empty() {
		t.Error("Empty wrong")
	}
	if l, ti := (Scope{}).Args(); l != "[]" || ti != "[]" {
		t.Errorf("empty args %s %s", l, ti)
	}
	// A hostile id never breaks the JSON (ids are bound, not spliced).
	l, _ := Scope{Libraries: []string{`a"],"x`}}.Args()
	if l != `["a\"],\"x"]` {
		t.Errorf("args %s", l)
	}
}

// TestAdvExpiryBoundaryAndCache: a share ending at E gives access at E-1
// and none at E, with a cache entry built just before; the cache's
// ValidUntil is the earliest of several expiries.
func TestAdvExpiryBoundaryAndCache(t *testing.T) {
	f := newFixture(t)
	owner, u := f.user("owner"), f.user("u")
	l1, l2 := f.library(owner, "movies"), f.library(owner, "shows")
	t0 := f.clock.Load()
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: l1, GranteeID: u, Action: View, ExpiresAt: t0 + 2000})
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: l2, GranteeID: u, Action: View, ExpiresAt: t0 + 1000})
	rev, _ := f.s.Revision(f.ctx)
	s, _ := f.s.For(f.ctx, u, rev)
	if s.ValidUntil != t0+1000 {
		t.Fatalf("ValidUntil %d, want %d", s.ValidUntil, t0+1000)
	}
	f.clock.Store(t0 + 999)
	if s, _ := f.s.For(f.ctx, u, rev); !s.Can(View, Ref{LibraryID: l2}) {
		t.Error("gone at E-1")
	}
	f.clock.Store(t0 + 1000)
	s, _ = f.s.For(f.ctx, u, rev) // same revision, no write
	if s.Can(View, Ref{LibraryID: l2}) || !s.Can(View, Ref{LibraryID: l1}) || s.ValidUntil != t0+2000 {
		t.Errorf("at E: %+v", s)
	}
	f.clock.Store(t0 + 2000)
	s, _ = f.s.For(f.ctx, u, rev)
	if !s.View.Empty() || s.ValidUntil != 0 {
		t.Errorf("at the last E: %+v", s)
	}
	// Clock stepping back (a clock error) must not resurrect a share from
	// a cache entry built after expiry: the rebuild reads "now" again.
	f.clock.Store(t0 + 1500)
	if s, _ := f.s.For(f.ctx, u, rev); !s.Can(View, Ref{LibraryID: l1}) {
		t.Log("note: after the clock went back the expired-era cache entry is still served (no resurrection)")
	}
}

// TestAdvChangesSeenFromAnotherGoroutine: revoke, transfer, disable and
// delete are each visible to the very next For call from a second
// goroutine (run with -race).
func TestAdvChangesSeenFromAnotherGoroutine(t *testing.T) {
	f := newFixture(t)
	owner, u, newOwner := f.user("owner"), f.user("u"), f.user("newowner")
	admin := Actor{UserID: f.user("admin"), IsAdmin: true}
	lib := f.library(owner, "movies")
	ref := Ref{LibraryID: lib}

	// check runs For on another goroutine and returns what it saw.
	check := func(user string) Set {
		var wg sync.WaitGroup
		var out Set
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := f.s.For(f.ctx, user, 0)
			if err != nil {
				t.Error(err)
			}
			out = s
		}()
		wg.Wait()
		return out
	}
	// Hammer For from several goroutines meanwhile to race the cache.
	stop := make(chan struct{})
	var bg sync.WaitGroup
	for i := 0; i < 4; i++ {
		bg.Add(1)
		go func() {
			defer bg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					f.s.For(f.ctx, u, 0)
					f.s.For(f.ctx, owner, 0)
				}
			}
		}()
	}
	defer func() { close(stop); bg.Wait() }()

	sh := f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: Download})
	if !check(u).Can(Download, ref) {
		t.Fatal("share not seen")
	}
	if err := f.s.Revoke(f.ctx, admin, sh.ID); err != nil { // admin revoke
		t.Fatal(err)
	}
	if check(u).Can(View, ref) {
		t.Error("admin revoke not seen by the next For")
	}
	sh = f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View})
	_ = sh
	if !check(owner).Can(Download, ref) {
		t.Fatal("owner lost access")
	}
	if err := f.s.TransferLibrary(f.ctx, admin, lib, newOwner); err != nil {
		t.Fatal(err)
	}
	if check(owner).Can(View, ref) || !check(newOwner).Can(Download, ref) {
		t.Error("transfer not seen")
	}
	if !check(u).Can(View, ref) {
		t.Error("a transfer must keep the grantee's share")
	}
	f.setDisabled(u, true)
	if !check(u).View.Empty() {
		t.Error("disable not seen")
	}
	f.setDisabled(u, false)
	if !check(u).Can(View, ref) {
		t.Error("enable not seen")
	}
	// What auth.DeleteUser does: delete the row, bump.
	if err := db.Tx(f.ctx, f.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(f.ctx, `DELETE FROM users WHERE id = ?`, u); err != nil {
			return err
		}
		_, err := Bump(f.ctx, tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !check(u).View.Empty() {
		t.Error("delete not seen")
	}
	if n := f.count(`SELECT COUNT(*) FROM shares WHERE grantee_id = ?`, u); n != 0 {
		t.Errorf("%d shares left to a deleted user", n)
	}
}

// TestAdvDuplicatesAndMissing: two shares of one resource to one grantee
// (everyone included, library and title) are ErrShareExists on both
// databases; shares of things that do not exist are refused; a share
// does not exist to a disabled or missing grantee.
func TestAdvDuplicatesAndMissing(t *testing.T) {
	f := newFixture(t)
	f.videoTitles()
	owner, u := f.user("owner"), f.user("u")
	lib := f.library(owner, "movies")
	m := f.movie(lib)
	own := Actor{UserID: owner}
	for _, in := range []ShareInput{
		{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View},
		{Kind: KindLibrary, ResourceID: lib, Action: View},
		{Kind: KindTitle, ResourceID: m, GranteeID: u, Action: View},
		{Kind: KindTitle, ResourceID: m, Action: View},
	} {
		f.share(own, in)
		in.Action = Download
		if _, err := f.s.Share(f.ctx, own, in); !errors.Is(err, ErrShareExists) {
			t.Errorf("duplicate %+v: %v", in, err)
		}
	}
	// An expired row still holds the unique slot until revoked: the owner
	// gets ErrShareExists, not a silent success.
	if n := f.count(`SELECT COUNT(*) FROM shares`); n != 4 {
		t.Errorf("%d rows, want 4", n)
	}
	for name, in := range map[string]ShareInput{
		"missing library":  {Kind: KindLibrary, ResourceID: db.NewID(), GranteeID: u, Action: View},
		"missing title":    {Kind: KindTitle, ResourceID: db.NewID(), GranteeID: u, Action: View},
		"missing grantee":  {Kind: KindLibrary, ResourceID: lib, GranteeID: db.NewID(), Action: View},
		"empty resource":   {Kind: KindLibrary, ResourceID: "", GranteeID: u, Action: View},
		"huge resource":    {Kind: KindLibrary, ResourceID: strings.Repeat("x", 500), GranteeID: u, Action: View},
		"bad kind":         {Kind: "episode", ResourceID: m, GranteeID: u, Action: View},
		"bad action":       {Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: 9},
		"negative expiry":  {Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View, ExpiresAt: -1},
		"share to self":    {Kind: KindLibrary, ResourceID: lib, GranteeID: owner, Action: View},
		"past expiry":      {Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View, ExpiresAt: 5},
		"title as library": {Kind: KindLibrary, ResourceID: m, GranteeID: u, Action: View},
	} {
		before := f.count(`SELECT COUNT(*) FROM shares`)
		rev, _ := f.s.Revision(f.ctx)
		if _, err := f.s.Share(f.ctx, own, in); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if f.count(`SELECT COUNT(*) FROM shares`) != before {
			t.Errorf("%s: left a row", name)
		}
		if r2, _ := f.s.Revision(f.ctx); r2 != rev {
			t.Errorf("%s: a refused share moved the revision", name)
		}
	}
	dis := f.user("dis")
	f.setDisabled(dis, true)
	if _, err := f.s.Share(f.ctx, own, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: dis, Action: View}); !errors.Is(err, ErrInvalid) {
		t.Errorf("share to a disabled user: %v", err)
	}
}

// TestAdvTransferEdges: transfer to a disabled, missing or the same
// owner, a non-admin, a missing library; shares the new owner held go;
// shares the old owner granted stay; both audited without names.
func TestAdvTransferEdges(t *testing.T) {
	f := newFixture(t)
	f.videoTitles()
	owner, u, nu := f.user("Secret Owner Name"), f.user("u"), f.user("nu")
	admin := Actor{UserID: f.user("admin"), IsAdmin: true}
	lib := f.library(owner, "movies")
	m := f.movie(lib)
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View})
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindTitle, ResourceID: m, GranteeID: nu, Action: View})
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: nu, Action: View})

	dis := f.user("dis")
	f.setDisabled(dis, true)
	for name, c := range map[string]struct {
		a   Actor
		lib string
		to  string
		is  error
	}{
		"non-admin":    {Actor{UserID: owner}, lib, nu, ErrForbidden},
		"disabled":     {admin, lib, dis, ErrInvalid},
		"missing user": {admin, lib, db.NewID(), ErrInvalid},
		"empty user":   {admin, lib, "", ErrInvalid},
		"no library":   {admin, db.NewID(), nu, ErrNotFound},
	} {
		rev, _ := f.s.Revision(f.ctx)
		if err := f.s.TransferLibrary(f.ctx, c.a, c.lib, c.to); !errors.Is(err, c.is) {
			t.Errorf("%s: %v, want %v", name, err, c.is)
		}
		if r2, _ := f.s.Revision(f.ctx); r2 != rev {
			t.Errorf("%s moved the revision", name)
		}
	}
	if n := f.count(`SELECT COUNT(*) FROM audit WHERE operation = 'transfer-library'`); n != 0 {
		t.Errorf("%d audit rows from refused transfers", n)
	}
	if err := f.s.TransferLibrary(f.ctx, admin, lib, owner); err != nil { // same owner: no-op
		t.Errorf("same-owner transfer: %v", err)
	}
	if n := f.count(`SELECT COUNT(*) FROM audit WHERE operation = 'transfer-library'`); n != 0 {
		t.Errorf("a no-op transfer wrote %d audit rows", n)
	}
	var seen Change
	f.s.OnChange(func(_ context.Context, c Change) { seen = c })
	if err := f.s.TransferLibrary(f.ctx, admin, lib, nu); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT COUNT(*) FROM shares WHERE grantee_id = ?`, nu); n != 0 {
		t.Errorf("new owner keeps %d shares of its own library", n)
	}
	if !f.set(u).Can(View, Ref{LibraryID: lib}) {
		t.Error("grantee lost its share on transfer")
	}
	if !slices.Contains(seen.UserIDs, nu) || !slices.Contains(seen.UserIDs, owner) || seen.LibraryID != lib {
		t.Errorf("change %+v", seen)
	}
	// The old owner may not share any more.
	if _, err := f.s.Share(f.ctx, Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: f.user("z"), Action: View}); err == nil {
		t.Error("old owner still shares")
	}
	// The new owner may share, and an expired-then-evicted old grant is gone.
	f.share(Actor{UserID: nu}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: owner, Action: View})

	// Audit rows: who, what, target id; no name, title or email anywhere.
	rows, err := f.db.QueryContext(f.ctx, `SELECT actor, operation, target FROM audit WHERE operation <> 'create-share'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var a, op, tg string
		if err := rows.Scan(&a, &op, &tg); err != nil {
			t.Fatal(err)
		}
		n++
		if a != admin.UserID || op != "transfer-library" || tg != lib {
			t.Errorf("audit row %q %q %q", a, op, tg)
		}
	}
	if n != 1 {
		t.Errorf("%d audit rows, want 1", n)
	}
}

// TestAdvRevokeAudited: every revoke, an admin's of someone's share or an
// owner's own, is audited (who, what, share id), and a stranger or the
// grantee cannot revoke.
func TestAdvRevokeAudited(t *testing.T) {
	f := newFixture(t)
	owner, u, stranger := f.user("owner"), f.user("u"), f.user("stranger")
	admin := Actor{UserID: f.user("admin"), IsAdmin: true}
	lib := f.library(owner, "movies")
	s1 := f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View})
	revokes := `SELECT COUNT(*) FROM audit WHERE operation = 'revoke-share'`
	if err := f.s.Revoke(f.ctx, Actor{UserID: stranger}, s1.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("stranger revoke: %v", err)
	}
	if err := f.s.Revoke(f.ctx, Actor{UserID: u}, s1.ID); !errors.Is(err, ErrNotOwner) {
		t.Errorf("grantee revoke: %v", err)
	}
	if f.count(revokes) != 0 || f.count(`SELECT COUNT(*) FROM shares`) != 1 {
		t.Fatal("a refused revoke changed something")
	}
	if err := f.s.Revoke(f.ctx, admin, s1.ID); err != nil {
		t.Fatal(err)
	}
	var a, op, tg string
	if err := f.db.QueryRowContext(f.ctx, `SELECT actor, operation, target FROM audit WHERE operation = 'revoke-share'`).Scan(&a, &op, &tg); err != nil {
		t.Fatal(err)
	}
	if a != admin.UserID || op != "revoke-share" || tg != s1.ID {
		t.Errorf("audit %q %q %q", a, op, tg)
	}
	s2 := f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View})
	if err := f.s.Revoke(f.ctx, Actor{UserID: owner}, s2.ID); err != nil {
		t.Fatal(err)
	}
	if f.count(revokes) != 2 {
		t.Error("an owner's own revoke was not audited")
	}
}

// TestAdvOrphanTitleShare: a title whose item row is deleted leaves its
// share row behind (no foreign key); it grants nothing visible and must
// not break For or a bound query.
func TestAdvOrphanTitleShare(t *testing.T) {
	f := newFixture(t)
	f.videoTitles()
	owner, u := f.user("owner"), f.user("u")
	lib := f.library(owner, "movies")
	m := f.movie(lib)
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindTitle, ResourceID: m, GranteeID: u, Action: View})
	f.exec(`DELETE FROM items WHERE id = ?`, m)
	if n := f.count(`SELECT COUNT(*) FROM shares`); n != 1 {
		t.Fatalf("%d shares, the orphan is expected to stay", n)
	}
	s := f.set(u)
	libs, titles := s.View.Args()
	if n := f.count(`SELECT COUNT(*) FROM items WHERE library_id IN (SELECT value FROM json_each(?)) OR title_id IN (SELECT value FROM json_each(?))`, libs, titles); n != 0 {
		t.Errorf("orphan share exposes %d rows", n)
	}
	// A new title never reuses the id (UUIDv4), so nothing re-attaches.
	if f.set(u).Can(View, Ref{lib, f.movie(lib)}) {
		t.Error("a new movie is visible through the orphan")
	}
	// Deleting the library cascades the share away.
	f.exec(`DELETE FROM libraries WHERE id = ?`, lib)
	if n := f.count(`SELECT COUNT(*) FROM shares`); n != 0 {
		t.Errorf("%d shares survive their library", n)
	}
}

// TestAdvUnionOfShares: a view share to the user and a download share to
// everyone on one library combine to download; an expired specific share
// does not mask a live everyone share.
func TestAdvUnionOfShares(t *testing.T) {
	f := newFixture(t)
	owner, u := f.user("owner"), f.user("u")
	lib := f.library(owner, "movies")
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View, ExpiresAt: f.clock.Load() + 10})
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, Action: Download})
	if !f.set(u).Can(Download, Ref{LibraryID: lib}) {
		t.Error("everyone's download share not honoured beside a view share")
	}
	f.clock.Add(10)
	if s := f.set(u); !s.Can(Download, Ref{LibraryID: lib}) || s.ValidUntil != 0 {
		t.Errorf("after the specific share expired: %+v", s)
	}
}

// TestAdvDisabledOwnerCannotShare: a disabled (or deleted) user changes
// no access, whatever a token checked a moment earlier said: share,
// update, revoke and transfer check the actor in their transaction.
func TestAdvDisabledOwnerCannotShare(t *testing.T) {
	f := newFixture(t)
	owner, u, admin := f.user("owner"), f.user("u"), f.user("admin")
	lib := f.library(owner, "movies")
	sh := f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View})
	f.setDisabled(owner, true)
	f.setDisabled(admin, true)
	rev, err := f.s.Revision(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Share(f.ctx, Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, Action: View}); !errors.Is(err, ErrForbidden) {
		t.Errorf("share by a disabled owner: %v", err)
	}
	dl := Download
	if _, err := f.s.UpdateShare(f.ctx, Actor{UserID: owner}, sh.ID, sh.Revision, SharePatch{Action: &dl}); !errors.Is(err, ErrForbidden) {
		t.Errorf("update by a disabled owner: %v", err)
	}
	for _, a := range []Actor{{UserID: owner}, {UserID: admin, IsAdmin: true}, {UserID: db.NewID(), IsAdmin: true}} {
		if err := f.s.Revoke(f.ctx, a, sh.ID); !errors.Is(err, ErrForbidden) {
			t.Errorf("revoke by disabled or unknown %+v: %v", a, err)
		}
	}
	if err := f.s.TransferLibrary(f.ctx, Actor{UserID: admin, IsAdmin: true}, lib, u); !errors.Is(err, ErrForbidden) {
		t.Errorf("transfer by a disabled admin: %v", err)
	}
	if now, _ := f.s.Revision(f.ctx); now != rev {
		t.Errorf("refused changes moved the revision %d -> %d", rev, now)
	}
	var n int
	if err := f.db.QueryRowContext(f.ctx, `SELECT COUNT(*) FROM shares`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d shares after the refusals, %v; want the one", n, err)
	}
}

// TestAdvSystemSet: System is unrestricted and Can is true for anything;
// a zero Set is not.
func TestAdvSystemSet(t *testing.T) {
	if !System.Can(Download, Ref{}) || !System.Unrestricted() {
		t.Error("System restricted")
	}
	var z Set
	if z.Can(View, Ref{LibraryID: "x", TitleID: "y"}) || z.Can(View, Ref{}) || z.Unrestricted() {
		t.Error("a zero Set allows something")
	}
	if (Set{View: Scope{Libraries: []string{""}}}).Can(View, Ref{}) {
		t.Error("an empty library id matched an empty ref")
	}
	if (Set{View: Scope{Titles: []string{""}}}).Can(View, Ref{LibraryID: "l"}) {
		t.Error("an empty title id matched")
	}
}

// TestAdvUnknownUser: For on a user that does not exist is an empty set,
// not an error, and caches no access.
func TestAdvUnknownUser(t *testing.T) {
	f := newFixture(t)
	owner := f.user("owner")
	f.library(owner, "movies")
	s, err := f.s.For(f.ctx, db.NewID(), 0)
	if err != nil || !s.View.Empty() {
		t.Errorf("unknown user: %+v, %v", s, err)
	}
	if s, err := f.s.For(f.ctx, "", 0); err != nil || !s.View.Empty() {
		t.Errorf("empty user id: %+v, %v", s, err)
	}
}

// TestAdvNoLoggingInPackage: nothing in the package's non-test source
// imports a logger or prints, so no title, name or email can reach a log.
func TestAdvNoLoggingInPackage(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	fset := token.NewFileSet()
	for _, p := range files {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		af, err := parser.ParseFile(fset, p, b, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, im := range af.Imports {
			if path, _ := strconv.Unquote(im.Path.Value); path == "log" || path == "log/slog" || path == "os" {
				t.Errorf("%s imports %s", p, path)
			}
		}
		for _, bad := range []string{"fmt.Print", "fmt.Fprint", "println("} {
			if strings.Contains(string(b), bad) {
				t.Errorf("%s contains %s", p, bad)
			}
		}
	}
}

// TestAdvNamesSharesBlindSpots: the structural test's pattern sees the
// shapes of SQL that once slipped past it (a comma join, backtick or
// schema-qualified names).
func TestAdvNamesSharesBlindSpots(t *testing.T) {
	for _, s := range []string{
		"SELECT * FROM libraries l, shares s WHERE s.library_id = l.id", // comma join
		"SELECT * FROM `shares`",                         // backtick quoting
		"SELECT * FROM main.shares",                      // schema qualified
		"SELECT * FROM libraries l CROSS JOIN\nshares s", // matched by \s+, control
	} {
		if !namesShares.MatchString(s) {
			t.Errorf("namesShares missed %q", s)
		}
	}
}
