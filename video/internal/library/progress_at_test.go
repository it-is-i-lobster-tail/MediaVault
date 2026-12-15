package library_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

func progressAt(t *testing.T, db *sql.DB, userID, itemID string) sql.NullInt64 {
	t.Helper()
	var v sql.NullInt64
	err := db.QueryRow(`SELECT progress_at FROM user_data WHERE user_id = ? AND item_id = ?`, userID, itemID).Scan(&v)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	return v
}

// TestProgressAtOrdering checks the offline rule: a change older than the
// last applied one is skipped, an equal one applies, a future one counts
// as now, and changes without at always apply and stamp now.
func TestProgressAtOrdering(t *testing.T) {
	ctx := context.Background()
	f := librarytest.Seed(t)
	s, alice := f.Store, f.Alice()
	const dur = 8_160_000
	ptr := func(v int64) *int64 { return &v }
	now := func() int64 { return f.Clock.Now().UnixMilli() }

	// No row yet: any change applies, and stamps progress_at with at.
	t0 := now() - 3_600_000
	r, err := s.SetProgressAt(ctx, alice, f.MatrixID, 1_000_000, dur, true, ptr(t0))
	xMust(t, err)
	if r.Skipped || r.UserData.PositionMs != 1_000_000 {
		t.Fatalf("first change: %+v", r)
	}
	if pa := progressAt(t, f.DB, f.AliceID, f.MatrixID); !pa.Valid || pa.Int64 != t0 {
		t.Fatalf("progress_at %v, want %d", pa, t0)
	}
	if lp := r.UserData.LastPlayedAt; lp == nil || *lp != t0 {
		t.Errorf("last_played_at %v, want the change's time %d", lp, t0)
	}

	// Older: skipped, nothing written, current data answered.
	r, err = s.SetProgressAt(ctx, alice, f.MatrixID, 2_000_000, dur, true, ptr(t0-1))
	xMust(t, err)
	if !r.Skipped || r.UserData.PositionMs != 1_000_000 {
		t.Fatalf("older change: %+v", r)
	}
	ud, changed, err := s.SetPlayedAt(ctx, alice, f.MatrixID, true, ptr(t0-1))
	xMust(t, err)
	if changed || ud.Played {
		t.Fatalf("older played: changed %v, %+v", changed, ud)
	}

	// Equal: applies (the later request wins).
	r, err = s.SetProgressAt(ctx, alice, f.MatrixID, 3_000_000, dur, true, ptr(t0))
	xMust(t, err)
	if r.Skipped || r.UserData.PositionMs != 3_000_000 {
		t.Fatalf("equal change: %+v", r)
	}

	// Future: taken as now, so a change sent now without at still applies.
	_, changed, err = s.SetPlayedAt(ctx, alice, f.MatrixID, true, ptr(now()+86_400_000))
	xMust(t, err)
	if !changed {
		t.Fatal("future played not applied")
	}
	if pa := progressAt(t, f.DB, f.AliceID, f.MatrixID); pa.Int64 > now() {
		t.Fatalf("progress_at %d is in the future", pa.Int64)
	}
	r, err = s.SetProgressAt(ctx, alice, f.MatrixID, 4_000_000, dur, true, nil)
	xMust(t, err)
	if r.Skipped || r.UserData.PositionMs != 4_000_000 {
		t.Fatalf("change without at after a future one: %+v", r)
	}

	// Unplayed made offline before the last change: skipped.
	ud, changed, err = s.SetPlayedAt(ctx, alice, f.MatrixID, false, ptr(t0))
	xMust(t, err)
	if changed || ud.PositionMs != 4_000_000 {
		t.Fatalf("older unplayed: changed %v %+v", changed, ud)
	}
	// SetProgress (play sessions) never compares and stamps now.
	before := now()
	_, err = s.SetProgress(ctx, alice, f.MatrixID, 5_000_000, dur, false)
	xMust(t, err)
	if pa := progressAt(t, f.DB, f.AliceID, f.MatrixID); pa.Int64 < before {
		t.Errorf("progress_at %d after play-session progress, want at least %d", pa.Int64, before)
	}

	// Negative at is invalid.
	if _, err := s.SetProgressAt(ctx, alice, f.MatrixID, 1, dur, true, ptr(-1)); !errors.Is(err, library.ErrInvalid) {
		t.Errorf("negative at: %v", err)
	}
	if _, _, err := s.SetPlayedAt(ctx, alice, f.MatrixID, true, ptr(-1)); !errors.Is(err, library.ErrInvalid) {
		t.Errorf("negative at: %v", err)
	}
}

// TestProgressAtContainer compares each leaf of a container on its own.
func TestProgressAtContainer(t *testing.T) {
	ctx := context.Background()
	f := librarytest.Seed(t)
	s, alice := f.Store, f.Alice()
	ptr := func(v int64) *int64 { return &v }
	base := f.Clock.Now().UnixMilli() - 3_600_000
	// Episode 0 was watched at base+100; the others never.
	_, changed, err := s.SetPlayedAt(ctx, alice, f.EpisodeIDs[0], true, ptr(base+100))
	xMust(t, err)
	if !changed {
		t.Fatal("episode not marked")
	}
	// Season 1 marked unplayed at base: episode 0 keeps its later state,
	// the others take the change.
	_, changed, err = s.SetPlayedAt(ctx, alice, f.SeasonIDs[0], false, ptr(base))
	xMust(t, err)
	if !changed {
		t.Fatal("season change applied to no leaf")
	}
	if pa := progressAt(t, f.DB, f.AliceID, f.EpisodeIDs[0]); pa.Int64 != base+100 {
		t.Errorf("episode 0 progress_at %v, want %d", pa, base+100)
	}
	if pa := progressAt(t, f.DB, f.AliceID, f.EpisodeIDs[1]); pa.Int64 != base {
		t.Errorf("episode 1 progress_at %v, want %d", pa, base)
	}
	ep, err := s.GetItem(ctx, alice, f.EpisodeIDs[0])
	xMust(t, err)
	if !ep.UserData.Played {
		t.Error("episode 0 lost its later played state")
	}
	// Every leaf newer: nothing changes.
	_, changed, err = s.SetPlayedAt(ctx, alice, f.SeasonIDs[0], true, ptr(base-1))
	xMust(t, err)
	if changed {
		t.Error("an older container change changed a leaf")
	}
}
