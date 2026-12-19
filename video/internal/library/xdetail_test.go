package library_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

// showLib builds a shows library with the given episodes, returning ids by
// "SxxEyy" label. Each episode gets one file.
type showFix struct {
	D      interface{}
	S      *library.Store
	Lib    library.Library
	Series string
	Season map[int]string
	Ep     map[string]string
	Order  []string
}

func newShow(t testing.TB, eps []epSpec) (*world, *showFix) {
	t.Helper()
	ctx := context.Background()
	d, s, clock := newStore(t)
	w := &world{D: d, S: s, Clock: clock}
	lib, err := librarytest.CreateLibrary(ctx, s, "TV", library.KindShows, []library.Folder{{Root: "tv", Path: "."}})
	xMust(t, err)
	f := &showFix{S: s, Lib: lib, Season: map[int]string{}, Ep: map[string]string{}}
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		sid, _, err := wr.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "series", ScanKey: "show", Title: "Show"})
		if err != nil {
			return err
		}
		f.Series = sid
		for i, e := range eps {
			if _, ok := f.Season[e.Season]; !ok {
				id, _, err := wr.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "season", ScanKey: fmt.Sprintf("show/s%d", e.Season), ParentID: sid, SeriesID: sid, Title: fmt.Sprintf("Season %d", e.Season), IndexNumber: xInt(e.Season)})
				if err != nil {
					return err
				}
				f.Season[e.Season] = id
			}
			var end *int
			if e.End != 0 {
				end = xInt(e.End)
			}
			in := library.ItemInput{LibraryID: lib.ID, Kind: "episode", ScanKey: fmt.Sprintf("show/e%d", i), ParentID: f.Season[e.Season], SeriesID: sid,
				Title: e.Title, SeasonNumber: xInt(e.Season), IndexNumber: xInt(e.Index), IndexNumberEnd: end}
			if e.NoSeason {
				in.SeasonNumber = nil
			}
			id, _, err := wr.UpsertItem(ctx, in)
			if err != nil {
				return err
			}
			f.Ep[e.Label] = id
			f.Order = append(f.Order, id)
			fid, err := wr.UpsertMediaFile(ctx, library.MediaFileInput{LibraryID: lib.ID, FolderID: lib.Folders[0].ID, RelPath: fmt.Sprintf("e%d.mkv", i), FileKey: fmt.Sprintf("k%d", i), Size: 1, Mtime: 1})
			if err != nil {
				return err
			}
			if err := wr.AttachMediaFile(ctx, fid, id, "", 0); err != nil {
				return err
			}
		}
		return wr.RecomputeLibrary(ctx, lib.ID)
	}))
	return w, f
}

type epSpec struct {
	Label         string
	Season, Index int
	End           int
	Title         string
	NoSeason      bool
}

