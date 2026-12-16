package scan

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
)

// flat renders a plan as sorted lines, one per item and file, for compact
// assertions:
//
//	movie d:film (2010) "Film" 2010
//	  file Film (2010)/a.mkv v="" p=0 subs=en
func flat(items []*Item) []string {
	var out []string
	var rec func(it *Item, depth int)
	rec = func(it *Item, depth int) {
		ind := strings.Repeat("  ", depth)
		line := fmt.Sprintf("%s%s %s %q", ind, it.Kind, it.Key, it.Meta.Title)
		if it.Meta.Year != nil {
			line += fmt.Sprintf(" y=%d", *it.Meta.Year)
		}
		if it.Meta.SeasonNumber != nil && it.Kind == "episode" {
			line += fmt.Sprintf(" s=%d", *it.Meta.SeasonNumber)
		}
		if it.Meta.IndexNumber != nil {
			line += fmt.Sprintf(" i=%d", *it.Meta.IndexNumber)
		}
		if it.Meta.IndexNumberEnd != nil {
			line += fmt.Sprintf("-%d", *it.Meta.IndexNumberEnd)
		}
		if it.Meta.ExtraKind != "" {
			line += " x=" + it.Meta.ExtraKind
		}
		out = append(out, line)
		for _, f := range it.Files {
			var subs []string
			for _, s := range f.Subtitles {
				subs = append(subs, s.Language)
			}
			l := fmt.Sprintf("%s  file %s", ind, f.File.Rel)
			if f.Version != "" {
				l += fmt.Sprintf(" v=%q", f.Version)
			}
			if f.Part != 0 {
				l += fmt.Sprintf(" p=%d", f.Part)
			}
			if len(subs) > 0 {
				l += " subs=" + strings.Join(subs, ",")
			}
			out = append(out, l)
		}
		var art []string
		for _, a := range it.Art {
			art = append(art, a.Kind+"="+a.File.Name)
		}
		if len(art) > 0 {
			sort.Strings(art)
			out = append(out, ind+"  art "+strings.Join(art, " "))
		}
		for _, c := range it.Children {
			rec(c, depth+1)
		}
	}
	for _, it := range items {
		rec(it, 0)
	}
	return out
}

func codes(r *Report) []string {
	var out []string
	for _, e := range r.Entries() {
		out = append(out, e.Code+" "+e.RelPath)
	}
	return out
}

func wantLines(t *testing.T, got []string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("missing line %q in:\n%s", w, strings.Join(got, "\n"))
		}
	}
}

func noLine(t *testing.T, got []string, prefix string) {
	t.Helper()
	for _, g := range got {
		if strings.HasPrefix(strings.TrimSpace(g), prefix) {
			t.Errorf("unexpected line %q", g)
		}
	}
}

