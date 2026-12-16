package naming

import (
	"strconv"
	"strings"
	"testing"
)

type erow struct {
	in         string
	series     string
	season, ep int // -1 = nil
	o          map[string]string
	nomatch    bool
	hintSeason int // -1 = none
}

// ep builds an episode row. Options: end=, title= ("?" skips the check; the
// default expects an empty title), abs=, date=, form=, conf=, yr=, part=, v=,
// hs=<season hint>, ambiguous=<why the design gives another answer>.
func ep(in, series string, season, episode int, o ...string) erow {
	m := optMap(o)
	r := erow{in: in, series: series, season: season, ep: episode, o: m, hintSeason: -1}
	if h, ok := m["hs"]; ok {
		r.hintSeason, _ = strconv.Atoi(h)
	}
	return r
}

// none builds a row that must NOT be recognised as an episode.
func none(in string, o ...string) erow {
	r := ep(in, "?", -1, -1, o...)
	r.nomatch = true
	return r
}

func checkEpisode(t *testing.T, r erow) {
	t.Helper()
	var h EpisodeHints
	if r.hintSeason >= 0 {
		h.Season = intp(r.hintSeason)
	}
	got := ParseEpisode(r.in, h)
	checkSane(t, r.in, got.SeriesName, got.Title, got.AirDate, got.Version)
	if r.nomatch {
		if got.OK() {
			t.Errorf("matched as episode: form=%s season=%s ep=%s", got.Form, intPtrStr(got.Season), intPtrStr(got.Episode))
		}
		return
	}
	if !got.OK() {
		t.Fatalf("no episode found, want season=%s ep=%s", wantPtr(r.season), wantPtr(r.ep))
	}
	if r.series != "?" && got.SeriesName != r.series {
		t.Errorf("series = %q, want %q", got.SeriesName, r.series)
	}
	if g, w := intPtrStr(got.Season), wantPtr(r.season); g != w {
		t.Errorf("season = %s, want %s", g, w)
	}
	if g, w := intPtrStr(got.Episode), wantPtr(r.ep); g != w {
		t.Errorf("episode = %s, want %s", g, w)
	}
	end := "nil"
	if e, ok := r.o["end"]; ok {
		end = e
	}
	if g := intPtrStr(got.EndEpisode); g != end {
		t.Errorf("end episode = %s, want %s", g, end)
	}
	if ti := r.o["title"]; ti != "?" && got.Title != ti {
		t.Errorf("title = %q, want %q", got.Title, ti)
	}
	if a, ok := r.o["abs"]; ok && intPtrStr(got.Absolute) != a {
		t.Errorf("absolute = %s, want %s", intPtrStr(got.Absolute), a)
	}
	if d, ok := r.o["date"]; ok && got.AirDate != d {
		t.Errorf("air date = %q, want %q", got.AirDate, d)
	}
	if f, ok := r.o["form"]; ok && string(got.Form) != f {
		t.Errorf("form = %q, want %q", got.Form, f)
	}
	if c, ok := r.o["conf"]; ok && string(got.Confidence) != c {
		t.Errorf("confidence = %q, want %q", got.Confidence, c)
	}
	if y, ok := r.o["yr"]; ok && strconv.Itoa(got.SeriesYear) != y {
		t.Errorf("series year = %d, want %s", got.SeriesYear, y)
	}
	if p, ok := r.o["part"]; ok && strconv.Itoa(got.Part) != p {
		t.Errorf("part = %d, want %s", got.Part, p)
	}
	if v, ok := r.o["v"]; ok && got.Version != v {
		t.Errorf("version = %q, want %q", got.Version, v)
	}
	if got.Season != nil && (*got.Season < 0 || *got.Season > 9999) || got.Episode != nil && (*got.Episode < 0 || *got.Episode > 9999) {
		t.Errorf("number out of range: %+v", got)
	}
}

type showName struct {
	name   string // library folder spelling
	scene  string // dotted scene spelling
	series string // expected series name from the scene spelling
	year   int    // expected series year from "name" spelling, 0 = none
}

var showNames = []showName{
	{"Breaking Bad", "Breaking.Bad", "Breaking Bad", 0},
	{"The 100", "The.100", "The 100", 0},
	{"24", "24", "24", 0},
	{"9-1-1", "9-1-1", "9-1-1", 0},
	{"1923", "1923", "1923", 0},
	{"1883", "1883", "1883", 0},
	{"Doctor Who (2005)", "Doctor.Who.2005", "Doctor Who", 2005},
	{"The Office (US)", "The.Office.US", "The Office US", 0},
	{"Room 104", "Room.104", "Room 104", 0},
	{"Reno 911!", "Reno.911!", "Reno 911!", 0},
	{"60 Minutes", "60.Minutes", "60 Minutes", 0},
	{"Area 51", "Area.51", "Area 51", 0},
	{"Stargate SG-1", "Stargate.SG-1", "Stargate SG-1", 0},
	{"Babylon 5", "Babylon.5", "Babylon 5", 0},
	{"Catch-22", "Catch-22", "Catch-22", 0},
	{"Law & Order: SVU", "Law.and.Order.SVU", "Law and Order SVU", 0},
	{"Mr. Robot", "Mr.Robot", "Mr Robot", 0},
	{"Marvel's Agents of S.H.I.E.L.D.", "Marvel's.Agents.of.S.H.I.E.L.D.", "Marvel's Agents of S.H.I.E.L.D.", 0},
	{"The X-Files", "The.X-Files", "The X-Files", 0},
	{"Blue's Clues", "Blue's.Clues", "Blue's Clues", 0},
	{"Bluey (2018)", "Bluey.2018", "Bluey", 2018},
	{"2 Broke Girls", "2.Broke.Girls", "2 Broke Girls", 0},
	{"3x3 Eyes", "3x3.Eyes", "3x3 Eyes", 0},
	{"S.W.A.T.", "S.W.A.T.", "S.W.A.T.", 0},
	{"SEAL Team", "SEAL.Team", "SEAL Team", 0},
	{"E.R.", "E.R.", "E.R.", 0},
	{"House of the Dragon", "House.of.the.Dragon", "House of the Dragon", 0},
	{"Game of Thrones", "Game.of.Thrones", "Game of Thrones", 0},
	{"Better Call Saul", "Better.Call.Saul", "Better Call Saul", 0},
	{"Friends", "Friends", "Friends", 0},
	{"Lost", "Lost", "Lost", 0},
	{"Dark", "Dark", "Dark", 0},
	{"Star Trek: The Next Generation", "Star.Trek.The.Next.Generation", "Star Trek The Next Generation", 0},
	{"Brooklyn Nine-Nine", "Brooklyn.Nine-Nine", "Brooklyn Nine-Nine", 0},
	{"It's Always Sunny in Philadelphia", "Its.Always.Sunny.in.Philadelphia", "Its Always Sunny in Philadelphia", 0},
	{"Shōgun (2024)", "Shōgun.2024", "Shōgun", 2024},
	{"NCIS: Los Angeles", "NCIS.Los.Angeles", "NCIS Los Angeles", 0},
	{"Hawaii Five-0", "Hawaii.Five-0", "Hawaii Five-0", 0},
	{"Black-ish", "Black-ish", "Black-ish", 0},
	{"House M.D.", "House.M.D.", "House M.D.", 0},
	{"The Big Bang Theory", "The.Big.Bang.Theory", "The Big Bang Theory", 0},
	{"Elite", "Elite", "Elite", 0},
	{"Pokémon", "Pokémon", "Pokémon", 0},
	{"進撃の巨人", "進撃の巨人", "進撃の巨人", 0},
	{"Игра престолов", "Игра.престолов", "Игра престолов", 0},
	{"오징어 게임 (2021)", "오징어.게임.2021", "오징어 게임", 2021},
	{"The Complete Guide to Everything", "The.Complete.Guide.to.Everything", "The Complete Guide to Everything", 0},
	{"Limited Series", "Limited.Series", "Limited Series", 0},
}

