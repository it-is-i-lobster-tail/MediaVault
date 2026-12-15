package metadata

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func tagsOf(t *testing.T, kv ...string) Item {
	t.Helper()
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	it := FromTags(m)
	checkItem(t, it)
	return it
}

func TestFromTagsRealistic(t *testing.T) {
	// iTunes / Subler style episode tags as the worker's probe lower-cases them.
	it := tagsOf(t,
		"title", "Ozymandias", "show", "Breaking Bad", "season_number", "5", "episode_sort", "14",
		"episode_id", "S05E14", "date", "2013-09-15T00:00:00Z", "genre", "Drama/Crime", "synopsis", "Walt's attempts...\n\nsecond paragraph",
		"encoder", "Lavf58.76.100", "creation_time", "2020-01-01T00:00:00.000000Z", "comment", "www.example.com", "artist", "AMC", "network", "AMC")
	if it.Title != "Ozymandias" || it.ShowTitle != "Breaking Bad" || *it.Season != 5 || *it.Episode != 14 || it.Year != 2013 ||
		it.Premiered != "2013-09-15" || !eqStrings(it.Genres, []string{"Drama", "Crime"}) || !strings.Contains(it.Overview, "\n\nsecond") {
		t.Errorf("%+v", it)
	}
	// Movie tags from a ripped MKV / MP4.
	it = tagsOf(t, "title", "Inception", "date", "2010", "genre", "Sci-Fi; Thriller, Action", "description", "A thief.")
	if it.Title != "Inception" || it.Year != 2010 || it.Premiered != "" || it.Overview != "A thief." || len(it.Genres) != 3 {
		t.Errorf("%+v", it)
	}
}

func TestFromTagsEmptyAndNil(t *testing.T) {
	if it := FromTags(nil); !reflect.DeepEqual(it, Item{}) {
		t.Errorf("%+v", it)
	}
	if it := FromTags(map[string]string{}); !reflect.DeepEqual(it, Item{}) {
		t.Errorf("%+v", it)
	}
	if it := FromTags(map[string]string{"title": "   ", "date": "", "genre": " ; , / "}); !reflect.DeepEqual(it, Item{}) {
		t.Errorf("%+v", it)
	}
}

func TestFromTagsNeverMutatesInput(t *testing.T) {
	m := map[string]string{"title": " x ", "genre": "a;b"}
	FromTags(m)
	if m["title"] != " x " || len(m) != 2 {
		t.Errorf("%v", m)
	}
}

func TestFromTagsKeysAreCaseSensitive(t *testing.T) {
	// The contract says keys arrive lower-cased; upper-case ones are
	// ignored. Pin that.
	it := FromTags(map[string]string{"TITLE": "Upper", "Title": "Mixed", "title": "ok"})
	if it.Title != "ok" {
		t.Errorf("%q", it.Title)
	}
	if it := FromTags(map[string]string{"TITLE": "Upper"}); it.Title != "" {
		t.Errorf("%q", it.Title)
	}
}