func TestMoviesClassifier(t *testing.T) {
	tests := []struct {
		name   string
		paths  []string
		side   MapSidecars
		want   []string
		absent []string
		report []string
	}{
		{
			name:  "movie per folder with subtitles and art",
			paths: []string{"Heat (1995)/Heat (1995).mkv", "Heat (1995)/Heat (1995).en.srt", "Heat (1995)/Heat (1995).es.forced.srt", "Heat (1995)/poster.jpg", "Heat (1995)/fanart.jpg", "Heat (1995)/clearlogo.png"},
			want:  []string{`movie d:Heat (1995) "Heat" y=1995`, `  file Heat (1995)/Heat (1995).mkv subs=en,es`, `  art backdrop=fanart.jpg logo=clearlogo.png poster=poster.jpg`},
		},
		{
			name:  "versions",
			paths: []string{"Film (2010)/Film (2010) - 1080p.mkv", "Film (2010)/Film (2010) - 4K.mkv", "Film (2010)/Film (2010) {edition-Director's Cut}.mkv"},
			want: []string{`movie d:Film (2010) "Film" y=2010`, `  file Film (2010)/Film (2010) - 1080p.mkv v="1080p"`, `  file Film (2010)/Film (2010) - 4K.mkv v="4K"`,
				`  file Film (2010)/Film (2010) {edition-Director's Cut}.mkv v="Director's Cut"`},
		},
		{
			name:  "parts",
			paths: []string{"Old Epic (1998)/Old Epic (1998) cd1.mkv", "Old Epic (1998)/Old Epic (1998) cd2.mkv"},
			want:  []string{`  file Old Epic (1998)/Old Epic (1998) cd1.mkv p=1`, `  file Old Epic (1998)/Old Epic (1998) cd2.mkv p=2`},
		},
		{
			name: "extras by suffix and by folder",
			paths: []string{"Extra Rich (2012)/Extra Rich (2012).mkv", "Extra Rich (2012)/Extra Rich (2012)-trailer.mp4",
				"Extra Rich (2012)/Trailers/Official Teaser.mp4", "Extra Rich (2012)/Behind The Scenes/Making Of.mkv", "Extra Rich (2012)/Extras/Deleted Scene.mkv"},
			want: []string{
				`movie d:Extra Rich (2012) "Extra Rich" y=2012`,
				`  extra d:Extra Rich (2012)/x:Extra Rich (2012)/Extra Rich (2012)-trailer.mp4 "Trailer" x=trailer`,
				`  extra d:Extra Rich (2012)/x:Extra Rich (2012)/Trailers/Official Teaser.mp4 "Official Teaser" x=trailer`,
				`  extra d:Extra Rich (2012)/x:Extra Rich (2012)/Behind The Scenes/Making Of.mkv "Making Of" x=behind_the_scenes`,
				`  extra d:Extra Rich (2012)/x:Extra Rich (2012)/Extras/Deleted Scene.mkv "Deleted Scene" x=other`,
			},
		},
		{
			name:  "loose file in the root",
			paths: []string{"The.Matrix.1999.1080p.BluRay.x264-GROUP.mkv"},
			want:  []string{`movie f:The Matrix (1999) "The Matrix" y=1999`},
		},
		{
			name:  "collection folder of loose movies",
			paths: []string{"Alien Collection/Alien (1979).mkv", "Alien Collection/Aliens (1986).mkv"},
			want:  []string{`movie f:Alien Collection/Alien (1979) "Alien" y=1979`, `movie f:Alien Collection/Aliens (1986) "Aliens" y=1986`},
		},
		{
			name:  "collection folder of movie folders",
			paths: []string{"Alien Collection/Alien (1979)/Alien (1979).mkv", "Alien Collection/Aliens (1986)/Aliens.1986.mkv", "Alien Collection/poster.jpg"},
			want:  []string{`movie d:Alien Collection/Alien (1979) "Alien" y=1979`, `movie d:Alien Collection/Aliens (1986) "Aliens" y=1986`},
		},
		{
			name:  "movie.nfo wins over the name",
			paths: []string{"Bunny (2008)/Bunny (2008).mp4", "Bunny (2008)/movie.nfo"},
			side:  MapSidecars{"Bunny (2008)/movie.nfo": `<movie><title>Big Buck Bunny</title><year>2008</year><plot>Rabbit.</plot><genre>Animation</genre><uniqueid type="imdb">tt1254207</uniqueid><actor><name>Big Buck</name><role>Bunny</role></actor></movie>`},
			want:  []string{`movie d:Bunny (2008) "Big Buck Bunny" y=2008`},
		},
		{
			name:  "URL-only NFO gives ids, name gives title",
			paths: []string{"Url Only (2015)/Url Only (2015).mp4", "Url Only (2015)/movie.nfo"},
			side:  MapSidecars{"Url Only (2015)/movie.nfo": "https://www.themoviedb.org/movie/12345-url-only\n"},
			want:  []string{`movie d:Url Only (2015) "Url Only" y=2015`},
		},
		{
			name:   "invalid NFO is reported",
			paths:  []string{"Bad (2001)/Bad (2001).mkv", "Bad (2001)/movie.nfo"},
			side:   MapSidecars{"Bad (2001)/movie.nfo": "just some words"},
			want:   []string{`movie d:Bad (2001) "Bad" y=2001`},
			report: []string{"nfo_invalid Bad (2001)/movie.nfo"},
		},
		{
			name:  "<base>-poster and <base>.jpg art",
			paths: []string{"Heat (1995)/Heat (1995).mkv", "Heat (1995)/Heat (1995)-fanart.jpg", "Heat (1995)/Heat (1995).jpg", "Heat (1995)/poster.jpg"},
			want:  []string{`  art backdrop=Heat (1995)-fanart.jpg poster=Heat (1995).jpg`},
		},
		{
			name:  "unrelated movie sharing a folder",
			paths: []string{"Movie (2010)/Movie (2010).mkv", "Movie (2010)/Other Film (2001).mkv"},
			want:  []string{`movie d:Movie (2010) "Movie" y=2010`, `movie f:Movie (2010)/Other Film (2001) "Other Film" y=2001`},
		},
		{
			name:   "extras folder outside a movie folder",
			paths:  []string{"Trailers/Something.mkv"},
			absent: []string{"movie"},
			report: []string{"loose_file Trailers"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rep := &Report{}
			got := flat(ClassifyMovies(BuildTree(tc.paths...), tc.side, rep))
			wantLines(t, got, tc.want...)
			for _, a := range tc.absent {
				noLine(t, got, a)
			}
			wantLines(t, codes(rep), tc.report...)
		})
	}
}

