package scan

import (
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"

	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/naming"
)

// ttVideos lists every video file of a tree.
func ttVideos(d *scanfw.Dir) []*scanfw.File {
	var out []*scanfw.File
	for _, f := range d.Files {
		if f.Class == classVideo {
			out = append(out, f)
		}
	}
	for _, c := range d.Dirs {
		out = append(out, ttVideos(c)...)
	}
	return out
}

// ttReported reports whether a report entry names rel or a folder above it.
func ttReported(rep *scanfw.Report, rel string) bool {
	for _, e := range rep.Entries() {
		if e.RelPath == rel || (e.RelPath != "" && strings.HasPrefix(rel, e.RelPath+"/")) {
			return true
		}
	}
	return false
}

// ttCheckPlan asserts the structural invariants of any plan:
//   - every video of the tree is attached to exactly one planned item, or is
//     named (or its folder is) in the report; nothing else is planned;
//   - item keys are unique per kind across the whole plan;
//   - every item can be written (title, key, a file for leaves, children for
//     containers) and has the right parent kind;
//   - an item's (version, part) pairs are distinct.
func ttCheckPlan(errf func(string, ...any), root *scanfw.Dir, items []*Item, rep *scanfw.Report) {
	planned := map[string]int{}
	keys := map[string]string{}
	check := func(it, parent *Item) {
		if strings.TrimSpace(it.Key) == "" {
			errf("%s item with an empty key (title %q)", it.Kind, it.Meta.Title)
		}
		if strings.TrimSpace(it.Meta.Title) == "" {
			errf("%s %q has a blank title (the store rejects it, failing the scan)", it.Kind, it.Key)
		}
		k := it.Kind + "\x00" + it.Key
		if prev, dup := keys[k]; dup {
			errf("duplicate plan key %s %q (also %s): two items would be written as one", it.Kind, it.Key, prev)
		}
		keys[k] = it.Meta.Title
		leaf := it.Kind == library.ItemMovie || it.Kind == library.ItemEpisode || it.Kind == library.ItemVideo || it.Kind == library.ItemExtra
		if leaf && len(it.Files) == 0 {
			errf("%s %q has no file", it.Kind, it.Key)
		}
		if !leaf && len(it.Children) == 0 {
			errf("container %s %q has no children", it.Kind, it.Key)
		}
		if !leaf && len(it.Files) > 0 {
			errf("container %s %q holds files", it.Kind, it.Key)
		}
		okParent := map[string][]string{
			library.ItemMovie: {""}, library.ItemSeries: {""}, library.ItemChannel: {""},
			library.ItemSeason: {library.ItemSeries}, library.ItemEpisode: {library.ItemSeason},
			library.ItemVideo: {library.ItemChannel}, library.ItemExtra: {library.ItemMovie, library.ItemSeries, library.ItemSeason},
		}[it.Kind]
		pk := ""
		if parent != nil {
			pk = parent.Kind
		}
		found := false
		for _, o := range okParent {
			found = found || o == pk
		}
		if !found {
			errf("%s %q under a %q", it.Kind, it.Key, pk)
		}
		vp := map[string]bool{}
		for _, f := range it.Files {
			planned[f.File.Rel]++
			s := fmt.Sprintf("%q/%d", f.Version, f.Part)
			if vp[s] {
				errf("%s %q has two files with version/part %s", it.Kind, it.Key, s)
			}
			vp[s] = true
		}
	}
	walkItems(items, check)
	inTree := map[string]bool{}
	for _, f := range ttVideos(root) {
		inTree[f.Rel] = true
		switch n := planned[f.Rel]; {
		case n > 1:
			errf("%s attached to %d items", f.Rel, n)
		case n == 0 && !naming.IsIgnoredPath(f.Rel) && !ttReported(rep, f.Rel):
			errf("%s vanished: not planned, not ignored, not in the report", f.Rel)
		}
	}
	for rel := range planned {
		if !inTree[rel] {
			errf("plan contains %s, which is not a video of the tree", rel)
		}
	}
}

func ttClassify(kind string, root *scanfw.Dir, side scanfw.Sidecars, rep scanfw.Reporter) []*Item {
	switch kind {
	case library.KindMovies:
		return ClassifyMovies(root, side, rep)
	case library.KindShows:
		return ClassifyShows(root, side, rep)
	}
	return ClassifyYouTube(root, side, rep)
}

// ttSafeClassify runs a classifier and turns a panic into a test failure.
func ttSafeClassify(t *testing.T, kind string, root *scanfw.Dir, side scanfw.Sidecars, rep scanfw.Reporter) (items []*Item) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Errorf("classifier panicked: %v", p)
			items = nil
		}
	}()
	return ttClassify(kind, root, side, rep)
}

type scn struct {
	name   string
	paths  []string
	side   scanfw.MapSidecars
	want   []string // exact lines of flat(plan) that must be present
	absent []string // line prefixes that must not be present
	report []string // "code rel" entries that must be in the report
	noCode []string // report codes that must not appear
	files  int      // exact number of planned files; -1 = do not check
	top    int      // exact number of top-level items; -1 = do not check
	extra  func(t *ttProblemT, items []*Item, rep *scanfw.Report)
}

