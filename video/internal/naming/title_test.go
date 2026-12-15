package naming

import (
	"reflect"
	"testing"
)

func TestClassifyAndIgnore(t *testing.T) {
	classes := map[string]FileClass{
		"Movie.mkv": ClassVideo, "a/b/Movie.M2TS": ClassVideo, "x.ts": ClassVideo,
		"Movie.en.srt": ClassSubtitle, "m.sup": ClassSubtitle, "poster.JPG": ClassImage,
		"movie.nfo": ClassNFO, "Title [id].info.json": ClassInfoJSON, "x.json": ClassUnknown,
		"README": ClassUnknown, ".mkv": ClassUnknown, "": ClassUnknown,
	}
	for in, want := range classes {
		if got := Classify(in); got != want {
			t.Errorf("Classify(%q) = %q, want %q", in, got, want)
		}
	}
	ignored := map[string]bool{
		".DS_Store": true, "._Movie.mkv": true, "@eaDir": true, "#recycle": true,
		"$RECYCLE.BIN": true, "System Volume Information": true, "lost+found": true,
		"movie-sample.mkv": true, "Sample": true, "Movie.SAMPLE.mkv": true,
		"Samples.mkv": false, "The Matrix (1999).mkv": false, MarkerIgnore: true,
	}
	for in, want := range ignored {
		if got := IsIgnoredName(in); got != want {
			t.Errorf("IsIgnoredName(%q) = %v, want %v", in, got, want)
		}
	}
	if !IsIgnoredPath("Movies/@eaDir/x.jpg") || IsIgnoredPath("Movies/Heat (1995)/Heat.mkv") {
		t.Error("IsIgnoredPath")
	}
}

func TestCleanTitle(t *testing.T) {
	tests := []struct {
		in   string
		want Title
	}{
		{"The.Matrix.1999.1080p.BluRay.x264-GROUP", Title{Title: "The Matrix", Year: 1999, Resolution: "1080p"}},
		{"The.Matrix.1999.1080p.BluRay.x264-GROUP.mkv", Title{Title: "The Matrix", Year: 1999, Resolution: "1080p"}},
		{"2001 A Space Odyssey (1968)", Title{Title: "2001 A Space Odyssey", Year: 1968}},
		{"1917 (2019)", Title{Title: "1917", Year: 2019}},
		{"1917", Title{Title: "1917"}},
		{"Blade Runner 2049 (2017)", Title{Title: "Blade Runner 2049", Year: 2017}},
		{"Blade.Runner.2049.2017.2160p.UHD.BluRay", Title{Title: "Blade Runner 2049", Year: 2017, Resolution: "2160p"}},
		{"S.W.A.T.2017", Title{Title: "S.W.A.T.", Year: 2017}},
		{"Mr. Robot", Title{Title: "Mr. Robot"}},
		{"Heat (1995) [imdbid-tt0113277]", Title{Title: "Heat", Year: 1995, IDs: IDs{"imdb": "tt0113277"}}},
		{"Heat (1995) {imdb-tt0113277} {tmdb-949}", Title{Title: "Heat", Year: 1995, IDs: IDs{"imdb": "tt0113277", "tmdb": "949"}}},
		{"Show (2010) [tvdbid-1234]", Title{Title: "Show", Year: 2010, IDs: IDs{"tvdb": "1234"}}},
		{"Show {tvdb-1234}", Title{Title: "Show", IDs: IDs{"tvdb": "1234"}}},
		{"Heat 1995 tt0113277", Title{Title: "Heat", Year: 1995, IDs: IDs{"imdb": "tt0113277"}}},
		{"Movie [tmdbid-603]", Title{Title: "Movie", IDs: IDs{"tmdb": "603"}}},
		{"Movie.2010.Directors.Cut.720p", Title{Title: "Movie", Year: 2010, Edition: "Directors Cut", Resolution: "720p"}},
		{"Movie (2010) {edition-Extended}", Title{Title: "Movie", Year: 2010, Edition: "Extended"}},
		{"The Extended Family", Title{Title: "The Extended Family"}},
		{"The French Connection (1971)", Title{Title: "The French Connection", Year: 1971}},
		{"Movie.Extended.1080p", Title{Title: "Movie", Edition: "Extended", Resolution: "1080p"}},
		{"The Office (US) (2005)", Title{Title: "The Office (US)", Year: 2005}},
		{"Spider-Man.2002.PROPER.DVDRip", Title{Title: "Spider-Man", Year: 2002}},
		{"Mission Impossible - Fallout (2018)", Title{Title: "Mission Impossible - Fallout", Year: 2018}},
		{"[Group] Some Show", Title{Title: "Some Show"}},
		{"Movie_Name_2004_DVDRip_XviD", Title{Title: "Movie Name", Year: 2004}},
		{"Movie.2010.DDP5.1.H.264", Title{Title: "Movie", Year: 2010}},
		{"2012 (2009)", Title{Title: "2012", Year: 2009}},
		{"Movie 1850", Title{Title: "Movie 1850"}},
		{"1080p", Title{Title: "1080p"}},
		{"", Title{}},
		{"Fast & Furious 6 (2013)", Title{Title: "Fast & Furious 6", Year: 2013}},
		{"Amélie.2001.FRENCH.1080p", Title{Title: "Amélie", Year: 2001, Resolution: "1080p"}},
		{"Movie (2010) - 1080p", Title{Title: "Movie", Year: 2010, Resolution: "1080p"}},
	}
	for _, tt := range tests {
		if got := CleanTitle(tt.in); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("CleanTitle(%q) = %+v, want %+v", tt.in, got, tt.want)
		}
	}
}

func FuzzAll(f *testing.F) {
	for _, s := range []string{"The.Matrix.1999.1080p", "Show S01E02-03", "[a](b){c", "\xff\xfe(", "season01-poster.jpg"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		CleanTitle(s)
		ParseMovieFile(s)
		ParseMovieFolder(s)
		GroupMovieFolder(s, []string{s, s + "-cd1.mkv", "x"})
		ParseEpisode(s, EpisodeHints{Season: intp(1)})
		ParseEpisode(s, EpisodeHints{})
		ParseSeasonFolder(s)
		ParseSeriesFolder(s)
		ParseYouTubeVideo(s)
		ParseChannelFolder(s)
		YearFolder(s)
		ParseSubtitle(s, s+".en.srt")
		ParseArtwork(s, s+"-poster.jpg")
		ParseArtwork("", s)
		IsIgnoredPath(s)
		NormalizeLanguage(s)
		ExtraFolderKind(s)
	})
}
