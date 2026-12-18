package api_test

import (
	"context"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
)

// TestCreateLibraryAsTheActorSeesIt: a library an admin creates for
// itself comes back as its owner's; one it creates for another user as
// an admin's (metadata, no download).
func TestCreateLibraryAsTheActorSeesIt(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	_, alice, admin := e.personas()
	var lib struct {
		MyRole      string `json:"my_role"`
		CanDownload bool   `json:"can_download"`
		Owner       struct{ ID string }
	}
	e.mustJSON(e.do("POST", "/core/v1/libraries", admin.AccessToken, map[string]any{"name": "Own", "kind": "music"}), 201, &lib)
	if lib.MyRole != "owner" || !lib.CanDownload || lib.Owner.ID != admin.User.ID {
		t.Errorf("for itself: %+v", lib)
	}
	lib.CanDownload = true
	e.mustJSON(e.do("POST", "/core/v1/libraries", admin.AccessToken, map[string]any{"name": "Theirs", "kind": "music", "owner_id": alice.User.ID}), 201, &lib)
	if lib.MyRole != "admin" || lib.CanDownload || lib.Owner.ID != alice.User.ID {
		t.Errorf("for alice: %+v", lib)
	}
}

// TestAdminDeleteLibraryIsAudited: the video admin route deletes through
// core/access, so the delete writes its audit row and moves the access
// revision on.
func TestAdminDeleteLibraryIsAudited(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	_, _, admin := e.personas()
	ctx := context.Background()
	revs := access.New(e.f.DB, testKeys{}, nil)
	before, err := revs.Revision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r := e.do("DELETE", "/api/v1/admin/libraries/"+e.f.Films.ID, admin.AccessToken, nil); r.status != 204 {
		t.Fatalf("delete: %d %s", r.status, r.body)
	}
	if after, _ := revs.Revision(ctx); after <= before {
		t.Errorf("revision %d after the delete, was %d", after, before)
	}
	var n int
	if err := e.f.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit WHERE operation = 'delete-library' AND target = ? AND actor = ?`,
		e.f.Films.ID, admin.User.ID).Scan(&n); err != nil || n != 1 {
		t.Errorf("audit rows: %d %v", n, err)
	}
	if r := e.do("DELETE", "/api/v1/admin/libraries/"+e.f.Films.ID, admin.AccessToken, nil); r.status != 404 {
		t.Errorf("second delete: %d %s", r.status, r.body)
	}
}