func ttRun(t *testing.T, kind string, tcs []scn) {
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			var problems []string
			problem := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
			root := BuildTree(tc.paths...)
			rep := &scanfw.Report{}
			items := ttSafeClassify(t, kind, root, tc.side, rep)
			ttCheckPlan(problem, root, items, rep)
			got := flat(items)
			for _, w := range tc.want {
				found := false
				for _, g := range got {
					if g == w {
						found = true
					}
				}
				if !found {
					problem("missing line %q in:\n%s", w, strings.Join(got, "\n"))
				}
			}
			for _, a := range tc.absent {
				for _, g := range got {
					if strings.HasPrefix(strings.TrimSpace(g), a) {
						problem("unexpected line %q", g)
					}
				}
			}
			cs := codes(rep)
			for _, r := range tc.report {
				found := false
				for _, c := range cs {
					found = found || c == r
				}
				if !found {
					problem("report lacks %q; has %q", r, cs)
				}
			}
			for _, c := range tc.noCode {
				for _, x := range rep.Entries() {
					if x.Code == c {
						problem("unexpected report entry %s %q", x.Code, x.RelPath)
					}
				}
			}
			if tc.files >= 0 {
				n := 0
				walkItems(items, func(it, _ *Item) { n += len(it.Files) })
				if n != tc.files {
					problem("planned files = %d, want %d:\n%s", n, tc.files, strings.Join(got, "\n"))
				}
			}
			if tc.top >= 0 && len(items) != tc.top {
				problem("top-level items = %d, want %d:\n%s", len(items), tc.top, strings.Join(got, "\n"))
			}
			if tc.extra != nil {
				tc.extra(&ttProblemT{t: t, problem: problem}, items, rep)
			}
			for _, p := range problems {
				t.Error(p)
			}
		})
	}
}

// ttProblemT routes Errorf calls of a scenario's extra check into the
// scenario's problem list.
type ttProblemT struct {
	t       *testing.T
	problem func(string, ...any)
}

func (p *ttProblemT) Errorf(format string, args ...any) { p.problem(format, args...) }

func ttFindItem(items []*Item, kind, title string) *Item {
	var found *Item
	walkItems(items, func(it, _ *Item) {
		if found == nil && it.Kind == kind && it.Meta.Title == title {
			found = it
		}
	})
	return found
}

func ttCountKind(items []*Item, kind string) int {
	n := 0
	walkItems(items, func(it, _ *Item) {
		if it.Kind == kind {
			n++
		}
	})
	return n
}

