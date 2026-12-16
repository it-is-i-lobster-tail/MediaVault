package naming

import (
	"reflect"
	"testing"
)

func TestParseMovieFile(t *testing.T) {
	tests := []struct {
		in   string
		want Movie
	}{
		{"Movie (2010).mkv", Movie{Title: "Movie", Year: 2010}},
		{"Movie (2010) - 1080p.mkv", Movie{Title: "Movie", Year: 2010, Version: "1080p", Resolution: "1080p"}},
		{"Movie (2010) - Director's Cut.mkv", Movie{Title: "Movie", Year: 2010, Version: "Director's Cut", Edition: "Director's Cut"}},
		{"Movie (2010) {edition-Extended}.mkv", Movie{Title: "Movie", Year: 2010, Version: "Extended", Edition: "Extended"}},
		{"Movie (2010) [4K].mkv", Movie{Title: "Movie", Year: 2010, Version: "4K", Resolution: "4K"}},
		{"Movie - 1080p.mkv", Movie{Title: "Movie", Version: "1080p", Resolution: "1080p"}},
		{"Movie - Director's Cut.mkv", Movie{Title: "Movie", Version: "Director's Cut", Edition: "Director's Cut"}},
		{"The.Matrix.1999.1080p.BluRay.x264-GROUP.mkv", Movie{Title: "The Matrix", Year: 1999, Resolution: "1080p"}},
		{"Movie.2010.Directors.Cut.1080p.mkv", Movie{Title: "Movie", Year: 2010, Version: "Directors Cut", Edition: "Directors Cut", Resolution: "1080p"}},
		{"Movie (2010) - cd2.avi", Movie{Title: "Movie", Year: 2010, Part: 2}},
		{"Movie (2010) - Part 1.avi", Movie{Title: "Movie", Year: 2010, Part: 1}},
		{"Movie.2010.CD1.DivX.avi", Movie{Title: "Movie", Year: 2010, Part: 1}},
		{"Movie-cd1.avi", Movie{Title: "Movie", Part: 1}},
		{"Movie disc2.mkv", Movie{Title: "Movie", Part: 2}},
		{"Movie (2010) pt3.mkv", Movie{Title: "Movie", Year: 2010, Part: 3}},
		{"Harry Potter and the Deathly Hallows Part 2 (2011).mkv", Movie{Title: "Harry Potter and the Deathly Hallows Part 2", Year: 2011}},
		{"Movie (2010)-trailer.mkv", Movie{Title: "Movie", Year: 2010, Extra: ExtraTrailer}},
		{"Movie (2010).featurette.mkv", Movie{Title: "Movie", Year: 2010, Extra: ExtraFeaturette}},
		{"Movie (2010)_behindthescenes.mkv", Movie{Title: "Movie", Year: 2010, Extra: ExtraBehindTheScenes}},
		{"Movie (2010) trailer 2.mkv", Movie{Title: "Movie", Year: 2010, Extra: ExtraTrailer}},
		{"Movie-deleted.mkv", Movie{Title: "Movie", Extra: ExtraDeletedScene}},
		{"Movie-scene.mkv", Movie{Title: "Movie", Extra: ExtraScene}},
		{"Movie-short.mkv", Movie{Title: "Movie", Extra: ExtraShort}},
		{"Movie-other.mkv", Movie{Title: "Movie", Extra: ExtraOther}},
		{"Movie-interview.mkv", Movie{Title: "Movie", Extra: ExtraInterview}},
		{"trailer.mkv", Movie{Extra: ExtraTrailer}},
		{"The Interview.mkv", Movie{Title: "The Interview"}},
		{"The Big Short.mkv", Movie{Title: "The Big Short"}},
		{"The Big Short (2015).mkv", Movie{Title: "The Big Short", Year: 2015}},
		{"Movie (2010)/Featurettes/Making of.mkv", Movie{Title: "Making of", Extra: ExtraFeaturette}},
		{"Movie (2010)/Behind The Scenes/x.mkv", Movie{Title: "x", Extra: ExtraBehindTheScenes}},
		{"Movie (2010)/Specials/x.mkv", Movie{Title: "x"}},
	}
	for _, tt := range tests {
		if got := ParseMovieFile(tt.in); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("ParseMovieFile(%q) =\n  %+v, want\n  %+v", tt.in, got, tt.want)
		}
	}
	if got := ParseMovieFolder("The Matrix (1999) [imdbid-tt0133093]"); got.Title != "The Matrix" || got.Year != 1999 || got.IDs["imdb"] != "tt0133093" {
		t.Errorf("ParseMovieFolder = %+v", got)
	}
	for in, want := range map[string]ExtraKind{"Trailers": ExtraTrailer, "behind_the_scenes": ExtraBehindTheScenes,
		"Deleted Scenes": ExtraDeletedScene, "Featurettes": ExtraFeaturette, "Interviews": ExtraInterview,
		"Scenes": ExtraScene, "Shorts": ExtraShort, "Extras": ExtraOther, "Other": ExtraOther, "Specials": ""} {
		if got, _ := ExtraFolderKind(in); got != want {
			t.Errorf("ExtraFolderKind(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGroupMovieFolder(t *testing.T) {
	tests := []struct {
		folder string
		files  []string
		want   []MovieGroup
	}{
		{"Movie (2010)", []string{"Movie (2010) - 2160p.mkv", "Movie (2010) - 1080p.mkv", "Movie (2010)-trailer.mkv", "Other Film (2001).mkv"},
			[]MovieGroup{
				{Title: "Movie", Year: 2010, Versions: []MovieVersion{{"1080p", []string{"Movie (2010) - 1080p.mkv"}}, {"2160p", []string{"Movie (2010) - 2160p.mkv"}}},
					Extras: []MovieExtra{{"Movie (2010)-trailer.mkv", ExtraTrailer, "Movie"}}},
				{Title: "Other Film", Year: 2001, Versions: []MovieVersion{{"", []string{"Other Film (2001).mkv"}}}},
			}},
		{"Movie (2010)", []string{"Movie (2010).mkv", "Movie (2010) [4K].mkv", "Movie (2010) {edition-Extended}.mkv", "Movie (2010) - Some Label.mkv"},
			[]MovieGroup{{Title: "Movie", Year: 2010, Versions: []MovieVersion{
				{"", []string{"Movie (2010).mkv"}}, {"4K", []string{"Movie (2010) [4K].mkv"}},
				{"Extended", []string{"Movie (2010) {edition-Extended}.mkv"}}, {"Some Label", []string{"Movie (2010) - Some Label.mkv"}}}}}},
		{"Movie (2010)", []string{"Movie (2010) - cd2.avi", "Movie (2010) - cd1.avi"},
			[]MovieGroup{{Title: "Movie", Year: 2010, Versions: []MovieVersion{{"", []string{"Movie (2010) - cd1.avi", "Movie (2010) - cd2.avi"}}}}}},
		{"Movie", []string{"Movie part b.mkv", "Movie part a.mkv"},
			[]MovieGroup{{Title: "Movie", Versions: []MovieVersion{{"", []string{"Movie part a.mkv", "Movie part b.mkv"}}}}}},
		{"Movie", []string{"Movie.mkv", "Movie 2.mkv"},
			[]MovieGroup{{Title: "Movie", Versions: []MovieVersion{{"", []string{"Movie.mkv"}}}}, {Title: "Movie 2", Versions: []MovieVersion{{"", []string{"Movie 2.mkv"}}}}}},
		{"The.Matrix.1999.1080p.BluRay", []string{"tm-1080p.mkv"},
			[]MovieGroup{{Title: "The Matrix", Year: 1999, Versions: []MovieVersion{{"", []string{"tm-1080p.mkv"}}}}}},
		{"Movie (2010)", []string{"Movie.2010.1080p.BluRay.mkv", "Movie.2010.2160p.UHD.mkv"},
			[]MovieGroup{{Title: "Movie", Year: 2010, Versions: []MovieVersion{{"1080p", []string{"Movie.2010.1080p.BluRay.mkv"}}, {"2160p", []string{"Movie.2010.2160p.UHD.mkv"}}}}}},
		{"Collection", []string{"Heat (1995).mkv", "Alien (1979).mkv", "trailer.mkv"},
			[]MovieGroup{{Title: "Heat", Year: 1995, Versions: []MovieVersion{{"", []string{"Heat (1995).mkv"}}}, Extras: []MovieExtra{{"trailer.mkv", ExtraTrailer, ""}}},
				{Title: "Alien", Year: 1979, Versions: []MovieVersion{{"", []string{"Alien (1979).mkv"}}}}}},
		{"Movie (2010)", []string{"Movie (2010).mkv", "movie-sample.mkv", ".hidden.mkv"},
			[]MovieGroup{{Title: "Movie", Year: 2010, Versions: []MovieVersion{{"", []string{"Movie (2010).mkv"}}}}}},
		{"Movie (2010)", nil, []MovieGroup{}},
	}
	for _, tt := range tests {
		if got := GroupMovieFolder(tt.folder, tt.files); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("GroupMovieFolder(%q, %q) =\n  %+v, want\n  %+v", tt.folder, tt.files, got, tt.want)
		}
	}
}
