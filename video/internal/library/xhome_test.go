package library_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

func homeSeries(t testing.TB, w *world, lib library.Library, key string, specs []epSpec) (string, map[string]string) {
	t.Helper()
	ctx := context.Background()
	eps := map[string]string{}
	var series string
	xMust(t, w.S.Write(ctx, func(wr *library.Writer) error {
		var err error
		series, _, err = wr.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "series", ScanKey: key, Title: "Series " + key})
		if err != nil {
			return err
		}
		seasons := map[int]string{}
		for _, e := range specs {
			if _, ok := seasons[e.Season]; !ok {
				seasons[e.Season], _, err = wr.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "season", ScanKey: fmt.Sprintf("%s/s%d", key, e.Season), ParentID: series, SeriesID: series, Title: fmt.Sprintf("Season %d", e.Season), IndexNumber: xInt(e.Season)})
				if err != nil {
					return err
				}
			}
			id, _, err := wr.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "episode", ScanKey: fmt.Sprintf("%s/%s", key, e.Label), ParentID: seasons[e.Season], SeriesID: series,
				Title: key + " " + e.Label, SeasonNumber: xInt(e.Season), IndexNumber: xInt(e.Index)})
			if err != nil {
				return err
			}
			eps[e.Label] = id
		}
		return wr.RecomputeLibrary(ctx, lib.ID)
	}))
	return series, eps
}

func ep(label string) epSpec {
	var s, e int
	fmt.Sscanf(label, "S%dE%d", &s, &e)
	return epSpec{Label: label, Season: s, Index: e}
}