func ttMovieScenarios() []scn {
	const nfoOK = `<movie><title>Real Title</title><year>2001</year><plot>Plot.</plot></movie>`
	return []scn{
		{name: "movie folder, file named differently", paths: []string{"Movie (2010)/movie.mkv"}, top: 1, files: 1,
			want: []string{`movie d:Movie (2010) "Movie" y=2010`}},
		{name: "movie folder with scene-style file name", paths: []string{"The Matrix (1999)/The.Matrix.1999.1080p.BluRay.x264-GRP.mkv"}, top: 1, files: 1,
			want: []string{`movie d:The Matrix (1999) "The Matrix" y=1999`}},
		{name: "two loose files in the root are two movies", paths: []string{"Some.Movie.2011.720p.mkv", "Another Movie (2012).avi"}, top: 2, files: 2,
			want: []string{`movie f:Some Movie (2011) "Some Movie" y=2011`, `movie f:Another Movie (2012) "Another Movie" y=2012`}},
		{name: "loose versions in the root are one movie", paths: []string{"Movie.2010.2160p.REMUX.mkv", "Movie.2010.1080p.mkv"}, top: 1, files: 2},
		{name: "deep collection", paths: []string{"Franchises/Space/Alien (1979)/Alien (1979).mkv", "Franchises/Space/Aliens (1986)/Aliens (1986).mkv"}, top: 2, files: 2,
			want: []string{`movie d:Franchises/Space/Alien (1979) "Alien" y=1979`}},
		{name: "collection folder with art and loose movies", paths: []string{"Trilogy/poster.jpg", "Trilogy/One (2001).mkv", "Trilogy/Two (2003).mkv", "Trilogy/Three (2005).mkv"}, top: 3, files: 3},
		{name: "versions with edition and resolution", paths: []string{"Film (2010)/Film (2010) - 720p.mkv", "Film (2010)/Film (2010) {edition-Extended}.mkv", "Film (2010)/Film (2010).mkv"}, top: 1, files: 3,
			want: []string{`  file Film (2010)/Film (2010).mkv`, `  file Film (2010)/Film (2010) - 720p.mkv v="720p"`}},
		{name: "same base name, three extensions", paths: []string{"Dup (2010)/Dup (2010).mkv", "Dup (2010)/Dup (2010).mp4", "Dup (2010)/Dup (2010).avi"}, top: 1, files: 3},
		{name: "parts cd1 cd2 cd3", paths: []string{"Epic (1998)/Epic (1998) cd1.avi", "Epic (1998)/Epic (1998) cd2.avi", "Epic (1998)/Epic (1998) cd3.avi"}, top: 1, files: 3,
			want: []string{`  file Epic (1998)/Epic (1998) cd1.avi p=1`, `  file Epic (1998)/Epic (1998) cd3.avi p=3`}},
		{name: "parts part1 part2 with a version", paths: []string{"Epic (1998)/Epic (1998) - part1.mkv", "Epic (1998)/Epic (1998) - part2.mkv"}, top: 1, files: 2,
			want: []string{`  file Epic (1998)/Epic (1998) - part1.mkv p=1`, `  file Epic (1998)/Epic (1998) - part2.mkv p=2`}},
		{name: "every extra suffix", paths: []string{"Ex (2012)/Ex (2012).mkv", "Ex (2012)/Ex (2012)-trailer.mkv", "Ex (2012)/Ex (2012)-behindthescenes.mkv",
			"Ex (2012)/Ex (2012)-deleted.mkv", "Ex (2012)/Ex (2012)-featurette.mkv", "Ex (2012)/Ex (2012)-interview.mkv", "Ex (2012)/Ex (2012)-scene.mkv", "Ex (2012)/Ex (2012)-short.mkv"},
			top: 1, files: 8, extra: func(t *ttProblemT, items []*Item, _ *scanfw.Report) {
				got := map[string]bool{}
				for _, c := range items[0].Children {
					got[c.Meta.ExtraKind] = true
				}
				for _, k := range []string{"trailer", "behind_the_scenes", "deleted_scene", "featurette", "interview", "scene", "short"} {
					if !got[k] {
						t.Errorf("no extra of kind %s; have %v", k, got)
					}
				}
			}},
		{name: "every extras folder", paths: []string{"Ex (2012)/Ex (2012).mkv", "Ex (2012)/Trailers/a.mkv", "Ex (2012)/Behind The Scenes/b.mkv", "Ex (2012)/Deleted Scenes/c.mkv",
			"Ex (2012)/Featurettes/d.mkv", "Ex (2012)/Interviews/e.mkv", "Ex (2012)/Scenes/f.mkv", "Ex (2012)/Shorts/g.mkv", "Ex (2012)/Extras/h.mkv"},
			top: 1, files: 9, extra: func(t *ttProblemT, items []*Item, _ *scanfw.Report) {
				if n := len(items[0].Children); n != 8 {
					t.Errorf("extras = %d, want 8", n)
				}
			}},
		{name: "extras nested in extras folder", paths: []string{"Ex (2012)/Ex (2012).mkv", "Ex (2012)/Extras/Disc 1/x.mkv", "Ex (2012)/Extras/Disc 2/deeper/y.mkv"}, top: 1, files: 3},
		{name: "extras only folder", paths: []string{"Ex (2012)/Ex (2012)-trailer.mkv"}, top: 0, files: 0,
			report: []string{"orphan_extra Ex (2012)/Ex (2012)-trailer.mkv"}}, // decision 5
		{name: "loose extras-only file in the root", paths: []string{"Alone (2012)-trailer.mkv"}, top: 0, files: 0,
			report: []string{"orphan_extra Alone (2012)-trailer.mkv"}}, // decision 5
		{name: "same-title different-year remakes in one folder", paths: []string{"Remakes/Dune (1984).mkv", "Remakes/Dune (2021).mkv"}, top: 2, files: 2,
			want: []string{`movie f:Remakes/Dune (1984) "Dune" y=1984`, `movie f:Remakes/Dune (2021) "Dune" y=2021`}},
		{name: "same-title different-year remakes in a movie folder without year", paths: []string{"Dune/Dune (1984).mkv", "Dune/Dune (2021).mkv"}, top: 2, files: 2,
			extra: func(t *ttProblemT, items []*Item, _ *scanfw.Report) {
				ys := map[int]bool{}
				for _, it := range items {
					if it.Meta.Year != nil {
						ys[*it.Meta.Year] = true
					}
				}
				if !ys[1984] || !ys[2021] {
					t.Errorf("years %v", ys)
				}
			}},
		{name: "same-title different-year remakes as loose files in the root", paths: []string{"Dune (1984).mkv", "Dune (2021).mkv", "Dune.2021.1080p.mkv"}, top: 2, files: 3},
		{name: "same-title remake inside the movie folder of the first", paths: []string{"Dune (1984)/Dune (1984).mkv", "Dune (1984)/Dune (2021).mkv"}, top: 2, files: 2,
			extra: func(t *ttProblemT, items []*Item, _ *scanfw.Report) {
				for _, it := range items {
					if it.Meta.Year == nil {
						t.Errorf("no year: %+v", it.Meta)
					}
				}
			}},
		{name: "NFO <base>.nfo overrides the name", paths: []string{"Name (2001)/Name (2001).mkv", "Name (2001)/Name (2001).nfo"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"Name (2001)/Name (2001).nfo": nfoOK},
			want: []string{`movie d:Name (2001) "Real Title" y=2001`}},
		{name: "NFO year differs from the folder's: key stays on the path", paths: []string{"Name (1999)/Name (1999).mkv", "Name (1999)/movie.nfo"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"Name (1999)/movie.nfo": nfoOK},
			want: []string{`movie d:Name (1999) "Real Title" y=2001`}},
		{name: "NFO on a loose file", paths: []string{"Loose (2001).mkv", "Loose (2001).nfo"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"Loose (2001).nfo": nfoOK},
			want: []string{`movie f:Loose (2001) "Real Title" y=2001`}},
		{name: "movie.nfo does not leak onto a second movie in the folder", paths: []string{"A (2001)/A (2001).mkv", "A (2001)/B (2002).mkv", "A (2001)/movie.nfo"}, top: 2, files: 2,
			side: scanfw.MapSidecars{"A (2001)/movie.nfo": nfoOK},
			extra: func(t *ttProblemT, items []*Item, _ *scanfw.Report) {
				if b := ttFindItem(items, "movie", "Real Title"); b == nil || b.Key != "d:A (2001)" {
					t.Errorf("NFO went to %+v", b)
				}
				if ttFindItem(items, "movie", "B") == nil {
					t.Errorf("second movie lost its own name")
				}
			}},
		{name: "URL-only NFO gives ids", paths: []string{"U (2015)/U (2015).mp4", "U (2015)/movie.nfo"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"U (2015)/movie.nfo": "https://www.themoviedb.org/movie/12345-u\n"},
			want: []string{`movie d:U (2015) "U" y=2015`},
			extra: func(t *ttProblemT, items []*Item, _ *scanfw.Report) {
				if items[0].Meta.ExternalIDs["tmdb"] != "12345" {
					t.Errorf("ids = %v", items[0].Meta.ExternalIDs)
				}
				if !items[0].NameOnly {
					t.Errorf("URL-only NFO must leave the item name-only")
				}
			}},
		{name: "invalid NFO falls back to the name", paths: []string{"Bad (2001)/Bad (2001).mkv", "Bad (2001)/movie.nfo"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"Bad (2001)/movie.nfo": "\x00\x01 not xml"}, report: []string{"nfo_invalid Bad (2001)/movie.nfo"},
			want: []string{`movie d:Bad (2001) "Bad" y=2001`}},
		{name: "truncated XML NFO", paths: []string{"Bad (2001)/Bad (2001).mkv", "Bad (2001)/movie.nfo"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"Bad (2001)/movie.nfo": "<movie><title>Half"}, want: []string{`movie d:Bad (2001) "Bad" y=2001`}},
		{name: "empty NFO", paths: []string{"Bad (2001)/Bad (2001).mkv", "Bad (2001)/movie.nfo"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"Bad (2001)/movie.nfo": ""}, want: []string{`movie d:Bad (2001) "Bad" y=2001`}},
		{name: "NFO over the size cap", paths: []string{"Big (2001)/Big (2001).mkv", "Big (2001)/movie.nfo"}, top: 1, files: 1,
			side:   scanfw.MapSidecars{"Big (2001)/movie.nfo": "<movie><title>" + strings.Repeat("x", 8<<20) + "</title></movie>"},
			report: []string{"nfo_invalid Big (2001)/movie.nfo"}, want: []string{`movie d:Big (2001) "Big" y=2001`}},
		{name: "tvshow NFO in a movie folder is reported", paths: []string{"W (2001)/W (2001).mkv", "W (2001)/movie.nfo"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"W (2001)/movie.nfo": `<tvshow><title>Show</title></tvshow>`}, report: []string{"nfo_invalid W (2001)/movie.nfo"}},
		{name: "NFO title with markup-ish text stays text", paths: []string{"X (2001)/X (2001).mkv", "X (2001)/movie.nfo"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"X (2001)/movie.nfo": `<movie><title>&lt;script&gt;alert(1)&lt;/script&gt;</title></movie>`}},
		{name: "movie subfolder inside a movie folder is its own movie", paths: []string{"Movie (2010)/Movie (2010).mkv", "Movie (2010)/Bonus Disc/Other (2011).mkv"}, top: 2, files: 2},
		{name: "sub folder without year inside a movie folder", paths: []string{"Movie (2010)/Movie (2010).mkv", "Movie (2010)/Disc 2/movie.mkv"}, top: 2, files: 2},
		{name: "subtitles folder is not a movie", paths: []string{"Movie (2010)/Movie (2010).mkv", "Movie (2010)/Subs/Movie (2010).en.srt", "Movie (2010)/Subs/Movie (2010).fr.srt"}, top: 1, files: 1,
			want: []string{`  file Movie (2010)/Movie (2010).mkv subs=en,fr`}},
		{name: "video inside a Subs folder", paths: []string{"Movie (2010)/Movie (2010).mkv", "Movie (2010)/Subs/Other Film (2001).mkv"}, top: 1, files: 1,
			report: []string{"unexpected_video Movie (2010)/Subs/Other Film (2001).mkv"}}, // decision 5
		{name: "unicode and punctuation", paths: []string{"Amélie (2001)/Amélie (2001).mkv", "千と千尋の神隠し (2001)/千と千尋の神隠し (2001).mkv", "Wall·E (2008)/Wall·E (2008).mkv", "Mr. & Mrs. Smith (2005)/x.mkv"}, top: 4, files: 4},
		{name: "empty and extras-only folders next to a movie", paths: []string{"Empty/", "Movie (2010)/Movie (2010).mkv", "Trailers/t.mkv"}, top: 1, files: 1,
			report: []string{"loose_file Trailers"}},
		{name: "numeric-only names must still get titles", paths: []string{"2012.mkv", "1917.mkv", "(1999).mkv", "[1080p].mkv", "2001 A Space Odyssey (1968).mkv"}, top: -1, files: 5},
		{name: "dot-only separators", paths: []string{"A.B.C.D.2010.mkv", "x...mkv"}, top: -1, files: 2},
		{name: "case-different sibling folders", paths: []string{"movie (2010)/a.mkv", "Movie (2010)/b.mkv"}, top: 2, files: 2},
	}
}

