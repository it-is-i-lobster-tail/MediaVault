package naming

import (
	"reflect"
	"testing"
)

func TestYouTube(t *testing.T) {
	videos := map[string]YouTubeVideo{
		"20230115 - Title [dQw4w9WgXcQ].mkv":       {"Title", "2023-01-15", "dQw4w9WgXcQ"},
		"Title [dQw4w9WgXcQ].mp4":                  {"Title", "", "dQw4w9WgXcQ"},
		"2023-01-15 Title (dQw4w9WgXcQ).webm":      {"Title", "2023-01-15", "dQw4w9WgXcQ"},
		"NA - Title [dQw4w9WgXcQ].mkv":             {"Title", "", "dQw4w9WgXcQ"},
		"2023.01.15 - A.B. Test [a_b-c1234XY].mkv": {"A.B. Test", "2023-01-15", "a_b-c1234XY"},
		"Song (Directorcut).mkv":                   {"Song (Directorcut)", "", ""},
		"Song (instrument).mkv":                    {"Song (instrument)", "", ""},
		"Live ｜ Part 1 [dQw4w9WgXcQ].mkv":          {"Live | Part 1", "", "dQw4w9WgXcQ"},
		"20231399 - Bad date [dQw4w9WgXcQ].mkv":    {"20231399 - Bad date", "", "dQw4w9WgXcQ"},
		"[dQw4w9WgXcQ].mkv":                        {"dQw4w9WgXcQ", "", "dQw4w9WgXcQ"},
		"1984 Documentary.mkv":                     {"1984 Documentary", "", ""},
	}
	for in, want := range videos {
		if got := ParseYouTubeVideo(in); got != want {
			t.Errorf("ParseYouTubeVideo(%q) = %+v, want %+v", in, got, want)
		}
	}
	channels := map[string]Channel{
		"Some Channel [UCabcdefghijklmnopqrstuv]": {"Some Channel", "UCabcdefghijklmnopqrstuv"},
		"Some Channel (UC-bcdefghijklmnopqrst_v)": {"Some Channel", "UC-bcdefghijklmnopqrst_v"},
		"Some Channel":           {"Some Channel", ""},
		"Some Channel [UCshort]": {"Some Channel [UCshort]", ""},
	}
	for in, want := range channels {
		if got := ParseChannelFolder(in); got != want {
			t.Errorf("ParseChannelFolder(%q) = %+v, want %+v", in, got, want)
		}
	}
	if y, ok := YearFolder("2023"); !ok || y != 2023 {
		t.Error("YearFolder(2023)")
	}
	if _, ok := YearFolder("Uploads"); ok {
		t.Error("YearFolder(Uploads)")
	}
}

func TestSubtitles(t *testing.T) {
	tests := []struct {
		video, cand string
		want        Subtitle
		ok          bool
	}{
		{"Movie", "Movie.en.srt", Subtitle{Language: "en"}, true},
		{"Movie", "Movie.eng.forced.srt", Subtitle{Language: "en", Forced: true}, true},
		{"Movie", "Movie.pt-BR.sdh.ass", Subtitle{Language: "pt-BR", SDH: true}, true},
		{"Movie", "Movie.English.srt", Subtitle{Language: "en"}, true},
		{"Movie", "Movie.default.en.srt", Subtitle{Language: "en", Default: true}, true},
		{"Movie", "Movie.en.hi.srt", Subtitle{Language: "en", SDH: true}, true},
		{"Movie", "Movie.hi.srt", Subtitle{Language: "hi"}, true},
		{"Movie", "Movie.srt", Subtitle{}, true},
		{"Movie", "movie.FRE.srt", Subtitle{Language: "fr"}, true},
		{"Movie", "Movie.zh-hant.srt", Subtitle{Language: "zh-Hant"}, true},
		{"Movie", "Movie.pt_br.srt", Subtitle{Language: "pt-BR"}, true},
		{"Movie", "Movie.chs.srt", Subtitle{Language: "zh-Hans"}, true},
		{"Movie", "Movie.de.Commentary.srt", Subtitle{Language: "de", Title: "Commentary"}, true},
		{"Movie", "Movie.Deutsch.forced.srt", Subtitle{Language: "de", Forced: true}, true},
		{"Movie", "Movie.en.cc.vtt", Subtitle{Language: "en", SDH: true}, true},
		{"Movie", "Movie2.en.srt", Subtitle{}, false},
		{"Movie", "Movie.en.mkv", Subtitle{}, false},
		{"Movie", "Other.en.srt", Subtitle{}, false},
		{"", "x.srt", Subtitle{}, false},
	}
	for _, tt := range tests {
		got, ok := ParseSubtitle(tt.video, tt.cand)
		if ok != tt.ok || got != tt.want {
			t.Errorf("ParseSubtitle(%q, %q) = %+v, %v; want %+v, %v", tt.video, tt.cand, got, ok, tt.want, tt.ok)
		}
	}
}

func TestArtwork(t *testing.T) {
	tests := []struct {
		video, cand string
		want        Artwork
		ok          bool
	}{
		{"", "poster.jpg", Artwork{Kind: ArtPoster}, true},
		{"", "folder.jpg", Artwork{Kind: ArtPoster}, true},
		{"", "cover.png", Artwork{Kind: ArtPoster}, true},
		{"", "movie.jpg", Artwork{Kind: ArtPoster}, true},
		{"", "fanart.jpg", Artwork{Kind: ArtBackdrop}, true},
		{"", "fanart2.jpg", Artwork{Kind: ArtBackdrop}, true},
		{"", "backdrop.jpg", Artwork{Kind: ArtBackdrop}, true},
		{"", "background.jpg", Artwork{Kind: ArtBackdrop}, true},
		{"", "art.jpg", Artwork{Kind: ArtBackdrop}, true},
		{"", "logo.png", Artwork{Kind: ArtLogo}, true},
		{"", "clearlogo.png", Artwork{Kind: ArtLogo}, true},
		{"", "thumb.jpg", Artwork{Kind: ArtThumb}, true},
		{"", "landscape.jpg", Artwork{Kind: ArtThumb}, true},
		{"", "season01-poster.jpg", Artwork{Kind: ArtPoster, Season: intp(1)}, true},
		{"", "season-specials-poster.jpg", Artwork{Kind: ArtPoster, Season: intp(0)}, true},
		{"", "season02.jpg", Artwork{Kind: ArtPoster, Season: intp(2)}, true},
		{"", "season03-fanart.jpg", Artwork{Kind: ArtBackdrop, Season: intp(3)}, true},
		{"Ep S01E01", "Ep S01E01-thumb.jpg", Artwork{Kind: ArtThumb, ForBase: "Ep S01E01"}, true},
		{"Ep S01E01", "Ep S01E01.jpg", Artwork{Kind: ArtThumb, ForBase: "Ep S01E01"}, true},
		{"Movie", "Movie-poster.jpg", Artwork{Kind: ArtPoster, ForBase: "Movie"}, true},
		{"Movie", "Movie-fanart.jpg", Artwork{Kind: ArtBackdrop, ForBase: "Movie"}, true},
		{"Movie", "Movie-poster.srt", Artwork{}, false},
		{"", "banner.jpg", Artwork{}, false},
		{"", "seasonal.jpg", Artwork{}, false},
		{"", "random.jpg", Artwork{}, false},
	}
	for _, tt := range tests {
		got, ok := ParseArtwork(tt.video, tt.cand)
		if ok != tt.ok || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("ParseArtwork(%q, %q) = %+v, %v; want %+v, %v", tt.video, tt.cand, got, ok, tt.want, tt.ok)
		}
	}
}