func genEpisodeRows() []erow {
	var rows []erow
	for _, s := range showNames {
		nm, sc := s.name, s.scene
		sceneYear := 0
		if s.year != 0 {
			sceneYear = s.year
		}
		yr := func(y int) []string {
			if y == 0 {
				return nil
			}
			return []string{"yr=" + strconv.Itoa(y)}
		}
		libName := nm
		libSeries := nm
		if s.year != 0 {
			libSeries = strings.TrimSuffix(nm, " ("+strconv.Itoa(s.year)+")")
		}
		// scene
		rows = append(rows,
			ep(sc+".S01E02.1080p.WEB-DL.DDP5.1.H.264-NTb.mkv", s.series, 1, 2, append(yr(sceneYear), "form=sxxeyy", "conf=high")...),
			ep(sc+".S01E02.Episode.Title.720p.HDTV.x264-CM8.mkv", s.series, 1, 2, append(yr(sceneYear), "title=Episode Title")...),
			ep(sc+".S10E11.REPACK.2160p.AMZN.WEB-DL.DDP5.1.Atmos.DV.HEVC-d3g.mkv", s.series, 10, 11, yr(sceneYear)...),
			ep(sc+".s01e02.mkv", s.series, 1, 2, yr(sceneYear)...),
			ep(sc+".S01E02E03.1080p.mkv", s.series, 1, 2, append(yr(sceneYear), "end=3")...),
			ep(sc+".S01E02-E04.1080p.mkv", s.series, 1, 2, append(yr(sceneYear), "end=4")...),
		)
		// library style
		rows = append(rows,
			ep(libName+" - S01E02 - Episode Title.mkv", libSeries, 1, 2, append(yr(s.year), "title=Episode Title")...),
			ep(libName+" - s01e02.mkv", libSeries, 1, 2, yr(s.year)...),
			ep(libName+" S01E02.mkv", libSeries, 1, 2, yr(s.year)...),
			ep(libName+" - S00E03 - Special.mkv", libSeries, 0, 3, append(yr(s.year), "title=Special")...),
			ep(libName+"/Season 1/"+libName+" - S01E02 - Episode Title.mkv", libSeries, 1, 2, append(yr(s.year), "title=Episode Title")...),
			ep(libName+"/Season 02/S02E05.mkv", "", 2, 5),
			ep(libName+"/Season 2/Episode 5 - Title.mkv", "", 2, 5, "title=Title", "form=episode", "conf=high"),
			ep(libName+" - 1x02 - Episode Title.mkv", libSeries, 1, 2, append(yr(s.year), "title=Episode Title", "form=nxnn")...),
			ep(libName+" - 2023-01-15 - Episode Title.mkv", libSeries, -1, -1, append(yr(s.year), "title=Episode Title", "date=2023-01-15", "form=date")...),
		)
	}
	return rows
}