func TestClassifyMoviesScenarios(t *testing.T) { ttRun(t, library.KindMovies, ttMovieScenarios()) }

func ttShowScenarios() []scn {
	return []scn{
		{name: "standard layout", paths: []string{"Show (2010)/Season 01/Show - S01E01 - Pilot.mkv", "Show (2010)/Season 01/Show - S01E02 - Two.mkv", "Show (2010)/Season 02/Show - S02E01.mkv"}, top: 1, files: 3,
			want: []string{`series s:Show (2010) "Show" y=2010`, `  season s:Show (2010)/season:1 "Season 1" i=1`, `  season s:Show (2010)/season:2 "Season 2" i=2`,
				`    episode s:Show (2010)/s1/e1 "Pilot" s=1 i=1`, `    episode s:Show (2010)/s1/e2 "Two" s=1 i=2`, `    episode s:Show (2010)/s2/e1 "Episode 1" s=2 i=1`}},
		{name: "season folder spellings", paths: []string{"S/Season 1/S S01E01.mkv", "S/Series 2/S S02E01.mkv", "S/S03/S S03E01.mkv", "S/Season 04/S S04E01.mkv", "S/Specials/S S00E01.mkv"}, top: 1, files: 5,
			extra: func(t *ttProblemT, items []*Item, _ *scanfw.Report) {
				if n := ttCountKind(items, "season"); n != 5 {
					t.Errorf("seasons = %d", n)
				}
				if ttFindItem(items, "season", "Specials") == nil {
					t.Errorf("no Specials season")
				}
			}},
		{name: "Season 0 and Specials are one season", paths: []string{"S/Season 0/S S00E01.mkv", "S/Specials/S S00E02.mkv"}, top: 1, files: 2,
			extra: func(t *ttProblemT, items []*Item, _ *scanfw.Report) {
				if n := ttCountKind(items, "season"); n != 1 {
					t.Errorf("seasons = %d, want 1", n)
				}
			}},
		{name: "no season folders", paths: []string{"Flat/Flat S01E01.mkv", "Flat/Flat S01E02.mkv", "Flat/Flat S02E01.mkv"}, top: 1, files: 3,
			want: []string{`    episode s:Flat/s1/e1 "Episode 1" s=1 i=1`, `    episode s:Flat/s2/e1 "Episode 1" s=2 i=1`}},
		{name: "season folder number wins over a bare episode number", paths: []string{"S/Season 3/Episode 05.mkv"}, top: 1, files: 1,
			want: []string{`    episode s:S/s3/e5 "Episode 5" s=3 i=5`}},
		{name: "season from the file overrides folder", paths: []string{"S/Season 2/S - S01E05.mkv"}, top: 1, files: 1,
			want: []string{`    episode s:S/s1/e5 "Episode 5" s=1 i=5`}},
		{name: "multi-episode ranges", paths: []string{"S/Season 1/S S01E01-E02.mkv", "S/Season 1/S S01E03E04.mkv", "S/Season 1/S 1x05-06.mkv", "S/Season 1/S S01E07-E09.mkv"}, top: 1, files: 4,
			want: []string{`    episode s:S/s1/e1 "Episodes 1-2" s=1 i=1-2`, `    episode s:S/s1/e3 "Episodes 3-4" s=1 i=3-4`,
				`    episode s:S/s1/e5 "Episodes 5-6" s=1 i=5-6`, `    episode s:S/s1/e7 "Episodes 7-9" s=1 i=7-9`}},
		{name: "overlapping multi-episode files", paths: []string{"S/Season 1/S S01E01-E02.mkv", "S/Season 1/S S01E02.mkv"}, top: 1, files: 2},
		{name: "date based", paths: []string{"D/D - 2023-01-16.mkv", "D/D - 2023-01-15.mkv", "D/D.2022.12.31.mkv"}, top: 1, files: 3,
			report: []string{"date_based_episodes D"}, extra: func(t *ttProblemT, items []*Item, _ *scanfw.Report) {
				if n := ttCountKind(items, "season"); n != 2 {
					t.Errorf("seasons = %d, want 2 (2022, 2023)", n)
				}
			}},
		{name: "date based in a season folder keeps the year season", paths: []string{"D/Season 2023/D - 2023-03-04.mkv"}, top: 1, files: 1,
			want: []string{`    episode s:D/date:2023-03-04 "2023-03-04" s=2023 i=1`}},
		{name: "absolute numbering across season folders", paths: []string{"A/Season 1/[G] A - 001 [720p].mkv", "A/Season 1/[G] A - 002 [720p].mkv", "A/Season 2/[G] A - 026 [720p].mkv"}, top: 1, files: 3,
			report: []string{"absolute_episodes A"}},
		{name: "ambiguous bare number", paths: []string{"S/Season 1/S - 102 - T.mkv"}, top: 1, files: 1,
			report: []string{"ambiguous_episode S/Season 1/S - 102 - T.mkv"}},
		{name: "unparseable files are reported only", paths: []string{"S/Season 1/S S01E01.mkv", "S/Season 1/clip.mkv", "S/Season 1/behind the lens.mkv", "S/final cut.mkv"}, top: 1, files: 1,
			report: []string{"unparsed_episode S/Season 1/clip.mkv", "unparsed_episode S/Season 1/behind the lens.mkv", "unparsed_episode S/final cut.mkv"}},
		{name: "series with nothing parseable", paths: []string{"Junk/a.mkv", "Junk/b.mkv"}, top: 0, files: 0,
			report: []string{"unparsed_episode Junk/a.mkv", "unparsed_episode Junk/b.mkv"}},
		{name: "two series folders with the same title", paths: []string{"Show (2010)/Show S01E01.mkv", "Show (2010) [tvdbid-1]/Show S01E01.mkv"}, top: 2, files: 2,
			report: []string{"duplicate_series Show (2010) [tvdbid-1]"}},
		{name: "case-different series folders", paths: []string{"Show (2010)/Show S01E01.mkv", "show (2010)/Show S01E02.mkv"}, top: 2, files: 2},
		{name: "same series in Show and Show (US) are different", paths: []string{"Show/Show S01E01.mkv", "Show (US)/Show S01E01.mkv"}, top: 2, files: 2},
		{name: "loose files at the shows root", paths: []string{"Show S01E01.mkv", "Show/Show S01E01.mkv"}, top: 1, files: 1,
			report: []string{"loose_file Show S01E01.mkv"}},
		{name: "season folder directly in the root", paths: []string{"Season 1/Show S01E01.mkv", "Season 1/Show S01E02.mkv"}, top: 0, files: 0,
			report: []string{"loose_season_folder Season 1"}, // decision 14
			extra: func(t *ttProblemT, items []*Item, rep *scanfw.Report) {
				if s := ttFindItem(items, "series", "Season 1"); s != nil {
					t.Errorf("a series titled %q was invented from a season folder", s.Meta.Title)
				}
			}},
		{name: "nested show inside show", paths: []string{"Show/Season 1/Show S01E01.mkv", "Show/Spinoff/Season 1/Spinoff S01E01.mkv"}, top: 2, files: 2,
			extra: func(t *ttProblemT, items []*Item, rep *scanfw.Report) {
				if n := ttCountKind(items, "episode"); n != 2 {
					t.Errorf("episodes = %d: the spinoff's S01E01 was folded into the parent's S01E01 as a version", n)
				}
			}, report: []string{"nested_series Show/Spinoff"}}, // decision 13
		{name: "extras under series and season", paths: []string{"S/Extras/making of.mkv", "S/Season 1/S S01E01.mkv", "S/Season 1/Featurettes/cast.mkv", "S/Season 2/S S02E01.mkv", "S/Season 2/Behind The Scenes/x.mkv"}, top: 1, files: 5,
			extra: func(t *ttProblemT, items []*Item, _ *scanfw.Report) {
				if n := ttCountKind(items, "extra"); n != 3 {
					t.Errorf("extras = %d", n)
				}
			}},
		{name: "extras for a season with no episodes", paths: []string{"S/Season 1/S S01E01.mkv", "S/Season 9/Extras/x.mkv"}, top: 1, files: 2},
		{name: "show with only extras", paths: []string{"S/Extras/x.mkv"}, top: -1, files: 1},
		{name: "episode versions", paths: []string{"S/Season 1/S S01E01 - 1080p.mkv", "S/Season 1/S S01E01 - 720p.mkv", "S/Season 1/S S01E01.mkv"}, top: 1, files: 3,
			extra: func(t *ttProblemT, items []*Item, _ *scanfw.Report) {
				if n := ttCountKind(items, "episode"); n != 1 {
					t.Errorf("episodes = %d, want 1", n)
				}
			}},
		{name: "same episode in Season 1 and Season 01", paths: []string{"S/Season 1/S S01E01.mkv", "S/Season 01/S S01E01.mkv"}, top: 1, files: 2},
		{name: "episode, three extensions of one base name", paths: []string{"S/Season 1/S S01E01.mkv", "S/Season 1/S S01E01.mp4", "S/Season 1/S S01E01.avi"}, top: 1, files: 3},
		{name: "episode parts", paths: []string{"S/Season 1/S S01E01 cd1.mkv", "S/Season 1/S S01E01 cd2.mkv"}, top: 1, files: 2,
			want: []string{`      file S/Season 1/S S01E01 cd1.mkv p=1`, `      file S/Season 1/S S01E01 cd2.mkv p=2`}},
		{name: "episode NFO rescues an unparseable name", paths: []string{"S/Season 1/clip.mkv", "S/Season 1/clip.nfo"}, top: 1, files: 1,
			want: []string{`    episode s:S/s1/e7 "Named" s=1 i=7`}, // decision 15
			side: scanfw.MapSidecars{"S/Season 1/clip.nfo": `<episodedetails><title>Named</title><season>1</season><episode>7</episode></episodedetails>`}},
		{name: "NFO episode numbers conflicting with the name", paths: []string{"S/Season 1/S S01E01.mkv", "S/Season 1/S S01E01.nfo", "S/Season 1/S S01E02.mkv", "S/Season 1/S S01E02.nfo"}, top: 1, files: 2,
			// Decision 13: the same S/E from two files are versions of one
			// episode, reported as duplicate_episode with both paths.
			report: []string{"duplicate_episode S/Season 1/S S01E02.mkv"},
			side: scanfw.MapSidecars{
				"S/Season 1/S S01E01.nfo": `<episodedetails><title>A</title><season>1</season><episode>5</episode></episodedetails>`,
				"S/Season 1/S S01E02.nfo": `<episodedetails><title>B</title><season>1</season><episode>5</episode></episodedetails>`},
			extra: func(t *ttProblemT, items []*Item, _ *scanfw.Report) {
				if n := ttCountKind(items, "episode"); n != 1 {
					t.Errorf("two files whose NFOs both claim S01E05 became %d episode(s), want 1 with two versions", n)
				}
			}},
		{name: "invalid episode NFO", paths: []string{"S/Season 1/S S01E01.mkv", "S/Season 1/S S01E01.nfo"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"S/Season 1/S S01E01.nfo": "garbage"}, report: []string{"nfo_invalid S/Season 1/S S01E01.nfo"},
			want: []string{`    episode s:S/s1/e1 "Episode 1" s=1 i=1`}},
		{name: "invalid tvshow NFO", paths: []string{"S/tvshow.nfo", "S/Season 1/S S01E01.mkv"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"S/tvshow.nfo": "<tvshow>"}, want: []string{`series s:S "S"`}},
		{name: "tvshow NFO overrides title", paths: []string{"folder/tvshow.nfo", "folder/Season 1/x S01E01.mkv"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"folder/tvshow.nfo": `<tvshow><title>Real Show</title><year>1999</year></tvshow>`},
			want: []string{`series s:folder "Real Show" y=1999`}},
		{name: "video inside a Subs folder", paths: []string{"S/Season 1/S S01E01.mkv", "S/Season 1/Subs/S S01E02.mkv"}, top: 1, files: 1,
			report: []string{"unexpected_video S/Season 1/Subs/S S01E02.mkv"}}, // decision 5
		{name: "unicode series", paths: []string{"进击的巨人/Season 1/进击的巨人 S01E01.mkv", "Pokémon (1997)/Pokémon S01E01.mkv"}, top: 2, files: 2},
		{name: "deep transparent folders", paths: []string{"S/Disc 1/Part A/S S01E01.mkv", "S/Disc 2/S S01E02.mkv"}, top: 1, files: 2},
		{name: "episode 0 and big numbers", paths: []string{"S/Season 1/S S01E00.mkv", "S/Season 1/S S01E999.mkv", "S/Season 99/S S99E01.mkv"}, top: 1, files: 3},
		{name: "empty series folder and junk", paths: []string{"Empty/", "Empty2/poster.jpg"}, top: 0, files: 0},
	}
}