func TestHomeNextUpRules(t *testing.T) {
	ctx := context.Background()
	d, s, clock := newStore(t)
	w := &world{D: d, S: s, Clock: clock}
	librarytest.CreateUser(t, d, "u1", "u1", true)
	librarytest.CreateUser(t, d, "u2", "u2", true)
	librarytest.CreateUser(t, d, "lim", "lim", false)
	lib, err := librarytest.CreateLibrary(ctx, s, "TV", library.KindShows, []library.Folder{{Root: "t", Path: "a"}})
	xMust(t, err)
	hidden, err := librarytest.CreateLibrary(ctx, s, "Hidden", library.KindShows, []library.Folder{{Root: "t", Path: "b"}})
	xMust(t, err)
	librarytest.Grant(t, d, "lim", lib.ID)
	mk := func(key string, labels ...string) (string, map[string]string) {
		var specs []epSpec
		for _, l := range labels {
			specs = append(specs, ep(l))
		}
		return homeSeries(t, w, lib, key, specs)
	}
	sA, A := mk("A", "S01E01", "S01E02", "S01E03")
	_, B := mk("B", "S01E01", "S01E02")
	_, C := mk("C", "S01E01", "S01E02", "S01E03")
	_, D1 := mk("D1", "S00E01", "S01E01")
	_, D2 := mk("D2", "S00E01", "S01E01", "S01E02")
	_, E := mk("E", "S01E01", "S01E02", "S02E01")
	_, F := mk("F", "S01E01", "S01E02", "S01E03")
	_, G := mk("G", "S00E01", "S00E02")
	_, H := homeSeries(t, w, hidden, "H", []epSpec{ep("S01E01"), ep("S01E02")})
	_, N := mk("N", "S01E01", "S01E02") // never watched
	_ = N
	played := func(user, id string, at int64) { w.setUD(t, user, id, true, 1, 0, false, at) }
	played("u1", A["S01E01"], 100)
	played("u1", B["S01E01"], 200)
	played("u1", B["S01E02"], 201)
	played("u1", C["S01E01"], 300)
	w.setUD(t, "u1", C["S01E02"], false, 0, 9000, false, 301) // in progress
	played("u1", D1["S00E01"], 400)
	played("u1", D2["S01E01"], 410)
	played("u1", E["S01E01"], 500)
	played("u1", E["S01E02"], 501)
	played("u1", F["S01E03"], 600)
	played("u1", G["S00E01"], 650)
	played("u1", H["S01E01"], 700)
	// u2 watched a different episode of A, later.
	played("u2", A["S01E02"], 900)
	// lim has the same data as u1 on the hidden series? No access: rows exist anyway.
	played("lim", H["S01E01"], 5)
	played("lim", A["S01E01"], 1000)

	ids := func(h library.Home) []string { return xIDs(h.NextUp) }
	h, err := s.Home(ctx, library.Access{UserID: "u1", AllLibraries: true})
	xMust(t, err)
	// Most recently watched first: H(700) is hidden? u1 has all libraries so H shows: H.E02 next.
	want := []string{H["S01E02"], E["S02E01"], D2["S01E02"], D1["S01E01"], A["S01E02"]}
	if !xEq(ids(h), want) {
		t.Errorf("u1 next up:\n got  %v\n want %v", label(ids(h)), label(want))
	}
	// Specials-only series (G): the next episode is a special, which is excluded.
	// The latest watched special in D1 leads to the first regular episode (informational).
	h, err = s.Home(ctx, library.Access{UserID: "u2", AllLibraries: true})
	xMust(t, err)
	if !xEq(ids(h), []string{A["S01E03"]}) {
		t.Errorf("u2 next up = %v", label(ids(h)))
	}
	// A user without access to the hidden library never gets its episodes.
	h, err = s.Home(ctx, library.Access{UserID: "lim"})
	xMust(t, err)
	if !xEq(ids(h), []string{A["S01E02"]}) {
		t.Errorf("limited next up = %v", label(ids(h)))
	}
	_ = F
	_ = sA
	// An episode in progress anywhere in the series hides the series; finishing it brings it back.
	w.setUD(t, "u1", C["S01E02"], true, 1, 0, false, 302)
	h, _ = s.Home(ctx, library.Access{UserID: "u1", AllLibraries: true})
	found := false
	for _, id := range ids(h) {
		found = found || id == C["S01E03"]
	}
	if !found {
		t.Errorf("C.S01E03 should be next up after finishing S01E02: %v", label(ids(h)))
	}
	// A new episode appearing after a fully watched series makes it next up again.
	var season, series string
	xMust(t, d.QueryRow(`SELECT id FROM items WHERE kind='season' AND scan_key = 'B/s1'`).Scan(&season))
	xMust(t, d.QueryRow(`SELECT id FROM items WHERE kind='series' AND scan_key = 'B'`).Scan(&series))
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		id, _, err := wr.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "episode", ScanKey: "B/S01E03", ParentID: season, SeriesID: series, Title: "B new", SeasonNumber: xInt(1), IndexNumber: xInt(3)})
		B["S01E03"] = id
		return err
	}))
	h, _ = s.Home(ctx, library.Access{UserID: "u1", AllLibraries: true})
	found = false
	for _, id := range ids(h) {
		found = found || id == B["S01E03"]
	}
	if !found {
		t.Errorf("new episode after a finished series not offered: %v", label(ids(h)))
	}
	// SetPlayed on the whole series: last_played_at ties, the last episode counts as latest, nothing is next.
	_, err = s.SetPlayed(ctx, library.Access{UserID: "u2", AllLibraries: true}, sA, true)
	xMust(t, err)
	h, _ = s.Home(ctx, library.Access{UserID: "u2", AllLibraries: true})
	if len(h.NextUp) != 0 {
		t.Errorf("series fully played via SetPlayed still next up: %v", label(ids(h)))
	}
	// Unplaying the last episode makes it next up again.
	_, err = s.SetPlayed(ctx, library.Access{UserID: "u2", AllLibraries: true}, A["S01E03"], false)
	xMust(t, err)
	h, _ = s.Home(ctx, library.Access{UserID: "u2", AllLibraries: true})
	t.Logf("after un-playing the last episode of a fully played series, next up = %v (empty: the 'latest played' is now E02, so E03 is next)", label(ids(h)))
	if !xEq(ids(h), []string{A["S01E03"]}) {
		t.Errorf("want E03 next: %v", label(ids(h)))
	}
	_ = G
}

func label(ids []string) []string {
	out := []string{}
	for _, id := range ids {
		if len(id) > 8 {
			id = id[:8]
		}
		out = append(out, id)
	}
	return out
}

