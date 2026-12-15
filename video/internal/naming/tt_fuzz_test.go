package naming

import (
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

// Property checks shared by the fuzz targets and the regression table.

const maxOut = 4*MaxElemBytes + 64

func hasLetterOrDigit(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func okNum(p *int) bool { return p == nil || (*p >= 0 && *p <= 9999) }

func propEpisode(t *testing.T, path string, hint *int) {
	t.Helper()
	h := EpisodeHints{Season: hint}
	e := ParseEpisode(path, h)
	if e2 := ParseEpisode(path, h); !reflect.DeepEqual(e, e2) {
		t.Fatalf("ParseEpisode(%q) not deterministic: %+v vs %+v", path, e, e2)
	}
	for _, s := range []string{e.SeriesName, e.Title, e.AirDate, e.Version} {
		if !utf8.ValidString(s) {
			t.Fatalf("ParseEpisode(%q): invalid UTF-8 in %+v", path, e)
		}
		if len(s) > maxOut {
			t.Fatalf("ParseEpisode(%q): output of %d bytes", path, len(s))
		}
	}
	if !okNum(e.Season) || !okNum(e.Episode) || !okNum(e.EndEpisode) || !okNum(e.Absolute) {
		t.Fatalf("ParseEpisode(%q): number out of range: %+v", path, e)
	}
	if e.OK() != (e.Form != FormNone) || e.OK() && e.Confidence == ConfidenceNone {
		t.Fatalf("ParseEpisode(%q): inconsistent form/confidence: %+v", path, e)
	}
	if e.EndEpisode != nil && (e.Episode == nil || *e.EndEpisode <= *e.Episode) {
		t.Fatalf("ParseEpisode(%q): end episode not after start: %+v", path, e)
	}
	if e.Form == FormDate {
		if len(e.AirDate) != 10 || e.AirDate[4] != '-' || e.AirDate[7] != '-' {
			t.Fatalf("ParseEpisode(%q): bad air date %q", path, e.AirDate)
		}
		if _, err := time.Parse("2006-01-02", e.AirDate); err != nil {
			t.Fatalf("ParseEpisode(%q): invalid air date %q", path, e.AirDate)
		}
	} else if e.AirDate != "" {
		t.Fatalf("ParseEpisode(%q): air date without date form: %+v", path, e)
	}
	if e.Form == FormSxxEyy || e.Form == FormNxNN {
		if e.Season == nil || e.Episode == nil {
			t.Fatalf("ParseEpisode(%q): form %s without numbers: %+v", path, e.Form, e)
		}
	}
	if e.Part < 0 || e.Part > 99 {
		t.Fatalf("ParseEpisode(%q): part %d", path, e.Part)
	}
}

func propMovie(t *testing.T, m Movie, in string) {
	t.Helper()
	for _, s := range []string{m.Title, m.Version, m.Edition, m.Resolution} {
		if !utf8.ValidString(s) {
			t.Fatalf("%q: invalid UTF-8 in %+v", in, m)
		}
		if len(s) > maxOut {
			t.Fatalf("%q: output of %d bytes", in, len(s))
		}
	}
	for k, v := range m.IDs {
		if !utf8.ValidString(v) || len(v) > 16 || k == "" {
			t.Fatalf("%q: bad id %q=%q", in, k, v)
		}
	}
	if m.Year != 0 && (m.Year < 1900 || m.Year > maxYear) {
		t.Fatalf("%q: year %d", in, m.Year)
	}
	if m.Part < 0 || m.Part > 99 {
		t.Fatalf("%q: part %d", in, m.Part)
	}
}

func propCleanTitle(t *testing.T, in string) {
	t.Helper()
	c := CleanTitle(in)
	if c2 := CleanTitle(in); !reflect.DeepEqual(c, c2) {
		t.Fatalf("CleanTitle(%q) not deterministic", in)
	}
	if !utf8.ValidString(c.Title) || len(c.Title) > maxOut {
		t.Fatalf("CleanTitle(%q): bad title %q", in, c.Title)
	}
	if c.Year != 0 && (c.Year < 1900 || c.Year > maxYear) {
		t.Fatalf("CleanTitle(%q): year %d", in, c.Year)
	}
	if hasLetterOrDigit(stripKnownExt(in)) && strings.TrimSpace(c.Title) == "" {
		t.Fatalf("CleanTitle(%q): empty title", in)
	}
	// Idempotence: re-reading a cleaned title keeps the title.
	if c.Title != "" && !strings.HasSuffix(c.Title, ".") {
		// A title that still ends in a year-like number legitimately loses
		// it on the second pass ("Wonder Woman 1984"), so those are exempt.
		if a := CleanTitle(c.Title); a.Year == 0 && a.Title != c.Title {
			t.Errorf("CleanTitle not idempotent: %.60q -> %.60q -> %.60q", in, c.Title, a.Title)
		}
	}
}

func propGroup(t *testing.T, folder string, files []string) {
	t.Helper()
	gs := GroupMovieFolder(folder, files)
	gs2 := GroupMovieFolder(folder, files)
	if !reflect.DeepEqual(gs, gs2) {
		t.Fatalf("GroupMovieFolder not deterministic")
	}
	in := map[string]int{}
	for _, f := range files {
		in[f]++
	}
	out := map[string]int{}
	for _, g := range gs {
		if !utf8.ValidString(g.Title) || len(g.Title) > maxOut {
			t.Fatalf("bad group title %q", g.Title)
		}
		for _, v := range g.Versions {
			if !utf8.ValidString(v.Label) || len(v.Label) > maxOut {
				t.Fatalf("bad label %q", v.Label)
			}
			if len(v.Files) == 0 {
				t.Fatalf("empty version %+v", v)
			}
			for _, f := range v.Files {
				out[f]++
			}
		}
		for _, e := range g.Extras {
			out[e.File]++
			if !utf8.ValidString(e.Title) || len(e.Title) > maxOut {
				t.Fatalf("bad extra title %q", e.Title)
			}
		}
	}
	for f, n := range out {
		if n > in[f] {
			t.Fatalf("file %q appears %d times in the output, %d in the input", f, n, in[f])
		}
		if IsIgnoredName(f) {
			t.Fatalf("ignored file %q was grouped", f)
		}
	}
	for f, n := range in {
		if !IsIgnoredName(f) && out[f] == 0 {
			t.Fatalf("file %q (x%d) vanished from the output", f, n)
		}
	}
}

func propSubtitle(t *testing.T, vb, cand string) {
	t.Helper()
	s, ok := ParseSubtitle(vb, cand)
	s2, ok2 := ParseSubtitle(vb, cand)
	if s != s2 || ok != ok2 {
		t.Fatalf("ParseSubtitle not deterministic")
	}
	if !ok && s != (Subtitle{}) {
		t.Fatalf("rejected candidate carries data: %+v", s)
	}
	if !utf8.ValidString(s.Title) || !utf8.ValidString(s.Language) || len(s.Title) > maxOut || len(s.Language) > 40 {
		t.Fatalf("ParseSubtitle(%q,%q): bad %+v", vb, cand, s)
	}
	if s.Language != "" {
		if n, ok := NormalizeLanguage(s.Language); !ok || n != s.Language {
			t.Fatalf("ParseSubtitle language %q does not round-trip through NormalizeLanguage (%q,%v)", s.Language, n, ok)
		}
	}
}

func propYouTube(t *testing.T, in string) {
	t.Helper()
	v := ParseYouTubeVideo(in)
	if v != ParseYouTubeVideo(in) {
		t.Fatalf("ParseYouTubeVideo not deterministic")
	}
	if !utf8.ValidString(v.Title) || len(v.Title) > maxOut {
		t.Fatalf("ParseYouTubeVideo(%q): bad title", in)
	}
	if v.VideoID != "" && (len(v.VideoID) != 11 || !allIDChars(v.VideoID)) {
		t.Fatalf("ParseYouTubeVideo(%q): bad id %q", in, v.VideoID)
	}
	if v.UploadDate != "" {
		if _, err := time.Parse("2006-01-02", v.UploadDate); err != nil {
			t.Fatalf("ParseYouTubeVideo(%q): bad date %q", in, v.UploadDate)
		}
	}
	if hasLetterOrDigit(stripKnownExt(in)) && v.Title == "" && v.UploadDate == "" {
		t.Fatalf("ParseYouTubeVideo(%q): empty title", in)
	}
}

// propMisc exercises the remaining entry points.
func propMisc(t *testing.T, in string) {
	t.Helper()
	m := ParseMovieFolder(in)
	propMovie(t, m, in)
	if hasLetterOrDigit(lastElem(in)) && m.Title == "" {
		t.Fatalf("ParseMovieFolder(%q): empty title", in)
	}
	s := ParseSeriesFolder(in)
	if !utf8.ValidString(s.Title) || len(s.Title) > maxOut || (hasLetterOrDigit(lastElem(in)) && s.Title == "") {
		t.Fatalf("ParseSeriesFolder(%q): bad title %q", in, s.Title)
	}
	if n, ok := ParseSeasonFolder(in); ok && (n < 0 || n > 9999) {
		t.Fatalf("ParseSeasonFolder(%q) = %d", in, n)
	}
	if y, ok := YearFolder(in); ok && (y < 1900 || y > maxYear) {
		t.Fatalf("YearFolder(%q) = %d", in, y)
	}
	c := ParseChannelFolder(in)
	if !utf8.ValidString(c.Name) || len(c.Name) > maxOut {
		t.Fatalf("ParseChannelFolder(%q)", in)
	}
	b, e := SplitExt(in)
	if !utf8.ValidString(b) || !utf8.ValidString(e) {
		t.Fatalf("SplitExt(%q) invalid UTF-8", in)
	}
	Classify(in)
	IsIgnoredName(in)
	IsIgnoredPath(in)
	IsSample(in)
	ExtraFolderKind(in)
	a, _ := ParseArtwork("", in)
	if a.Season != nil && (*a.Season < 0 || *a.Season > 9999) {
		t.Fatalf("ParseArtwork(%q): season %d", in, *a.Season)
	}
	if l, ok := NormalizeLanguage(in); ok && (l == "" || !utf8.ValidString(l)) {
		t.Fatalf("NormalizeLanguage(%q) = %q", in, l)
	}
	ParseSubtitleTags(in)
}

var fuzzSeeds = []string{
	"", " ", ".", "..", "/", "//", "a/", "/a", ".mkv", "a.mkv", "S01E01", "s1e1", "1x01", "x264", "1080p",
	"Show.S01E02.Title.1080p.WEB-DL.DDP5.1.H.264-NTb.mkv", "Show - 1x02-03 - Title.mkv", "Show 2023-01-15.mkv",
	"[SubsPlease] Sousou no Frieren - 12 (1080p) [ABCD1234].mkv", "One Piece - 1071.mkv",
	"Movie (2010) - Director's Cut.mkv", "The Matrix (1999) [imdbid-tt0133093].mkv", "Movie.2010.CD1.avi",
	"Movie (2010).en.forced.srt", "20230115 - Title [dQw4w9WgXcQ].mkv", "Season 1/Episode 2.mkv",
	"S99999999999999999999E1", "Show S1E99999999999999999999.mkv", "((((((((", "]]]]]]]]", "[[[[[[[[", "{{{{{{{",
	"\xff\xfe\xfd", "Mo\xffvie (2010).mkv", "日本語 (2001).mkv", "S01E01S01E01S01E01S01E01", "1.1.1.1.1.1.1.1.1",
	"a.b.c.d.e.f.g.h.i.j", "- - - - - -", "-----", "     ", "\x00", "a\x00b", "[1A2B3C4D][E3B2A1C4]",
	"Show.S01E01-E02-E03-E04-E05-E06", "Show S01E01E02E03E04E05E06E07E08", "9-1-1 S01E01", "2023-02-30", "99999999999999999999",
}

func FuzzTTParseEpisode(f *testing.F) {
	for _, s := range fuzzSeeds {
		f.Add(s, 0, false)
		f.Add("Season 2/"+s, 3, true)
	}
	f.Fuzz(func(t *testing.T, path string, hint int, use bool) {
		var h *int
		if use {
			n := hint % 10000
			if n < 0 {
				n = -n
			}
			h = &n
		}
		propEpisode(t, path, h)
	})
}

func FuzzTTParseMovieFile(f *testing.F) {
	for _, s := range fuzzSeeds {
		f.Add(s)
		f.Add("Movie (2010)/Extras/" + s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		m := ParseMovieFile(in)
		propMovie(t, m, in)
		if !reflect.DeepEqual(m, ParseMovieFile(in)) {
			t.Fatalf("not deterministic")
		}
		if m.Extra == ExtraNone && hasLetterOrDigit(lastElem(in)) && m.Title == "" {
			t.Fatalf("ParseMovieFile(%q): empty title", in)
		}
	})
}

func FuzzTTCleanTitle(f *testing.F) {
	for _, s := range fuzzSeeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) { propCleanTitle(t, in) })
}