func TestClassifyShowsScenarios(t *testing.T) { ttRun(t, library.KindShows, ttShowScenarios()) }

func ttYouTubeScenarios() []scn {
	const ch = "Chan [UCabcdefghijklmnopqrstuv]"
	return []scn{
		{name: "channel with id", paths: []string{ch + "/20230301 - Third [wxyzABCDEFG].mkv"}, top: 1, files: 1,
			extra: func(t *ttProblemT, items []*Item, _ *scanfw.Report) {
				if items[0].Meta.ExternalIDs["youtube"] != "UCabcdefghijklmnopqrstuv" {
					t.Errorf("channel ids = %v", items[0].Meta.ExternalIDs)
				}
			}},
		{name: "channel without id", paths: []string{"Plain/Some Video [wxyzABCDEFG].mkv"}, top: 1, files: 1,
			want: []string{`channel c:Plain "Plain"`}},
		{name: "year subfolders and playlists group only", paths: []string{"C/2022/a [dQw4w9WgXcQ].mkv", "C/2023/Playlist One/b [9bZkp7q19f0].mkv", "C/c [kJQP7kiw5Fk].mkv"}, top: 1, files: 3,
			extra: func(t *ttProblemT, items []*Item, _ *scanfw.Report) {
				if n := len(items[0].Children); n != 3 {
					t.Errorf("videos = %d", n)
				}
			}},
		{name: "videos without info.json use the file name", paths: []string{"C/20240105 - Some Video [wxyzABCDEFG].mkv", "C/No Id Here.mp4"}, top: 1, files: 2,
			want: []string{`  video c:C/vf:No Id Here "No Id Here"`}},
		{name: "channel-level info.json", paths: []string{"C/C.info.json", "C/x [wxyzABCDEFG].mkv"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"C/C.info.json": `{"id":"UC0123456789ABCDEFGHIJ_-","_type":"playlist","title":"C - Videos","channel":"Real Channel","channel_id":"UC0123456789ABCDEFGHIJ_-"}`},
			want: []string{`channel c:C "Real Channel"`}},
		{name: "invalid video info.json", paths: []string{"C/x [wxyzABCDEFG].mkv", "C/x [wxyzABCDEFG].info.json"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"C/x [wxyzABCDEFG].info.json": "{{{"}, report: []string{"infojson_invalid C/x [wxyzABCDEFG].info.json"}},
		{name: "invalid channel info.json", paths: []string{"C/C.info.json", "C/x [wxyzABCDEFG].mkv"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"C/C.info.json": "[]"}, report: []string{"infojson_invalid C/C.info.json"}},
		{name: "info.json over the size cap", paths: []string{"C/x [wxyzABCDEFG].mkv", "C/x [wxyzABCDEFG].info.json"}, top: 1, files: 1,
			side:   scanfw.MapSidecars{"C/x [wxyzABCDEFG].info.json": `{"id":"wxyzABCDEFG","title":"` + strings.Repeat("a", 40<<20) + `"}`},
			report: []string{"infojson_invalid C/x [wxyzABCDEFG].info.json"}},
		{name: "info.json id wins over the name", paths: []string{"C/x [wxyzABCDEFG].mkv", "C/x [wxyzABCDEFG].info.json"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"C/x [wxyzABCDEFG].info.json": `{"id":"ZZZZZZZZZZZ","title":"Real","extractor_key":"Youtube"}`},
			want: []string{`  video c:C/v:ZZZZZZZZZZZ "Real"`}},
		{name: "other extractor ids give identity only", paths: []string{"C/clip.mp4", "C/clip.info.json"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"C/clip.info.json": `{"id":"12345","title":"Vimeo Clip","extractor_key":"Vimeo"}`},
			extra: func(t *ttProblemT, items []*Item, _ *scanfw.Report) {
				if v := items[0].Children[0]; v.Meta.ExternalIDs["youtube"] != "" {
					t.Errorf("non-YouTube id stored as a youtube id: %v", v.Meta.ExternalIDs)
				}
			}},
		{name: "two channels with the same name", paths: []string{"Chan/a [dQw4w9WgXcQ].mkv", "Chan [UCabcdefghijklmnopqrstuv]/b [9bZkp7q19f0].mkv"}, top: 2, files: 2},
		{name: "same video id in two channels", paths: []string{"One/x [dQw4w9WgXcQ].mkv", "Two/x [dQw4w9WgXcQ].mkv"}, top: 2, files: 2,
			extra: func(t *ttProblemT, items []*Item, _ *scanfw.Report) {
				for _, c := range items {
					if len(c.Children) != 1 {
						t.Errorf("channel %s has %d videos", c.Meta.Title, len(c.Children))
					}
				}
			}},
		{name: "same video id twice in one channel is two versions", paths: []string{"C/x [dQw4w9WgXcQ].mkv", "C/2023/x [dQw4w9WgXcQ].mp4"}, top: 1, files: 2},
		{name: "same base name, three extensions", paths: []string{"C/x [dQw4w9WgXcQ].mkv", "C/x [dQw4w9WgXcQ].mp4", "C/x [dQw4w9WgXcQ].webm"}, top: 1, files: 3},
		{name: "videos at the library root", paths: []string{"x [dQw4w9WgXcQ].mkv", "y.mp4", "C/z [9bZkp7q19f0].mkv"}, top: 1, files: 1,
			report: []string{"loose_file x [dQw4w9WgXcQ].mkv", "loose_file y.mp4"}},
		{name: "channel with only images", paths: []string{"C/poster.jpg", "C/banner.png"}, top: 0, files: 0},
		{name: "case-different channel folders", paths: []string{"chan/a [dQw4w9WgXcQ].mkv", "Chan/b [9bZkp7q19f0].mkv"}, top: 2, files: 2},
		{name: "ids that do not look like ids", paths: []string{"C/Title [short].mkv", "C/Title [has space 1].mkv", "C/Title [wxyz*BCDEFG].mkv"}, top: 1, files: 3},
		{name: "video with empty info.json title", paths: []string{"C/x [wxyzABCDEFG].mkv", "C/x [wxyzABCDEFG].info.json"}, top: 1, files: 1,
			side: scanfw.MapSidecars{"C/x [wxyzABCDEFG].info.json": `{"id":"wxyzABCDEFG","title":"   "}`}},
		{name: "thumbnails and subtitles", paths: []string{"C/x [wxyzABCDEFG].mkv", "C/x [wxyzABCDEFG].jpg", "C/x [wxyzABCDEFG].en.srt"}, top: 1, files: 1},
	}
}