var plainEpisodes = []erow{
	// marker forms
	ep("Show.S01E02.mkv", "Show", 1, 2), ep("SHOW.S01E02.MKV", "SHOW", 1, 2), ep("show.s01e02.mkv", "show", 1, 2),
	ep("Show S1E2.mkv", "Show", 1, 2), ep("Show s1e2.mkv", "Show", 1, 2),
	ep("Show.S01.E02.mkv", "Show", 1, 2), ep("Show S01 E02.mkv", "Show", 1, 2),
	ep("Show S01-E02.mkv", "Show", 1, 2), ep("Show S01_E02.mkv", "Show", 1, 2),
	ep("Show_S01E02.mkv", "Show", 1, 2), ep("Show-S01E02.mkv", "Show", 1, 2),
	ep("Show - S01E02.mkv", "Show", 1, 2), ep("Show.-.S01E02.mkv", "Show", 1, 2),
	ep("Show.Season.1.Episode.2.mkv", "Show", 1, 2),
	ep("Show Season 1 Episode 2 - Title.mkv", "Show", 1, 2, "title=Title"),
	ep("Show - Season 01 Episode 02.mkv", "Show", 1, 2),
	ep("Show Season 1 Ep 2.mkv", "Show", 1, 2),
	ep("Show S01E02 Title.mkv", "Show", 1, 2, "title=Title"),
	ep("Show 1x02.mkv", "Show", 1, 2, "form=nxnn"), ep("Show 01x02.mkv", "Show", 1, 2),
	ep("Show 10x15.mkv", "Show", 10, 15), ep("Show 1X02.mkv", "Show", 1, 2),
	ep("Show - 1x02 - Title.mkv", "Show", 1, 2, "title=Title"),
	ep("Show.1x02.720p.HDTV.XviD-GRP.avi", "Show", 1, 2),
	ep("Show 1x102.mkv", "Show", 1, 102),
	ep("Show 1x2.mkv", "Show", 1, 2),
	// multi-episode
	ep("Show S01E01E02.mkv", "Show", 1, 1, "end=2"), ep("Show S01E01-E02.mkv", "Show", 1, 1, "end=2"),
	ep("Show S01E01-02.mkv", "Show", 1, 1, "end=2"), ep("Show s01e01e02e03.mkv", "Show", 1, 1, "end=3"),
	ep("Show S01E01-E03.mkv", "Show", 1, 1, "end=3"), ep("Show S01E01.E02.mkv", "Show", 1, 1, "end=2"),
	ep("Show S01E01-S01E02.mkv", "Show", 1, 1, "end=2"),
	ep("Show S01E01-S01E03 - Title.mkv", "Show", 1, 1, "end=3", "title=Title"),
	ep("Show 1x01-02.mkv", "Show", 1, 1, "end=2"), ep("Show 1x01x02.mkv", "Show", 1, 1, "end=2"),
	ep("Show 1x01-1x02.mkv", "Show", 1, 1, "end=2"),
	ep("Show S01E01+E02.mkv", "Show", 1, 1, "end=2"),
	ep("Show S01E01 & E02.mkv", "Show", 1, 1, "end=2"),
	ep("Show S01E01 E02.mkv", "Show", 1, 1, "end=2"),
	ep("Show - S01E01-E02 - Title.mkv", "Show", 1, 1, "end=2", "title=Title"),
	ep("Show S01E01E02 Title.mkv", "Show", 1, 1, "end=2", "title=Title"),
	ep("Show S01E05-E04.mkv", "Show", 1, 5, "title=?"), // backwards range is not a range
	// specials and big numbers
	ep("Show S00E01.mkv", "Show", 0, 1), ep("Show S00E01 - Special.mkv", "Show", 0, 1, "title=Special"),
	ep("Show - s00e12 - Behind the Scenes.mkv", "Show", 0, 12, "title=Behind the Scenes"),
	ep("Show S01E100.mkv", "Show", 1, 100), ep("Show S01E999.mkv", "Show", 1, 999),
	ep("Show S2021E05.mkv", "Show", 2021, 5), ep("Show S01E1000.mkv", "Show", 1, 1000),
	ep("Show S9999E9999.mkv", "Show", 9999, 9999),
	ep("Show S01E0.mkv", "Show", 1, 0),
	ep("Show S01E001.mkv", "Show", 1, 1),
	none("Show S01E10000.mkv"),
	none("Show S99999999999999999999E1.mkv"),
	none("Show S1E99999999999999999999.mkv"),
	// year-named and digit-named shows
	ep("The 100 S01E01.mkv", "The 100", 1, 1), ep("The.100.S01E01.720p.HDTV.x264-KILLERS.mkv", "The 100", 1, 1),
	ep("24 S01E01.mkv", "24", 1, 1), ep("24.S01E01.720p.HDTV.x264-GRP.mkv", "24", 1, 1),
	ep("24 - 1x01 - Day 1 - 12_00 AM-1_00 AM.mkv", "24", 1, 1, "title=?"),
	ep("9-1-1 S01E01.mkv", "9-1-1", 1, 1), ep("9-1-1.S01E01.1080p.WEB.h264-GRP.mkv", "9-1-1", 1, 1),
	ep("9-1-1 - 1x01 - Pilot.mkv", "9-1-1", 1, 1, "title=Pilot"),
	ep("1923 S01E01.mkv", "1923", 1, 1), ep("1923.S01E01.1080p.WEB.H264-GRP.mkv", "1923", 1, 1),
	ep("1883 - S01E01 - Title.mkv", "1883", 1, 1, "title=Title"),
	ep("Doctor Who (2005) S01E01.mkv", "Doctor Who", 1, 1, "yr=2005"),
	ep("Doctor Who (2005) - S01E01 - Rose.mkv", "Doctor Who", 1, 1, "yr=2005", "title=Rose"),
	ep("Doctor.Who.2005.S01E01.720p.HDTV.x264-GRP.mkv", "Doctor Who", 1, 1, "yr=2005"),
	ep("Doctor Who (1963) S01E01.mkv", "Doctor Who", 1, 1, "yr=1963"),
	ep("The Office (US) S01E01.mkv", "The Office (US)", 1, 1),
	ep("The Office (US) (2005) - S01E01 - Pilot.mkv", "The Office (US)", 1, 1, "yr=2005", "title=Pilot"),
	ep("Room 104 S01E01.mkv", "Room 104", 1, 1), ep("Room.104.S01E01.mkv", "Room 104", 1, 1),
	ep("Reno 911! S01E01.mkv", "Reno 911!", 1, 1), ep("Reno 911! - 1x01.mkv", "Reno 911!", 1, 1),
	ep("60 Minutes - 2023-01-15.mkv", "60 Minutes", -1, -1, "date=2023-01-15"),
	ep("60 Minutes S55E10.mkv", "60 Minutes", 55, 10),
	ep("Area 51 - S01E01.mkv", "Area 51", 1, 1),
	ep("Stargate SG-1 S01E01.mkv", "Stargate SG-1", 1, 1), ep("Stargate SG-1 - 1x01 - Children of the Gods.mkv", "Stargate SG-1", 1, 1, "title=Children of the Gods"),
	ep("Babylon 5 1x01.mkv", "Babylon 5", 1, 1), ep("Babylon 5 - S01E01.mkv", "Babylon 5", 1, 1),
	ep("Catch-22 S01E01.mkv", "Catch-22", 1, 1), ep("Catch-22 - 1x01.mkv", "Catch-22", 1, 1),
	ep("Law & Order: SVU - S01E01 - Payback.mkv", "Law & Order: SVU", 1, 1, "title=Payback"),
	ep("Mr. Robot S01E01.mkv", "Mr. Robot", 1, 1),
	ep("Marvel's Agents of S.H.I.E.L.D. S01E01.mkv", "Marvel's Agents of S.H.I.E.L.D.", 1, 1),
	ep("S.W.A.T. S01E01.mkv", "S.W.A.T.", 1, 1), ep("S.W.A.T.2017.S01E01.720p.mkv", "S.W.A.T.", 1, 1, "yr=2017"),
	ep("The X-Files S01E01.mkv", "The X-Files", 1, 1),
	ep("Blue's Clues S01E01.mkv", "Blue's Clues", 1, 1),
	ep("Bluey (2018) - S02E26 - Sleepytime.mkv", "Bluey", 2, 26, "yr=2018", "title=Sleepytime"),
	ep("2 Broke Girls S01E01.mkv", "2 Broke Girls", 1, 1), ep("2 Broke Girls - 01 - Pilot.mkv", "2 Broke Girls", -1, 1, "title=Pilot", "form=absolute"),
	ep("3x3 Eyes S01E01.mkv", "3x3 Eyes", 1, 1), ep("3x3 Eyes - 01.mkv", "3x3 Eyes", -1, 1),
	ep("Show 2019 S01E01.mkv", "Show", 1, 1, "yr=2019"), ep("Show (2019) S01E01.mkv", "Show", 1, 1, "yr=2019"),
	ep("Show.2019.S01E01.mkv", "Show", 1, 1, "yr=2019"),
	ep("1917 S01E01.mkv", "1917", 1, 1),
	// release-group and technical traps
	ep("Show.S01E01.1080p.WEB-DL-d3g.mkv", "Show", 1, 1), ep("Show.S01E01.720p.HDTV.x264-CM8.mkv", "Show", 1, 1),
	ep("Show.S01E01.1080p.AMZN.WEB-DL.DDP5.1.H.264-NTb.mkv", "Show", 1, 1),
	ep("Show.S01E01.1080p.WEB.H264-SuccessfulCrab[rarbg].mkv", "Show", 1, 1),
	ep("Show.S01E01.HDTV.x264-DIMENSION.mkv", "Show", 1, 1), ep("Show.S01E01.WEB.h264-KOGi.mkv", "Show", 1, 1),
	ep("Show.S01E01.2160p.UHD.BluRay.x265.10bit.HDR.TrueHD.7.1.Atmos-GRP.mkv", "Show", 1, 1),
	ep("Show.S01E01.1080p.BluRay.DTS-HD.MA.5.1.AVC.REMUX-FraMeSToR.mkv", "Show", 1, 1),
	ep("Show - S01E01 [1080p x265 10bit][AAC 2.0][E3B2A1C4].mkv", "Show", 1, 1),
	ep("Show - S01E01 - Title [WEBDL-1080p][8bit][h264]-GRP.mkv", "Show", 1, 1, "title=Title"),
	ep("Show S01E01 1920x1080 x264 5.1.mkv", "Show", 1, 1),
	ep("Show S01E01 Hi10P HDR10 DV.mkv", "Show", 1, 1),
	ep("Show.S01E01.iNTERNAL.1080p.WEB.x264-GRP.mkv", "Show", 1, 1),
	ep("Show.S01E01.Title.Words.PROPER.1080p.WEB.x264-GRP.mkv", "Show", 1, 1, "title=Title Words"),
	ep("Show.S01E01.MULTi.1080p.WEB.x264-GRP.mkv", "Show", 1, 1),
	ep("Show.S01E01.FRENCH.1080p.WEB.x264-GRP.mkv", "Show", 1, 1),
	ep("Show S01E01 Title (2015).mkv", "Show", 1, 1, "title=?"),
	ep("Show - S01E01 - Title - 1080p.mkv", "Show", 1, 1, "title=Title", "v=1080p"),
	ep("Show - S01E01 - Title [1080p].mkv", "Show", 1, 1, "title=Title"),
	ep("Show - S01E01 - The Title (Part 2).mkv", "Show", 1, 1, "title=?"),
	ep("Show - S01E01 - Chapter 2.mkv", "Show", 1, 1, "title=Chapter 2"),
	ep("Show - S01E01 - The Complete Story.mkv", "Show", 1, 1, "title=The Complete Story"),
	ep("Show - S01E01 - What If...?.mkv", "Show", 1, 1, "title=?"),
	ep("Show - S01E01 - 2 Fast.mkv", "Show", 1, 1, "title=2 Fast"),
	ep("Show - S01E01 - 1999.mkv", "Show", 1, 1, "title=1999"),
	ep("Show - S01E01 - Mr. Smith.mkv", "Show", 1, 1, "title=Mr. Smith"),
	ep("Show - S01E01 - S.W.A.T..mkv", "Show", 1, 1, "title=S.W.A.T."),
	ep("Show - S01E01 - 日本語タイトル.mkv", "Show", 1, 1, "title=日本語タイトル"),
	none("Show.1080p.WEB-DL.x264-GRP.mkv"), none("Show 720p.mkv"), none("Show x264.mkv"),
	none("Show 1920x1080.mkv"), none("Show 5.1.mkv"), none("Show DDP5.1.mkv"), none("Show AAC2.0.mkv"),
	none("Show 10bit.mkv"), none("Show 8bit.mkv"), none("Show Hi10P.mkv"), none("Show HDR10.mkv"),
	none("Show DV.mkv"), none("Show 2023.mkv"), none("Show (2023).mkv"), none("Show [1A2B3C4D].mkv"),
	none("Show [E3B2A1C4].mkv"), none("Show.Name.mkv"), none("Show Name.mkv"),
	none("Show H.264.mkv"),
	none("Show H.265 AAC.mkv"),
	none("Show.x265.mkv"), none("Show.2160p.mkv"), none("Show 4K.mkv"), none("Show.7.1.mkv"),
	none("Show 5.1 DDP.mkv"), none("Show S01.mkv"), none("Show Season 1.mkv"),
	none("Show [1A2B3C4D] 1080p.mkv"),
	none("Show - 1080p 5.1.mkv"),
	none("E.T. the Extra-Terrestrial.mkv"),
	none("S.W.A.T..mkv"),
	none("Se7en.mkv"),
	none("Movie Title (2010).mkv"),
	none("Show 12.5.mkv"),
	// decision: numbered NCOP/NCED/OVA/SP items are season-0 specials, low confidence
	ep("Show - NCOP1.mkv", "Show", 0, 1, "conf=low"), ep("Show - NCED2.mkv", "Show", 0, 2, "conf=low"),
	// dates
	ep("Show 2023-01-15.mkv", "Show", -1, -1, "date=2023-01-15", "form=date"),
	ep("Show.2023.01.15.mkv", "Show", -1, -1, "date=2023-01-15"),
	ep("Show 2023 01 15.mkv", "Show", -1, -1, "date=2023-01-15"),
	ep("Show_2023_01_15.mkv", "Show", -1, -1, "date=2023-01-15"),
	ep("Show - 2023-01-15 - Title.mkv", "Show", -1, -1, "date=2023-01-15", "title=Title"),
	ep("Show 2023-01-15 Title Words.mkv", "Show", -1, -1, "date=2023-01-15", "title=Title Words"),
	ep("Show.2023.01.15.Title.Words.720p.HDTV.x264-GRP.mkv", "Show", -1, -1, "date=2023-01-15", "title=Title Words"),
	ep("Show 2023-12-31.mkv", "Show", -1, -1, "date=2023-12-31"),
	ep("Show 2024-02-29.mkv", "Show", -1, -1, "date=2024-02-29"),
	ep("The Daily Show 2023-01-15.mkv", "The Daily Show", -1, -1, "date=2023-01-15"),
	ep("The.Daily.Show.2023.01.15.Guest.Name.720p.WEB.h264-GRP.mkv", "The Daily Show", -1, -1, "date=2023-01-15", "title=Guest Name"),
	ep("Show 20230115.mkv", "Show", -1, -1, "date=2023-01-15"),
	ep("Show.20230115.720p.mkv", "Show", -1, -1, "date=2023-01-15"),
	ep("Show 2023-01-15 S01E02.mkv", "?", 1, 2, "form=sxxeyy"),
	none("Show 2023-02-30.mkv"), none("Show 2023-13-01.mkv"), none("Show 2023-00-10.mkv"), none("Show 2023-01-32.mkv"),
	none("Show 2023-02-29.mkv"),
	none("Show 1899-01-01.mkv"),
	none("Show 15-01-2023.mkv"),
	// absolute numbering / anime
	ep("[SubsPlease] Sousou no Frieren - 12 (1080p) [ABCD1234].mkv", "Sousou no Frieren", -1, 12, "abs=12", "form=absolute"),
	ep("[Erai-raws] Show - 12 [1080p][Multiple Subtitle].mkv", "Show", -1, 12, "abs=12"),
	ep("[Erai-raws] Show - 12 [1080p][Multiple Subtitle][E3B2A1C4].mkv", "Show", -1, 12, "abs=12"),
	ep("[HorribleSubs] Show - 05 [720p].mkv", "Show", -1, 5, "abs=5"),
	ep("[Group] Show - 05 [BD 1080p HEVC 10bit FLAC][1A2B3C4D].mkv", "Show", -1, 5, "abs=5"),
	ep("[Group] Show - 05 (BD 1920x1080 x264 FLAC) [1A2B3C4D].mkv", "Show", -1, 5, "abs=5"),
	ep("[Group] Show - 012v2 [1080p].mkv", "Show", -1, 12, "abs=12"),
	ep("Show - 012v2.mkv", "Show", -1, 12, "abs=12"),
	ep("Show - 05v2.mkv", "Show", -1, 5, "abs=5"),
	ep("Show - 05 - Title.mkv", "Show", -1, 5, "abs=5", "title=Title"),
	ep("Show - 05 [BD 1080p].mkv", "Show", -1, 5, "abs=5"),
	ep("Show 05.mkv", "Show", -1, 5, "abs=5", "conf=low"),
	ep("Show - 05.mkv", "Show", -1, 5, "abs=5"),
	ep("Show - 005.mkv", "Show", -1, 5, "abs=5"),
	ep("Show - 0005.mkv", "Show", -1, 5, "abs=5"),
	ep("Show - 100.mkv", "Show", -1, 100, "abs=100"),
	ep("Show - 500.mkv", "Show", -1, 500, "abs=500"),
	ep("Show - 1000.mkv", "Show", -1, 1000, "abs=1000"),
	ep("One Piece - 1071.mkv", "One Piece", -1, 1071, "abs=1071"),
	ep("[Group] One Piece - 1071 [1080p].mkv", "One Piece", -1, 1071, "abs=1071"),
	ep("Detective Conan - 1100.mkv", "Detective Conan", -1, 1100, "abs=1100"),
	ep("Detective Conan - 1105.mkv", "Detective Conan", -1, 1105, "abs=1105"),
	ep("Naruto Shippuden - 366.mkv", "Naruto Shippuden", -1, 366, "abs=366", "ambiguous=a 3-digit number after a dash is read as SEE (season 3 episode 66): that is the documented design, Show - 102 relies on it, and the name alone cannot tell the two apart"),
	ep("Show - S2 - 05.mkv", "Show", 2, 5),
	ep("Show S2 - 05.mkv", "Show", 2, 5),
	ep("Show 2nd Season - 05.mkv", "Show", 2, 5), // decision: ordinal season marker gives the season
	ep("Show Season 2 - 05.mkv", "Show", 2, 5),
	ep("Show - OVA 2.mkv", "Show", 0, 2),
	ep("Show - OVA02.mkv", "Show", 0, 2),
	ep("Show - SP01.mkv", "Show", 0, 1),
	ep("Show EP05.mkv", "Show", -1, 5, "form=episode", "conf=low"),
	ep("Show.E05.mkv", "Show", -1, 5), ep("Show Ep 5.mkv", "Show", -1, 5), ep("Show Episode 5.mkv", "Show", -1, 5),
	ep("Show Episode 5 - Title.mkv", "Show", -1, 5, "title=Title"),
	ep("Show #05.mkv", "Show", -1, 5), ep("Show - #05.mkv", "Show", -1, 5),
	ep("Show 第05話.mkv", "Show", -1, 5),
	ep("[Group] Show 第5話 [1080p].mkv", "Show", -1, 5),
	ep("Show Folge 5.mkv", "Show", -1, 5),
	ep("Show - Staffel 1 Folge 2.mkv", "Show", 1, 2),
	ep("Show - Saison 1 Episode 2.mkv", "Show", 1, 2),
	ep("Show Temporada 1 Capitulo 2.mkv", "Show", 1, 2),
	// SEE form
	ep("Show - 102 - Title.mkv", "Show", 1, 2, "form=see", "conf=low", "title=Title"),
	ep("Show 102.mkv", "Show", 1, 2, "form=see", "conf=low"),
	ep("Show - 1012.mkv", "Show", -1, 1012, "abs=1012", "form=absolute", "conf=low"), // decision: 4 digits are SEE only with an agreeing season hint
	ep("Show 1x02 - 102.mkv", "Show", 1, 2, "form=nxnn", "title=?"),
	ep("102.mkv", "", 1, 2, "form=see", "conf=low"),
	ep("Show - 102.mkv", "Show", 1, 2, "form=see", "conf=low", "hs=1"),
	ep("Show - 102.mkv", "Show", 2, 102, "hs=2", "form=absolute", "conf=low"),
	ep("Show - 203.mkv", "Show", 2, 3, "form=see", "conf=low", "hs=2"),
	ep("Show - 203.mkv", "Show", 1, 203, "form=absolute", "hs=1"),
	ep("Season 2/203.mkv", "", 2, 3, "form=see", "conf=low"),
	ep("Season 2/Show - 205 - Title.mkv", "Show", 2, 5, "form=see", "title=Title"),
	ep("Season 1/101.mkv", "", 1, 1, "form=see"),
	ep("Show/Season 3/Show 304.mkv", "Show", 3, 4, "form=see"),
	ep("Show - 100 - Title.mkv", "Show", -1, 100, "abs=100", "title=Title"),
	ep("Show - 010.mkv", "Show", -1, 10, "abs=10"),
	// season folder context
	ep("Season 1/01.mkv", "", 1, 1, "form=absolute"), ep("Season 1/05 - Title.mkv", "", 1, 5, "title=Title"),
	ep("Season 01/Show - 05.mkv", "Show", 1, 5),
	ep("Season 1/Episode 2.mkv", "", 1, 2, "form=episode", "conf=high"),
	ep("Season 2/Episode 12.mkv", "", 2, 12), ep("Season 2/E12.mkv", "", 2, 12),
	ep("Season 2/Ep12 - Title.mkv", "", 2, 12, "title=Title"),
	ep("Show/Season 2/12 - Title.mkv", "", 2, 12, "title=Title"),
	ep("Show/Season 2/12. Title.mkv", "", 2, 12, "title=Title"),
	ep("Show/Season 02/Show - S02E12.mkv", "Show", 2, 12),
	ep("Show/Specials/Show - 01.mkv", "Show", 0, 1),
	ep("Show/Season 0/Show - 01.mkv", "Show", 0, 1),
	ep("Show/Season 1/Show S02E05.mkv", "Show", 2, 5), // the file wins over the folder
	ep("Show/Season 1/Show - 1x05.mkv", "Show", 1, 5),
	ep("Show - 05.mkv", "Show", 3, 5, "hs=3", "form=absolute"),
	ep("12 - Title.mkv", "", 4, 12, "hs=4", "title=Title"),
	ep("Episode 5.mkv", "", 7, 5, "hs=7"),
	ep("Show/Staffel 2/Show - 05.mkv", "Show", 2, 5),
	ep("Show/Series 2/Show - 05.mkv", "Show", 2, 5),
	ep("Show/S02/Show - 05.mkv", "Show", 2, 5),
	ep("Show/Season 2 (2011)/Show - 05.mkv", "Show", 2, 5),
	ep("Show/Season 2 - Subtitle/05.mkv", "", 2, 5),
	ep("Season 2/Season 3/05.mkv", "", 3, 5),
	// path and hint oddities
	ep("a/b/c/d/e/f/g/h/i/j/Season 2/05.mkv", "", 2, 5),
	ep("\\Show\\S01E02.mkv", "?", 1, 2),
	ep("Show.S01E02.mkv/", "?", 1, 2),
	ep("  Show   S01E02  .mkv", "Show", 1, 2),
	ep("Show S01E02..mkv", "Show", 1, 2),
	ep("Show S01E02.MKV", "Show", 1, 2), ep("Show S01E02.mkv.mkv", "Show", 1, 2, "title=?"),
	ep("Show S01E02 .nfo", "Show", 1, 2),
	ep("SHOW NAME - S01E02 - TITLE.MKV", "SHOW NAME", 1, 2, "title=TITLE"),
	ep("Show Name - S01E02 - Title (Réalisateur's cut).mkv", "Show Name", 1, 2, "title=?"),
	ep("Séries Ñandú - S01E02.mkv", "Séries Ñandú", 1, 2),
	ep("進撃の巨人 - S01E02 - 題名.mkv", "進撃の巨人", 1, 2, "title=題名"),
	ep("進撃の巨人 - 02.mkv", "進撃の巨人", -1, 2),
	ep("Игра престолов S01E02.mkv", "Игра престолов", 1, 2),
	ep("مسلسل S01E02.mkv", "مسلسل", 1, 2),
	// sample-ish and lookalike words with S/E letters
	ep("Seasons Greetings S01E02.mkv", "Seasons Greetings", 1, 2),
	ep("Sense8 S01E02.mkv", "Sense8", 1, 2),
	ep("Sense8 - 1x02.mkv", "Sense8", 1, 2),
	ep("S1 S01E02.mkv", "S1", 1, 2),
	ep("Episodes S01E02.mkv", "Episodes", 1, 2),
	ep("Ep S01E02.mkv", "Ep", 1, 2),
	ep("Seven S01E02.mkv", "Seven", 1, 2),
	ep("Show S01E02 S01E03.mkv", "Show", 1, 2, "title=?"),
}