func FuzzTTGroupMovieFolder(f *testing.F) {
	f.Add("Movie (2010)", "Movie (2010).mkv\nMovie (2010) - cd1.mkv\nMovie (2010)-trailer.mkv\nOther (2001).mkv")
	f.Add("", "")
	f.Add("Heat", "Heat (1995).mkv\nHeat.1995.1080p.mkv\nsample.mkv\n.DS_Store")
	f.Add("Movie", "Movie part a.mkv\nMovie part b.mkv\nMovie part c.mkv\nMovie part d.mkv")
	for _, s := range fuzzSeeds {
		f.Add(s, s+"\n"+s+".mkv\n"+s+" - cd1.mkv")
	}
	f.Fuzz(func(t *testing.T, folder, files string) {
		var fl []string
		if files != "" {
			fl = strings.Split(files, "\n")
		}
		if len(fl) > 200 {
			fl = fl[:200]
		}
		propGroup(t, folder, fl)
	})
}

func FuzzTTParseSubtitle(f *testing.F) {
	f.Add("Movie (2010)", "Movie (2010).en.forced.srt")
	f.Add("Movie", "Movie 2.en.srt")
	for _, s := range fuzzSeeds {
		f.Add(s, s+".en.srt")
		f.Add("Movie", "Movie."+s+".srt")
	}
	f.Fuzz(func(t *testing.T, vb, cand string) {
		propSubtitle(t, vb, cand)
		propSubtitleTags(t, cand)
	})
}

