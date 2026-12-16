package naming

import (
	"fmt"
	"testing"
)

func TestParseSeasonFolder(t *testing.T) {
	tests := map[string]int{
		"Season 1": 1, "Season 01": 1, "season.2": 2, "S01": 1, "s3": 3, "Series 2": 2, "Staffel 1": 1,
		"Saison 4": 4, "Temporada 1": 1, "Season 1 - Subtitle": 1, "Season 2 (2011)": 2,
		"Specials": 0, "Season 0": 0, "Season 00": 0, "Season 2023": 2023,
	}
	for in, want := range tests {
		if got, ok := ParseSeasonFolder(in); !ok || got != want {
			t.Errorf("ParseSeasonFolder(%q) = %d, %v; want %d", in, got, ok, want)
		}
	}
	for _, in := range []string{"Extras", "S01E01", "Seasonal", "1", "Season", "Special Features", "Show Name (2010)", "Season 12345"} {
		if got, ok := ParseSeasonFolder(in); ok {
			t.Errorf("ParseSeasonFolder(%q) = %d, true; want false", in, got)
		}
	}
	if s := ParseSeriesFolder("Doctor Who (2005) [tvdbid-78804]"); s.Title != "Doctor Who" || s.Year != 2005 || s.IDs["tvdb"] != "78804" {
		t.Errorf("ParseSeriesFolder = %+v", s)
	}
}

func ip(p *int) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprint(*p)
}

// short renders the fields tests compare: series|season|ep|end|abs|date|title|conf|form|version|part
func short(e Episode) string {
	return fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%d", e.SeriesName, ip(e.Season), ip(e.Episode), ip(e.EndEpisode),
		ip(e.Absolute), e.AirDate, e.Title, e.Confidence, e.Form, e.Version, e.Part)
}

func TestParseEpisode(t *testing.T) {
	one := intp(1)
	tests := []struct {
		in     string
		season *int
		want   string
	}{
		{"Show.Name.S01E02.Title.1080p.WEB.x264-GRP.mkv", nil, "Show Name|1|2|-|-||Title|high|sxxeyy||0"},
		{"Show - s01e02e03.mkv", nil, "Show|1|2|3|-|||high|sxxeyy||0"},
		{"Show S01E02-E03 Title.mkv", nil, "Show|1|2|3|-||Title|high|sxxeyy||0"},
		{"Show S01E02-03.mkv", nil, "Show|1|2|3|-|||high|sxxeyy||0"},
		{"Show S01E02-1080p.mkv", nil, "Show|1|2|-|-|||high|sxxeyy||0"},
		{"Show (2010) - S02E10 - The Title.mkv", nil, "Show|2|10|-|-||The Title|high|sxxeyy||0"},
		{"S.W.A.T.2017.S01E01.720p.mkv", nil, "S.W.A.T.|1|1|-|-|||high|sxxeyy||0"},
		{"Show S01 E05.mkv", nil, "Show|1|5|-|-|||high|sxxeyy||0"},
		{"Show Season 1 Episode 2.mkv", nil, "Show|1|2|-|-|||high|sxxeyy||0"},
		{"Show 1x02 Title.mkv", nil, "Show|1|2|-|-||Title|high|nxnn||0"},
		{"Show 1x02-03.mkv", nil, "Show|1|2|3|-|||high|nxnn||0"},
		{"Show 1920x1080.mkv", nil, "NOMATCH"},
		{"Show - 102 - Title.mkv", one, "Show|1|2|-|-||Title|low|see||0"},
		{"Show - 102 - Title.mkv", nil, "Show|1|2|-|-||Title|low|see||0"},
		{"Show - 102 - Title.mkv", intp(3), "Show|3|102|-|102||Title|low|absolute||0"},
		{"Show - 012 - Title.mkv", nil, "Show|-|12|-|12||Title|high|absolute||0"},
		{"[SubsPlease] Show - 01 (1080p) [ABCD1234].mkv", one, "Show|1|1|-|1|||high|absolute||0"},
		{"Show 2 - 05.mkv", nil, "Show 2|-|5|-|5|||high|absolute||0"},
		{"Season 2/Episode 12.mkv", nil, "|2|12|-|-|||high|episode||0"},
		{"Show Ep12.mkv", one, "Show|1|12|-|-|||high|episode||0"},
		{"Show E12.mkv", nil, "Show|-|12|-|-|||low|episode||0"},
		{"Show 2023-01-15 News.mkv", nil, "Show|-|-|-|-|2023-01-15|News|high|date||0"},
		{"Show.2023.01.15.mkv", nil, "Show|-|-|-|-|2023-01-15||high|date||0"},
		{"Show 2023-02-30.mkv", nil, "NOMATCH"},
		{"Show.2010.1080p.x264.DDP5.1.10bit.mkv", nil, "NOMATCH"},
		{"Show [ABCD1234].mkv", nil, "NOMATCH"},
		{"Show S01E01 - 1080p.mkv", nil, "Show|1|1|-|-|||high|sxxeyy|1080p|0"},
		{"Show S01E01 - part2.mkv", nil, "Show|1|1|-|-|||high|sxxeyy||2"},
		{"Show S01E01 Pilot Part 1.mkv", nil, "Show|1|1|-|-||Pilot Part 1|high|sxxeyy||0"},
		{"9-1-1 S02E03.mkv", nil, "9-1-1|2|3|-|-|||high|sxxeyy||0"},
		{"Show - 05v2.mkv", nil, "Show|-|5|-|5|||high|absolute||0"},
		{"S01E01.mkv", nil, "|1|1|-|-|||high|sxxeyy||0"},
		{"Mass.Effect.S01E01.mkv", nil, "Mass Effect|1|1|-|-|||high|sxxeyy||0"},
	}
	for _, tt := range tests {
		got := ParseEpisode(tt.in, EpisodeHints{Season: tt.season})
		s := short(got)
		if !got.OK() {
			s = "NOMATCH"
		}
		if s != tt.want {
			t.Errorf("ParseEpisode(%q, %s) =\n  %s, want\n  %s", tt.in, ip(tt.season), s, tt.want)
		}
	}
}