func TestTTEpisodes(t *testing.T) {
	rows := append(append([]erow{}, plainEpisodes...), genEpisodeRows()...)
	for i, r := range rows {
		run(t, i, r.in, r.o, func(t *testing.T) { checkEpisode(t, r) })
	}
	t.Logf("%d episode rows", len(rows))
}

type srow struct {
	in  string
	n   int
	ok  bool
	bug string
}

func sf(in string, n int, ok bool, bug ...string) srow {
	r := srow{in: in, n: n, ok: ok}
	if len(bug) > 0 {
		r.bug = bug[0]
	}
	return r
}

var seasonFolders = []srow{
	sf("Season 1", 1, true), sf("Season 01", 1, true), sf("Season 001", 1, true), sf("season 1", 1, true),
	sf("SEASON 1", 1, true), sf("Season1", 1, true), sf("Season01", 1, true), sf("Season_1", 1, true),
	sf("Season.1", 1, true), sf("Season-1", 1, true), sf("Season  1", 1, true), sf(" Season 1 ", 1, true),
	sf("SEASON.01", 1, true), sf("S01", 1, true), sf("S1", 1, true), sf("s01", 1, true), sf("S001", 1, true),
	sf("S01 (2010)", 1, true), sf("Season 1 (2010)", 1, true), sf("Season 1 - The Beginning", 1, true),
	sf("Season 1 [1080p]", 1, true), sf("Season 1 (1080p) [BluRay]", 1, true), sf("S02 - Title", 2, true),
	sf("Season 10", 10, true), sf("Season 12", 12, true), sf("Season 100", 100, true),
	sf("Season 0", 0, true), sf("Season 00", 0, true), sf("S00", 0, true), sf("S0", 0, true),
	sf("Season 2023", 2023, true), sf("Season 2 - 2019", 2, true), sf("Season 12345", 0, false),
	sf("Series 1", 1, true), sf("Series 2", 2, true), sf("Series 12", 12, true), sf("series 3", 3, true),
	sf("Series 2 (2012)", 2, true),
	sf("Staffel 1", 1, true), sf("Staffel 01", 1, true), sf("Saison 1", 1, true), sf("Saison 02", 2, true),
	sf("Temporada 1", 1, true), sf("Temporada 01 - Titulo", 1, true), sf("Stagione 1", 1, true),
	sf("Seizoen 02", 2, true), sf("Sezon 1", 1, true), sf("Kausi 1", 1, true), sf("Säsong 1", 1, true),
	sf("Сезон 1", 1, true),
	sf("シーズン1", 1, true),
	sf("第1季", 1, true),
	sf("시즌 1", 1, true),
	sf("Season One", 1, true),
	sf("Season Two", 2, true),
	sf("1", 0, false),   // decision: a bare number folder is not a season
	sf("01", 0, false),  // decision: a bare number folder is not a season
	sf("001", 0, false), // decision: a bare number folder is not a season
	sf("Specials", 0, true), sf("specials", 0, true), sf("SPECIALS", 0, true), sf("Special", 0, true),
	sf("Specials (2010)", 0, true), sf("Season 0 - Specials", 0, true), sf("Specials 2", 0, true),
	sf("Extras", 0, false), sf("Special Features", 0, false), sf("Featurettes", 0, false),
	sf("Season", 0, false), sf("Seasons", 0, false), sf("Seasonal Favourites", 0, false),
	sf("Series Finale Party", 0, false), sf("Series", 0, false), sf("Season A", 0, false),
	sf("Seasoned Players", 0, false), sf("Season 1x", 0, false),
	sf("S01E01", 0, false), sf("s01e01", 0, false), sf("S1E1", 0, false), sf("Sample", 0, false),
	sf("Samples", 0, false), sf("S", 0, false), sf("SP", 0, false), sf("Soundtrack", 0, false),
	sf("Show Name", 0, false), sf("2023", 0, false), sf("", 0, false), sf("   ", 0, false),
	sf("Season 1-3", 0, false),
	sf("S01-S03", 0, false),
	sf("Seasons 1-2", 0, false),
	sf("Show/Season 3", 3, true), sf("Season 3/", 3, true), sf("a/b/Season 04", 4, true),
	sf("Season 1.5", 0, false),
}