func propSubtitleTags(t *testing.T, tags string) {
	t.Helper()
	s := ParseSubtitleTags(tags)
	if !utf8.ValidString(s.Title) || len(s.Title) > maxOut {
		t.Fatalf("ParseSubtitleTags(%q): bad %+v", tags, s)
	}
}

func FuzzTTParseYouTubeVideo(f *testing.F) {
	for _, s := range fuzzSeeds {
		f.Add(s)
		f.Add("20230115 - " + s + " [dQw4w9WgXcQ].mkv")
	}
	f.Fuzz(func(t *testing.T, in string) { propYouTube(t, in); propMisc(t, in) })
}

// Regression rows: every input here once crashed, hung, or broke a property.
// A bug= option documents a property violation that is still open.
var fuzzRegressions = []struct {
	name, in string
	bug      string
}{
	{"overflowing season", "S99999999999999999999E1", ""},
	{"overflowing episode", "Show S1E99999999999999999999.mkv", ""},
	{"huge digit run", strings.Repeat("9", 5000), ""},
	{"digit run with E", "S" + strings.Repeat("1", 30) + "E" + strings.Repeat("1", 30), ""},
	{"repeated markers", strings.Repeat("S01E01", 400), ""},
	{"repeated marker with dashes", strings.Repeat("S01E01-", 400), ""},
	{"repeated multi-episode", "Show S01" + strings.Repeat("E01", 400), ""},
	{"repeated multi-episode ascending", "Show S01" + func() string {
		var b strings.Builder
		for i := 1; i < 120; i++ {
			b.WriteString("E")
			b.WriteString(itoa(i))
		}
		return b.String()
	}(), ""},
	{"open parens", strings.Repeat("(", 5000), ""},
	{"close parens", strings.Repeat(")", 5000), ""},
	{"open brackets", strings.Repeat("[", 5000), ""},
	{"nested brackets", strings.Repeat("[(", 2500) + strings.Repeat(")]", 2500), ""},
	{"many empty groups", strings.Repeat("[]", 3000), ""},
	{"many groups", strings.Repeat("[a]", 3000), ""},
	{"dots", strings.Repeat(".", 5000), ""},
	{"dot letters", strings.Repeat("a.", 3000), ""},
	{"dot digits", strings.Repeat("1.", 3000), ""},
	{"single letters acronym", strings.Repeat("A.", 3000), ""},
	{"x264 chain", strings.Repeat("x.264.", 2000), ""},
	{"dashes", strings.Repeat("-", 5000), ""},
	{"spaced dashes", strings.Repeat(" - ", 2000), ""},
	{"slashes", strings.Repeat("/", 5000), ""},
	{"deep path", strings.Repeat("Season 1/", 2000) + "05.mkv", ""},
	{"deep path dots", strings.Repeat("../", 2000) + "a.mkv", ""},
	{"invalid utf8", strings.Repeat("\xff", 3000), ""},
	{"invalid utf8 mid-name", "Mo\xffvie (2010)\xc3.mkv", ""},
	{"truncated multibyte at cut", strings.Repeat("a", MaxElemBytes-1) + "日本語", ""},
	{"multibyte at the cut", strings.Repeat("é", 300), ""},
	{"nul bytes", "Show\x00S01E01\x00.mkv", ""},
	{"year run", strings.Repeat("2010 ", 1000), ""},
	{"date run", strings.Repeat("2023-01-15 ", 500), ""},
	{"date digits", strings.Repeat("2023", 1500), ""},
	{"x run", strings.Repeat("1x01", 1000), ""},
	{"e run", strings.Repeat("e1 ", 1000), ""},
	{"episode word run", strings.Repeat("Episode ", 1000), ""},
	{"season word run", strings.Repeat("Season ", 1000), ""},
	{"season 1 episode run", strings.Repeat("Season 1 Episode ", 500), ""},
	{"cd run", strings.Repeat("cd1 ", 1000), ""},
	{"part run", strings.Repeat("Part 1 ", 1000), ""},
	{"edition run", strings.Repeat("Director's Cut ", 500), ""},
	{"weak tag run", strings.Repeat("Extended Unrated ", 500), ""},
	{"id tags", strings.Repeat("[imdbid-tt0133093]", 500), ""},
	{"edition tags", strings.Repeat("{edition-Final Cut}", 500), ""},
	{"video id tags", strings.Repeat("[dQw4w9WgXcQ]", 500), ""},
	{"language tags", "Movie" + strings.Repeat(".en", 3000) + ".srt", ""},
	{"forced tags", "Movie" + strings.Repeat(".forced", 3000) + ".srt", ""},
	{"only extension", ".mkv", ""},
	{"only info.json", ".info.json", ""},
	{"double info.json", ".info.json.info.json", ""},
	{"extension only dots", "...mkv", ""},
	{"emoji", strings.Repeat("🔥", 500), ""},
	{"RTL", strings.Repeat("ש", 400) + " (2010).mkv", ""},
	{"combining marks", "e" + strings.Repeat("́", 600), ""},
	{"max year digits", "Movie (99999999).mkv", ""},
	{"negative looking", "Show S-1E-1.mkv", ""},
	{"trailing slash", "Show/", ""},
	{"only separators", " ._-_. ", ""},
}

