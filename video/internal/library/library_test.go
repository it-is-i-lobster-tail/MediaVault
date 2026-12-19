package library_test

import (
	"context"
	"errors"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

func ids(items []library.ItemSummary) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.ID
	}
	return out
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestSortTitle(t *testing.T) {
	for in, want := range map[string]string{
		"The Matrix": "matrix", "A Quiet Place": "quiet place", "An Education": "education",
		"Alien": "alien", "...And Justice for All": "and justice for all", "The": "the", "'Salem's Lot'": "salem's lot",
	} {
		if got := library.SortTitle(in); got != want {
			t.Errorf("SortTitle(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestListItemsFiltersAndPaging(t *testing.T) {
	ctx := context.Background()
	f := librarytest.Seed(t)
	s := f.Store

	// Top level of Films by title, two per page: Alien, Blade Runner | The Matrix.
	p1, err := s.ListItems(ctx, f.Alice(), library.ItemFilter{LibraryID: f.Films.ID}, library.Page{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !equal(ids(p1.Items), []string{f.AlienID, f.BladeRunnerID}) || p1.NextCursor == "" {
		t.Fatalf("page 1 = %v cursor %q", ids(p1.Items), p1.NextCursor)
	}
	p2, err := s.ListItems(ctx, f.Alice(), library.ItemFilter{LibraryID: f.Films.ID}, library.Page{Limit: 2, Cursor: p1.NextCursor})
	if err != nil {
		t.Fatal(err)
	}
	if !equal(ids(p2.Items), []string{f.MatrixID}) || p2.NextCursor != "" {
		t.Fatalf("page 2 = %v cursor %q", ids(p2.Items), p2.NextCursor)
	}
	m := p2.Items[0]
	if m.Artwork.Poster == nil || m.Artwork.Poster.ID != f.MatrixPosterID || m.RuntimeMs == nil || *m.RuntimeMs != 8_160_000 {
		t.Errorf("matrix summary = %+v", m)
	}

	// A cursor made for one sort is refused for another.
	if _, err := s.ListItems(ctx, f.Alice(), library.ItemFilter{LibraryID: f.Films.ID, Sort: library.SortByYear}, library.Page{Cursor: p1.NextCursor}); !errors.Is(err, library.ErrInvalid) {
		t.Errorf("mismatched cursor err = %v", err)
	}

	// Year descending across a page boundary.
	var got []string
	cursor := ""
	for {
		pg, err := s.ListItems(ctx, f.Alice(), library.ItemFilter{LibraryID: f.Films.ID, Sort: library.SortByYear, Desc: true}, library.Page{Limit: 1, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, ids(pg.Items)...)
		if cursor = pg.NextCursor; cursor == "" {
			break
		}
	}
	if !equal(got, []string{f.MatrixID, f.BladeRunnerID, f.AlienID}) {
		t.Errorf("year desc = %v", got)
	}

	// Added descending uses an integer key.
	pg, err := s.ListItems(ctx, f.Alice(), library.ItemFilter{LibraryID: f.Films.ID, Sort: library.SortByAdded, Desc: true}, library.Page{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	pg2, err := s.ListItems(ctx, f.Alice(), library.ItemFilter{LibraryID: f.Films.ID, Sort: library.SortByAdded, Desc: true}, library.Page{Limit: 2, Cursor: pg.NextCursor})
	if err != nil {
		t.Fatal(err)
	}
	if !equal(append(ids(pg.Items), ids(pg2.Items)...), []string{f.BladeRunnerID, f.AlienID, f.MatrixID}) {
		t.Errorf("added desc = %v %v", ids(pg.Items), ids(pg2.Items))
	}

	// Filters.
	detail, err := s.GetItem(ctx, f.Alice(), f.MatrixID)
	if err != nil {
		t.Fatal(err)
	}
	var scifi string
	for _, g := range detail.Genres {
		if g.Name == "Science Fiction" {
			scifi = g.ID
		}
	}
	for name, tc := range map[string]struct {
		f    library.ItemFilter
		want []string
	}{
		"genre":      {library.ItemFilter{GenreID: scifi}, []string{f.AlienID, f.BladeRunnerID, f.MatrixID}},
		"person":     {library.ItemFilter{PersonID: f.KeanuID}, []string{f.MatrixID}},
		"year range": {library.ItemFilter{YearFrom: ptr(1980), YearTo: ptr(2000)}, []string{f.BladeRunnerID, f.MatrixID}},
		"year":       {library.ItemFilter{Year: ptr(1979)}, []string{f.AlienID}},
		"kinds":      {library.ItemFilter{Kinds: []string{"season"}}, f.SeasonIDs},
		"parent":     {library.ItemFilter{ParentID: f.SeasonIDs[1]}, f.EpisodeIDs[3:]},
		"top level":  {library.ItemFilter{LibraryID: f.TV.ID}, []string{f.SeriesID}},
	} {
		pg, err := s.ListItems(ctx, f.Alice(), tc.f, library.Page{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !equal(ids(pg.Items), tc.want) {
			t.Errorf("%s = %v, want %v", name, ids(pg.Items), tc.want)
		}
	}
	if _, err := s.ListItems(ctx, f.Alice(), library.ItemFilter{Kinds: []string{"bogus"}}, library.Page{}); !errors.Is(err, library.ErrInvalid) {
		t.Errorf("bad kind err = %v", err)
	}
}

func ptr[T any](v T) *T { return &v }

func TestAccessFiltering(t *testing.T) {
	ctx := context.Background()
	f := librarytest.Seed(t)
	s := f.Store

	libs, err := s.ListLibraries(ctx, f.Bob())
	if err != nil || len(libs) != 0 {
		t.Fatalf("bob libraries = %v, %v", libs, err)
	}
	libs, err = s.ListLibraries(ctx, f.Alice())
	if err != nil || len(libs) != 2 {
		t.Fatalf("alice libraries = %d, %v", len(libs), err)
	}
	if _, err := s.GetLibrary(ctx, f.Alice(), f.Tube.ID); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("alice tube library err = %v", err)
	}
	if _, err := s.GetItem(ctx, f.Bob(), f.MatrixID); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("bob get item err = %v", err)
	}
	if _, err := s.GetItem(ctx, f.Alice(), f.ChannelID); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("alice get channel err = %v", err)
	}
	if _, err := s.ListChildren(ctx, f.Alice(), f.ChannelID, library.Page{}); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("alice channel children err = %v", err)
	}
	pg, err := s.ListItems(ctx, f.Bob(), library.ItemFilter{}, library.Page{})
	if err != nil || len(pg.Items) != 0 {
		t.Errorf("bob items = %v, %v", ids(pg.Items), err)
	}
	if _, err := s.GetMediaFile(ctx, f.Bob(), f.MatrixFileIDs[0]); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("bob media file err = %v", err)
	}
	if _, err := s.GetArtwork(ctx, f.Bob(), f.MatrixPosterID); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("bob poster err = %v", err)
	}
	// A person's photo is visible only with one of their credits.
	if _, err := s.GetArtwork(ctx, f.Bob(), f.KeanuPhotoID); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("bob person photo err = %v", err)
	}
	if res, err := s.Search(ctx, f.Bob(), "matrix", "", 10); err != nil || len(res.Items) != 0 || len(res.People) != 0 {
		t.Errorf("bob search = %+v, %v", res, err)
	}
	if _, err := s.SetPlayed(ctx, f.Bob(), f.MatrixID, true); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("bob set played err = %v", err)
	}
	full, err := s.ListItems(ctx, f.Admin(), library.ItemFilter{}, library.Page{})
	if err != nil || len(full.Items) != 5 {
		t.Errorf("admin top level = %d, %v", len(full.Items), err)
	}
}

func TestDetail(t *testing.T) {
	ctx := context.Background()
	f := librarytest.Seed(t)
	d, err := f.Store.GetItem(ctx, f.Alice(), f.MatrixID)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Versions) != 2 || d.Versions[0].Name != "" || d.Versions[1].Name != "4K" || len(d.Versions[0].Parts[0].Subtitles) != 1 {
		t.Errorf("versions = %+v", d.Versions)
	}
	if string(d.Versions[0].Parts[0].Probe) == "" || d.ExternalIDs["imdb"] != "tt0133093" || d.Tagline != "Free your mind" {
		t.Errorf("detail = %+v", d)
	}
	if len(d.People) != 3 || d.People[0].Role != "director" || d.People[1].Name != "Keanu Reeves" || d.People[1].Photo == nil {
		t.Errorf("people = %+v", d.People)
	}
	ep, err := f.Store.GetItem(ctx, f.Alice(), f.EpisodeIDs[2])
	if err != nil {
		t.Fatal(err)
	}
	if ep.PreviousID != f.EpisodeIDs[1] || ep.NextID != f.EpisodeIDs[3] || ep.Series == nil || ep.Season == nil || ep.Season.ID != f.SeasonIDs[0] {
		t.Errorf("episode = prev %q next %q series %+v season %+v", ep.PreviousID, ep.NextID, ep.Series, ep.Season)
	}
	series, err := f.Store.GetItem(ctx, f.Alice(), f.SeriesID)
	if err != nil {
		t.Fatal(err)
	}
	if !equal(ids(series.Seasons), f.SeasonIDs) || series.ChildCount != 5 {
		t.Errorf("series seasons = %v count %d", ids(series.Seasons), series.ChildCount)
	}
	eps, err := f.Store.ListEpisodes(ctx, f.Alice(), f.SeriesID, nil, library.Page{Limit: 4})
	if err != nil || !equal(ids(eps.Items), f.EpisodeIDs[:4]) || eps.NextCursor == "" {
		t.Fatalf("episodes = %v, %v", ids(eps.Items), err)
	}
	eps, err = f.Store.ListEpisodes(ctx, f.Alice(), f.SeriesID, nil, library.Page{Limit: 4, Cursor: eps.NextCursor})
	if err != nil || !equal(ids(eps.Items), f.EpisodeIDs[4:]) {
		t.Fatalf("episodes page 2 = %v, %v", ids(eps.Items), err)
	}
	vids, err := f.Store.ListChildren(ctx, f.Admin(), f.ChannelID, library.Page{})
	if err != nil || !equal(ids(vids.Items), []string{f.VideoIDs[1], f.VideoIDs[0]}) {
		t.Errorf("channel children = %v, %v", ids(vids.Items), err)
	}
}

func TestSetPlayedSeriesAndNextUp(t *testing.T) {
	ctx := context.Background()
	f := librarytest.Seed(t)
	s := f.Store
	a := f.Alice()

	// Watch season 1 episode 1 and 2: next up is episode 3.
	for _, id := range f.EpisodeIDs[:2] {
		if _, err := s.SetPlayed(ctx, a, id, true); err != nil {
			t.Fatal(err)
		}
	}
	h, err := s.Home(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if !equal(ids(h.NextUp), []string{f.EpisodeIDs[2]}) {
		t.Errorf("next up = %v, want episode 3", ids(h.NextUp))
	}
	if len(h.Latest) != 2 || h.Latest[0].LibraryID != f.Films.ID {
		t.Errorf("latest = %+v", h.Latest)
	}
	sum, err := s.GetItem(ctx, a, f.SeriesID)
	if err != nil {
		t.Fatal(err)
	}
	if sum.UserData.Played || sum.UserData.UnplayedCount != 3 {
		t.Errorf("series user data = %+v", sum.UserData)
	}

	// Unplayed filter on series.
	pg, err := s.ListItems(ctx, a, library.ItemFilter{Kinds: []string{"season"}, Played: ptr(false)}, library.Page{})
	if err != nil || !equal(ids(pg.Items), f.SeasonIDs) {
		t.Errorf("unplayed seasons = %v, %v", ids(pg.Items), err)
	}

	ud, err := s.SetPlayed(ctx, a, f.SeriesID, true)
	if err != nil {
		t.Fatal(err)
	}
	if !ud.Played || ud.UnplayedCount != 0 {
		t.Errorf("after series played = %+v", ud)
	}
	pg, err = s.ListItems(ctx, a, library.ItemFilter{Kinds: []string{"episode"}, Played: ptr(true)}, library.Page{})
	if err != nil || len(pg.Items) != 5 {
		t.Errorf("played episodes = %d, %v", len(pg.Items), err)
	}
	h, err = s.Home(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.NextUp) != 0 {
		t.Errorf("next up after all played = %v", ids(h.NextUp))
	}
	ud, err = s.SetPlayed(ctx, a, f.SeasonIDs[1], false)
	if err != nil || ud.Played || ud.UnplayedCount != 2 {
		t.Errorf("season unplayed = %+v, %v", ud, err)
	}
	ud, err = s.SetFavourite(ctx, a, f.MatrixID, true)
	if err != nil || !ud.Favourite {
		t.Errorf("favourite = %+v, %v", ud, err)
	}
	h, err = s.Home(ctx, a)
	if err != nil || !equal(ids(h.Favourites), []string{f.MatrixID}) {
		t.Errorf("favourites = %v, %v", ids(h.Favourites), err)
	}
	// Bob's view is untouched by Alice's data.
	other, err := s.GetItem(ctx, f.Admin(), f.SeriesID)
	if err != nil || other.UserData.Played {
		t.Errorf("admin sees alice's played state: %+v, %v", other.UserData, err)
	}
}

func TestSearch(t *testing.T) {
	ctx := context.Background()
	f := librarytest.Seed(t)
	s := f.Store
	res, err := s.Search(ctx, f.Alice(), "matr", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if !equal(ids(res.Items), []string{f.MatrixID}) {
		t.Errorf("search matr = %v", ids(res.Items))
	}
	res, err = s.Search(ctx, f.Alice(), "keanu", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.People) != 1 || res.People[0].ID != f.KeanuID || !equal(ids(res.Items), []string{f.MatrixID}) {
		t.Errorf("search keanu = %+v", res)
	}
	// Query syntax of other engines is plain text, not an error.
	for _, q := range []string{`"`, `title:matrix OR`, `NEAR(a b)`, `*`, `-x ^y`, ``} {
		if _, err := s.Search(ctx, f.Alice(), q, "", 10); err != nil {
			t.Errorf("search %q: %v", q, err)
		}
	}
	res, err = s.Search(ctx, f.Alice(), "video", "", 10)
	if err != nil || len(res.Items) != 0 {
		t.Errorf("alice sees tube videos: %v, %v", ids(res.Items), err)
	}
}

func TestLibraryFoldersAndScans(t *testing.T) {
	ctx := context.Background()
	f := librarytest.Seed(t)
	s := f.Store
	for _, folders := range [][]library.Folder{
		{{Root: "films", Path: "../x"}},
		{{Root: "films", Path: "/abs"}},
		{{Root: "films", Path: "a//b"}},
		{{Root: "new", Path: "a"}, {Root: "new", Path: "a/b"}},
	} {
		if _, err := librarytest.CreateLibrary(ctx, s, "X", library.KindMovies, folders); !errors.Is(err, library.ErrInvalid) {
			t.Errorf("folders %v: err = %v", folders, err)
		}
	}
	if _, err := librarytest.CreateLibrary(ctx, s, "X", library.KindMovies, []library.Folder{{Root: "tv", Path: "shows/sub"}}); !errors.Is(err, library.ErrConflict) {
		t.Errorf("overlap err = %v", err)
	}
	if _, err := librarytest.CreateLibrary(ctx, s, "Films", library.KindMovies, []library.Folder{{Root: "other", Path: "."}}); !errors.Is(err, access.ErrNameTaken) {
		t.Errorf("duplicate name err = %v", err)
	}

	sc, err := s.CreateScan(ctx, f.Films.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateScan(ctx, f.Films.ID); !errors.Is(err, library.ErrConflict) {
		t.Errorf("second scan err = %v", err)
	}
	if err := s.MarkScanRunning(ctx, sc.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.AddScanEntries(ctx, sc.ID, []scan.Entry{{Severity: "warning", Code: "x", RelPath: "a", Message: "m"}, {Severity: "error", Code: "y", RelPath: "b", Message: "n"}}); err != nil {
		t.Fatal(err)
	}
	ents, err := s.ListScanEntries(ctx, sc.ID, "", library.Page{Limit: 1})
	if err != nil || len(ents.Entries) != 1 || ents.NextCursor == "" {
		t.Fatalf("entries = %+v, %v", ents, err)
	}
	ents, err = s.ListScanEntries(ctx, sc.ID, "", library.Page{Limit: 1, Cursor: ents.NextCursor})
	if err != nil || len(ents.Entries) != 1 || ents.Entries[0].Code != "y" {
		t.Fatalf("entries page 2 = %+v, %v", ents, err)
	}
	if n, err := s.FailInterruptedScans(ctx); err != nil || n != 1 {
		t.Errorf("fail interrupted = %d, %v", n, err)
	}
	if err := s.MarkScanFinished(ctx, sc.ID, scan.Done, scan.Counters{}, ""); !errors.Is(err, library.ErrConflict) {
		t.Errorf("finish failed scan err = %v", err)
	}

	// Removing every file of the series prunes it, and search forgets it.
	files, err := s.KnownFiles(ctx, f.TV.Folders[0].ID)
	if err != nil || len(files) != 5 {
		t.Fatalf("known files = %d, %v", len(files), err)
	}
	var fids []string
	for _, kf := range files {
		fids = append(fids, kf.ID)
	}
	err = s.Write(ctx, func(w *library.Writer) error {
		if _, err := w.MarkFilesMissing(ctx, fids); err != nil {
			return err
		}
		if _, err := w.DeleteFilesMissingBefore(ctx, f.TV.ID, f.Clock.Now().UnixMilli()+1); err != nil {
			return err
		}
		res, err := w.PruneItems(ctx, f.TV.ID)
		if err != nil {
			return err
		}
		if res.ItemsRemoved != 8 {
			t.Errorf("pruned %d items, want 8", res.ItemsRemoved)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	librarytest.CatchUpSearch(t, s)
	if res, err := s.Search(ctx, f.Admin(), "episode", "", 10); err != nil || len(res.Items) != 0 {
		t.Errorf("search after prune = %v, %v", ids(res.Items), err)
	}
	// A rescan finds the same item again and keeps search in step.
	err = s.Write(ctx, func(w *library.Writer) error {
		id, created, err := w.UpsertItem(ctx, library.ItemInput{LibraryID: f.Films.ID, Kind: library.ItemMovie, ScanKey: "Alien (1979)", Title: "Alien Director's Cut"})
		if err != nil {
			return err
		}
		if id != f.AlienID || created {
			t.Errorf("rescan upsert = %s created %v, want %s", id, created, f.AlienID)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	librarytest.CatchUpSearch(t, s)
	if res, err := s.Search(ctx, f.Admin(), "director", "", 10); err != nil || !equal(ids(res.Items), []string{f.AlienID}) {
		t.Errorf("search after rename = %v, %v", ids(res.Items), err)
	}
	// One document per item: the renamed one replaced the old.
	if res, err := s.Search(ctx, f.Admin(), "alien", "", 10); err != nil || !equal(ids(res.Items), []string{f.AlienID}) {
		t.Errorf("search alien after rename = %v, %v", ids(res.Items), err)
	}

	c, err := s.Counts(ctx)
	if err != nil || c.Libraries != 3 || c.ItemsByKind["movie"] != 3 || c.ItemsByKind["episode"] != 0 || c.Files != 6 {
		t.Errorf("counts = %+v, %v", c, err)
	}
	if _, err := s.DeleteLibraryForTest(ctx, f.Films.ID); err != nil {
		t.Fatal(err)
	}
	librarytest.CatchUpSearch(t, s)
	if res, err := s.Search(ctx, f.Admin(), "matrix", "", 10); err != nil || len(res.Items) != 0 {
		t.Errorf("search after delete = %v, %v", ids(res.Items), err)
	}
}