func TestTTSeasonFolders(t *testing.T) {
	for i, r := range seasonFolders {
		o := map[string]string{}
		if r.bug != "" {
			o["bug"] = r.bug
		}
		run(t, i, r.in, o, func(t *testing.T) {
			n, ok := ParseSeasonFolder(r.in)
			if ok != r.ok || (ok && n != r.n) {
				t.Errorf("ParseSeasonFolder(%q) = %d,%v want %d,%v", r.in, n, ok, r.n, r.ok)
			}
		})
	}
	t.Logf("%d season folder rows", len(seasonFolders))
}

func TestTTYearFolder(t *testing.T) {
	rows := []struct {
		in string
		y  int
		ok bool
	}{
		{"2023", 2023, true}, {"2020", 2020, true}, {"1999", 1999, true}, {" 2023 ", 2023, true},
		{"Season 2023", 2023, true}, {"S2023", 2023, true}, {"1899", 0, false}, {"3000", 0, false},
		{"Uploads", 0, false}, {"2023 Uploads", 0, false}, {"Season 12", 0, false}, {"20233", 0, false},
		{"202", 0, false}, {"", 0, false}, {"Year 2023", 0, false},
	}
	for _, r := range rows {
		y, ok := YearFolder(r.in)
		if y != r.y || ok != r.ok {
			t.Errorf("YearFolder(%q) = %d,%v want %d,%v", r.in, y, ok, r.y, r.ok)
		}
	}
}