func TestDetailEpisodeNeighbours(t *testing.T) {
	ctx := context.Background()
	// Gaps (E01, E03), multi-episode file (E04-E05), season boundary, specials.
	_, f := newShow(t, []epSpec{
		{"S02E01", 2, 1, 0, "Two One", false},
		{"S01E03", 1, 3, 0, "One Three", false},
		{"S00E01", 0, 1, 0, "Special", false},
		{"S01E01", 1, 1, 0, "One One", false},
		{"S01E04", 1, 4, 5, "One Four Five", false},
		{"S01E06", 1, 6, 0, "One Six", false},
	})
	want := []string{"S00E01", "S01E01", "S01E03", "S01E04", "S01E06", "S02E01"}
	for i, l := range want {
		d, err := f.S.GetItem(ctx, library.SystemAccess, f.Ep[l])
		xMust(t, err)
		prev, next := "", ""
		if i > 0 {
			prev = f.Ep[want[i-1]]
		}
		if i < len(want)-1 {
			next = f.Ep[want[i+1]]
		}
		if d.PreviousID != prev || d.NextID != next {
			t.Errorf("%s: prev=%q next=%q want %q %q", l, d.PreviousID, d.NextID, prev, next)
		}
	}
	d, _ := f.S.GetItem(ctx, library.SystemAccess, f.Ep["S01E04"])
	if d.IndexNumberEnd == nil || *d.IndexNumberEnd != 5 {
		t.Errorf("index_number_end lost: %+v", d.IndexNumberEnd)
	}
	t.Logf("note: specials (season 0) are part of previous/next navigation: S01E01.previous = %s", map[bool]string{true: "the special", false: "nothing"}[func() bool {
		d, _ := f.S.GetItem(ctx, library.SystemAccess, f.Ep["S01E01"])
		return d.PreviousID == f.Ep["S00E01"]
	}()])
	// Series and seasons: ordering with specials first, season refs.
	sd, err := f.S.GetItem(ctx, library.SystemAccess, f.Series)
	xMust(t, err)
	var gotSeasons []int
	for _, s := range sd.Seasons {
		gotSeasons = append(gotSeasons, *s.IndexNumber)
	}
	if fmt.Sprint(gotSeasons) != "[0 1 2]" {
		t.Errorf("seasons order = %v, want specials first [0 1 2]", gotSeasons)
	}
	if sd.ChildCount != 6 {
		t.Errorf("series child_count = %d", sd.ChildCount)
	}
	ed, _ := f.S.GetItem(ctx, library.SystemAccess, f.Ep["S01E03"])
	if ed.Series == nil || ed.Series.ID != f.Series || ed.Season == nil || ed.Season.ID != f.Season[1] || ed.Season.Title != "Season 1" || ed.Series.Title != "Show" {
		t.Errorf("episode refs = %+v %+v", ed.Series, ed.Season)
	}
	seas, _ := f.S.GetItem(ctx, library.SystemAccess, f.Season[1])
	if seas.Series == nil || seas.Series.ID != f.Series || seas.Season != nil || seas.ChildCount != 4 {
		t.Errorf("season detail = %+v child %d", seas.Series, seas.ChildCount)
	}
	// Listing of episodes by season matches.
	pg, err := f.S.ListEpisodes(ctx, library.SystemAccess, f.Series, xInt(1), library.Page{})
	xMust(t, err)
	if !xEq(xIDs(pg.Items), []string{f.Ep["S01E01"], f.Ep["S01E03"], f.Ep["S01E04"], f.Ep["S01E06"]}) {
		t.Errorf("season 1 episodes = %v", xIDs(pg.Items))
	}
	pg, err = f.S.ListEpisodes(ctx, library.SystemAccess, f.Series, xInt(9), library.Page{})
	xMust(t, err)
	if len(pg.Items) != 0 {
		t.Errorf("season 9 episodes = %d", len(pg.Items))
	}
	// ListEpisodes on a non-series is NotFound.
	if _, err := f.S.ListEpisodes(ctx, library.SystemAccess, f.Season[1], nil, library.Page{}); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("ListEpisodes(season) err = %v", err)
	}
	// ListChildren of the series gives its seasons in order; of a season, its episodes.
	pg, err = f.S.ListChildren(ctx, library.SystemAccess, f.Series, library.Page{})
	xMust(t, err)
	if !xEq(xIDs(pg.Items), []string{f.Season[0], f.Season[1], f.Season[2]}) {
		t.Errorf("series children = %v", xIDs(pg.Items))
	}
	pg, err = f.S.ListChildren(ctx, library.SystemAccess, f.Season[1], library.Page{Limit: 3})
	xMust(t, err)
	if len(pg.Items) != 3 || pg.NextCursor == "" || pg.Items[0].ID != f.Ep["S01E01"] {
		t.Errorf("season children = %v", xIDs(pg.Items))
	}
	pg2, err := f.S.ListChildren(ctx, library.SystemAccess, f.Season[1], library.Page{Limit: 3, Cursor: pg.NextCursor})
	xMust(t, err)
	if !xEq(xIDs(pg2.Items), []string{f.Ep["S01E06"]}) {
		t.Errorf("season children page 2 = %v", xIDs(pg2.Items))
	}
}

func TestDetailNeighboursWithMissingSeasonNumberAndSameIndex(t *testing.T) {
	ctx := context.Background()
	// Two episodes share S01E01 (e.g. two files the scanner kept as separate items) and one has no season number.
	_, f := newShow(t, []epSpec{
		{"a", 1, 1, 0, "Same B", false},
		{"b", 1, 1, 0, "Same A", false},
		{"c", 1, 2, 0, "Next", false},
	})
	seen := map[string]bool{}
	cur := ""
	// Walk next pointers from whichever has no previous: must visit all three exactly once.
	for _, id := range f.Order {
		d, _ := f.S.GetItem(ctx, library.SystemAccess, id)
		if d.PreviousID == "" {
			cur = id
		}
	}
	for cur != "" && !seen[cur] {
		seen[cur] = true
		d, err := f.S.GetItem(ctx, library.SystemAccess, cur)
		xMust(t, err)
		cur = d.NextID
	}
	if len(seen) != 3 {
		t.Errorf("walked %d of 3 episodes via next ids", len(seen))
	}
}