func TestHomeContinueWatchingAndFavourites(t *testing.T) {
	ctx := context.Background()
	d, s, _ := newStore(t)
	w := &world{D: d, S: s}
	for _, u := range []string{"u1", "u2"} {
		librarytest.CreateUser(t, d, u, u, true)
	}
	lib, _ := librarytest.CreateLibrary(ctx, s, "Films", library.KindMovies, []library.Folder{{Root: "f", Path: "."}})
	var movies []string
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		for i := 0; i < 30; i++ {
			id, _, err := wr.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: fmt.Sprintf("m%02d", i), Title: fmt.Sprintf("M%02d", i)})
			if err != nil {
				return err
			}
			movies = append(movies, id)
		}
		return nil
	}))
	u := library.Access{UserID: "u1", AllLibraries: true}
	// 0..24 in progress with last_played_at = i (so 24 is the newest); 25: played with a position; 26: position 0; 27: other user's; 28: in progress, no last_played_at (falls back to updated_at).
	for i := 0; i < 25; i++ {
		w.setUD(t, "u1", movies[i], false, 0, 1000, false, int64(1000+i))
	}
	w.setUD(t, "u1", movies[25], true, 1, 500, false, 5000)
	w.setUD(t, "u1", movies[26], false, 0, 0, false, 5001)
	w.setUD(t, "u2", movies[27], false, 0, 500, false, 5002)
	if _, err := d.Exec(`INSERT INTO user_data (user_id, item_id, played, play_count, favourite, position_ms, last_played_at, updated_at) VALUES ('u1', ?, 0, 0, 0, 10, NULL, 2000)`, movies[28]); err != nil {
		t.Fatal(err)
	}
	h, err := s.Home(ctx, u)
	xMust(t, err)
	var want []string
	want = append(want, movies[28]) // updated_at 2000 beats 1024
	for i := 24; i >= 6; i-- {
		want = append(want, movies[i])
	}
	if !xEq(xIDs(h.ContinueWatching), want) || len(want) != 20 {
		t.Errorf("continue watching:\n got  %v\n want %v", label(xIDs(h.ContinueWatching)), label(want))
	}
	// Ties on time break by id.
	w.setUD(t, "u1", movies[0], false, 0, 1000, false, 1024)
	w.setUD(t, "u1", movies[1], false, 0, 1000, false, 1024)
	h, _ = s.Home(ctx, u)
	var tied []string
	for _, it := range h.ContinueWatching {
		if it.ID == movies[0] || it.ID == movies[1] || it.ID == movies[24] {
			tied = append(tied, it.ID)
		}
	}
	if len(tied) != 3 || !(tied[0] < tied[1] && tied[1] < tied[2]) {
		t.Errorf("ties not ordered by id: %v", tied)
	}
	// Favourites: most recently favourited first; independent of played; removed when unfavourited.
	for _, i := range []int{3, 1, 2} {
		if _, err := s.SetFavourite(ctx, u, movies[i], true); err != nil {
			t.Fatal(err)
		}
	}
	h, _ = s.Home(ctx, u)
	if !xEq(xIDs(h.Favourites), []string{movies[2], movies[1], movies[3]}) {
		t.Errorf("favourites = %v", label(xIDs(h.Favourites)))
	}
	if _, err := s.SetFavourite(ctx, u, movies[1], false); err != nil {
		t.Fatal(err)
	}
	_, _ = s.SetPlayed(ctx, u, movies[3], true)
	h, _ = s.Home(ctx, u)
	if !xSetEq(xIDs(h.Favourites), []string{movies[2], movies[3]}) {
		t.Errorf("favourites after changes = %v", label(xIDs(h.Favourites)))
	}
	if !xEq(xIDs(h.Favourites), []string{movies[2], movies[3]}) {
		t.Errorf("playing a favourite reordered the favourites row: %v", label(xIDs(h.Favourites)))
	}
	// The favourite row of one user is not the other's.
	h2, _ := s.Home(ctx, library.Access{UserID: "u2", AllLibraries: true})
	if len(h2.Favourites) != 0 || len(h2.ContinueWatching) != 1 {
		t.Errorf("u2 home = %d favourites, %d continue", len(h2.Favourites), len(h2.ContinueWatching))
	}
	// 25 favourites: capped at 20.
	for i := 0; i < 25; i++ {
		_, _ = s.SetFavourite(ctx, u, movies[i], true)
	}
	h, _ = s.Home(ctx, u)
	if len(h.Favourites) != 20 {
		t.Errorf("favourites = %d, want 20", len(h.Favourites))
	}
	// Played movies are marked, in-progress ones carry their position.
	if len(h.ContinueWatching) == 0 || h.ContinueWatching[0].UserData.PositionMs == 0 {
		t.Errorf("continue watching items carry no position: %+v", h.ContinueWatching[:1])
	}
}