type serrow struct {
	in    string
	title string
	year  int
	id    string
	bug   string
}

func se(in, title string, year int, o ...string) serrow {
	r := serrow{in: in, title: title, year: year}
	for _, x := range o {
		k, v, _ := strings.Cut(x, "=")
		switch k {
		case "id":
			r.id = v
		case "bug":
			r.bug = v
		}
	}
	return r
}

func genSeriesRows() []serrow {
	var rows []serrow
	for _, s := range showNames {
		y := ""
		if s.year != 0 {
			y = " (" + strconv.Itoa(s.year) + ")"
		}
		base := strings.TrimSuffix(s.name, y)
		if s.year == 0 {
			rows = append(rows, se(base+" (2010)", base, 2010))
		}
		rows = append(rows,
			se(base+y, base, s.year),
			se(base+y+" [tvdbid-81189]", base, s.year, "id=tvdb:81189"),
			se(base+y+" {tvdb-81189}", base, s.year, "id=tvdb:81189"),
			se(base+y+" [imdbid-tt0903747]", base, s.year, "id=imdb:tt0903747"),
		)
	}
	return rows
}

var plainSeries = []serrow{
	se("Breaking Bad", "Breaking Bad", 0), se("Breaking Bad (2008)", "Breaking Bad", 2008),
	se("Breaking Bad (2008) [tvdbid-81189]", "Breaking Bad", 2008, "id=tvdb:81189"),
	se("Breaking Bad [tvdb-81189]", "Breaking Bad", 0, "id=tvdb:81189"),
	se("Breaking Bad (2008) {tmdb-1396}", "Breaking Bad", 2008, "id=tmdb:1396"),
	se("Breaking Bad (2008) [tmdbid-1396] [tvdbid-81189]", "Breaking Bad", 2008, "id=tmdb:1396,tvdb:81189"),
	se("Breaking.Bad.2008", "Breaking Bad", 2008),
	se("Breaking_Bad_(2008)", "Breaking Bad", 2008),
	se("breaking bad", "breaking bad", 0), se("BREAKING BAD", "BREAKING BAD", 0),
	se("Shows/Breaking Bad (2008)", "Breaking Bad", 2008), se("Breaking Bad (2008)/", "Breaking Bad", 2008),
	se(" Breaking Bad ", "Breaking Bad", 0),
	se("The Office (US) (2005)", "The Office (US)", 2005), se("The Office (UK) (2001)", "The Office (UK)", 2001),
	se("The Office (2005)", "The Office", 2005), se("The Office (US)", "The Office (US)", 0),
	se("Doctor Who (1963)", "Doctor Who", 1963), se("Doctor Who (2005)", "Doctor Who", 2005),
	se("Doctor Who (2005) [tvdbid-78804]", "Doctor Who", 2005, "id=tvdb:78804"),
	se("1883", "1883", 0), se("1923 (2022)", "1923", 2022), se("1899 (2022)", "1899", 2022),
	se("24 (2001)", "24", 2001), se("24", "24", 0), se("9-1-1 (2018)", "9-1-1", 2018),
	se("The 100 (2014)", "The 100", 2014), se("Room 104 (2017)", "Room 104", 2017),
	se("Reno 911!", "Reno 911!", 0), se("60 Minutes", "60 Minutes", 0), se("Area 51", "Area 51", 0),
	se("2 Broke Girls (2011)", "2 Broke Girls", 2011), se("3x3 Eyes", "3x3 Eyes", 0),
	se("Stargate SG-1 (1997)", "Stargate SG-1", 1997), se("Babylon 5 (1993)", "Babylon 5", 1993),
	se("Law & Order: SVU (1999)", "Law & Order: SVU", 1999), se("Law & Order - SVU (1999)", "Law & Order - SVU", 1999),
	se("Mr. Robot (2015)", "Mr. Robot", 2015),
	se("Marvel's Agents of S.H.I.E.L.D. (2013)", "Marvel's Agents of S.H.I.E.L.D.", 2013),
	se("The X-Files (1993)", "The X-Files", 1993), se("Blue's Clues (1996)", "Blue's Clues", 1996),
	se("Star Trek: The Next Generation (1987)", "Star Trek: The Next Generation", 1987),
	se("Star Trek - The Next Generation (1987)", "Star Trek - The Next Generation", 1987),
	se("Cosmos: A Spacetime Odyssey (2014)", "Cosmos: A Spacetime Odyssey", 2014),
	se("NCIS - Los Angeles (2009)", "NCIS - Los Angeles", 2009),
	se("Hawaii Five-0 (2010)", "Hawaii Five-0", 2010), se("Black-ish (2014)", "Black-ish", 2014),
	se("S.W.A.T. (2017)", "S.W.A.T.", 2017), se("E.R. (1994)", "E.R.", 1994),
	se("M*A*S*H (1972)", "M*A*S*H", 1972), se("House M.D. (2004)", "House M.D.", 2004),
	se("Dexter: Resurrection (2025)", "Dexter: Resurrection", 2025),
	se("Limited Series (2020)", "Limited Series", 2020), se("Internal (2012)", "Internal", 2012),
	se("Dual (2022)", "Dual", 2022), se("Complete (2012)", "Complete", 2012),
	se("Shōgun (2024)", "Shōgun", 2024), se("Shogun (2024)", "Shogun", 2024),
	se("進撃の巨人", "進撃の巨人", 0), se("進撃の巨人 (2013)", "進撃の巨人", 2013),
	se("Игра престолов (2011)", "Игра престолов", 2011), se("오징어 게임 (2021)", "오징어 게임", 2021),
	se("La Casa de Papel (2017)", "La Casa de Papel", 2017),
	se("Breaking.Bad.S01.1080p.BluRay.x264-GRP", "Breaking Bad", 0),
	se("Breaking.Bad.S01-S05.COMPLETE.1080p.BluRay.x264-GRP", "Breaking Bad", 0),
	se("Breaking Bad Season 1", "Breaking Bad", 0),
	se("Breaking.Bad.Complete.Series.1080p", "Breaking Bad", 0),
	se("Show (2010) - Extended", "Show", 2010),
	se("Show (2010-2015)", "Show", 0),
	se("Show [2010]", "Show", 2010),
	se("Show (2010) [1080p]", "Show", 2010),
	se("[Group] Show (2010)", "Show", 2010),
	se("Show (US) (2010)", "Show (US)", 2010),
	se("", "", 0),
}

func TestTTSeriesFolders(t *testing.T) {
	rows := append(append([]serrow{}, plainSeries...), genSeriesRows()...)
	for i, r := range rows {
		o := map[string]string{}
		if r.bug != "" {
			o["bug"] = r.bug
		}
		run(t, i, r.in, o, func(t *testing.T) {
			got := ParseSeriesFolder(r.in)
			if got.Title != r.title {
				t.Errorf("title = %q, want %q", got.Title, r.title)
			}
			if got.Year != r.year {
				t.Errorf("year = %d, want %d", got.Year, r.year)
			}
			if s := idsString(got.IDs); s != r.id {
				t.Errorf("ids = %q, want %q", s, r.id)
			}
		})
	}
	t.Logf("%d series folder rows", len(rows))
}