func TestFromTagsNumbers(t *testing.T) {
	cases := []struct {
		kv      []string
		s, e    *int
		comment string
	}{
		{[]string{"season_number", "0", "episode_sort", "0"}, intPtr(0), intPtr(0), "zero is valid (specials)"},
		{[]string{"season_number", " 3 ", "episode_sort", "04"}, intPtr(3), intPtr(4), "trim and leading zero"},
		{[]string{"season_number", "-1", "episode_sort", "-1"}, nil, nil, "negative"},
		{[]string{"season_number", "100000", "episode_sort", "100001"}, intPtr(100000), nil, "limits"},
		{[]string{"season_number", "99999999999999999999", "episode_sort", "1e3"}, nil, nil, "overflow"},
		{[]string{"season_number", "1/10", "episode_sort", "x"}, nil, nil, "junk"},
		{[]string{"season_number", "+2"}, intPtr(2), nil, "plus"},
		{[]string{"episode_id", "S01E02"}, intPtr(1), intPtr(2), "episode_id"},
		{[]string{"episode_id", "s1.e2"}, intPtr(1), intPtr(2), "separator"},
		{[]string{"episode_id", "S1_E2"}, intPtr(1), intPtr(2), "underscore"},
		{[]string{"episode_id", "s01-e02"}, intPtr(1), intPtr(2), "dash"},
		{[]string{"episode_id", "S01 E02 extra"}, intPtr(1), intPtr(2), "words around"},
		{[]string{"episode_id", "S99999E99999"}, nil, nil, "digit-count limit"},
		{[]string{"episode_id", "S1234E12345"}, intPtr(1234), intPtr(12345), "max digit counts"},
		{[]string{"episode_id", "S01E02", "season_number", "7", "episode_sort", "8"}, intPtr(7), intPtr(8), "explicit tags beat episode_id"},
		{[]string{"episode_id", "S01E02", "season_number", "x"}, intPtr(1), intPtr(2), "bad explicit falls back"},
		{[]string{"episode_id", "1x02"}, nil, nil, "1x02 form unsupported"},
		{[]string{"episode_id", "102"}, nil, nil, "bare number"},
		{[]string{"episode_id", "xS01E02"}, nil, nil, "word boundary"},
		{[]string{"episode_id", "S01E02x"}, nil, nil, "word boundary after"},
	}
	for _, c := range cases {
		it := tagsOf(t, c.kv...)
		eq := func(a, b *int) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
		if !eq(it.Season, c.s) || !eq(it.Episode, c.e) {
			t.Errorf("%s %v: got %v/%v", c.comment, c.kv, it.Season, it.Episode)
		}
	}
}

func TestFromTagsDates(t *testing.T) {
	cases := []struct {
		kv   []string
		prem string
		year int
	}{
		{[]string{"date", "2013-09-15"}, "2013-09-15", 2013},
		{[]string{"date", "2013-09-15T10:11:12Z"}, "2013-09-15", 2013},
		{[]string{"date", "2013-09-15 10:11:12"}, "2013-09-15", 2013},
		{[]string{"date", "20130915"}, "2013-09-15", 2013},
		{[]string{"date", "2013"}, "", 2013},
		{[]string{"year", "2013"}, "", 2013},
		{[]string{"date", "garbage", "year", "2013"}, "", 2013},
		{[]string{"date", "2013-09-15", "year", "1999"}, "2013-09-15", 2013},
		{[]string{"date", "0000"}, "", 0},
		{[]string{"date", "1970-01-01"}, "1970-01-01", 1970},
		{[]string{"date", "2013-02-30"}, "", 0},
		{[]string{"year", "99999"}, "", 0},
		{[]string{"year", "2013 "}, "", 2013},
		{[]string{"creation_time", "2020-01-01T00:00:00Z"}, "", 0},
	}
	for _, c := range cases {
		it := tagsOf(t, c.kv...)
		if it.Premiered != c.prem || it.Year != c.year {
			t.Errorf("%v: %q/%d want %q/%d", c.kv, it.Premiered, it.Year, c.prem, c.year)
		}
	}
}

func TestFromTagsYearMonthIsLost(t *testing.T) {
	// "2013-09" is a common container date (ID3 style); it is rejected, and
	// with it the year, even though the year is certain.
	it := tagsOf(t, "date", "2013-09")
	if it.Year == 0 {
		t.Error("FromTags/parseDate reject \"2013-09\" (year-month)")
	}
	if it.Premiered != "" {
		t.Errorf("year-month gave a full date %q", it.Premiered)
	}
}

func TestFromTagsGenres(t *testing.T) {
	it := tagsOf(t, "genre", "Drama;Crime, Thriller/Mystery;drama; ;")
	if !eqStrings(it.Genres, []string{"Drama", "Crime", "Thriller", "Mystery"}) {
		t.Errorf("%v", it.Genres)
	}
	it = tagsOf(t, "genre", strings.Repeat("g1;", 500)+strings.Repeat("x", 500))
	if len(it.Genres) != 2 || len([]rune(it.Genres[1])) != maxShort {
		t.Errorf("%d genres", len(it.Genres))
	}
	var b strings.Builder
	for i := 0; i < 1000; i++ {
		b.WriteString("g")
		b.WriteString(strings.Repeat("a", i%7))
		b.WriteString(string(rune('A' + i%26)))
		b.WriteString(string(rune('a' + i/26%26)))
		b.WriteString(string(rune('a' + i/676)))
		b.WriteString(";")
	}
	if it := tagsOf(t, "genre", b.String()); len(it.Genres) != maxGenres {
		t.Errorf("%d", len(it.Genres))
	}
}