func TestMoviesNFOMetadata(t *testing.T) {
	side := MapSidecars{"Bunny (2008)/movie.nfo": `<movie><title>Big Buck Bunny</title><year>2008</year><plot>Rabbit.</plot><genre>Animation</genre><genre>Comedy</genre><studio>Blender</studio><mpaa>G</mpaa><uniqueid type="imdb">tt1254207</uniqueid><actor><name>Big Buck</name><role>Bunny</role></actor><director>Sacha</director></movie>`}
	items := ClassifyMovies(BuildTree("Bunny (2008)/Bunny (2008).mp4", "Bunny (2008)/movie.nfo"), side, &Report{})
	if len(items) != 1 {
		t.Fatalf("items = %d", len(items))
	}
	it := items[0]
	if it.NameOnly || it.Meta.Overview != "Rabbit." || it.Meta.OfficialRating != "G" || it.Meta.ExternalIDs["imdb"] != "tt1254207" {
		t.Errorf("meta = %+v", it.Meta)
	}
	if !slices.Equal(it.Genres, []string{"Animation", "Comedy"}) || !slices.Equal(it.Studios, []string{"Blender"}) {
		t.Errorf("genres %v studios %v", it.Genres, it.Studios)
	}
	var names []string
	for _, c := range it.Credits {
		names = append(names, c.Role+":"+c.Name)
	}
	if !slices.Contains(names, "actor:Big Buck") || !slices.Contains(names, "director:Sacha") {
		t.Errorf("credits = %v", names)
	}
}