func TestTTFuzzRegressions(t *testing.T) {
	for i, r := range fuzzRegressions {
		o := map[string]string{}
		if r.bug != "" {
			o["bug"] = r.bug
		}
		run(t, i, r.name, o, func(t *testing.T) {
			in := r.in
			for _, h := range []*int{nil, intp(0), intp(2), intp(9999)} {
				propEpisode(t, in, h)
				propEpisode(t, "Season 2/"+in, h)
			}
			propMovie(t, ParseMovieFile(in), in)
			propMovie(t, ParseMovieFile("Extras/"+in), in)
			propCleanTitle(t, in)
			propGroup(t, in, []string{in, in + ".mkv", "x/" + in})
			propGroup(t, "Movie (2010)", []string{in, "Movie (2010).mkv", in + " - cd1.mkv"})
			propSubtitle(t, in, in+".en.srt")
			propSubtitle(t, "Movie", in)
			propYouTube(t, in)
			propMisc(t, in)
		})
	}
}

// Hints come from the caller, but ParseEpisode must not turn a nonsensical
// hint into a nonsensical result.
func TestTTEpisodeHintRange(t *testing.T) {
	for _, n := range []int{-1, -1 << 40, 1 << 40, 10000, 1<<63 - 1} {
		n := n
		run(t, 0, itoa(n), map[string]string{}, func(t *testing.T) {
			e := ParseEpisode("Show - 05.mkv", EpisodeHints{Season: &n})
			if e.Season != nil && (*e.Season < 0 || *e.Season > 9999) {
				t.Errorf("season %d echoed from hint %d", *e.Season, n)
			}
		})
	}
}

