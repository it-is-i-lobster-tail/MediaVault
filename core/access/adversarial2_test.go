package access

import (
	"errors"
	"sync"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// TestAdvRefusedActorWritesNothing: an actor disabled or deleted after
// its token was checked is refused by all four writes, with no row, no
// audit row and no revision movement, an admin included.
func TestAdvRefusedActorWritesNothing(t *testing.T) {
	f := newFixture(t)
	f.videoTitles()
	owner, u, adminID := f.user("owner"), f.user("u"), f.user("admin")
	lib := f.library(owner, "movies")
	m := f.movie(lib)
	sh := f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View})
	f.setDisabled(owner, true)
	f.setDisabled(adminID, true)
	ghost := db.NewID()
	rev, _ := f.s.Revision(f.ctx)
	shares, audits := f.count(`SELECT COUNT(*) FROM shares`), f.count(`SELECT COUNT(*) FROM audit`)
	dl := Download
	for _, a := range []Actor{{UserID: owner}, {UserID: adminID, IsAdmin: true}, {UserID: ghost}, {UserID: ghost, IsAdmin: true}, {}} {
		if _, err := f.s.Share(f.ctx, a, ShareInput{Kind: KindTitle, ResourceID: m, GranteeID: u, Action: View}); !errors.Is(err, ErrForbidden) {
			t.Errorf("Share %+v: %v", a, err)
		}
		if _, err := f.s.UpdateShare(f.ctx, a, sh.ID, sh.Revision, SharePatch{Action: &dl}); !errors.Is(err, ErrForbidden) {
			t.Errorf("UpdateShare %+v: %v", a, err)
		}
		if err := f.s.Revoke(f.ctx, a, sh.ID); !errors.Is(err, ErrForbidden) {
			t.Errorf("Revoke %+v: %v", a, err)
		}
		if a.IsAdmin {
			if err := f.s.TransferLibrary(f.ctx, a, lib, u); !errors.Is(err, ErrForbidden) {
				t.Errorf("Transfer %+v: %v", a, err)
			}
		}
	}
	if r, _ := f.s.Revision(f.ctx); r != rev {
		t.Errorf("revision %d -> %d", rev, r)
	}
	if f.count(`SELECT COUNT(*) FROM shares`) != shares || f.count(`SELECT COUNT(*) FROM audit`) != audits {
		t.Error("a refused write changed shares or the audit log")
	}
	var action string
	if err := f.db.QueryRowContext(f.ctx, `SELECT action FROM shares WHERE id = ?`, sh.ID).Scan(&action); err != nil || action != "view" {
		t.Errorf("share now %q, %v", action, err)
	}
	// Reads for a disabled actor: empty set; Can is false everywhere.
	if s := f.set(owner); !s.View.Empty() || s.Can(View, Ref{LibraryID: lib}) {
		t.Errorf("disabled owner's set %+v", s)
	}
}

// TestAdvReplaceExpiredBoundary: a new share replaces an expired one for
// the same slot with one bump; at now-1, now and now+1 the evaluation
// and the replacement agree on what is expired.
func TestAdvReplaceExpiredBoundary(t *testing.T) {
	for _, everyone := range []bool{false, true} {
		for _, delta := range []int64{-1, 0, 1} { // expiry relative to the clock at the second Share
			f := newFixture(t)
			owner, u := f.user("owner"), f.user("u")
			lib := f.library(owner, "movies")
			grantee := u
			if everyone {
				grantee = ""
			}
			now0 := f.clock.Load()
			exp := now0 + 1000
			old := f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: grantee, Action: View, ExpiresAt: exp})
			f.clock.Store(exp - delta) // delta=-1: now = exp+1 (expired); 0: now = exp; 1: now = exp-1 (live)
			live := f.set(u).Can(View, Ref{LibraryID: lib})
			rev, _ := f.s.Revision(f.ctx)
			nw, err := f.s.Share(f.ctx, Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: grantee, Action: Download})
			if live {
				if !errors.Is(err, ErrShareExists) {
					t.Errorf("everyone=%v delta=%d: live share (now<exp) replaced or odd error: %v", everyone, delta, err)
				}
				if r, _ := f.s.Revision(f.ctx); r != rev {
					t.Errorf("a refused replacement moved the revision")
				}
				continue
			}
			if err != nil {
				t.Errorf("everyone=%v delta=%d: expired (evaluation) but Share refused: %v", everyone, delta, err)
				continue
			}
			if r, _ := f.s.Revision(f.ctx); r != rev+1 {
				t.Errorf("everyone=%v delta=%d: revision %d -> %d, want one bump", everyone, delta, rev, r)
			}
			if f.count(`SELECT COUNT(*) FROM shares`) != 1 || f.count(`SELECT COUNT(*) FROM shares WHERE id = ?`, old.ID) != 0 || f.count(`SELECT COUNT(*) FROM shares WHERE id = ?`, nw.ID) != 1 {
				t.Errorf("everyone=%v delta=%d: old share not replaced by exactly the new one", everyone, delta)
			}
			if !f.set(u).Can(Download, Ref{LibraryID: lib}) {
				t.Errorf("replacement not effective")
			}
		}
	}
}

