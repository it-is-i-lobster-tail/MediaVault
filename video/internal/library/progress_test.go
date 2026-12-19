package library_test

import (
	"context"
	"errors"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

func sameIDs(t *testing.T, what string, got []library.ItemSummary, want ...string) {
	t.Helper()
	g := ids(got)
	if want == nil {
		want = []string{}
	}
	if len(g) != len(want) {
		t.Fatalf("%s = %v, want %v", what, g, want)
	}
	for i := range g {
		if g[i] != want[i] {
			t.Fatalf("%s = %v, want %v", what, g, want)
		}
	}
}

func TestSetProgressZones(t *testing.T) {
	ctx := context.Background()
	f := librarytest.Seed(t)
	s, alice := f.Store, f.Alice()
	const dur = 8_160_000 // The Matrix

	set := func(pos, d int64, count bool) library.ProgressResult {
		t.Helper()
		r, err := s.SetProgress(ctx, alice, f.MatrixID, pos, d, count)
		xMust(t, err)
		return r
	}
	ud := func() udRow { t.Helper(); return getUD(t, f.DB, f.AliceID, f.MatrixID) }

	// An accidental start creates no resume entry but records the play.
	r := set(10_000, dur, true)
	if r.Finished || r.Counted || r.UserData.PositionMs != 0 {
		t.Fatalf("accidental start: %+v", r)
	}
	if u := ud(); !u.Present || u.Pos != 0 || !u.Last.Valid || u.Played != 0 {
		t.Fatalf("accidental start row: %+v", u)
	}
	// Just under 5% of the duration (and over 30 s) is still the start zone.
	set(dur*5/100-1, dur, true)
	if u := ud(); u.Pos != 0 {
		t.Fatalf("below 5%%: position %d, want 0", u.Pos)
	}
	set(dur*5/100, dur, true)
	if u := ud(); u.Pos != dur*5/100 {
		t.Fatalf("at 5%%: position %d", u.Pos)
	}
	h, err := s.Home(ctx, alice)
	xMust(t, err)
	sameIDs(t, "continue watching", h.ContinueWatching, f.MatrixID)

	// Going back to the start of an item with a resume position keeps the
	// entry at the reported position.
	set(20_000, dur, true)
	if u := ud(); u.Pos != 20_000 {
		t.Fatalf("rewind: position %d, want 20000", u.Pos)
	}
	set(4_000_000, dur, true)
	if u := ud(); u.Pos != 4_000_000 || u.Played != 0 {
		t.Fatalf("middle: %+v", u)
	}

	// The last minute of a long item finishes it.
	r = set(dur-59_000, dur, true)
	if !r.Finished || !r.Counted || !r.UserData.Played || r.UserData.PlayCount != 1 || r.UserData.PositionMs != 0 {
		t.Fatalf("finish: %+v", r)
	}
	h, err = s.Home(ctx, alice)
	xMust(t, err)
	sameIDs(t, "continue watching after finishing", h.ContinueWatching)

	// Finishing again without countPlay (same play session) does not count.
	r = set(dur, dur, false)
	if !r.Finished || r.Counted || r.UserData.PlayCount != 1 {
		t.Fatalf("finish again uncounted: %+v", r)
	}
	// A new play session counts again.
	r = set(dur-1000, dur, true)
	if r.UserData.PlayCount != 2 {
		t.Fatalf("second play: count %d", r.UserData.PlayCount)
	}
	// Rewatching a played item stores the position but keeps it played (so
	// it stays out of continue watching).
	r = set(3_000_000, dur, true)
	if !r.UserData.Played || r.UserData.PositionMs != 3_000_000 || r.UserData.PlayCount != 2 {
		t.Fatalf("rewatch: %+v", r)
	}
	// A position past the end is clamped and finishes.
	r = set(dur*2, dur, true)
	if !r.Finished || r.UserData.PositionMs != 0 {
		t.Fatalf("past end: %+v", r)
	}
}

func TestSetProgressDurationRules(t *testing.T) {
	ctx := context.Background()
	f := librarytest.Seed(t)
	s, alice := f.Store, f.Alice()

	// 90% of a short item finishes it, even inside the first 30 s.
	r, err := s.SetProgress(ctx, alice, f.AlienID, 18_000, 20_000, true)
	xMust(t, err)
	if !r.Finished {
		t.Fatalf("90%% of a 20 s item: %+v", r)
	}
	// Within the last minute of a 10-minute-or-shorter item is not enough.
	r, err = s.SetProgress(ctx, alice, f.BladeRunnerID, 500_000, 600_000, true)
	xMust(t, err)
	if r.Finished || r.UserData.PositionMs != 500_000 {
		t.Fatalf("83%% of a 10 min item: %+v", r)
	}

	// Duration 0 falls back to the item's runtime.
	it, err := s.GetItem(ctx, alice, f.EpisodeIDs[0])
	xMust(t, err)
	if it.RuntimeMs == nil {
		t.Fatal("fixture episode has no runtime")
	}
	r, err = s.SetProgress(ctx, alice, f.EpisodeIDs[0], *it.RuntimeMs-1000, 0, true)
	xMust(t, err)
	if !r.Finished {
		t.Fatalf("runtime fallback: %+v", r)
	}

	// Favourite state is untouched.
	_, err = s.SetFavourite(ctx, alice, f.AlienID, true)
	xMust(t, err)
	r, err = s.SetProgress(ctx, alice, f.AlienID, 1_000_000, 7_000_000, true)
	xMust(t, err)
	if !r.UserData.Favourite {
		t.Fatal("progress cleared favourite")
	}
}

func TestSetProgressErrors(t *testing.T) {
	ctx := context.Background()
	f := librarytest.Seed(t)
	s := f.Store
	cases := []struct {
		name string
		a    access.Set
		item string
		pos  int64
		want error
	}{
		{"no user", access.System, f.MatrixID, 1, library.ErrInvalid},
		{"negative", f.Alice(), f.MatrixID, -1, library.ErrInvalid},
		{"container", f.Alice(), f.SeriesID, 1, library.ErrInvalid},
		{"invisible", f.Bob(), f.MatrixID, 1, library.ErrNotFound},
		{"invisible library", f.Alice(), f.VideoIDs[0], 1, library.ErrNotFound},
		{"unknown", f.Alice(), "nope", 1, library.ErrNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := s.SetProgress(ctx, c.a, c.item, c.pos, 0, true)
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
		})
	}
	if u := getUD(t, f.DB, f.BobID, f.MatrixID); u.Present {
		t.Fatal("a refused write left a row")
	}
}