func TestShowsClassifier(t *testing.T) {
	tests := []struct {
		name   string
		paths  []string
		side   MapSidecars
		want   []string
		absent []string
		report []string
	}{
		{
			name:  "season folders and specials",
			paths: []string{"Show/Season 01/Show - S01E01 - Pilot.mkv", "Show/Season 01/Show - S01E02.mkv", "Show/Specials/Show - S00E01 - Extra Bit.mkv"},
			want: []string{`series s:Show "Show"`, `  season s:Show/season:0 "Specials" i=0`, `  season s:Show/season:1 "Season 1" i=1`,
				`    episode s:Show/s1/e1 "Pilot" s=1 i=1`, `    episode s:Show/s1/e2 "Episode 2" s=1 i=2`, `    episode s:Show/s0/e1 "Extra Bit" s=0 i=1`},
		},
		{
			name:  "UK series folders",
			paths: []string{"UK Show/Series 2/UK Show - S02E01.mkv"},
			want:  []string{`  season s:UK Show/season:2 "Season 2" i=2`, `    episode s:UK Show/s2/e1 "Episode 1" s=2 i=1`},
		},
		{
			name:  "episodes directly in the series folder",
			paths: []string{"Flat Show/Flat Show S01E01.mkv", "Flat Show/Flat Show S01E02.mkv"},
			want:  []string{`    episode s:Flat Show/s1/e2 "Episode 2" s=1 i=2`},
		},
		{
			name:  "NxNN form",
			paths: []string{"Old/Season 1/Old - 1x02 - Middle.mp4"},
			want:  []string{`    episode s:Old/s1/e2 "Middle" s=1 i=2`},
		},
		{
			name:  "multi-episode file is one item with a range",
			paths: []string{"Show/Season 01/Show - S01E03-E04 - Double.mkv"},
			want:  []string{`    episode s:Show/s1/e3 "Double" s=1 i=3-4`},
		},
		{
			name:  "multi-episode NFO joins titles",
			paths: []string{"Show/Season 01/Show - S01E03-E04 - Double.mkv", "Show/Season 01/Show - S01E03-E04 - Double.nfo"},
			side: MapSidecars{"Show/Season 01/Show - S01E03-E04 - Double.nfo": `<episodedetails><title>Double (1)</title><season>1</season><episode>3</episode></episodedetails>
<episodedetails><title>Double (2)</title><season>1</season><episode>4</episode></episodedetails>`},
			want: []string{`    episode s:Show/s1/e3 "Double (1) / Double (2)" s=1 i=3-4`},
		},
		{
			name:   "date-based episodes: season per year, numbered by date",
			paths:  []string{"Daily/Daily - 2023-01-16.mkv", "Daily/Daily - 2023-01-15.mkv", "Daily/Daily - 2022-12-31.mkv"},
			want:   []string{`  season s:Daily/season:2023 "Season 2023" i=2023`, `    episode s:Daily/date:2023-01-15 "2023-01-15" s=2023 i=1`, `    episode s:Daily/date:2023-01-16 "2023-01-16" s=2023 i=2`, `    episode s:Daily/date:2022-12-31 "2022-12-31" s=2022 i=1`},
			report: []string{"date_based_episodes Daily"},
		},
		{
			name:   "absolute numbering",
			paths:  []string{"Anime/[Group] Anime - 012 [1080p][ABCD1234].mkv"},
			want:   []string{`    episode s:Anime/s1/e12 "Episode 12" s=1 i=12`},
			report: []string{"absolute_episodes Anime"},
		},
		{
			name:   "unparsed episodes are reported, not added",
			paths:  []string{"Messy/Season 1/Messy - S01E01.mkv", "Messy/Season 1/clip.mkv", "Messy/Season 1/final cut v2.mkv"},
			absent: []string{"file Messy/Season 1/clip.mkv", "file Messy/Season 1/final cut v2.mkv"},
			report: []string{"unparsed_episode Messy/Season 1/clip.mkv", "unparsed_episode Messy/Season 1/final cut v2.mkv"},
		},
		{
			name:   "low confidence is reported as ambiguous",
			paths:  []string{"Show/Season 1/Show - 102 - Title.mkv"},
			want:   []string{`    episode s:Show/s1/e2 "Title" s=1 i=2`},
			report: []string{"ambiguous_episode Show/Season 1/Show - 102 - Title.mkv"},
		},
		{
			name:  "episode versions",
			paths: []string{"Show/Season 02/Show - S02E02 - Choices - 1080p.mkv", "Show/Season 02/Show - S02E02 - Choices - 720p.mkv"},
			want:  []string{`      file Show/Season 02/Show - S02E02 - Choices - 1080p.mkv v="1080p"`, `      file Show/Season 02/Show - S02E02 - Choices - 720p.mkv v="720p"`},
		},
		{
			name: "series art, season posters, episode thumbs",
			paths: []string{"Show/poster.jpg", "Show/fanart.jpg", "Show/season01-poster.jpg", "Show/Season 02/poster.jpg",
				"Show/Season 01/Show - S01E01.mkv", "Show/Season 01/Show - S01E01-thumb.jpg", "Show/Season 02/Show - S02E01.mkv"},
			want: []string{`  art backdrop=fanart.jpg poster=poster.jpg`, `    art poster=season01-poster.jpg`, `    art poster=poster.jpg`, `      art thumb=Show - S01E01-thumb.jpg`},
		},
		{
			name:   "loose file at the root and duplicate series",
			paths:  []string{"loose S01E01.mkv", "Show (2010)/Show S01E01.mkv", "Show (2010) [tvdbid-1]/Show S01E01.mkv"},
			want:   []string{`series s:Show (2010) "Show" y=2010`, `series s:Show (2010) [tvdbid-1] "Show" y=2010`},
			report: []string{"loose_file loose S01E01.mkv", "duplicate_series Show (2010) [tvdbid-1]"},
		},
		{
			name:  "series and season extras",
			paths: []string{"Show/Extras/Making Of.mkv", "Show/Season 01/Show - S01E01.mkv", "Show/Season 01/Featurettes/Cast.mkv"},
			want:  []string{`  extra s:Show/x:Show/Extras/Making Of.mkv "Making Of" x=other`, `    extra s:Show/x:Show/Season 01/Featurettes/Cast.mkv "Cast" x=featurette`},
		},
		{
			name:  "tvshow.nfo",
			paths: []string{"Test Show/tvshow.nfo", "Test Show/Test Show S01E01.mkv"},
			side:  MapSidecars{"Test Show/tvshow.nfo": `<tvshow><title>The Test Show</title><year>2019</year><uniqueid type="tvdb">900001</uniqueid></tvshow>`},
			want:  []string{`series s:Test Show "The Test Show" y=2019`},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rep := &Report{}
			got := flat(ClassifyShows(BuildTree(tc.paths...), tc.side, rep))
			wantLines(t, got, tc.want...)
			for _, a := range tc.absent {
				noLine(t, got, a)
			}
			wantLines(t, codes(rep), tc.report...)
		})
	}
}