// TestAdvReplaceNeverTouchesLiveShares: a new share never deletes a live
// share of another grantee, another resource in the library, or the same
// id in the other resource kind, nor an expired share of those.
func TestAdvReplaceNeverTouchesLiveShares(t *testing.T) {
	f := newFixture(t)
	f.videoTitles()
	owner, a, b := f.user("owner"), f.user("a"), f.user("b")
	lib := f.library(owner, "movies")
	m1, m2 := f.movie(lib), f.movie(lib)
	exp := f.clock.Load() + 10_000
	own := Actor{UserID: owner}
	f.share(own, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: a, Action: View, ExpiresAt: exp})
	f.share(own, ShareInput{Kind: KindLibrary, ResourceID: lib, Action: View, ExpiresAt: exp})
	f.share(own, ShareInput{Kind: KindTitle, ResourceID: m1, GranteeID: a, Action: View, ExpiresAt: exp})
	// An expired one to b on m1.
	f.share(own, ShareInput{Kind: KindTitle, ResourceID: m1, GranteeID: b, Action: View, ExpiresAt: f.clock.Load() + 1})
	f.clock.Add(1)
	before := f.count(`SELECT COUNT(*) FROM shares`)                                                // 4
	f.share(own, ShareInput{Kind: KindTitle, ResourceID: m2, GranteeID: a, Action: View})           // other resource
	f.share(own, ShareInput{Kind: KindTitle, ResourceID: m1, GranteeID: f.user("c"), Action: View}) // other grantee
	if n := f.count(`SELECT COUNT(*) FROM shares`); n != before+2 {
		t.Fatalf("%d rows, want %d (a live share was deleted)", n, before+2)
	}
	// Replacing b's expired title share leaves a's and everyone's.
	f.share(own, ShareInput{Kind: KindTitle, ResourceID: m1, GranteeID: b, Action: Download})
	if n := f.count(`SELECT COUNT(*) FROM shares`); n != before+2 {
		t.Errorf("%d rows after replacing one expired share, want %d", n, before+2)
	}
	if !f.set(a).Can(View, Ref{LibraryID: lib}) || !f.set(a).Can(View, Ref{lib, m1}) {
		t.Error("a's live shares gone")
	}
	// A refused duplicate of a live share keeps it.
	if _, err := f.s.Share(f.ctx, own, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: a, Action: Download}); !errors.Is(err, ErrShareExists) {
		t.Errorf("live duplicate: %v", err)
	}
	if f.count(`SELECT COUNT(*) FROM shares WHERE resource_kind = 'library' AND grantee_id = ? AND action = 'view'`, a) != 1 {
		t.Error("the live library share was altered")
	}
}

// TestAdvConcurrentShareSameSlot: concurrent Share calls for one slot
// (fresh, and replacing an expired row) leave exactly one row; the others
// get ErrShareExists.
func TestAdvConcurrentShareSameSlot(t *testing.T) {
	for _, expired := range []bool{false, true} {
		f := newFixture(t)
		owner, u := f.user("owner"), f.user("u")
		lib := f.library(owner, "movies")
		if expired {
			f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View, ExpiresAt: f.clock.Load() + 5})
			f.clock.Add(5)
		}
		const n = 8
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = f.s.Share(f.ctx, Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View})
			}()
		}
		wg.Wait()
		ok := 0
		for _, err := range errs {
			switch {
			case err == nil:
				ok++
			case !errors.Is(err, ErrShareExists):
				t.Errorf("expired=%v: unexpected error %v", expired, err)
			}
		}
		if ok != 1 || f.count(`SELECT COUNT(*) FROM shares`) != 1 {
			t.Errorf("expired=%v: %d successes, %d rows; want 1 and 1", expired, ok, f.count(`SELECT COUNT(*) FROM shares`))
		}
	}
}