func TestFromTagsTextFields(t *testing.T) {
	it := tagsOf(t, "title", "  A\x00 B\u202e ", "synopsis", "", "description", "short\n\n\n\nlong", "show", strings.Repeat("é", 1000))
	if it.Title != "A B" || it.Overview != "short\n\nlong" || len([]rune(it.ShowTitle)) != maxTitle {
		t.Errorf("%q %q %d", it.Title, it.Overview, len([]rune(it.ShowTitle)))
	}
	it = tagsOf(t, "synopsis", "synopsis wins", "description", "d")
	if it.Overview != "synopsis wins" {
		t.Errorf("%q", it.Overview)
	}
	it = tagsOf(t, "description", strings.Repeat("x", 100000))
	if len([]rune(it.Overview)) != maxOverview {
		t.Errorf("%d", len([]rune(it.Overview)))
	}
	huge := strings.Repeat("a ", 4<<20)
	timed(t, "huge tags", func() { tagsOf(t, "title", huge, "description", huge, "genre", huge, "show", huge) })
}

func TestJunkTitleClassification(t *testing.T) {
	// Titles that must be rejected. Under the architect's criteria (see
	// junkTitle) dotted or underscored names without a release token are
	// accepted like "Tom_and_Jerry", so "Some_File_Name", "a.b.c",
	// "VID_20200101_123456" and "Movie [YTS.MX]" moved out of this list.
	for _, s := range []string{
		"Movie.Name.2010.1080p.BluRay.x264-GRP", "www.example.com", "http://example.com/x", "Encoded by HandBrake 1.5",
		"Lavf58.76.100", "mkvmerge v70", "Show.S01E02.720p.WEB-DL.H264", "Some Movie (2010) 1080p BluRay x265 HEVC",
		"movie.mkv", "Movie Name.mp4", "RARBG", "Movie.Name.2010", "IMG_0001.MOV", "Mr. Robot.S01", "Show - S01E02 - Title",
		"untitled", "  Video ", "New Project", "HandBrake 1.5", "Show_S01E02",
	} {
		if !junkTitle(s) {
			t.Errorf("junk %q accepted", s)
		}
	}
	// Titles that must be kept.
	for _, s := range []string{"Ozymandias", "The Matrix", "Mr. Robot", "Dr. Strangelove", "Se7en", "Up", "Alien 3", "Blade Runner 2049",
		"Hello, World!", "Mission: Impossible - Fallout", "Mr.Robot", "A.I. Artificial Intelligence", "WALL-E", "1917", "2001: A Space Odyssey",
		"The Lord of the Rings: The Fellowship of the Ring", "E.T.", "S.W.A.T.", "M.A.S.H.", "Kingdom.Come", "Startup.com",
		"Dot.com Disaster", "Tom_and_Jerry", "Some_File_Name", "a.b.c", "The 1080p Generation", "Movie 1080P", "Galaxy S10 Review",
		"Handbrake Rising", "Untitled Goose Game"} {
		if junkTitle(s) {
			t.Errorf("good title %q rejected", s)
		}
	}
}

func TestJunkTitleKnownFalsePositives(t *testing.T) {
	var fp []string
	for _, s := range []string{"E.T.", "S.W.A.T.", "M.A.S.H.", "R.I.P.D.", "S.H.I.E.L.D.", "Kingdom.Come", "Dot.com Disaster", "Startup.com", "Welcome to the .org era",
		"Breaking Bad: Season.Finale", "The 1080p Generation", "Bubble.Gum.Boys", "Tom_and_Jerry"} {
		if junkTitle(s) {
			fp = append(fp, s)
		}
	}
	t.Logf("false positives: %q", fp)
	if len(fp) > 0 {
		t.Errorf("real titles rejected as junk: %q", fp)
	}
}