// TestUserDataWritesForADeletedUser: a user deleted after the access
// check (a request already past authentication when its user is deleted)
// gets not found from every user-data write, never a raw foreign-key
// failure, and no row is left.
func TestUserDataWritesForADeletedUser(t *testing.T) {
	ctx := context.Background()
	f := librarytest.Seed(t)
	// An all-libraries user: the access snapshot still sees the item, so
	// the write itself meets the missing user.
	a := librarytest.All(f.DB, f.AliceID)
	if _, err := f.DB.Exec(`DELETE FROM users WHERE id = ?`, a.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Store.SetProgress(ctx, a, f.MatrixID, 60_000, 0, true); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("progress: %v, want not found", err)
	}
	if _, err := f.Store.SetPlayed(ctx, a, f.MatrixID, true); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("played: %v, want not found", err)
	}
	if _, err := f.Store.SetFavourite(ctx, a, f.MatrixID, true); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("favourite: %v, want not found", err)
	}
	if u := getUD(t, f.DB, a.UserID, f.MatrixID); u.Present {
		t.Fatal("a refused write left a row")
	}
}

// TestHomeFollowsProgress drives continue watching and next up through
// SetProgress the way playback does.
func TestHomeFollowsProgress(t *testing.T) {
	ctx := context.Background()
	f := librarytest.Seed(t)
	s, alice := f.Store, f.Alice()
	const dur = 2_700_000
	e := f.EpisodeIDs // S1E1 S1E2 S1E3 S2E1 S2E2
	prog := func(id string, pos int64) {
		t.Helper()
		_, err := s.SetProgress(ctx, alice, id, pos, dur, true)
		xMust(t, err)
	}
	home := func() library.Home {
		t.Helper()
		h, err := s.Home(ctx, alice)
		xMust(t, err)
		return h
	}

	// An accidental start is in neither row.
	prog(e[0], 5_000)
	h := home()
	sameIDs(t, "cw after accidental start", h.ContinueWatching)
	sameIDs(t, "next up after accidental start", h.NextUp)

	prog(e[0], 1_000_000)
	h = home()
	sameIDs(t, "cw in progress", h.ContinueWatching, e[0])
	sameIDs(t, "next up in progress", h.NextUp)

	prog(e[0], dur-30_000)
	h = home()
	sameIDs(t, "cw after finishing", h.ContinueWatching)
	sameIDs(t, "next up after finishing", h.NextUp, e[1])

	// Starting the next episode moves the series from next up to continue
	// watching.
	prog(e[1], 900_000)
	h = home()
	sameIDs(t, "cw next episode", h.ContinueWatching, e[1])
	sameIDs(t, "next up while next episode in progress", h.NextUp)

	prog(e[1], dur)
	prog(e[2], dur)
	h = home()
	sameIDs(t, "next up across seasons", h.NextUp, e[3])
	sameIDs(t, "cw empty", h.ContinueWatching)

	// An accidental start of the next-up episode leaves it next up.
	prog(e[3], 3_000)
	h = home()
	sameIDs(t, "next up after accidental start", h.NextUp, e[3])
	sameIDs(t, "cw after accidental start of next up", h.ContinueWatching)

	// Rewatching an earlier, played episode does not resurrect it in
	// continue watching, and next up continues after it with the first
	// unplayed episode.
	prog(e[0], 1_200_000)
	h = home()
	sameIDs(t, "cw rewatch", h.ContinueWatching)
	sameIDs(t, "next up after rewatch", h.NextUp, e[3])

	prog(e[3], dur)
	prog(e[4], dur)
	h = home()
	sameIDs(t, "next up when all watched", h.NextUp)
}
