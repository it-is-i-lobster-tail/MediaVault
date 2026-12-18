package auth_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// TestSecAccessRevisionFollowsUserChanges: the token check hands the
// request the current access revision; disabling or enabling a user, or
// deleting one, moves it on (a cached access set must not outlive the
// change), and other edits do not; a library's owner cannot be deleted.
func TestSecAccessRevisionFollowsUserChanges(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	e.admins(1)
	rev := func() int { return e.count(`SELECT revision FROM access_state WHERE id = 1`) }
	ts := e.login("u1", nil, "")
	if p := e.principal(ts); p.AccessRevision != int64(rev()) || p.AccessRevision == 0 {
		t.Fatalf("principal's access revision %d, current %d", p.AccessRevision, rev())
	}
	start := rev()
	if _, err := e.s.UpdateUser(ctx, ts.UserID, auth.UserPatch{DisplayName: strp("New name")}); err != nil {
		t.Fatal(err)
	}
	if rev() != start {
		t.Errorf("a name change moved the revision %d -> %d", start, rev())
	}
	for i, disabled := range []bool{true, false} {
		if _, err := e.s.UpdateUser(ctx, ts.UserID, auth.UserPatch{Disabled: boolp(disabled)}); err != nil {
			t.Fatal(err)
		}
		if rev() != start+i+1 {
			t.Errorf("disabled=%v: revision %d, want %d", disabled, rev(), start+i+1)
		}
	}
	if p := e.principal(e.login("u1", nil, "")); p.AccessRevision != int64(start+2) {
		t.Errorf("principal after the changes at %d, want %d", p.AccessRevision, start+2)
	}

	owner := e.login("owner", nil, "")
	if err := db.Tx(ctx, e.db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO libraries (id, name, kind, created_at, updated_at, owner_id) VALUES (?, 'Films', 'movies', 1, 1, ?)`, db.NewID(), owner.UserID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.DeleteUser(ctx, owner.UserID); !errors.Is(err, auth.ErrOwnsLibraries) || !errors.Is(err, auth.ErrConflict) {
		t.Errorf("deleting a library's owner: %v", err)
	}
	before := rev()
	if err := e.s.DeleteUser(ctx, ts.UserID); err != nil {
		t.Fatal(err)
	}
	if rev() != before+1 {
		t.Errorf("deleting a user: revision %d, want %d", rev(), before+1)
	}
}

func strp(s string) *string { return &s }