func TestClassifyYouTubeScenarios(t *testing.T) {
	ttRun(t, library.KindYouTube, ttYouTubeScenarios())
}

// ---------------------------------------------------------------- random trees

var ttMovieNames = []string{
	"Movie (2010)", "Movie (2011)", "The.Movie.2010.1080p.BluRay.x264-GRP", "Dune (1984)", "Dune (2021)", "Amélie (2001)", "2012", "(1999)", "[1080p]", " x ", "A", "...", "-", "movie",
	"Movie (2010) - 1080p", "Movie (2010) - 4K", "Movie (2010) cd1", "Movie (2010) cd2", "Movie (2010)-trailer", "Movie (2010)-featurette", "Movie (2010) {edition-Extended}",
	"Movie (2010) [imdbid-tt0000001]", "Ünïcode (2020)", "名前 (2019)", "Sample", "Show S01E01", "x S01E02-E03", "x - 102", "-Dash", "a/b",
}

var ttShowNames = []string{
	"Show S01E01", "Show S01E02", "Show - S01E01 - Pilot", "Show S02E01", "Show S01E01-E02", "Show S01E03E04", "Show 1x05", "Show 1x05-06", "Show - 2023-01-15", "Show.2023.01.16",
	"[G] Show - 012 [720p]", "Show - 102", "Episode 5", "E07", "clip", "final cut", "Show S01E01 - 1080p", "Show S01E01 - 720p", "Show S01E01 cd1", "Show S00E01", "Show S99E999",
	"Show S01E00", "2012", "1917", "S01E01", "Show Season 1 Episode 2", "Show - Ep3", "x", " x ", "Show S01E01-E01",
}