func TestTTScaling(t *testing.T) {
	gens := map[string]func(n int) string{
		"digits":       func(n int) string { return strings.Repeat("1", n) },
		"open":         func(n int) string { return strings.Repeat("(", n) },
		"brackets":     func(n int) string { return strings.Repeat("[", n/2) + strings.Repeat("]", n/2) },
		"groups":       func(n int) string { return strings.Repeat("[a]", n/3) },
		"dots":         func(n int) string { return strings.Repeat(".", n) },
		"letter dots":  func(n int) string { return strings.Repeat("A.", n/2) },
		"num dots":     func(n int) string { return strings.Repeat("1.", n/2) },
		"S01E01":       func(n int) string { return strings.Repeat("S01E01", n/6) },
		"S01E01 dash":  func(n int) string { return "Show " + strings.Repeat("S01E01-", n/7) },
		"E chain":      func(n int) string { return "Show S01" + strings.Repeat("E01", n/3) },
		"year words":   func(n int) string { return strings.Repeat("2010 ", n/5) },
		"dates":        func(n int) string { return strings.Repeat("2023-01-15 ", n/11) },
		"x run":        func(n int) string { return strings.Repeat("1x01", n/4) },
		"ep words":     func(n int) string { return strings.Repeat("Episode 1 ", n/10) },
		"part words":   func(n int) string { return strings.Repeat("Part 1 ", n/7) },
		"slashes":      func(n int) string { return strings.Repeat("a/", n/2) + "S01E01.mkv" },
		"deep seasons": func(n int) string { return strings.Repeat("Season 1/", n/9) + "05.mkv" },
		"bad utf8":     func(n int) string { return strings.Repeat("\xff", n) },
		"tags":         func(n int) string { return "Movie" + strings.Repeat(".en", n/3) + ".srt" },
		"weak":         func(n int) string { return strings.Repeat("Extended ", n/9) },
		"words":        func(n int) string { return strings.Repeat("word ", n/5) },
		"dashes":       func(n int) string { return strings.Repeat(" - ", n/3) },
		"imdb":         func(n int) string { return strings.Repeat("tt0133093 ", n/10) },
		"ids":          func(n int) string { return strings.Repeat("[tmdbid-1]", n/10) },
		"fullwidth":    func(n int) string { return strings.Repeat("｜", n/3) },
	}
	fns := map[string]func(s string){
		"ParseEpisode":       func(s string) { ParseEpisode(s, EpisodeHints{}) },
		"ParseEpisode hint":  func(s string) { ParseEpisode(s, EpisodeHints{Season: intp(1)}) },
		"ParseMovieFile":     func(s string) { ParseMovieFile(s) },
		"ParseMovieFolder":   func(s string) { ParseMovieFolder(s) },
		"CleanTitle":         func(s string) { CleanTitle(s) },
		"ParseSeriesFolder":  func(s string) { ParseSeriesFolder(s) },
		"ParseSeasonFolder":  func(s string) { ParseSeasonFolder(s) },
		"ParseChannelFolder": func(s string) { ParseChannelFolder(s) },
		"ParseYouTubeVideo":  func(s string) { ParseYouTubeVideo(s) },
		"ParseSubtitle":      func(s string) { ParseSubtitle("Movie", s+".srt") },
		"ParseSubtitle both": func(s string) { ParseSubtitle(s, s+".en.srt") },
		"ParseSubtitleTags":  func(s string) { ParseSubtitleTags(s) },
		"ParseArtwork":       func(s string) { ParseArtwork(s, s+"-poster.jpg") },
		"IsIgnoredPath":      func(s string) { IsIgnoredPath(s) },
		"IsSample":           func(s string) { IsSample(s) },
		"SplitExt":           func(s string) { SplitExt(s) },
		"NormalizeLanguage":  func(s string) { NormalizeLanguage(s) },
		"YearFolder":         func(s string) { YearFolder(s) },
		"ExtraFolderKind":    func(s string) { ExtraFolderKind(s) },
		"GroupMovieFolder":   func(s string) { GroupMovieFolder(s, []string{s, s + ".mkv", s + "-trailer.mkv"}) },
		"GroupMovieFolder 1k": func(s string) {
			GroupMovieFolder("Movie (2010)", []string{s + ".mkv", s + " - cd1.mkv", s + " - cd2.mkv"})
		},
	}
	for fname, fn := range fns {
		for gname, g := range gens {
			small, big := g(1<<10), g(64<<10)
			d1 := bestOf(5, func() { fn(small) })
			d2 := bestOf(5, func() { fn(big) })
			if d2 > 16*d1+ttSlow*3*time.Millisecond || d2 > ttSlow*100*time.Millisecond {
				t.Errorf("%s on %q: 1 KB %v, 64 KB %v", fname, gname, d1, d2)
			}
			if d1 > ttSlow*20*time.Millisecond {
				t.Errorf("%s on %q: 1 KB took %v", fname, gname, d1)
			}
		}
	}
}