func TestHomeLatest(t *testing.T) {
	ctx := context.Background()
	d, s, _ := newStore(t)
	w := &world{D: d, S: s}
	librarytest.CreateUser(t, d, "u1", "u1", true)
	films, _ := librarytest.CreateLibrary(ctx, s, "Films", library.KindMovies, []library.Folder{{Root: "f", Path: "."}})
	shows, _ := librarytest.CreateLibrary(ctx, s, "Aaa Shows", library.KindShows, []library.Folder{{Root: "s", Path: "."}})
	tube, _ := librarytest.CreateLibrary(ctx, s, "Tube", library.KindYouTube, []library.Folder{{Root: "y", Path: "."}})
	_, _ = librarytest.CreateLibrary(ctx, s, "Empty", library.KindMovies, []library.Folder{{Root: "e", Path: "."}})
	var movies []string
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		for i := 0; i < 20; i++ {
			id, _, _ := wr.UpsertItem(ctx, library.ItemInput{LibraryID: films.ID, Kind: "movie", ScanKey: fmt.Sprintf("m%02d", i), Title: fmt.Sprintf("M%02d", i)})
			movies = append(movies, id)
		}
		// An extra and its movie parent: extras never show.
		_, _, _ = wr.UpsertItem(ctx, library.ItemInput{LibraryID: films.ID, Kind: "extra", ScanKey: "x", ParentID: movies[0], Title: "X"})
		return nil
	}))
	sOld, eOld := homeSeries(t, w, shows, "old", []epSpec{ep("S01E01")})
	sNew, eNew := homeSeries(t, w, shows, "new", []epSpec{ep("S01E01"), ep("S01E02")})
	sNone, _ := homeSeries(t, w, shows, "none", nil)
	var ch, v1 string
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		ch, _, _ = wr.UpsertItem(ctx, library.ItemInput{LibraryID: tube.ID, Kind: "channel", ScanKey: "c", Title: "C"})
		v1, _, _ = wr.UpsertItem(ctx, library.ItemInput{LibraryID: tube.ID, Kind: "video", ScanKey: "v", ParentID: ch, Title: "V"})
		return nil
	}))
	set := func(id string, at int64) {
		if _, err := d.Exec(`UPDATE items SET added_at = ? WHERE id = ?`, at, id); err != nil {
			t.Fatal(err)
		}
	}
	for i, m := range movies {
		set(m, int64(1000+i))
	}
	set(eOld["S01E01"], 5000)
	set(eNew["S01E01"], 4000)
	set(eNew["S01E02"], 9000) // a late episode lifts its series
	set(v1, 100)
	h, err := s.Home(ctx, library.Access{UserID: "u1", AllLibraries: true})
	xMust(t, err)
	if len(h.Latest) != 3 || h.Latest[0].LibraryName != "Aaa Shows" || h.Latest[1].LibraryName != "Films" || h.Latest[2].LibraryName != "Tube" {
		t.Fatalf("sections = %+v", h.Latest)
	}
	if !xEq(xIDs(h.Latest[0].Items), []string{sNew, sOld}) {
		t.Errorf("shows latest = %v (series with no episodes %s must be absent)", label(xIDs(h.Latest[0].Items)), sNone[:6])
	}
	var wantFilms []string
	for i := 19; i >= 4; i-- {
		wantFilms = append(wantFilms, movies[i])
	}
	if !xEq(xIDs(h.Latest[1].Items), wantFilms) || len(wantFilms) != 16 {
		t.Errorf("films latest = %v want %v", label(xIDs(h.Latest[1].Items)), label(wantFilms))
	}
	if !xEq(xIDs(h.Latest[2].Items), []string{v1}) {
		t.Errorf("tube latest = %v (videos, not channels)", label(xIDs(h.Latest[2].Items)))
	}
	// Restricted: only granted libraries, in name order.
	librarytest.CreateUser(t, d, "lim", "lim", false)
	librarytest.Grant(t, d, "lim", tube.ID)
	librarytest.Grant(t, d, "lim", films.ID)
	h, _ = s.Home(ctx, library.Access{UserID: "lim"})
	if len(h.Latest) != 2 || h.Latest[0].LibraryID != films.ID || h.Latest[1].LibraryID != tube.ID {
		t.Errorf("limited sections = %+v", h.Latest)
	}
	// System access has sections but no personal rows.
	h, _ = s.Home(ctx, library.SystemAccess)
	if len(h.Latest) != 3 || len(h.ContinueWatching)+len(h.NextUp)+len(h.Favourites) != 0 {
		t.Errorf("system home = %+v", h)
	}
}