var ttChanNames = []string{
	"20230101 - A [dQw4w9WgXcQ]", "20230102 - B [9bZkp7q19f0]", "No Id", "Title [short]", "20231301 - Bad Date [kJQP7kiw5Fk]", "x [dQw4w9WgXcQ]", "2012", "(1999)", " x ",
	"[wxyzABCDEFG]", "Ünï [Zz9Yy8Xx7Ww]", "A - B - C", "20230101", "Video (2020)",
}

var ttDirNames = []string{
	"Season 1", "Season 01", "Season 2", "Specials", "Season 0", "Series 3", "S04", "Extras", "Trailers", "Behind The Scenes", "Featurettes", "2022", "2023", "Disc 1", "Collection",
	"Movie (2010)", "Movie (2011)", "Dune", "Show", "Show (2010)", "Chan [UCabcdefghijklmnopqrstuv]", "Plain", "Ünï", "Samples", "Extra", "Season", "S", "Dune (1984)", "Dune (2021)", "Alien",
}

var ttExts = []string{"mkv", "mp4", "avi", "mkv", "mkv", "m2ts", "MKV", "webm"}

// ttRandomTree builds a seeded random tree mixing every name shape. Paths are
// deduplicated case-insensitively so the tree is also valid on case-folding
// systems; case-only collisions have their own scenarios.
func ttRandomTree(r *rand.Rand, kind string, n int) ([]string, scanfw.MapSidecars) {
	names := ttMovieNames
	switch kind {
	case library.KindShows:
		names = ttShowNames
	case library.KindYouTube:
		names = ttChanNames
	}
	seen := map[string]bool{}
	var paths []string
	side := scanfw.MapSidecars{}
	add := func(p string) {
		if seen[strings.ToLower(p)] {
			return
		}
		seen[strings.ToLower(p)] = true
		paths = append(paths, p)
	}
	for i := 0; i < n; i++ {
		depth := r.Intn(4)
		var parts []string
		for d := 0; d < depth; d++ {
			parts = append(parts, ttDirNames[r.Intn(len(ttDirNames))])
		}
		name := strings.ReplaceAll(names[r.Intn(len(names))], "/", "_")
		base := name
		file := base + "." + ttExts[r.Intn(len(ttExts))]
		dir := strings.Join(parts, "/")
		join := func(f string) string {
			if dir == "" {
				return f
			}
			return dir + "/" + f
		}
		add(join(file))
		switch r.Intn(12) {
		case 0:
			add(join(base + ".en.srt"))
		case 1:
			add(join("poster.jpg"))
		case 2:
			add(join(base + ".nfo"))
			switch r.Intn(5) {
			case 0:
				side[join(base+".nfo")] = `<movie><title>From NFO</title><year>2001</year></movie>`
			case 1:
				side[join(base+".nfo")] = `<episodedetails><title>E</title><season>1</season><episode>` + fmt.Sprint(r.Intn(4)) + `</episode></episodedetails>`
			case 2:
				side[join(base+".nfo")] = "junk"
			case 3:
				side[join(base+".nfo")] = "https://www.imdb.com/title/tt0000001/"
			default:
				side[join(base+".nfo")] = `<tvshow><title>T</title></tvshow>`
			}
		case 3:
			add(join(base + ".info.json"))
			side[join(base+".info.json")] = fmt.Sprintf(`{"id":"%011d","title":"J%d","extractor_key":"Youtube"}`, r.Intn(3), r.Intn(5))
		case 4:
			add(join("movie.nfo"))
			side[join("movie.nfo")] = `<movie><title>Folder NFO</title></movie>`
		case 5:
			add(join("tvshow.nfo"))
			side[join("tvshow.nfo")] = `<tvshow><title>Show NFO</title></tvshow>`
		}
	}
	return paths, side
}

func TestClassifyRandomTrees(t *testing.T) {
	iters := 400
	if testing.Short() {
		iters = 80
	}
	for _, kind := range []string{library.KindMovies, library.KindShows, library.KindYouTube} {
		t.Run(kind, func(t *testing.T) {
			for seed := int64(1); seed <= int64(iters); seed++ {
				r := rand.New(rand.NewSource(seed))
				paths, side := ttRandomTree(r, kind, 3+r.Intn(40))
				root := BuildTree(paths...)
				rep := &scanfw.Report{}
				var bad []string
				items := ttSafeClassify(t, kind, root, side, rep)
				ttCheckPlan(func(f string, a ...any) {
					bad = append(bad, fmt.Sprintf(f, a...))
				}, root, items, rep)
				if len(bad) > 0 {
					sort.Strings(paths)
					t.Errorf("seed %d: %s\npaths:\n%s", seed, strings.Join(bad, "\n"), strings.Join(paths, "\n"))
					return
				}
			}
		})
	}
}
