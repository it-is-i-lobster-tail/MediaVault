package api_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// recordingKeys is a library key hook that records each call and whether
// it saw the library row as the create's transaction does (Ensure) or as
// everyone does once it has committed (PutObject).
type recordingKeys struct {
	mu                         sync.Mutex
	d                          *sql.DB
	ensured                    []string
	put                        []string
	ensureInTx, putAfterCommit map[string]bool
}

func newRecordingKeys() *recordingKeys {
	return &recordingKeys{ensureInTx: map[string]bool{}, putAfterCommit: map[string]bool{}}
}

func (k *recordingKeys) Ensure(ctx context.Context, tx *sql.Tx, id string) error {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM libraries WHERE id = ?`, id).Scan(&n)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.ensured = append(k.ensured, id)
	k.ensureInTx[id] = err == nil && n == 1
	return nil
}

func (k *recordingKeys) PutObject(ctx context.Context, id string) error {
	var n int
	err := k.d.QueryRowContext(ctx, `SELECT COUNT(*) FROM libraries WHERE id = ?`, id).Scan(&n)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.put = append(k.put, id)
	k.putAfterCommit[id] = err == nil && n == 1
	return nil
}

func (k *recordingKeys) counts() (ensured, put int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.ensured), len(k.put)
}

// mkdirs makes directories in the "more" media root, for libraries'
// folders that overlap none of the seeded libraries'.
func mkdirs(t *testing.T, e *env, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(e.media, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func count(t *testing.T, e *env, q string, args ...any) int {
	t.Helper()
	var n int
	if err := e.f.DB.QueryRowContext(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestAdminCreateLibraryOnePath: the video admin route creates through
// core/access: the library has an owner (the admin, or the one named),
// the key hook's Ensure ran inside the create's transaction and PutObject
// after its commit, and there is a create-library audit row. A folder
// step that fails leaves no library, no stored key object and no audit
// row.
func TestAdminCreateLibraryOnePath(t *testing.T) {
	keys := newRecordingKeys()
	e := newAdvEnv(t, advOpts{keys: keys})
	keys.d = e.f.DB
	bob, _, admin := e.personas()
	mkdirs(t, e, "Other")
	folders := []map[string]string{{"root": "more", "path": "Movies"}}

	var lib apigen.AdminLibrary
	e.mustJSON(e.do("POST", "/api/v1/admin/libraries", admin.AccessToken, map[string]any{"name": "Mine", "kind": "movies", "folders": folders}), 201, &lib)
	if lib.OwnerID != admin.User.ID || lib.OwnerName != "Admin" || len(lib.Folders) != 1 {
		t.Fatalf("created %+v", lib)
	}
	if !keys.ensureInTx[lib.ID] || !keys.putAfterCommit[lib.ID] {
		t.Errorf("Ensure in the transaction %v, PutObject after the commit %v", keys.ensureInTx[lib.ID], keys.putAfterCommit[lib.ID])
	}
	if n := count(t, e, `SELECT COUNT(*) FROM audit WHERE operation = 'create-library' AND target = ? AND actor = ?`, lib.ID, admin.User.ID); n != 1 {
		t.Errorf("%d create-library audit rows", n)
	}
	if n := count(t, e, `SELECT COUNT(*) FROM libraries WHERE id = ? AND owner_id = ?`, lib.ID, admin.User.ID); n != 1 {
		t.Error("the library row has no owner")
	}

	// An admin names another owner.
	var theirs apigen.AdminLibrary
	e.mustJSON(e.do("POST", "/api/v1/admin/libraries", admin.AccessToken, map[string]any{
		"name": "Theirs", "kind": "shows", "owner_id": bob.User.ID, "folders": []map[string]string{{"root": "more", "path": "Other"}},
	}), 201, &theirs)
	if theirs.OwnerID != bob.User.ID || theirs.OwnerName != "Bob" {
		t.Errorf("created for bob: %+v", theirs)
	}
	e.problem(e.do("POST", "/api/v1/admin/libraries", admin.AccessToken, map[string]any{
		"name": "Nobody's", "kind": "shows", "owner_id": "6a2e7c1d-0b3f-4d5a-8e9c-1f2a3b4c5d6e", "folders": folders,
	}), 400, "invalid_request")

	// The folder overlaps Mine's: the step fails inside the transaction.
	ensured, put := keys.counts()
	audits := count(t, e, `SELECT COUNT(*) FROM audit WHERE operation = 'create-library'`)
	e.problem(e.do("POST", "/api/v1/admin/libraries", admin.AccessToken, map[string]any{"name": "Overlap", "kind": "movies", "folders": folders}), 409, "conflict")
	if n := count(t, e, `SELECT COUNT(*) FROM libraries WHERE name = 'Overlap'`); n != 0 {
		t.Error("a failed folder step left a library row")
	}
	if n := count(t, e, `SELECT COUNT(*) FROM audit WHERE operation = 'create-library'`); n != audits {
		t.Error("a failed folder step left an audit row")
	}
	if e2, p2 := keys.counts(); e2 != ensured+1 || p2 != put {
		t.Errorf("a failed folder step: %d Ensure and %d PutObject calls, want 1 and 0", e2-ensured, p2-put)
	}
	if n := count(t, e, `SELECT COUNT(*) FROM library_folders f LEFT JOIN libraries l ON l.id = f.library_id WHERE l.id IS NULL`); n != 0 {
		t.Errorf("%d folders without a library", n)
	}
}

// TestAdminLibraryNamesPerOwner: two owners may each have a library of
// the same name; a clash is with the owner's own library only, and its
// answer names no one else's.
func TestAdminLibraryNamesPerOwner(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	bob, alice, admin := e.personas()
	mkdirs(t, e, "A", "B")
	mk := func(owner, dir string) (int, []byte) {
		r := e.do("POST", "/api/v1/admin/libraries", admin.AccessToken, map[string]any{
			"name": "Home videos", "kind": "movies", "owner_id": owner, "folders": []map[string]string{{"root": "more", "path": dir}},
		})
		return r.status, r.body
	}
	if st, body := mk(alice.User.ID, "A"); st != 201 {
		t.Fatalf("alice's: %d %s", st, body)
	}
	if st, body := mk(bob.User.ID, "B"); st != 201 {
		t.Fatalf("bob's library of the same name: %d %s", st, body)
	}
	p := e.problem(e.do("POST", "/api/v1/admin/libraries", admin.AccessToken, map[string]any{
		"name": "Home videos", "kind": "shows", "owner_id": bob.User.ID, "folders": []map[string]string{{"root": "more", "path": "Movies/Alien (1979)"}},
	}), 409, "conflict")
	if d := *p.Detail; strings.Contains(d, "Alice") || strings.Contains(d, alice.User.ID) {
		t.Errorf("the clash names another owner: %q", d)
	}

	// Through the core API a clash is with the user's own library only: a
	// name another user has is free.
	if _, err := e.f.DB.Exec(`UPDATE users SET may_create_libraries = 1 WHERE id = ?`, alice.User.ID); err != nil {
		t.Fatal(err)
	}
	if r := e.do("POST", "/core/v1/libraries", alice.AccessToken, map[string]any{"name": "Home videos", "kind": "music"}); r.status != 409 {
		t.Fatalf("alice's own second Home videos: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/core/v1/libraries", alice.AccessToken, map[string]any{"name": "Bob's music", "kind": "music"}); r.status != 201 {
		t.Fatalf("alice's music: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/api/v1/admin/libraries", admin.AccessToken, map[string]any{
		"name": "Bob's music", "kind": "movies", "owner_id": bob.User.ID, "folders": []map[string]string{{"root": "more", "path": "Movies/Alien (1979)"}},
	}); r.status != 201 {
		t.Fatalf("bob's of alice's name: %d %s", r.status, r.body)
	}
	var mine apigen.AdminLibraryPage
	e.mustJSON(e.do("GET", "/api/v1/admin/libraries", admin.AccessToken, nil), 200, &mine)
	owners := map[string]bool{}
	for _, l := range mine.Items {
		if l.Name == "Home videos" {
			owners[l.OwnerID] = true
		}
	}
	if !owners[alice.User.ID] || !owners[bob.User.ID] || len(owners) != 2 {
		t.Errorf("the admin list does not tell the two apart by owner: %v", owners)
	}
}

// TestAdminRenameLibraryAudited: a rename through the video admin route
// goes through core/access: audited, and the access revision moves on.
func TestAdminRenameLibraryAudited(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	_, _, admin := e.personas()
	rev := func() int64 {
		t.Helper()
		r, err := e.acc.Revision(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	before := rev()
	var l apigen.AdminLibrary
	e.mustJSON(e.do("PATCH", "/api/v1/admin/libraries/"+e.f.Films.ID, admin.AccessToken, map[string]any{"name": "Cinema"}), 200, &l)
	if l.Name != "Cinema" {
		t.Fatalf("renamed %+v", l)
	}
	if n := count(t, e, `SELECT COUNT(*) FROM audit WHERE operation = 'rename-library' AND target = ? AND actor = ?`, e.f.Films.ID, admin.User.ID); n != 1 {
		t.Errorf("%d rename-library audit rows", n)
	}
	if rev() <= before {
		t.Error("a rename did not move the access revision")
	}
	// A folder change that fails rolls the rename in the same request back.
	before = rev()
	e.problem(e.do("PATCH", "/api/v1/admin/libraries/"+e.f.Films.ID, admin.AccessToken, map[string]any{
		"name": "Cinema 2", "folders": []map[string]string{{"root": "more", "path": "Movies"}, {"root": "more", "path": "Movies/Alien (1979)"}},
	}), 400, "invalid_request")
	var got apigen.AdminLibrary
	e.mustJSON(e.do("GET", "/api/v1/admin/libraries/"+e.f.Films.ID, admin.AccessToken, nil), 200, &got)
	if got.Name != "Cinema" || rev() != before {
		t.Errorf("a failed folder change kept the rename: %q", got.Name)
	}
	e.problem(e.do("PATCH", "/api/v1/admin/libraries/"+db0(), admin.AccessToken, map[string]any{"name": "X"}), 404, "not_found")
}

func db0() string { return "00000000-0000-4000-8000-000000000000" }
