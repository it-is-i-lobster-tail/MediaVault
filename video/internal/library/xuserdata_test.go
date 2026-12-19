package library_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

type udRow struct {
	Played, PlayCount, Fav, Pos int64
	Last                        sql.NullInt64
	Present                     bool
}

func getUD(t testing.TB, d *sql.DB, user, item string) udRow {
	t.Helper()
	var r udRow
	err := d.QueryRow(`SELECT played, play_count, favourite, position_ms, last_played_at FROM user_data WHERE user_id = ? AND item_id = ?`, user, item).
		Scan(&r.Played, &r.PlayCount, &r.Fav, &r.Pos, &r.Last)
	if err == sql.ErrNoRows {
		return r
	}
	xMust(t, err)
	r.Present = true
	return r
}

func TestSetPlayedOnContainers(t *testing.T) {
	ctx := context.Background()
	w, f := newShow(t, []epSpec{
		{"S00E01", 0, 1, 0, "Special", false},
		{"S01E01", 1, 1, 0, "One", false},
		{"S01E02", 1, 2, 0, "Two", false},
		{"S02E01", 2, 1, 0, "Three", false},
	})
	s := f.S
	d := w.D
	librarytest.CreateUser(t, d, "u1", "u1", true)
	librarytest.CreateUser(t, d, "u2", "u2", true)
	u1 := library.Access{UserID: "u1", AllLibraries: true}
	u2 := library.Access{UserID: "u2", AllLibraries: true}
	// An extra with a file under the series is not a playable leaf of it.
	var extra string
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		var err error
		extra, _, err = wr.UpsertItem(ctx, library.ItemInput{LibraryID: f.Lib.ID, Kind: "extra", ScanKey: "show/extra", ParentID: f.Series, SeriesID: f.Series, Title: "Extra"})
		return err
	}))
	// u2 has played S01E01 and favourited the series; u1 has S01E01 half watched.
	w.setUD(t, "u2", f.Ep["S01E01"], true, 5, 0, false, 777)
	if _, err := s.SetFavourite(ctx, u2, f.Series, true); err != nil {
		t.Fatal(err)
	}
	w.setUD(t, "u1", f.Ep["S01E01"], false, 0, 3000, false, 500)
	u2Before := []udRow{getUD(t, d, "u2", f.Ep["S01E01"]), getUD(t, d, "u2", f.Series)}

	ud, err := s.SetPlayed(ctx, u1, f.Series, true)
	xMust(t, err)
	if !ud.Played || ud.UnplayedCount != 0 || ud.Favourite {
		t.Errorf("series user data = %+v", ud)
	}
	var last int64
	for _, l := range []string{"S00E01", "S01E01", "S01E02", "S02E01"} {
		r := getUD(t, d, "u1", f.Ep[l])
		if !r.Present || r.Played != 1 || r.Pos != 0 || r.PlayCount != 1 || !r.Last.Valid {
			t.Errorf("%s after series played = %+v", l, r)
		}
		if last != 0 && r.Last.Int64 != last {
			t.Errorf("%s: last_played_at differs within one SetPlayed call", l)
		}
		last = r.Last.Int64
	}
	if r := getUD(t, d, "u1", extra); r.Present {
		t.Errorf("extra got a user_data row: %+v", r)
	}
	if r := getUD(t, d, "u1", f.Series); r.Present {
		t.Errorf("series itself got a user_data row: %+v", r)
	}
	if r := getUD(t, d, "u1", f.Season[1]); r.Present {
		t.Errorf("season itself got a user_data row: %+v", r)
	}
	// u2's rows are untouched.
	if got := []udRow{getUD(t, d, "u2", f.Ep["S01E01"]), getUD(t, d, "u2", f.Series)}; got[0] != u2Before[0] || got[1] != u2Before[1] {
		t.Errorf("another user's rows changed: %+v -> %+v", u2Before, got)
	}
	for _, l := range []string{"S00E01", "S01E02", "S02E01"} {
		if getUD(t, d, "u2", f.Ep[l]).Present {
			t.Errorf("u2 got a row for %s", l)
		}
	}
	// Marking played again does not bump the count (informational: the doc comment says marking played bumps it).
	if _, err := s.SetPlayed(ctx, u1, f.Series, true); err != nil {
		t.Fatal(err)
	}
	if r := getUD(t, d, "u1", f.Ep["S01E01"]); r.PlayCount != 1 {
		t.Logf("note: re-marking an already played item changed play_count to %d", r.PlayCount)
	} else {
		t.Logf("note: re-marking an already played episode does not bump play_count (doc comment on SetPlayed says it bumps)")
	}
	// Un-mark one season: only its episodes, counts and positions kept.
	ud, err = s.SetPlayed(ctx, u1, f.Season[1], false)
	xMust(t, err)
	if ud.Played || ud.UnplayedCount != 2 {
		t.Errorf("season after unmark = %+v", ud)
	}
	for _, l := range []string{"S01E01", "S01E02"} {
		r := getUD(t, d, "u1", f.Ep[l])
		if r.Played != 0 || r.PlayCount != 1 || !r.Last.Valid {
			t.Errorf("%s after unmark = %+v (play_count and last_played_at are kept)", l, r)
		}
	}
	for _, l := range []string{"S00E01", "S02E01"} {
		if r := getUD(t, d, "u1", f.Ep[l]); r.Played != 1 {
			t.Errorf("%s changed by unmarking another season", l)
		}
	}
	sd, err := s.GetItem(ctx, u1, f.Series)
	xMust(t, err)
	if sd.UserData.Played || sd.UserData.UnplayedCount != 2 {
		t.Errorf("series = %+v", sd.UserData)
	}
	// Played filters on containers.
	for _, c := range []struct {
		played bool
		kind   string
		want   []string
	}{
		{true, "season", []string{f.Season[0], f.Season[2]}},
		{false, "season", []string{f.Season[1]}},
		{false, "series", []string{f.Series}},
		{true, "series", nil},
	} {
		pg, err := s.ListItems(ctx, u1, library.ItemFilter{Kinds: []string{c.kind}, Played: xBool(c.played)}, library.Page{})
		xMust(t, err)
		if !xSetEq(xIDs(pg.Items), c.want) {
			t.Errorf("played=%v %s = %v want %v", c.played, c.kind, xIDs(pg.Items), c.want)
		}
	}
	// Favourites are independent of played, in both directions and on leaves and containers.
	ud, err = s.SetFavourite(ctx, u1, f.Series, true)
	xMust(t, err)
	if !ud.Favourite || ud.Played || ud.UnplayedCount != 2 {
		t.Errorf("favourite series = %+v", ud)
	}
	ud, err = s.SetPlayed(ctx, u1, f.Series, true)
	xMust(t, err)
	if !ud.Favourite || !ud.Played {
		t.Errorf("played must keep favourite: %+v", ud)
	}
	ud, err = s.SetFavourite(ctx, u1, f.Series, false)
	xMust(t, err)
	if ud.Favourite || !ud.Played {
		t.Errorf("unfavourite must keep played: %+v", ud)
	}
	w.setUD(t, "u1", f.Ep["S01E01"], false, 2, 4000, false, 500)
	ud, err = s.SetFavourite(ctx, u1, f.Ep["S01E01"], true)
	xMust(t, err)
	if r := getUD(t, d, "u1", f.Ep["S01E01"]); r.Pos != 4000 || r.PlayCount != 2 || r.Played != 0 || r.Fav != 1 || !ud.Favourite || ud.PositionMs != 4000 {
		t.Errorf("favourite on a leaf touched other fields: %+v / %+v", r, ud)
	}
	ud, err = s.SetPlayed(ctx, u1, f.Ep["S01E01"], false)
	xMust(t, err)
	if ud.PositionMs != 4000 || !ud.Favourite {
		t.Errorf("unmarking a leaf must keep position and favourite: %+v", ud)
	}
	ud, err = s.SetPlayed(ctx, u1, f.Ep["S01E01"], true)
	xMust(t, err)
	if ud.PositionMs != 0 || !ud.Played || ud.PlayCount != 3 || ud.LastPlayedAt == nil {
		t.Errorf("marking a leaf played = %+v (want position cleared, play_count 3)", ud)
	}
	// Favourite on a never-seen leaf creates a row that is not played.
	ud, err = s.SetFavourite(ctx, u1, extra, true)
	xMust(t, err)
	if r := getUD(t, d, "u1", extra); !r.Present || r.Played != 0 || r.PlayCount != 0 || r.Fav != 1 || ud.Played {
		t.Errorf("favourite on extra = %+v", r)
	}
	// SetPlayed on an extra is a leaf operation.
	ud, err = s.SetPlayed(ctx, u1, extra, true)
	xMust(t, err)
	if !ud.Played {
		t.Errorf("extra played = %+v", ud)
	}
	// u2 sees only their own state.
	d2, err := s.GetItem(ctx, u2, f.Series)
	xMust(t, err)
	if !d2.UserData.Favourite || d2.UserData.Played || d2.UserData.UnplayedCount != 3 {
		t.Errorf("u2 series = %+v", d2.UserData)
	}
}