func bestOf(n int, f func()) time.Duration {
	best := time.Duration(1 << 62)
	for i := 0; i < n; i++ {
		s := time.Now()
		f()
		if d := time.Since(s); d < best {
			best = d
		}
	}
	return best
}

func TestTTNonEmptyTitles(t *testing.T) {
	for _, in := range []string{"1080p.mkv", "x264.mkv", "BluRay.1080p.x264.mkv", "[1080p].mkv", "720p.HDTV.x264.mkv", "WEB-DL.mkv",
		"S01E01.mkv", "2010.mkv", "(2010).mkv", "[2010].mkv", "(2010)", "Proper.mkv", "REPACK.mkv", "x.mkv", "-a-.mkv", "(a).mkv",
		"[Group] .mkv", "[Group] 1080p.mkv", "cd1.mkv", "disc 2.mkv", "Extended.mkv", "Unrated.mkv", "tt0133093.mkv",
		"{edition-Extended}.mkv", "[imdbid-tt0133093] x.mkv", "[tmdbid-1].mkv", "[imdbid-tt0133093].mkv", "(1999) [imdbid-tt0133093].mkv",
		"2160p.UHD.BluRay.mkv", "DVDRip.mkv", "German.mkv", "French.1080p.mkv", "Dual.Audio.mkv", "日本語.mkv", "1.mkv", "0.mkv"} {
		if hasLetterOrDigit(lastElem(in)) {
			if c := CleanTitle(in); strings.TrimSpace(c.Title) == "" {
				t.Errorf("CleanTitle(%q) has an empty title: %+v", in, c)
			}
			if m := ParseMovieFolder(in); m.Title == "" {
				t.Errorf("ParseMovieFolder(%q) has an empty title", in)
			}
			if m := ParseSeriesFolder(in); m.Title == "" {
				t.Errorf("ParseSeriesFolder(%q) has an empty title", in)
			}
		}
	}
}