func TestJunkTitleKnownFalseNegatives(t *testing.T) {
	var fn []string
	for _, s := range []string{
		"Mr. Robot.S01", // documented as rejected, but contains a space so the dot rule never fires
		"Movie Name (2010) DVDRip XviD-GRP", "Movie-Name-2010-DVDRip-GRP", "Movie Name BDRip", "Movie Name 1080i", "Movie Name REMUX",
		"Movie Name 2010 PROPER", "Movie Name AAC DTS", "Show - S01E02 - Title", "Movie Name [1080P]", "movie.name-grp",
		"track 01", "Untitled", "Title", "Video", "Screen Recording 2020-01-01 at 10.00.00", "Movie Name WEB", "Movie Name HDRip", "Movie Name UHD",
	} {
		if !junkTitle(s) {
			fn = append(fn, s)
		}
	}
	t.Logf("accepted although junk-looking: %q", fn)
	if !junkTitle("Mr. Robot.S01") {
		t.Errorf("\"Mr. Robot.S01\" is accepted as a title; also accepted: %q", fn)
	}
}

func TestJunkTitleCaseAndLength(t *testing.T) {
	// "Movie 1080P", "Movie X264" and "a.a.a..." are accepted under the
	// architect's criteria (one token with spaces; no token), like "The
	// 1080p Generation" and "Bubble.Gum.Boys".
	for _, s := range []string{"MOVIE.NAME.2010.1080P.BLURAY", "WWW.Example.COM", "MOVIE.mkv", "MOVIE.1080P.X264"} {
		if !junkTitle(s) {
			t.Errorf("%q", s)
		}
	}
	timed(t, "huge junk check", func() {
		junkTitle(strings.Repeat("a", 4<<20))
		FromTags(map[string]string{"title": strings.Repeat("a.", 2<<20)})
	})
}

