package access

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

func (f *fixture) rev() int64 {
	f.t.Helper()
	r, err := f.s.Revision(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fixture) audits(op, target string) int {
	return f.count(`SELECT COUNT(*) FROM audit WHERE operation = ? AND target = ?`, op, target)
}

// TestCreateLibrarySourceModes: a create without a source mode is vault;
// native is music only (422), admins only (403) and, while the switch is
// off, refused (409) before anything else is read; the body's folder must
// match the mode.
func TestCreateLibrarySourceModes(t *testing.T) {
	f := newFixture(t)
	admin := Actor{UserID: f.user("admin"), IsAdmin: true}
	f.exec(`UPDATE users SET is_admin = 1 WHERE id = ?`, admin.UserID)
	creator := f.user("creator")
	f.exec(`UPDATE users SET may_create_libraries = 1 WHERE id = ?`, creator)
	plain := f.user("plain")

	l, err := f.s.CreateLibrary(f.ctx, Actor{UserID: creator}, LibraryInput{Name: " Films ", Kind: "movies"})
	if err != nil {
		t.Fatal(err)
	}
	if l.SourceMode != SourceVault || l.Name != "Films" || l.Role != RoleOwner || l.OwnerID != creator || !l.CanDownload {
		t.Errorf("created %+v", l)
	}
	if got, _ := f.s.ListLibraries(f.ctx, Actor{UserID: creator}, 0, false); len(got) != 1 || got[0].ID != l.ID {
		t.Errorf("a library without a folder is not listed: %+v", got)
	}
	if f.audits("create-library", l.ID) != 1 {
		t.Error("create not audited")
	}

	before := f.count(`SELECT COUNT(*) FROM libraries`)
	for name, c := range map[string]struct {
		a  Actor
		in LibraryInput
		is error
	}{
		"podcasts native":  {admin, LibraryInput{Name: "p", Kind: "podcasts", SourceMode: SourceNative, NativeFolder: true}, ErrSourceModeNotAllowed},
		"movies native":    {admin, LibraryInput{Name: "m", Kind: "movies", SourceMode: SourceNative, NativeFolder: true}, ErrSourceModeNotAllowed},
		"audiobook native": {admin, LibraryInput{Name: "a", Kind: "audiobooks", SourceMode: SourceNative, NativeFolder: true}, ErrSourceModeNotAllowed},
		"user native":      {Actor{UserID: creator}, LibraryInput{Name: "n", Kind: "music", SourceMode: SourceNative, NativeFolder: true}, ErrNativeAdminOnly},
		"switch off":       {admin, LibraryInput{Name: "n", Kind: "music", SourceMode: SourceNative, NativeFolder: true}, ErrNativeDisabled},
		"native no folder": {admin, LibraryInput{Name: "n", Kind: "music", SourceMode: SourceNative}, ErrInvalid},
		"vault folder":     {admin, LibraryInput{Name: "n", Kind: "music", NativeFolder: true}, ErrInvalid},
		"unknown mode":     {admin, LibraryInput{Name: "n", Kind: "music", SourceMode: "cloud"}, ErrInvalid},
		"unknown kind":     {admin, LibraryInput{Name: "n", Kind: "games"}, ErrInvalid},
		"empty name":       {admin, LibraryInput{Name: "  ", Kind: "music"}, ErrInvalid},
		"control in name":  {admin, LibraryInput{Name: "a\u202eb", Kind: "music"}, ErrInvalid},
		"no right":         {Actor{UserID: plain}, LibraryInput{Name: "x", Kind: "music"}, ErrForbidden},
		"for someone else": {Actor{UserID: creator}, LibraryInput{Name: "x", Kind: "music", OwnerID: plain}, ErrForbidden},
		"duplicate name":   {Actor{UserID: creator}, LibraryInput{Name: "Films", Kind: "shows"}, ErrNameTaken},
		"owner's name":     {admin, LibraryInput{Name: "Films", Kind: "shows", OwnerID: creator}, ErrNameTaken},
		"gone owner":       {admin, LibraryInput{Name: "y", Kind: "music", OwnerID: db.NewID()}, ErrInvalid},
	} {
		if _, err := f.s.CreateLibrary(f.ctx, c.a, c.in); !errors.Is(err, c.is) {
			t.Errorf("%s: %v, want %v", name, err, c.is)
		}
	}
	if n := f.count(`SELECT COUNT(*) FROM libraries`); n != before {
		t.Errorf("refused creates left %d libraries", n-before)
	}
	// An admin creates for another user, and names are unique per owner:
	// another owner's "Films" is no clash.
	l2, err := f.s.CreateLibrary(f.ctx, admin, LibraryInput{Name: "Films", Kind: "music", OwnerID: plain})
	if err != nil || l2.OwnerID != plain || l2.Role != RoleAdmin || l2.CanDownload {
		t.Errorf("admin create for another: %+v %v", l2, err)
	}
}

// TestCreateLibraryKeys: Ensure runs inside the create's transaction and
// its error rolls the create back, leaving no library row; PutObject runs
// after the commit, and its error comes with the created library
// (ErrKeyObject), for the API to log and answer as a success.
func TestCreateLibraryKeys(t *testing.T) {
	f := newFixture(t)
	admin := Actor{UserID: f.user("admin"), IsAdmin: true}
	f.exec(`UPDATE users SET is_admin = 1 WHERE id = ?`, admin.UserID)
	l, err := f.s.CreateLibrary(f.ctx, admin, LibraryInput{Name: "A", Kind: "music"})
	if err != nil || len(f.keys.ensured) != 1 || f.keys.ensured[0] != l.ID || !f.keys.sawLibraryInEnsure {
		t.Fatalf("ensure: %v %+v", err, f.keys)
	}
	if len(f.keys.put) != 1 || f.keys.put[0] != l.ID {
		t.Errorf("put object: %+v", f.keys.put)
	}

	f.keys.ensureErr = errors.New("no key")
	rev := f.rev()
	if _, err := f.s.CreateLibrary(f.ctx, admin, LibraryInput{Name: "B", Kind: "music"}); err == nil {
		t.Fatal("create without a key succeeded")
	}
	if n := f.count(`SELECT COUNT(*) FROM libraries WHERE name = 'B'`); n != 0 || f.rev() != rev {
		t.Error("a failed Ensure left a library or moved the revision")
	}
	if len(f.keys.put) != 1 {
		t.Error("PutObject ran for a create that rolled back")
	}

	f.keys.ensureErr, f.keys.putErr = nil, errors.New("object store down")
	c, err := f.s.CreateLibrary(f.ctx, admin, LibraryInput{Name: "C", Kind: "music"})
	if !errors.Is(err, ErrKeyObject) || c.ID == "" || f.count(`SELECT COUNT(*) FROM libraries WHERE id = ?`, c.ID) != 1 {
		t.Errorf("a failed PutObject: %+v %v", c, err)
	}
}

// TestLibrarySteps: a caller's step runs in the create's (or update's)
// transaction after the key's Ensure and before the audit row; its error
// rolls everything back, with no key object stored and no audit row, and
// its after-commit callback runs only once the change has committed.
func TestLibrarySteps(t *testing.T) {
	f := newFixture(t)
	admin := Actor{UserID: f.user("admin"), IsAdmin: true}
	f.exec(`UPDATE users SET is_admin = 1 WHERE id = ?`, admin.UserID)
	var (
		order    []string
		inTx     bool
		afterRan int
	)
	step := func(fail error, creating bool) LibraryStep {
		return func(ctx context.Context, tx *sql.Tx, id string) (func(context.Context), error) {
			order = append(order, fmt.Sprintf("step after %d ensures", len(f.keys.ensured)))
			var n int
			inTx = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM libraries WHERE id = ?`, id).Scan(&n) == nil && n == 1
			var audits int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit WHERE operation = 'create-library' AND target = ?`, id).Scan(&audits); creating && (err != nil || audits != 0) {
				t.Errorf("an audit row before the step: %d %v", audits, err)
			}
			if fail != nil {
				return nil, fail
			}
			return func(ctx context.Context) {
				var n int
				if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit WHERE target = ?`, id).Scan(&n); err != nil || n == 0 {
					t.Errorf("after ran before the commit: %d %v", n, err)
				}
				afterRan++
			}, nil
		}
	}
	l, err := f.s.CreateLibrary(f.ctx, admin, LibraryInput{Name: "A", Kind: "movies", Step: step(nil, true)})
	if err != nil || !inTx || afterRan != 1 || fmt.Sprint(order) != "[step after 1 ensures]" {
		t.Fatalf("create with a step: %v in tx %v, after %d, %v", err, inTx, afterRan, order)
	}

	rev, puts := f.rev(), len(f.keys.put)
	boom := errors.New("folder overlaps")
	if _, err := f.s.CreateLibrary(f.ctx, admin, LibraryInput{Name: "B", Kind: "movies", Step: step(boom, true)}); !errors.Is(err, boom) {
		t.Fatalf("failing step: %v", err)
	}
	if f.count(`SELECT COUNT(*) FROM libraries WHERE name = 'B'`) != 0 || f.count(`SELECT COUNT(*) FROM audit WHERE operation = 'create-library'`) != 1 ||
		f.rev() != rev || len(f.keys.put) != puts || afterRan != 1 {
		t.Error("a failed step left a library, an audit row, a key object or a revision")
	}

	name := "A2"
	if _, err := f.s.UpdateLibrary(f.ctx, admin, l.ID, LibraryPatch{Name: &name, Step: step(boom, false)}); !errors.Is(err, boom) {
		t.Fatalf("failing update step: %v", err)
	}
	if f.count(`SELECT COUNT(*) FROM libraries WHERE name = 'A'`) != 1 || f.audits("rename-library", l.ID) != 0 || f.rev() != rev {
		t.Error("a failed update step kept the rename")
	}
	if _, err := f.s.UpdateLibrary(f.ctx, admin, l.ID, LibraryPatch{Name: &name, Step: step(nil, false)}); err != nil || afterRan != 2 || f.audits("rename-library", l.ID) != 1 {
		t.Errorf("update with a step: %v, after %d", err, afterRan)
	}
}

// TestLibraryNamesPerOwner: two owners may each have a library of one
// name; a clash is only with the owner's own, on create and on rename.
func TestLibraryNamesPerOwner(t *testing.T) {
	f := newFixture(t)
	a, b := f.user("a"), f.user("b")
	f.exec(`UPDATE users SET may_create_libraries = 1 WHERE id IN (?, ?)`, a, b)
	la, err := f.s.CreateLibrary(f.ctx, Actor{UserID: a}, LibraryInput{Name: "Films", Kind: "movies"})
	if err != nil {
		t.Fatal(err)
	}
	lb, err := f.s.CreateLibrary(f.ctx, Actor{UserID: b}, LibraryInput{Name: "Films", Kind: "movies"})
	if err != nil {
		t.Fatalf("another owner's name refused: %v", err)
	}
	if _, err := f.s.CreateLibrary(f.ctx, Actor{UserID: b}, LibraryInput{Name: "Films", Kind: "shows"}); !errors.Is(err, ErrNameTaken) {
		t.Errorf("own duplicate: %v", err)
	}
	other, err := f.s.CreateLibrary(f.ctx, Actor{UserID: b}, LibraryInput{Name: "Other", Kind: "movies"})
	if err != nil {
		t.Fatal(err)
	}
	films := "Films"
	if _, err := f.s.UpdateLibrary(f.ctx, Actor{UserID: b}, other.ID, LibraryPatch{Name: &films}); !errors.Is(err, ErrNameTaken) {
		t.Errorf("rename onto own name: %v", err)
	}
	mine := "Mine"
	if _, err := f.s.UpdateLibrary(f.ctx, Actor{UserID: a}, la.ID, LibraryPatch{Name: &mine}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.UpdateLibrary(f.ctx, Actor{UserID: a}, la.ID, LibraryPatch{Name: &films}); err != nil {
		t.Errorf("rename back while another owner has the name: %v", err)
	}
	if la.ID == lb.ID {
		t.Fatal("one library")
	}
}

// TestLibraryRoles: an owner, a whole-library viewer and an
// admin see a library with their role; anyone else gets ErrNotFound, and
// a plain list never shows an admin what it does not own or see.
func TestLibraryRoles(t *testing.T) {
	f := newFixture(t)
	f.videoTitles()
	owner, viewer, titleViewer, stranger := f.user("owner"), f.user("viewer"), f.user("tv"), f.user("stranger")
	admin := Actor{UserID: f.user("admin"), IsAdmin: true}
	lib := f.library(owner, "movies")
	m := f.movie(lib)
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: viewer, Action: Download})
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindTitle, ResourceID: m, GranteeID: titleViewer, Action: Download})
	for name, c := range map[string]struct {
		a    Actor
		role Role
		dl   bool
	}{
		"owner":  {Actor{UserID: owner}, RoleOwner, true},
		"viewer": {Actor{UserID: viewer}, RoleViewer, true},
		"admin":  {admin, RoleAdmin, false},
	} {
		l, err := f.s.GetLibrary(f.ctx, c.a, 0, lib)
		if err != nil || l.Role != c.role || l.CanDownload != c.dl {
			t.Errorf("%s: %+v %v", name, l, err)
		}
	}
	if _, err := f.s.GetLibrary(f.ctx, Actor{UserID: titleViewer}, 0, lib); !errors.Is(err, ErrNotFound) {
		t.Errorf("title viewer: %v", err)
	}
	if ls, err := f.s.ListLibraries(f.ctx, Actor{UserID: titleViewer}, 0, false); err != nil || len(ls) != 0 {
		t.Errorf("title viewer list: %d %v", len(ls), err)
	}
	if _, err := f.s.GetLibrary(f.ctx, Actor{UserID: stranger}, 0, lib); !errors.Is(err, ErrNotFound) {
		t.Errorf("stranger: %v", err)
	}
	if ls, _ := f.s.ListLibraries(f.ctx, admin, 0, false); len(ls) != 0 {
		t.Errorf("an admin's own list holds %d libraries", len(ls))
	}
	if ls, _ := f.s.ListLibraries(f.ctx, admin, 0, true); len(ls) != 1 || ls[0].Role != RoleAdmin {
		t.Errorf("all: %+v", ls)
	}
	if _, err := f.s.ListLibraries(f.ctx, Actor{UserID: owner}, 0, true); !errors.Is(err, ErrForbidden) {
		t.Errorf("non-admin all: %v", err)
	}
}

// TestDeleteLibrary: only the owner or an admin deletes; a viewer is told
// it is not the owner and a stranger that there is no such library; a
// delete runs the kind's deleters in its transaction, is audited and
// moves the revision on (read before and after).
func TestDeleteLibrary(t *testing.T) {
	f := newFixture(t)
	owner, viewer, stranger := f.user("owner"), f.user("viewer"), f.user("stranger")
	admin := Actor{UserID: f.user("admin"), IsAdmin: true}
	lib := f.library(owner, "movies")
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: viewer, Action: View})
	var inTx, after, other int
	f.s.OnLibraryDelete([]string{"movies"}, func(ctx context.Context, tx *sql.Tx, id string) (func(context.Context), error) {
		if id == lib {
			inTx++
		}
		return func(context.Context) { after++ }, nil
	})
	f.s.OnLibraryDelete([]string{"music"}, func(context.Context, *sql.Tx, string) (func(context.Context), error) {
		other++
		return nil, nil
	})
	rev := f.rev()
	if err := f.s.DeleteLibrary(f.ctx, Actor{UserID: viewer}, lib); !errors.Is(err, ErrNotOwner) {
		t.Errorf("viewer: %v", err)
	}
	if err := f.s.DeleteLibrary(f.ctx, Actor{UserID: stranger}, lib); !errors.Is(err, ErrNotFound) {
		t.Errorf("stranger: %v", err)
	}
	if err := f.s.DeleteLibrary(f.ctx, Actor{UserID: owner}, db.NewID()); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
	if f.rev() != rev || inTx != 0 {
		t.Fatal("a refused delete moved the revision or ran a deleter")
	}
	if err := f.s.DeleteLibrary(f.ctx, Actor{UserID: owner}, lib); err != nil {
		t.Fatal(err)
	}
	if got := f.rev(); got <= rev {
		t.Errorf("revision %d after delete, was %d", got, rev)
	}
	if inTx != 1 || after != 1 || other != 0 {
		t.Errorf("deleters ran %d in, %d after, %d of another kind", inTx, after, other)
	}
	if f.count(`SELECT COUNT(*) FROM libraries WHERE id = ?`, lib) != 0 || f.count(`SELECT COUNT(*) FROM shares WHERE library_id = ?`, lib) != 0 {
		t.Error("the library or its shares remain")
	}
	if f.audits("delete-library", lib) != 1 {
		t.Error("delete not audited")
	}
	if f.set(viewer).SeesLibrary(lib) {
		t.Error("the viewer still sees the deleted library")
	}
	// An admin deletes another owner's library.
	lib2 := f.library(owner, "music")
	if err := f.s.DeleteLibrary(f.ctx, admin, lib2); err != nil || other != 1 {
		t.Errorf("admin delete: %v (%d)", err, other)
	}
	// A deleter's failure keeps everything.
	lib3 := f.library(owner, "movies")
	f.s.OnLibraryDelete([]string{"movies"}, func(context.Context, *sql.Tx, string) (func(context.Context), error) {
		return nil, errors.New("boom")
	})
	rev = f.rev()
	if err := f.s.DeleteLibrary(f.ctx, Actor{UserID: owner}, lib3); err == nil {
		t.Fatal("delete went through a failed deleter")
	}
	if f.count(`SELECT COUNT(*) FROM libraries WHERE id = ?`, lib3) != 1 || f.rev() != rev || f.audits("delete-library", lib3) != 0 {
		t.Error("a failed delete changed something")
	}
}

// TestUpdateLibrary: an owner renames, a viewer may not, a non-admin may
// not transfer, and an admin's transfer is audited and moves the
// revision on (read before and after).
func TestUpdateLibrary(t *testing.T) {
	f := newFixture(t)
	owner, viewer, other := f.user("owner"), f.user("viewer"), f.user("other")
	admin := Actor{UserID: f.user("admin"), IsAdmin: true}
	lib := f.library(owner, "movies")
	f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: viewer, Action: View})
	name := "Renamed"
	rev := f.rev()
	l, err := f.s.UpdateLibrary(f.ctx, Actor{UserID: owner}, lib, LibraryPatch{Name: &name})
	if err != nil || l.Name != name {
		t.Fatalf("rename: %+v %v", l, err)
	}
	if f.rev() <= rev || f.audits("rename-library", lib) != 1 {
		t.Error("a rename did not move the access revision or was not audited")
	}
	rev = f.rev()
	if _, err := f.s.UpdateLibrary(f.ctx, Actor{UserID: owner}, lib, LibraryPatch{Name: &name}); err != nil || f.rev() != rev || f.audits("rename-library", lib) != 1 {
		t.Errorf("a rename to the same name changed something: %v", err)
	}
	if _, err := f.s.UpdateLibrary(f.ctx, Actor{UserID: viewer}, lib, LibraryPatch{Name: &name}); !errors.Is(err, ErrNotOwner) {
		t.Errorf("viewer rename: %v", err)
	}
	if _, err := f.s.UpdateLibrary(f.ctx, Actor{UserID: other}, lib, LibraryPatch{Name: &name}); !errors.Is(err, ErrNotFound) {
		t.Errorf("stranger rename: %v", err)
	}
	if _, err := f.s.UpdateLibrary(f.ctx, Actor{UserID: owner}, lib, LibraryPatch{OwnerID: &other}); !errors.Is(err, ErrForbidden) {
		t.Errorf("owner transfer: %v", err)
	}
	if f.rev() != rev {
		t.Fatal("a refused update moved the revision")
	}
	l, err = f.s.UpdateLibrary(f.ctx, admin, lib, LibraryPatch{OwnerID: &other})
	if err != nil || l.OwnerID != other || l.Role != RoleAdmin {
		t.Fatalf("transfer: %+v %v", l, err)
	}
	if got := f.rev(); got <= rev {
		t.Errorf("revision %d after transfer, was %d", got, rev)
	}
	if f.audits("transfer-library", lib) != 1 {
		t.Error("transfer not audited")
	}
}

// TestShareChangesAudited: creating, changing and revoking a share each
// write one audit row naming the share, and nothing else.
func TestShareChangesAudited(t *testing.T) {
	f := newFixture(t)
	owner, u := f.user("owner"), f.user("u")
	lib := f.library(owner, "movies")
	sh := f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View})
	dl := Download
	if _, err := f.s.UpdateShare(f.ctx, Actor{UserID: owner}, sh.ID, sh.Revision, SharePatch{Action: &dl}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Revoke(f.ctx, Actor{UserID: owner}, sh.ID); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"create-share", "update-share", "revoke-share"} {
		if f.audits(op, sh.ID) != 1 {
			t.Errorf("%s not audited once", op)
		}
	}
	if n := f.count(`SELECT COUNT(*) FROM audit WHERE actor <> ?`, owner); n != 0 {
		t.Errorf("%d audit rows name another actor", n)
	}
}

// TestRecipientsAndSharedWith: only an owner or an admin lists recipients;
// a grantee's list holds its live shares and not its own libraries.
func TestRecipientsAndSharedWith(t *testing.T) {
	f := newFixture(t)
	owner, u, nobody := f.user("Owner"), f.user("Una"), f.user("Nobody")
	lib := f.library(owner, "movies")
	if rs, _ := f.s.Recipients(f.ctx, Actor{UserID: nobody}, ""); len(rs) != 0 {
		t.Errorf("a user without libraries lists %d recipients", len(rs))
	}
	rs, err := f.s.Recipients(f.ctx, Actor{UserID: owner}, "u")
	if err != nil || len(rs) != 1 || rs[0].ID != u {
		t.Errorf("recipients: %+v %v", rs, err)
	}
	sh := f.share(Actor{UserID: owner}, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View})
	got, err := f.s.SharedWith(f.ctx, u)
	if err != nil || len(got) != 1 || got[0].ShareID != sh.ID || got[0].OwnerName != "Owner" {
		t.Errorf("shared with: %+v %v", got, err)
	}
	if got, _ := f.s.SharedWith(f.ctx, owner); len(got) != 0 {
		t.Errorf("an owner's own library is listed as shared with it: %+v", got)
	}
	if _, err := f.s.GetShare(f.ctx, Actor{UserID: nobody}, sh.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("stranger get share: %v", err)
	}
	if _, err := f.s.GetShare(f.ctx, Actor{UserID: u}, sh.ID); err != nil {
		t.Errorf("grantee get share: %v", err)
	}
}