// ParseEpisode lower-cases the name and then indexes the original with
// offsets found in the lower-cased copy. Runes whose lower case has another
// UTF-8 length (U+0130 "İ", U+212A Kelvin sign, U+2126 Ohm sign, ...) shift
// the offsets and panic with index out of range. "İstanbul" is a real show
// name, so a scan of a Turkish library would crash.
func TestTTLowerCaseLength(t *testing.T) {
	bug := map[string]string{}
	for i, in := range []string{
		"İstanbul S01E02.mkv",
		"İstanbul - 05.mkv",
		"İ S01E02.mkv",
		"Season 1 İ Episode 2",
		"Show \u212a - 05.mkv",
		"Show \u2126 S01E02.mkv",
		"Show Ep 5 İ.mkv",
		"Show - 1x02 - İ.mkv",
		"0000000000000000000000000000000000000000000000000000000000000000000000000000000000000000İ",
		"Season 2/İzmir - 05.mkv",
	} {
		in := in
		run(t, i, in, bug, func(t *testing.T) {
			propEpisode(t, in, nil)
			propEpisode(t, in, intp(2))
		})
	}
}

// CleanTitle keeps or drops a trailing dot depending on what follows it, so a
// cleaned title is not always a fixed point.
func TestTTCleanTitleTrailingDot(t *testing.T) {
	for i, in := range []string{"a0b0. ,", "Title. ,", "Mr. ,", "x0. ,"} {
		in := in
		run(t, i, in, map[string]string{}, func(t *testing.T) {
			c := CleanTitle(in)
			if a := CleanTitle(c.Title); a.Title != c.Title {
				t.Errorf("%q -> %q -> %q", in, c.Title, a.Title)
			}
		})
	}
}

// The Title doc says "never empty for a non-empty input"; a blank base name in
// front of a known extension breaks that.
func TestTTCleanTitleBlankBase(t *testing.T) {
	for i, in := range []string{" .m2v", " .mkv", "  .mp4", "\t.avi"} {
		in := in
		run(t, i, in, map[string]string{}, func(t *testing.T) {
			if c := CleanTitle(in); c.Title == "" {
				t.Errorf("CleanTitle(%q).Title is empty", in)
			}
			if m := ParseMovieFolder(in); m.Title == "" {
				t.Errorf("ParseMovieFolder(%q).Title is empty", in)
			}
		})
	}
}