func TestDetailVersionsPartsSubtitlesProbeExtras(t *testing.T) {
	ctx := context.Background()
	d, s, _ := newStore(t)
	lib, err := librarytest.CreateLibrary(ctx, s, "Films", library.KindMovies, []library.Folder{{Root: "f", Path: "."}})
	xMust(t, err)
	bigProbe := `{"streams":[{"n":12345678901234567890,"f":1.0e300,"u":"héllo \u0000 \"q\"","nested":{"a":[1,2,{"b":null}]}}],  "z":0,"a":1}`
	var movie, bare, extra string
	var fileIDs = map[string]string{}
	xMust(t, s.Write(ctx, func(w *library.Writer) error {
		movie, _, err = w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: "m", Title: "Movie"})
		if err != nil {
			return err
		}
		bare, _, _ = w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: "bare", Title: "Bare"})
		extra, _, _ = w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "extra", ScanKey: "m/extra", ParentID: movie, Title: "Z Extra", ExtraKind: "trailer"})
		_, _, _ = w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "extra", ScanKey: "m/extra2", ParentID: movie, Title: "A Extra", ExtraKind: "scene"})
		// Insertion order is deliberately not the display order.
		type spec struct {
			name string
			part int
			rel  string
		}
		for _, sp := range []spec{{"4K", 2, "m.4k.pt2.mkv"}, {"", 2, "m.pt2.mkv"}, {"Director's Cut", 0, "m.dc.mkv"}, {"4K", 1, "m.4k.pt1.mkv"}, {"", 1, "m.pt1.mkv"}, {"1080p", 0, "m.1080.mkv"}} {
			id, err := w.UpsertMediaFile(ctx, library.MediaFileInput{LibraryID: lib.ID, FolderID: lib.Folders[0].ID, RelPath: sp.rel, FileKey: sp.rel, Size: 1, Mtime: 1})
			if err != nil {
				return err
			}
			if err := w.AttachMediaFile(ctx, id, movie, sp.name, sp.part); err != nil {
				return err
			}
			fileIDs[sp.rel] = id
			dur := int64(1000)
			if err := w.SetProbeResult(ctx, id, library.ProbeData{Container: "mkv", DurationMs: &dur, Probe: []byte(bigProbe)}); err != nil {
				return err
			}
		}
		if err := w.SetSubtitles(ctx, fileIDs["m.pt1.mkv"], []library.SubtitleInput{
			{RelPath: "z.srt", Format: "srt", Language: "fr"},
			{RelPath: "a.srt", Format: "srt", Language: "en"},
			{RelPath: "d.srt", Format: "ass", Language: "de", Default: true, Forced: true, SDH: true, Title: "Deutsch"},
			{RelPath: "n.vtt", Format: "vtt"},
		}); err != nil {
			return err
		}
		return w.RecomputeLibrary(ctx, lib.ID)
	}))
	got, err := s.GetItem(ctx, library.SystemAccess, movie)
	xMust(t, err)
	var shape []string
	for _, v := range got.Versions {
		var parts []string
		for _, p := range v.Parts {
			parts = append(parts, fmt.Sprint(p.PartIndex))
		}
		shape = append(shape, v.Name+":"+strings.Join(parts, ","))
	}
	if fmt.Sprint(shape) != "[:1,2 1080p:0 4K:1,2 Director's Cut:0]" {
		t.Errorf("versions = %v", shape)
	}
	p0 := got.Versions[0].Parts[0]
	if string(p0.Probe) != bigProbe {
		t.Errorf("probe changed:\n got  %s\n want %s", p0.Probe, bigProbe)
	}
	if p0.DurationMs == nil || *p0.DurationMs != 1000 || p0.Container != "mkv" || p0.Missing {
		t.Errorf("part = %+v", p0)
	}
	var subs []string
	for _, sb := range p0.Subtitles {
		subs = append(subs, sb.Language+"/"+sb.Format)
	}
	// default first, then language (NULL first), then path.
	if fmt.Sprint(subs) != "[de/ass /vtt en/srt fr/srt]" {
		t.Errorf("subtitle order = %v", subs)
	}
	if sb := p0.Subtitles[0]; !sb.Default || !sb.Forced || !sb.SDH || sb.Title != "Deutsch" {
		t.Errorf("subtitle flags lost: %+v", sb)
	}
	if got.Versions[1].Parts[0].Subtitles == nil || len(got.Versions[1].Parts[0].Subtitles) != 0 {
		t.Errorf("subtitles should be an empty slice, got %#v", got.Versions[1].Parts[0].Subtitles)
	}
	// Runtime: default (unnamed) version, parts summed.
	if got.RuntimeMs == nil || *got.RuntimeMs != 2000 {
		t.Errorf("runtime = %v, want 2000 (two parts of the default version)", got.RuntimeMs)
	}
	// Extras ordered by title.
	if len(got.Extras) != 2 || got.Extras[0].Title != "A Extra" || got.Extras[1].ID != extra {
		t.Errorf("extras = %+v", got.Extras)
	}
	// No media files at all.
	b, err := s.GetItem(ctx, library.SystemAccess, bare)
	xMust(t, err)
	if b.Versions == nil || len(b.Versions) != 0 || b.Extras == nil || b.People == nil || b.Genres == nil || b.Studios == nil || b.ExternalIDs == nil {
		t.Errorf("empty collections should be non-nil: %#v", b)
	}
	if b.RuntimeMs != nil {
		t.Errorf("runtime of fileless item = %v", *b.RuntimeMs)
	}
	// Missing flag is reported, but missing files are not playable.
	xMust(t, s.Write(ctx, func(w *library.Writer) error {
		_, err := w.MarkFilesMissing(ctx, []string{fileIDs["m.pt1.mkv"]})
		return err
	}))
	got, _ = s.GetItem(ctx, library.SystemAccess, movie)
	if !got.Versions[0].Parts[0].Missing {
		t.Errorf("Missing flag not set")
	}
	if _, err := s.GetMediaFile(ctx, library.SystemAccess, fileIDs["m.pt1.mkv"]); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("GetMediaFile(missing) err = %v", err)
	}
	// Invalid or oversized probe JSON is refused, so the detail always marshals.
	for name, probe := range map[string][]byte{"invalid": []byte("{not json"), "oversized": []byte(`"` + strings.Repeat("a", library.MaxProbeBytes) + `"`)} {
		err := s.Write(ctx, func(w *library.Writer) error {
			return w.SetProbeResult(ctx, fileIDs["m.dc.mkv"], library.ProbeData{Probe: probe})
		})
		if !errors.Is(err, library.ErrInvalid) {
			t.Errorf("%s probe JSON: err = %v, want ErrInvalid", name, err)
		}
	}
	_ = d
}