func TestYouTubeClassifier(t *testing.T) {
	const ch = "Chan [UCabcdefghijklmnopqrstuv]"
	info := func(id, title, date string) string {
		return fmt.Sprintf(`{"id":%q,"title":%q,"upload_date":%q,"description":"About %s.","channel":"Chan","extractor_key":"Youtube","categories":["Science"],"tags":["a","b"]}`, id, title, date, title)
	}
	tests := []struct {
		name   string
		paths  []string
		side   MapSidecars
		want   []string
		absent []string
		report []string
	}{
		{
			name:  "channel with id from the folder",
			paths: []string{ch + "/20230301 - Third [wxyzABCDEFG].mkv"},
			want:  []string{`channel c:Chan [UCabcdefghijklmnopqrstuv] "Chan" `, `  video c:Chan [UCabcdefghijklmnopqrstuv]/v:wxyzABCDEFG "Third" y=2023 `},
		},
		{
			name:  "info.json wins over the name",
			paths: []string{ch + "/20230115 - First [abcdefghijk].mkv", ch + "/20230115 - First [abcdefghijk].info.json"},
			side:  MapSidecars{ch + "/20230115 - First [abcdefghijk].info.json": info("abcdefghijk", "First Video Title", "20230115")},
			want:  []string{`  video c:Chan [UCabcdefghijklmnopqrstuv]/v:abcdefghijk "First Video Title" y=2023 `},
		},
		{
			name:  "year subfolders only group",
			paths: []string{ch + "/2022/20221231 - Review [Hh1_-2Ii3Jj].mkv", ch + "/2023/20230704 - Summer [k9Zx_4Qw-Lp].mkv"},
			want:  []string{`  video c:Chan [UCabcdefghijklmnopqrstuv]/v:Hh1_-2Ii3Jj "Review" y=2022 `, `  video c:Chan [UCabcdefghijklmnopqrstuv]/v:k9Zx_4Qw-Lp "Summer" y=2023 `},
		},
		{
			name:  "thumbnail is thumb and poster; vtt subtitles",
			paths: []string{ch + "/20230220 - Second [lmnopqrsTUV].mkv", ch + "/20230220 - Second [lmnopqrsTUV].webp", ch + "/20230220 - Second [lmnopqrsTUV].en.vtt"},
			want:  []string{`    file ` + ch + `/20230220 - Second [lmnopqrsTUV].mkv subs=en`, `    art poster=20230220 - Second [lmnopqrsTUV].webp thumb=20230220 - Second [lmnopqrsTUV].webp`},
		},
		{
			name:  "channel art",
			paths: []string{ch + "/poster.jpg", ch + "/a [Zz9Yy8Xx7Ww].mkv"},
			want:  []string{`  art poster=poster.jpg`},
		},
		{
			name:  "channel art named after the folder",
			paths: []string{ch + "/" + ch + ".jpg", ch + "/a [Zz9Yy8Xx7Ww].mkv"},
			want:  []string{`  art poster=` + ch + `.jpg`},
		},
		{
			name:  "plain channel without id",
			paths: []string{"Plain Channel/20240105 - Some Video [Zz9Yy8Xx7Ww].mkv"},
			want:  []string{`channel c:Plain Channel "Plain Channel" `},
		},
		{
			name:  "channel-level info.json",
			paths: []string{"Plain/Plain.info.json", "Plain/x [Zz9Yy8Xx7Ww].mkv"},
			side:  MapSidecars{"Plain/Plain.info.json": `{"id":"UC0123456789ABCDEFGHIJ_-","_type":"playlist","title":"Plain - Videos","channel":"Plain Name","channel_id":"UC0123456789ABCDEFGHIJ_-","description":"Desc"}`},
			want:  []string{`channel c:Plain "Plain Name" `},
		},
		{
			name:  "video without id falls back to its path",
			paths: []string{"Chan/My Home Video.mp4"},
			want:  []string{`  video c:Chan/vf:My Home Video "My Home Video" `},
		},
		{
			name:   "invalid info.json is reported",
			paths:  []string{"Chan/x [Zz9Yy8Xx7Ww].mkv", "Chan/x [Zz9Yy8Xx7Ww].info.json"},
			side:   MapSidecars{"Chan/x [Zz9Yy8Xx7Ww].info.json": `{not json`},
			want:   []string{`  video c:Chan/v:Zz9Yy8Xx7Ww "x" `},
			report: []string{"infojson_invalid Chan/x [Zz9Yy8Xx7Ww].info.json"},
		},
		{
			name:   "loose video at the root",
			paths:  []string{"x [Zz9Yy8Xx7Ww].mkv"},
			absent: []string{"channel"},
			report: []string{"loose_file x [Zz9Yy8Xx7Ww].mkv"},
		},
		{
			name:   "channel folder without videos makes no item",
			paths:  []string{"Empty/poster.jpg"},
			absent: []string{"channel"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rep := &Report{}
			got := flat(ClassifyYouTube(BuildTree(tc.paths...), tc.side, rep))
			for i := range got {
				got[i] += " "
			}
			for i := range tc.want {
				if !strings.HasSuffix(tc.want[i], " ") {
					tc.want[i] += " "
				}
			}
			wantLines(t, got, tc.want...)
			for _, a := range tc.absent {
				noLine(t, got, a)
			}
			wantLines(t, codes(rep), tc.report...)
		})
	}
}