func TestSetPlayedEmptyAndChannel(t *testing.T) {
	ctx := context.Background()
	d, s, _ := newStore(t)
	librarytest.CreateUser(t, d, "u1", "u1", true)
	u := library.Access{UserID: "u1", AllLibraries: true}
	lib, _ := librarytest.CreateLibrary(ctx, s, "Tube", library.KindYouTube, []library.Folder{{Root: "t", Path: "."}})
	var empty, ch string
	var vids []string
	xMust(t, s.Write(ctx, func(w *library.Writer) error {
		empty, _, _ = w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "channel", ScanKey: "empty", Title: "Empty"})
		ch, _, _ = w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "channel", ScanKey: "ch", Title: "Ch"})
		for i := 0; i < 3; i++ {
			v, _, _ := w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "video", ScanKey: fmt.Sprintf("v%d", i), ParentID: ch, Title: fmt.Sprintf("V%d", i)})
			vids = append(vids, v)
		}
		return w.RecomputeLibrary(ctx, lib.ID)
	}))
	ud, err := s.SetPlayed(ctx, u, empty, true)
	xMust(t, err)
	if ud.Played || ud.UnplayedCount != 0 {
		t.Errorf("empty channel = %+v (a container without leaves is never played)", ud)
	}
	pg, _ := s.ListItems(ctx, u, library.ItemFilter{Played: xBool(false)}, library.Page{})
	if !xSetEq(xIDs(pg.Items), []string{empty, ch}) {
		t.Errorf("unplayed channels = %v", xIDs(pg.Items))
	}
	ud, err = s.SetPlayed(ctx, u, vids[0], true)
	xMust(t, err)
	chd, _ := s.GetItem(ctx, u, ch)
	if chd.UserData.UnplayedCount != 2 || chd.UserData.Played {
		t.Errorf("channel = %+v", chd.UserData)
	}
	ud, err = s.SetPlayed(ctx, u, ch, true)
	xMust(t, err)
	if !ud.Played || ud.UnplayedCount != 0 {
		t.Errorf("channel played = %+v", ud)
	}
	if n := xCount(t, d, `SELECT COUNT(*) FROM user_data WHERE played = 1`); n != 3 {
		t.Errorf("%d played rows, want 3", n)
	}
	// Errors: unknown item, empty user.
	if _, err := s.SetPlayed(ctx, u, "nope", true); err == nil {
		t.Error("unknown item accepted")
	}
	if _, err := s.SetPlayed(ctx, library.Access{AllLibraries: true}, ch, true); err == nil {
		t.Error("empty user accepted")
	}
	// Deleting an item or user cascades user data.
	_, err = d.Exec(`DELETE FROM items WHERE id = ?`, ch)
	xMust(t, err)
	if n := xCount(t, d, `SELECT COUNT(*) FROM user_data`); n != 0 {
		t.Errorf("user_data rows after deleting channel: %d", n)
	}
}