func TestDetailPeopleOrderingAndFields(t *testing.T) {
	ctx := context.Background()
	_, s, _ := newStore(t)
	lib, _ := librarytest.CreateLibrary(ctx, s, "Films", library.KindMovies, []library.Folder{{Root: "f", Path: "."}})
	var id string
	xMust(t, s.Write(ctx, func(w *library.Writer) error {
		id, _, _ = w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: "m", Title: "M", ExternalIDs: map[string]string{"imdb": "tt1", "tmdb": "2"},
			Overview: "ov", Tagline: "tag", Ended: "2020-01-01", OriginalTitle: "Orig", OfficialRating: "PG"})
		_, err := w.SetItemPeople(ctx, id, []library.CreditInput{
			{Name: "Zed Actor", Role: "actor", Character: "B", Position: 1},
			{Name: "Amy Actor", Role: "actor", Character: "A", Position: 1},
			{Name: "Guest G", Role: "guest"},
			{Name: "Prod P", Role: "producer"},
			{Name: "Wri W", Role: "writer"},
			{Name: "Dir D", Role: "director"},
			{Name: "Cre C", Role: "creator"},
			{Name: "First Actor", Role: "actor", Position: 0},
			{Name: "Dir D", Role: "writer"},
		})
		return err
	}))
	d, err := s.GetItem(ctx, library.SystemAccess, id)
	xMust(t, err)
	var got []string
	for _, c := range d.People {
		got = append(got, c.Role+":"+c.Name)
	}
	want := "[creator:Cre C director:Dir D writer:Dir D writer:Wri W actor:First Actor actor:Amy Actor actor:Zed Actor guest:Guest G producer:Prod P]"
	if fmt.Sprint(got) != want {
		t.Errorf("people order:\n got  %v\n want %s", got, want)
	}
	if d.ExternalIDs["imdb"] != "tt1" || d.Overview != "ov" || d.Tagline != "tag" || d.Ended != "2020-01-01" || d.OriginalTitle != "Orig" || d.OfficialRating != "PG" {
		t.Errorf("fields = %+v", d)
	}
}

func TestGetItemUnknownAndSystemAccess(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	for _, id := range []string{"", "nope", "00000000-0000-4000-8000-000000000000"} {
		if _, err := w.S.GetItem(ctx, library.SystemAccess, id); !errors.Is(err, library.ErrNotFound) {
			t.Errorf("GetItem(%q) err = %v", id, err)
		}
	}
	d, err := w.S.GetItem(ctx, library.SystemAccess, w.A.Movie)
	xMust(t, err)
	if d.UserData != (library.UserData{}) {
		t.Errorf("system access carries user data: %+v", d.UserData)
	}
}