func TestYouTubeInfoMetadata(t *testing.T) {
	side := MapSidecars{"C/v [abcdefghiJK].info.json": `{"id":"abcdefghiJK","title":"T","upload_date":"20230115","description":"D","channel":"Chan","extractor_key":"Youtube","categories":["Science"],"tags":["a","b","science"]}`}
	items := ClassifyYouTube(BuildTree("C/v [abcdefghiJK].mkv", "C/v [abcdefghiJK].info.json"), side, &Report{})
	v := items[0].Children[0]
	if v.Meta.Premiered != "2023-01-15" || v.Meta.Overview != "D" || v.Meta.ExternalIDs["youtube"] != "abcdefghiJK" {
		t.Errorf("meta = %+v", v.Meta)
	}
	if !slices.Equal(v.Genres, []string{"Science", "a", "b"}) || !slices.Equal(v.Studios, []string{"Chan"}) {
		t.Errorf("genres %v studios %v", v.Genres, v.Studios)
	}
}

func TestMergeItems(t *testing.T) {
	a := ClassifyShows(BuildTree("Show/Season 1/Show S01E01.mkv"), nil, &Report{})
	b := ClassifyShows(BuildTree("Show/Season 1/Show S01E02.mkv", "Show/Season 2/Show S02E01.mkv"), nil, &Report{})
	got := flat(mergeItems(a, b))
	wantLines(t, got, `series s:Show "Show"`, `    episode s:Show/s1/e1 "Episode 1" s=1 i=1`, `    episode s:Show/s1/e2 "Episode 2" s=1 i=2`, `  season s:Show/season:2 "Season 2" i=2`)
	n := 0
	for _, l := range got {
		if strings.HasPrefix(l, "  season s:Show/season:1 ") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("season 1 appears %d times:\n%s", n, strings.Join(got, "\n"))
	}
}

// TestReportCap: the cap is reserved per severity (decision 17), with a
// share of each kept for the probe and artwork phases.
func TestReportCap(t *testing.T) {
	r := &Report{}
	for i := range maxReportEntries + 10 {
		r.Info("x", fmt.Sprint(i), "m")
	}
	early := reportCap(sevInfo, false)
	e := r.Entries()
	if len(e) != early+1 || e[len(e)-1].Code != CodeTruncated {
		t.Fatalf("entries = %d, last %+v", len(e), e[len(e)-1])
	}
	r.Error("e", "x", "an error still lands")
	r.lateEntries()
	r.Info("late", "x", "a late info still lands")
	e = r.Entries()
	if e[len(e)-2].Code != "e" || e[len(e)-1].Code != "late" {
		t.Fatalf("last entries %+v", e[len(e)-2:])
	}
}

func TestArtworkRelPath(t *testing.T) {
	id := "0123abcd-0000-4000-8000-000000000000"
	if rel, ok := ArtworkRelPath(id, "large"); !ok || rel != "artwork/01/"+id+"-l.jpg" {
		t.Errorf("got %q %v", rel, ok)
	}
	for _, bad := range []string{"../../etc/passwd-0000-4000-8000-00000000", "0123ABCD-0000-4000-8000-000000000000"} {
		if _, ok := ArtworkRelPath(bad, "small"); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}