func TestMergeSemantics(t *testing.T) {
	season, episode := intPtr(2), intPtr(3)
	src := Item{
		Title: "S", OriginalTitle: "SO", SortTitle: "SS", Overview: "SOv", Tagline: "ST", Year: 1999, Premiered: "1999-01-01", Ended: "2000-01-01",
		RuntimeMS: 5, OfficialRating: "R", CommunityRating: 7, Genres: []string{"g1", "g2"}, Studios: []string{"s1"}, Tags: []string{"t1"},
		People: []Person{{Name: "P", Role: RoleActor, Character: "C", Order: 1}}, IDs: map[string]string{IDIMDb: "tt1234567", IDTMDb: "5"},
		Season: season, Episode: episode, ShowTitle: "SH", Status: "Ended", Set: "SET",
	}
	srcCopy := func() Item {
		c := src
		c.Genres = append([]string(nil), src.Genres...)
		c.Studios = append([]string(nil), src.Studios...)
		c.Tags = append([]string(nil), src.Tags...)
		c.People = append([]Person(nil), src.People...)
		c.IDs = map[string]string{}
		for k, v := range src.IDs {
			c.IDs[k] = v
		}
		c.Season, c.Episode = intPtr(*src.Season), intPtr(*src.Episode)
		return c
	}
	want := srcCopy()

	// Empty dst takes everything.
	var dst Item
	Merge(&dst, src)
	if !reflect.DeepEqual(dst, want) {
		t.Errorf("empty dst:\n got %+v\nwant %+v", dst, want)
	}
	// Nothing is shared with src.
	dst.Genres[0], dst.Studios[0], dst.Tags[0], dst.People[0].Name = "x", "x", "x", "x"
	dst.IDs[IDIMDb] = "x"
	*dst.Season, *dst.Episode = 99, 99
	if !reflect.DeepEqual(src, want) {
		t.Errorf("mutating dst changed src: %+v", src)
	}
	dst = Item{}
	Merge(&dst, src)
	src.Genres[0], src.Studios[0], src.Tags[0], src.People[0].Name = "y", "y", "y", "y"
	src.IDs[IDIMDb] = "y"
	*src.Season, *src.Episode = 77, 77
	if !reflect.DeepEqual(dst, want) {
		t.Errorf("mutating src changed dst: %+v", dst)
	}

	// A full dst keeps everything.
	full := srcCopy()
	full2 := srcCopy()
	other := Item{
		Title: "o", OriginalTitle: "o", SortTitle: "o", Overview: "o", Tagline: "o", Year: 1, Premiered: "o", Ended: "o", RuntimeMS: 1,
		OfficialRating: "o", CommunityRating: 1, Genres: []string{"o"}, Studios: []string{"o"}, Tags: []string{"o"},
		People: []Person{{Name: "o"}}, IDs: map[string]string{IDIMDb: "o", IDYouTube: "o"}, Season: intPtr(1), Episode: intPtr(1),
		ShowTitle: "o", Status: "o", Set: "o",
	}
	Merge(&full, other)
	full2.IDs[IDYouTube] = "o" // the only addition: ids are merged key by key
	if !reflect.DeepEqual(full, full2) {
		t.Errorf("full dst changed:\n got %+v\nwant %+v", full, full2)
	}

	// Zero season is "set" (a pointer), not empty.
	d := Item{Season: intPtr(0)}
	Merge(&d, Item{Season: intPtr(5)})
	if *d.Season != 0 {
		t.Errorf("season 0 overwritten: %d", *d.Season)
	}
	// Empty IDs are not copied and do not create a map.
	d = Item{}
	Merge(&d, Item{IDs: map[string]string{IDIMDb: ""}})
	if d.IDs != nil {
		t.Errorf("%v", d.IDs)
	}
	d = Item{IDs: map[string]string{IDIMDb: ""}}
	Merge(&d, Item{IDs: map[string]string{IDIMDb: "tt1234567"}})
	if d.IDs[IDIMDb] != "tt1234567" {
		t.Errorf("empty dst id not filled: %v", d.IDs)
	}
	// Merging into itself or from an empty item is a no-op.
	x := srcCopy()
	Merge(&x, x)
	Merge(&x, Item{})
	if !reflect.DeepEqual(x, srcCopy()) {
		t.Errorf("self merge changed: %+v", x)
	}
	// Empty-but-non-nil slices do not replace and do not allocate.
	d = Item{}
	Merge(&d, Item{Genres: []string{}})
	if d.Genres != nil {
		t.Errorf("%#v", d.Genres)
	}
	// Idempotent.
	a := Item{Title: "a"}
	Merge(&a, src)
	b := a
	b.IDs = map[string]string{}
	for k, v := range a.IDs {
		b.IDs[k] = v
	}
	Merge(&a, src)
	if !reflect.DeepEqual(a, b) {
		t.Errorf("not idempotent")
	}
}

func TestMergeLayering(t *testing.T) {
	// The documented layering order: NFO, then info.json, then tags.
	nfo := Item{Title: "NFO title", IDs: map[string]string{IDIMDb: "tt0000001"}}
	info := Item{Title: "info title", Overview: "from info", Year: 2010}
	tags := Item{Title: "tag title", Overview: "from tags", Genres: []string{"Drama"}, Year: 2011}
	var it Item
	for _, s := range []Item{nfo, info, tags} {
		Merge(&it, s)
	}
	if it.Title != "NFO title" || it.Overview != "from info" || it.Year != 2010 || !eqStrings(it.Genres, []string{"Drama"}) {
		t.Errorf("%+v", it)
	}
}

func TestMergeYearPremieredMismatch(t *testing.T) {
	// Year and Premiered are filled independently, so layering sources can
	// yield a year that contradicts the date.
	dst := Item{Premiered: "2011-05-05"}
	Merge(&dst, Item{Year: 2010, Premiered: "2010-01-01"})
	if dst.Year != 0 && dst.Premiered[:4] != fmt.Sprint(dst.Year) {
		t.Errorf("Merge yields Year=%d with Premiered=%s; Year should follow a kept Premiered", dst.Year, dst.Premiered)
	}
}
