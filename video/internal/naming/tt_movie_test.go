package naming

import (
	"strings"
	"testing"
)

type mrow struct {
	in     string
	folder bool
	title  string
	year   int
	part   int
	o      map[string]string
}

// mv builds a movie file row. Options: v=<version> (v=none expects ""),
// p=<part>, x=<extra kind>, e=<edition>, r=<resolution>, id=imdb:tt1,tmdb:2,
// ambiguous=<why>.
func mv(in, title string, year int, o ...string) mrow {
	m := optMap(o)
	p, _ := strconv_atoi(m["p"])
	return mrow{in: in, title: title, year: year, part: p, o: m}
}

func mvf(in, title string, year int, o ...string) mrow {
	r := mv(in, title, year, o...)
	r.folder = true
	return r
}

func strconv_atoi(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	return atoi(s)
}

func checkMovie(t *testing.T, r mrow) {
	t.Helper()
	var got Movie
	if r.folder {
		got = ParseMovieFolder(r.in)
	} else {
		got = ParseMovieFile(r.in)
	}
	if got.Title != r.title {
		t.Errorf("title = %q, want %q", got.Title, r.title)
	}
	if got.Year != r.year {
		t.Errorf("year = %d, want %d", got.Year, r.year)
	}
	if got.Part != r.part {
		t.Errorf("part = %d, want %d", got.Part, r.part)
	}
	if got.Extra != ExtraKind(r.o["x"]) {
		t.Errorf("extra = %q, want %q", got.Extra, r.o["x"])
	}
	if v, ok := r.o["v"]; ok {
		if v == "none" {
			v = ""
		}
		if got.Version != v {
			t.Errorf("version = %q, want %q", got.Version, v)
		}
	}
	if e, ok := r.o["e"]; ok {
		if e == "none" {
			e = ""
		}
		if got.Edition != e {
			t.Errorf("edition = %q, want %q", got.Edition, e)
		}
	}
	if e, ok := r.o["r"]; ok {
		if e == "none" {
			e = ""
		}
		if got.Resolution != e {
			t.Errorf("resolution = %q, want %q", got.Resolution, e)
		}
	}
	if id, ok := r.o["id"]; ok {
		if id == "none" {
			id = ""
		}
		if s := idsString(got.IDs); s != id {
			t.Errorf("ids = %q, want %q", s, id)
		}
	}
	checkSane(t, r.in, got.Title, got.Version, got.Edition, got.Resolution)
}

type famousMovie struct {
	title string // as a Plex folder would spell it
	year  int
	scene string // dotted scene spelling of the title, "" = derive from title
	st    string // title expected from the scene spelling, "" = title
}

// libTitle is the title expected from the library spelling of a famous
// movie. Decision: fullwidth stand-ins for illegal file-name characters map
// back to ASCII in titles.
func libTitle(f famousMovie) string { return unFullwidth(f.title) }

var famousMovies = []famousMovie{
	{"1917", 2019, "1917", ""},
	{"2001 - A Space Odyssey", 1968, "2001.A.Space.Odyssey", "2001 A Space Odyssey"},
	{"2012", 2009, "2012", ""},
	{"Blade Runner 2049", 2017, "Blade.Runner.2049", "Blade Runner 2049"},
	{"1984", 1984, "1984", ""},
	{"1984", 1956, "1984", ""},
	{"Wonder Woman 1984", 2020, "Wonder.Woman.1984", "Wonder Woman 1984"},
	{"2 Fast 2 Furious", 2003, "2.Fast.2.Furious", "2 Fast 2 Furious"},
	{"Se7en", 1995, "Se7en", ""},
	{"300", 2006, "300", ""},
	{"21 Jump Street", 2012, "21.Jump.Street", "21 Jump Street"},
	{"Apollo 13", 1995, "Apollo.13", "Apollo 13"},
	{"District 9", 2009, "District.9", "District 9"},
	{"10 Things I Hate About You", 1999, "10.Things.I.Hate.About.You", "10 Things I Hate About You"},
	{"Ocean's 8", 2018, "Ocean's.8", "Ocean's 8"},
	{"The 400 Blows", 1959, "The.400.Blows", "The 400 Blows"},
	{"12 Angry Men", 1957, "12.Angry.Men", "12 Angry Men"},
	{"8½", 1963, "8½", ""},
	{"Fahrenheit 451", 1966, "Fahrenheit.451", "Fahrenheit 451"},
	{"Catch-22", 1970, "Catch-22", ""},
	{"The Matrix", 1999, "The.Matrix", "The Matrix"},
	{"Heat", 1995, "Heat", ""},
	{"Alien", 1979, "Alien", ""},
	{"Aliens", 1986, "Aliens", ""},
	{"Gladiator", 2000, "Gladiator", ""},
	{"Up", 2009, "Up", ""},
	{"Her", 2013, "Her", ""},
	{"It", 2017, "It", ""},
	{"Us", 2019, "Us", ""},
	{"X", 2022, "X", ""},
	{"M", 1931, "M", ""},
	{"Z", 1969, "Z", ""},
	{"Pi", 1998, "Pi", ""},
	{"Cars 2", 2011, "Cars.2", "Cars 2"},
	{"Toy Story 3", 2010, "Toy.Story.3", "Toy Story 3"},
	{"Ted 2", 2015, "Ted.2", "Ted 2"},
	{"Rocky IV", 1985, "Rocky.IV", "Rocky IV"},
	{"Jaws", 1975, "Jaws", ""},
	{"Psycho", 1960, "Psycho", ""},
	{"Titanic", 1997, "Titanic", ""},
	{"Avatar", 2009, "Avatar", ""},
	{"Inception", 2010, "Inception", ""},
	{"Interstellar", 2014, "Interstellar", ""},
	{"Pulp Fiction", 1994, "Pulp.Fiction", "Pulp Fiction"},
	{"Fight Club", 1999, "Fight.Club", "Fight Club"},
	{"The Godfather Part II", 1974, "The.Godfather.Part.II", "The Godfather Part II"},
	{"Back to the Future Part III", 1990, "Back.to.the.Future.Part.III", "Back to the Future Part III"},
	{"Kill Bill Vol. 1", 2003, "Kill.Bill.Vol.1", "Kill Bill Vol 1"},
	{"Harry Potter and the Deathly Hallows Part 1", 2010, "Harry.Potter.and.the.Deathly.Hallows.Part.1", "Harry Potter and the Deathly Hallows Part 1"},
	{"Harry Potter and the Deathly Hallows Part 2", 2011, "Harry.Potter.and.the.Deathly.Hallows.Part.2", "Harry Potter and the Deathly Hallows Part 2"},
	{"Dune Part Two", 2024, "Dune.Part.Two", "Dune Part Two"},
	{"Dune", 2021, "Dune", ""},
	{"Spider-Man No Way Home", 2021, "Spider-Man.No.Way.Home", "Spider-Man No Way Home"},
	{"The Extended Family", 2008, "The.Extended.Family", "The Extended Family"},
	{"The Interview", 2014, "The.Interview", "The Interview"},
	{"The Big Short", 2015, "The.Big.Short", "The Big Short"},
	{"Trailer Park Boys The Movie", 2006, "Trailer.Park.Boys.The.Movie", "Trailer Park Boys The Movie"},
	{"Deleted Scenes", 2013, "Deleted.Scenes", "Deleted Scenes"},
	{"Uncut Gems", 2019, "Uncut.Gems", "Uncut Gems"},
	{"Internal Affairs", 1990, "Internal.Affairs", "Internal Affairs"},
	{"Other People", 2016, "Other.People", "Other People"},
	{"Short Term 12", 2013, "Short.Term.12", "Short Term 12"},
	{"Part of the Family", 2010, "Part.of.the.Family", "Part of the Family"},
	{"Proper", 2012, "Proper", ""},
	{"Limited", 2013, "Limited", ""},
	{"Remastered", 2012, "Remastered", ""},
	{"The Unrated", 2011, "The.Unrated", "The Unrated"},
	{"S.W.A.T.", 2003, "S.W.A.T.", ""},
	{"M*A*S*H", 1970, "M*A*S*H", ""},
	{"E.T. the Extra-Terrestrial", 1982, "E.T.The.Extra-Terrestrial", "E.T. The Extra-Terrestrial"},
	{"WALL·E", 2008, "WALL·E", ""},
	{"Mr. & Mrs. Smith", 2005, "Mr.and.Mrs.Smith", "Mr and Mrs Smith"},
	{"Dr. Strangelove or - How I Learned to Stop Worrying and Love the Bomb", 1964, "Dr.Strangelove.or.How.I.Learned.to.Stop.Worrying.and.Love.the.Bomb", "Dr Strangelove or How I Learned to Stop Worrying and Love the Bomb"},
	{"(500) Days of Summer", 2009, "500.Days.of.Summer", "500 Days of Summer"},
	{"*batteries not included", 1987, "batteries.not.included", "batteries not included"},
	{"Face-Off", 1997, "Face-Off", ""},
	{"V.H.S.", 2012, "V.H.S.", ""},
	{"L.A. Confidential", 1997, "L.A.Confidential", "L.A. Confidential"},
	{"U.S. Marshals", 1998, "U.S.Marshals", "U.S. Marshals"},
	{"A.I. Artificial Intelligence", 2001, "A.I.Artificial.Intelligence", "A.I. Artificial Intelligence"},
	{"Tron - Legacy", 2010, "Tron.Legacy", "Tron Legacy"},
	{"Tron: Legacy", 2010, "Tron.Legacy", "Tron Legacy"},
	{"Tron： Legacy", 2010, "Tron.Legacy", "Tron Legacy"}, // library title expected as "Tron: Legacy", see libTitle
	{"Amélie", 2001, "Amélie", ""},
	{"Amélie", 2001, "Amélie", ""},
	{"千と千尋の神隠し", 2001, "千と千尋の神隠し", ""},
	{"Пираты Карибского моря", 2003, "Пираты.Карибского.моря", "Пираты Карибского моря"},
	{"기생충", 2019, "기생충", ""},
	{"ישראל", 2010, "ישראל", ""},
	{"مصر القديمة", 2005, "مصر.القديمة", "مصر القديمة"},
	{"Léon - The Professional", 1994, "Léon.The.Professional", "Léon The Professional"},
	{"Crouching Tiger, Hidden Dragon", 2000, "Crouching.Tiger.Hidden.Dragon", "Crouching Tiger Hidden Dragon"},
	{"Mission Impossible - Fallout", 2018, "Mission.Impossible.Fallout", "Mission Impossible Fallout"},
	{"Star Wars Episode IV - A New Hope", 1977, "Star.Wars.Episode.IV.A.New.Hope", "Star Wars Episode IV A New Hope"},
	{"John Wick Chapter 4", 2023, "John.Wick.Chapter.4", "John Wick Chapter 4"},
	{"Ocean's Eleven", 2001, "Ocean's.Eleven", "Ocean's Eleven"},
	{"Schindler's List", 1993, "Schindler's.List", "Schindler's List"},
	{"Das Boot", 1981, "Das.Boot", "Das Boot"},
	{"Mr. Nobody", 2009, "Mr.Nobody", "Mr Nobody"},
	{"St. Elmo's Fire", 1985, "St.Elmo's.Fire", "St Elmo's Fire"},
	{"Dr. No", 1962, "Dr.No", "Dr No"},
	{"The French Connection", 1971, "The.French.Connection", "The French Connection"},
	{"The Italian Job", 2003, "The.Italian.Job", "The Italian Job"},
	{"The German Doctor", 2013, "The.German.Doctor", "The German Doctor"},
	{"My Dual Life", 2014, "My.Dual.Life", "My Dual Life"},
	{"Complete Unknown", 2024, "Complete.Unknown", "Complete Unknown"},
	{"Hell or High Water", 2016, "Hell.or.High.Water", "Hell or High Water"},
	{"The Web", 2014, "The.Web", "The Web"},
	{"Dolby Dreams", 2015, "Dolby.Dreams", "Dolby Dreams"},
	{"Multi", 2013, "Multi", ""},
}

var plainMovies = []mrow{
	// bare names with no year
	mv("Heat.mkv", "Heat", 0), mv("The Matrix.mkv", "The Matrix", 0), mv("1917.mkv", "1917", 0),
	mv("The Extended Family.mkv", "The Extended Family", 0), mv("The Interview.mkv", "The Interview", 0),
	mv("Deleted Scenes.mkv", "Deleted Scenes", 0), mv("Uncut Gems.mkv", "Uncut Gems", 0),
	mv("Internal Affairs.mkv", "Internal Affairs", 0), mv("Other People.mkv", "Other People", 0),
	mv("Short Term 12.mkv", "Short Term 12", 0), mv("Part of the Family.mkv", "Part of the Family", 0),
	mv("The Scene.mkv", "The Scene", 0), mv("Proper.mkv", "Proper", 0),
	mv("Trailer Park Boys The Movie.mkv", "Trailer Park Boys The Movie", 0),
	mv("Apollo 13.mkv", "Apollo 13", 0), mv("Se7en.mkv", "Se7en", 0), mv("300.mkv", "300", 0),
	mv("12 Angry Men.mkv", "12 Angry Men", 0), mv("Catch-22.mkv", "Catch-22", 0),
	mv("Face-Off.mkv", "Face-Off", 0), mv("Amélie.mkv", "Amélie", 0),
	mv("Harry Potter and the Deathly Hallows Part 1.mkv", "Harry Potter and the Deathly Hallows Part 1", 0),
	mv("Kill Bill Vol. 1.mkv", "Kill Bill Vol. 1", 0),
	mv("Dune Part Two.mkv", "Dune Part Two", 0),
	mv("Mr. Robot Movie.mkv", "Mr. Robot Movie", 0),
	mv("S.W.A.T..mkv", "S.W.A.T.", 0),
	// year forms
	mv("Movie (2010).mkv", "Movie", 2010), mv("Movie [2010].mkv", "Movie", 2010),
	mv("Movie {2010}.mkv", "Movie", 0), // decision: {2010} is not a year mv("Movie 2010.mkv", "Movie", 2010),
	mv("Movie.2010.mkv", "Movie", 2010), mv("Movie_2010_.mkv", "Movie", 2010),
	mv("Movie (1899).mkv", "Movie (1899)", 0), // out of range: stays in title
	mv("Movie (3000).mkv", "Movie (3000)", 0),
	mv("Movie (2010) (2011).mkv", "Movie (2010)", 2011),
	mv("Movie (1999) 2010.mkv", "Movie (1999)", 2010),
	// versions
	mv("Movie (2010) - 1080p.mkv", "Movie", 2010, "v=1080p", "r=1080p"),
	mv("Movie (2010) - 720p.mkv", "Movie", 2010, "v=720p", "r=720p"),
	mv("Movie (2010) - 2160p HDR.mkv", "Movie", 2010, "v=2160p HDR", "r=2160p"),
	mv("Movie (2010) - 4K.mkv", "Movie", 2010, "v=4K", "r=4K"),
	mv("Movie (2010) - 4K HDR10.mkv", "Movie", 2010, "v=4K HDR10", "r=4K"),
	mv("Movie (2010) - 1080p BluRay.mkv", "Movie", 2010, "v=1080p BluRay"),
	mv("Movie (2010) [1080p].mkv", "Movie", 2010, "v=1080p"),
	mv("Movie (2010) (1080p).mkv", "Movie", 2010, "v=1080p"),
	mv("Movie (2010) [Bluray-1080p].mkv", "Movie", 2010, "v=Bluray-1080p"),
	mv("Movie (2010) - SD.mkv", "Movie", 2010, "v=SD"),
	mv("Movie (2010) - DVD.mkv", "Movie", 2010, "v=DVD"),
	mv("Movie (2010) - Blu-ray.mkv", "Movie", 2010, "v=Blu-ray"),
	mv("Movie (2010) - HDR.mkv", "Movie", 2010, "v=HDR"),
	mv("Movie (2010) - Dolby Vision.mkv", "Movie", 2010, "v=Dolby Vision"),
	mv("Movie (2010) - 3D.mkv", "Movie", 2010, "v=3D"),
	mv("Movie (2010) - 3D HSBS.mkv", "Movie", 2010, "v=3D HSBS"),
	mv("Movie (2010) [3D].mkv", "Movie", 2010, "v=3D"),
	mv("Movie (2010) - Theatrical.mkv", "Movie", 2010, "v=Theatrical", "e=Theatrical"),
	mv("Movie (2010) - Final Cut.mkv", "Movie", 2010, "v=Final Cut", "e=Final Cut"),
	mv("Movie (2010) - Extended Edition.mkv", "Movie", 2010, "v=Extended Edition", "e=Extended Edition"),
	mv("Movie (2010) - Unrated.mkv", "Movie", 2010, "v=Unrated", "e=Unrated"),
	mv("Movie (2010) - IMAX.mkv", "Movie", 2010, "v=IMAX", "e=IMAX"),
	mv("Movie (2010) - Remastered.mkv", "Movie", 2010, "v=Remastered", "e=Remastered"),
	mv("Movie (2010) - Open Matte.mkv", "Movie", 2010, "v=Open Matte", "e=Open Matte"),
	mv("Movie (2010) - Criterion.mkv", "Movie", 2010, "v=Criterion", "e=Criterion"),
	mv("Movie (2010) - Special Edition.mkv", "Movie", 2010, "v=Special Edition", "e=Special Edition"),
	mv("Movie (2010) - Ultimate Edition.mkv", "Movie", 2010, "v=Ultimate Edition", "e=Ultimate Edition"),
	mv("Movie (2010) - Collector's Edition.mkv", "Movie", 2010, "v=Collector's Edition", "e=Collector's Edition"),
	mv("Movie (2010) - Director's Cut 1080p.mkv", "Movie", 2010, "e=Director's Cut"),
	mv("Movie (2010) - Producer's Cut.mkv", "Movie", 2010, "v=Producer's Cut"),
	mv("Movie (2010) {edition-Director's Cut}.mkv", "Movie", 2010, "v=Director's Cut", "e=Director's Cut"),
	mv("Movie (2010) {edition-IMAX}.mkv", "Movie", 2010, "v=IMAX", "e=IMAX"),
	mv("Movie (2010) {edition-Extended Cut}.mkv", "Movie", 2010, "e=Extended Cut"),
	mv("Movie (2010) {edition-Black & White}.mkv", "Movie", 2010, "e=Black & White"),
	mv("Movie (2010) {edition-}.mkv", "Movie", 2010, "e=none"),
	mv("Movie (2010) [imdbid-tt0133093] {edition-Final Cut}.mkv", "Movie", 2010, "e=Final Cut", "id=imdb:tt0133093"),
	mv("Movie.2010.Directors.Cut.1080p.BluRay.x264-GRP.mkv", "Movie", 2010, "e=Directors Cut", "r=1080p"),
	mv("Movie.2010.Extended.Edition.1080p.BluRay.x264-GRP.mkv", "Movie", 2010, "e=Extended Edition"),
	mv("Movie.2010.EXTENDED.1080p.BluRay.x264-GRP.mkv", "Movie", 2010, "e=EXTENDED"),
	mv("Movie.2010.UNRATED.1080p.BluRay.x264-GRP.mkv", "Movie", 2010, "e=UNRATED"),
	mv("Movie.2010.REMASTERED.1080p.BluRay.x264-GRP.mkv", "Movie", 2010, "e=REMASTERED"),
	mv("Movie.2010.IMAX.1080p.BluRay.x264-GRP.mkv", "Movie", 2010, "e=IMAX"),
	mv("Movie.2010.Theatrical.Cut.1080p.BluRay.x264-GRP.mkv", "Movie", 2010, "e=Theatrical Cut"),
	mv("Movie.2010.Open.Matte.1080p.WEB-DL.mkv", "Movie", 2010, "e=Open Matte"),
	mv("Movie.2010.Final.Cut.1080p.BluRay.mkv", "Movie", 2010, "e=Final Cut"),
	mv("Movie.2010.Criterion.1080p.BluRay.x264-GRP.mkv", "Movie", 2010, "e=Criterion"),
	mv("Movie.2010.Ultimate.Edition.2160p.UHD.BluRay.mkv", "Movie", 2010, "e=Ultimate Edition"),
	mv("Blade.Runner.1982.Final.Cut.1080p.BluRay.x264-GRP.mkv", "Blade Runner", 1982, "e=Final Cut"),
	mv("Blade Runner (1982) {edition-Final Cut}.mkv", "Blade Runner", 1982, "e=Final Cut", "v=Final Cut"),
	mv("Apocalypse Now (1979) - Redux.mkv", "Apocalypse Now", 1979, "e=Redux", "v=Redux"),
	mv("Apocalypse.Now.1979.Final.Cut.2160p.UHD.BluRay.mkv", "Apocalypse Now", 1979, "e=Final Cut"),
	mv("Movie.2010.1080p.BluRay.x264-GRP.mkv", "Movie", 2010, "r=1080p", "v=none"),
	mv("Movie.2010.2160p.WEB-DL.DDP5.1.Atmos.DV.HDR.H.265-GRP.mkv", "Movie", 2010, "r=2160p"),
	mv("Movie.2010.720p.HDTV.x264-GRP.mkv", "Movie", 2010, "r=720p"),
	mv("Movie.2010.PROPER.1080p.BluRay.x264-GRP.mkv", "Movie", 2010),
	mv("Movie.2010.REPACK.1080p.BluRay.x264-GRP.mkv", "Movie", 2010),
	mv("Movie.2010.INTERNAL.1080p.BluRay.x264-GRP.mkv", "Movie", 2010),
	mv("Movie.2010.LIMITED.1080p.BluRay.x264-GRP.mkv", "Movie", 2010),
	mv("Movie.2010.MULTi.1080p.BluRay.x264-GRP.mkv", "Movie", 2010),
	mv("Movie.2010.FRENCH.1080p.BluRay.x264-GRP.mkv", "Movie", 2010),
	mv("Movie.2010.TRUEFRENCH.720p.BDRip.XviD-GRP.avi", "Movie", 2010),
	mv("Movie.2010.DVDRip.XviD-GRP.avi", "Movie", 2010),
	mv("Movie.2010.DVDScr.XviD-GRP.avi", "Movie", 2010),
	mv("Movie.2010.HDCAM.x264-GRP.mkv", "Movie", 2010),
	mv("Movie.2010.BDRip.x264-GRP.mkv", "Movie", 2010),
	mv("Movie.2010.BRRip.XviD.AC3-GRP.avi", "Movie", 2010),
	mv("Movie.2010.REMUX.1080p.BluRay.AVC.DTS-HD.MA.5.1-GRP.mkv", "Movie", 2010),
	mv("Movie.2010.1080p.BluRay.DDP7.1.x265.10bit-GRP.mkv", "Movie", 2010),
	mv("Movie.2010.1080p.AMZN.WEB-DL.DDP5.1.H.264-NTb.mkv", "Movie", 2010),
	mv("Movie.2010.1080p.NF.WEB-DL.DD+5.1.Atmos.x264-CM8.mkv", "Movie", 2010),
	mv("Movie.2010.1080p.WEB-DL.AAC2.0.H.264-d3g.mkv", "Movie", 2010),
	mv("Movie.2010.HDR.2160p.WEB.H265-GRP.mkv", "Movie", 2010),
	mv("Movie.2010.2160p.UHD.BluRay.x265.10bit.HDR.TrueHD.7.1.Atmos-GRP.mkv", "Movie", 2010),
	mv("Movie.2010.1080p.Hi10P.BluRay.x264-GRP.mkv", "Movie", 2010),
	mv("Movie (2010) [Bluray-1080p][DTS 5.1][x264]-GRP.mkv", "Movie", 2010),
	mv("Movie (2010) {imdb-tt0133093} [Bluray-1080p Proper][DV HDR10][DTS-HD MA 5.1][x265]-RlsGrp.mkv", "Movie", 2010, "id=imdb:tt0133093"),
	mv("Movie (2010) [WEBDL-2160p][HDR10][EAC3 Atmos 5.1][h265]-GRP.mkv", "Movie", 2010),
	mv("Movie.Title.2010.1080p.BluRay.H264.AAC-RARBG.mp4", "Movie Title", 2010),
	mv("Movie.Title.2010.720p.BluRay.x264.[YTS.MX].mp4", "Movie Title", 2010),
	mv("Movie Title (2010) [1080p] [BluRay] [5.1] [YTS.MX].mp4", "Movie Title", 2010),
	mv("Movie.Title.2010.1080p.WEBRip.x264-[GRP].mkv", "Movie Title", 2010),
	mv("[GRP] Movie Title (2010) [1080p].mkv", "Movie Title", 2010),
	mv("[GRP] Movie Title [1080p].mkv", "Movie Title", 0),
	mv("Movie.Title.2010.1080p.BluRay.x264-GRP.sample.mkv", "Movie Title", 2010),
	// ids
	mv("The Matrix (1999) [imdbid-tt0133093].mkv", "The Matrix", 1999, "id=imdb:tt0133093"),
	mv("The Matrix (1999) {imdb-tt0133093}.mkv", "The Matrix", 1999, "id=imdb:tt0133093"),
	mv("The Matrix (1999) [imdb-tt0133093].mkv", "The Matrix", 1999, "id=imdb:tt0133093"),
	mv("The Matrix (1999) (imdbid-tt0133093).mkv", "The Matrix", 1999, "id=imdb:tt0133093"),
	mv("The Matrix (1999) [tmdbid-603].mkv", "The Matrix", 1999, "id=tmdb:603"),
	mv("The Matrix (1999) {tmdb-603}.mkv", "The Matrix", 1999, "id=tmdb:603"),
	mv("The Matrix (1999) [tmdb=603].mkv", "The Matrix", 1999, "id=tmdb:603"),
	mv("The Matrix (1999) [tmdbid=603].mkv", "The Matrix", 1999, "id=tmdb:603"),
	mv("The Matrix (1999) [tmdb 603].mkv", "The Matrix", 1999, "id=tmdb:603"),
	mv("The Matrix (1999) [tmdb:603].mkv", "The Matrix", 1999, "id=tmdb:603"),
	mv("The Matrix (1999) [IMDBID-TT0133093].mkv", "The Matrix", 1999, "id=imdb:tt0133093"),
	mv("The Matrix (1999) [tvdbid-290434].mkv", "The Matrix", 1999, "id=tvdb:290434"),
	mv("The Matrix (1999) [imdbid-tt0133093] [tmdbid-603].mkv", "The Matrix", 1999, "id=imdb:tt0133093,tmdb:603"),
	mv("The Matrix (1999) {tmdb-603} {imdb-tt0133093}.mkv", "The Matrix", 1999, "id=imdb:tt0133093,tmdb:603"),
	mv("The Matrix (1999) [imdbid-tt0133093] - 1080p.mkv", "The Matrix", 1999, "id=imdb:tt0133093", "v=1080p"),
	mv("The Matrix (1999) {tmdb-603} - 4K.mkv", "The Matrix", 1999, "id=tmdb:603", "v=4K"),
	mv("The.Matrix.1999.tt0133093.1080p.BluRay.x264-GRP.mkv", "The Matrix", 1999, "id=imdb:tt0133093"),
	mv("The Matrix [imdbid-tt0133093].mkv", "The Matrix", 0, "id=imdb:tt0133093"),
	mv("The Matrix [tmdbid-603] (1999).mkv", "The Matrix", 1999, "id=tmdb:603"),
	mv("[imdbid-tt0133093] The Matrix (1999).mkv", "The Matrix", 1999, "id=imdb:tt0133093"),
	mv("The Matrix (1999) [imdbid-tt12].mkv", "The Matrix", 1999, "id=none"),
	mv("The Matrix (1999) [tmdbid-abc].mkv", "The Matrix", 1999, "id=none"),
	mv("The Matrix (1999) [tmdbid-].mkv", "The Matrix", 1999, "id=none"),
	mv("The Matrix (1999) [tmdbid-12345678901].mkv", "The Matrix", 1999, "id=none"),
	mv("The Matrix (1999) [imdbid-tt01330930000].mkv", "The Matrix", 1999, "id=none"),
	mv("The Matrix (1999) [imdbid-nm0000206].mkv", "The Matrix", 1999, "id=none"),
	mv("Tt0133093 Movie (2010).mkv", "Movie", 2010, "id=imdb:tt0133093"),
	// parts
	mv("Movie (2010) - cd1.mkv", "Movie", 2010, "p=1"),
	mv("Movie (2010) - cd2.mkv", "Movie", 2010, "p=2"),
	mv("Movie (2010) cd2.avi", "Movie", 2010, "p=2"),
	mv("Movie (2010) CD 2.avi", "Movie", 2010, "p=2"),
	mv("Movie (2010) CD2.avi", "Movie", 2010, "p=2"),
	mv("Movie.2010.cd1.avi", "Movie", 2010, "p=1"),
	mv("Movie.2010.CD.2.avi", "Movie", 2010, "p=2"),
	mv("Movie.2010.disc1.mkv", "Movie", 2010, "p=1"),
	mv("Movie.2010.Disc.2.mkv", "Movie", 2010, "p=2"),
	mv("Movie (2010) disk1.mkv", "Movie", 2010, "p=1"),
	mv("Movie (2010) disk-2.mkv", "Movie", 2010, "p=2"),
	mv("Movie (2010) cd-2.mkv", "Movie", 2010, "p=2"),
	mv("Movie (2010) part1.mkv", "Movie", 2010, "p=1"),
	mv("Movie (2010) part2.mkv", "Movie", 2010, "p=2"),
	mv("Movie (2010) - part 2.mkv", "Movie", 2010, "p=2"),
	mv("Movie (2010) - Part 1.mkv", "Movie", 2010, "p=1"),
	mv("Movie (2010) pt1.mkv", "Movie", 2010, "p=1"),
	mv("Movie (2010) pt.2.mkv", "Movie", 2010, "p=2"),
	mv("Movie (2010) - pt2.mkv", "Movie", 2010, "p=2"),
	mv("Movie (2010) dvd1.mkv", "Movie", 2010, "p=1"),
	mv("Movie (2010) DVD 2.mkv", "Movie", 2010, "p=2"),
	mv("Movie - pt1.mkv", "Movie", 0, "p=1"),
	mv("Movie - part 2.mkv", "Movie", 0, "p=2"),
	mv("Movie-cd1.avi", "Movie", 0, "p=1"),
	mv("Movie_cd2.avi", "Movie", 0, "p=2"),
	mv("Movie.cd2.avi", "Movie", 0, "p=2"),
	mv("Movie (2010) - cd10.avi", "Movie", 2010, "p=10"),
	mv("Movie (2010) - cd0.avi", "Movie", 2010, "p=0"),
	mv("Movie (2010) - cd1 - 1080p.avi", "Movie", 2010, "p=1"),
	mv("Movie (2010) - 1080p - cd2.avi", "Movie", 2010, "p=2", "v=1080p"),
	// titles that contain part words
	mv("Harry Potter and the Deathly Hallows Part 1 (2010).mkv", "Harry Potter and the Deathly Hallows Part 1", 2010),
	mv("Harry Potter and the Deathly Hallows - Part 1 (2010).mkv", "Harry Potter and the Deathly Hallows - Part 1", 2010),
	mv("Kill Bill Vol. 1 (2003).mkv", "Kill Bill Vol. 1", 2003),
	mv("Kill Bill - Vol. 2 (2004).mkv", "Kill Bill - Vol. 2", 2004),
	mv("Dune Part Two (2024).mkv", "Dune Part Two", 2024),
	mv("Dune - Part Two (2024).mkv", "Dune - Part Two", 2024),
	mv("Dune Part 2 (2024) - 4K.mkv", "Dune Part 2", 2024, "v=4K"),
	mv("The Hunger Games Mockingjay - Part 1 (2014).mkv", "The Hunger Games Mockingjay - Part 1", 2014),
	mv("The Godfather Part II (1974) - cd1.mkv", "The Godfather Part II", 1974, "p=1"),
	mv("Harry.Potter.and.the.Deathly.Hallows.Part.1.2010.1080p.BluRay.x264-GRP.mkv", "Harry Potter and the Deathly Hallows Part 1", 2010),
	mv("Harry.Potter.and.the.Deathly.Hallows.Part.2.2011.720p.BluRay.x264-GRP.mkv", "Harry Potter and the Deathly Hallows Part 2", 2011),
	mv("Dune.Part.Two.2024.2160p.WEB-DL.DDP5.1.Atmos.DV.HDR.H.265-GRP.mkv", "Dune Part Two", 2024),
	mv("Dune.Part.2.2024.1080p.WEB-DL.DDP5.1.H.264-GRP.mkv", "Dune Part 2", 2024),
	mv("Kill.Bill.Vol.1.2003.1080p.BluRay.x264-GRP.mkv", "Kill Bill Vol 1", 2003),
	mv("Kill.Bill.Vol.2.2004.1080p.BluRay.x264-GRP.mkv", "Kill Bill Vol 2", 2004),
	mv("Back.to.the.Future.Part.II.1989.1080p.BluRay.x264-GRP.mkv", "Back to the Future Part II", 1989),
	// titles that are years / contain years
	mv("1917 (2019).mkv", "1917", 2019), mv("1917.2019.1080p.BluRay.x264-GRP.mkv", "1917", 2019),
	mv("1917 (2019) - 4K.mkv", "1917", 2019, "v=4K"),
	mv("2012 (2009).mkv", "2012", 2009), mv("2012.2009.720p.BluRay.x264-GRP.mkv", "2012", 2009),
	mv("2001 A Space Odyssey (1968).mkv", "2001 A Space Odyssey", 1968),
	mv("2001.A.Space.Odyssey.1968.1080p.BluRay.x264-GRP.mkv", "2001 A Space Odyssey", 1968),
	mv("2010 (1984).mkv", "2010", 1984), mv("2010.The.Year.We.Make.Contact.1984.720p.mkv", "2010 The Year We Make Contact", 1984),
	mv("Blade Runner 2049.mkv", "Blade Runner 2049", 0),
	mv("2046 (2004).mkv", "2046", 2004), mv("1408 (2007).mkv", "1408", 2007),
	mv("2001 Maniacs (2005).mkv", "2001 Maniacs", 2005),
	mv("2012.Doomsday.2008.DVDRip.XviD-GRP.avi", "2012 Doomsday", 2008),
	mv("1941 (1979).mkv", "1941", 1979), mv("1900 (1976).mkv", "1900", 1976),
	mv("Fahrenheit 451 (2018) [1080p].mkv", "Fahrenheit 451", 2018, "v=1080p"),
	mv("Apollo 13 (1995) - 1080p.mkv", "Apollo 13", 1995, "v=1080p"),
	mv("Se7en (1995) {tmdb-807}.mkv", "Se7en", 1995, "id=tmdb:807"),
	mv("300 (2006) {tmdb-1271}.mkv", "300", 2006, "id=tmdb:1271"),
	mv("300.mkv", "300", 0), mv("300 - 1080p.mkv", "300", 0, "v=1080p"),
	mv("12 Angry Men (1957) [1080p].mkv", "12 Angry Men", 1957, "v=1080p"),
	mv("Fahrenheit.451.1966.1080p.BluRay.x264-GRP.mkv", "Fahrenheit 451", 1966),
	mv("Wonder Woman 1984 (2020) [imdbid-tt7126948].mkv", "Wonder Woman 1984", 2020, "id=imdb:tt7126948"),
	mv("Wonder.Woman.1984.2020.2160p.WEB-DL.DDP5.1.Atmos.HDR.H.265-GRP.mkv", "Wonder Woman 1984", 2020),
	mv("Space Odyssey 2001.1968.mkv", "Space Odyssey 2001", 1968),
	mv("Mission Impossible 3 (2006).mkv", "Mission Impossible 3", 2006),
	mv("Alien 3 (1992).mkv", "Alien 3", 1992),
	mv("Police Academy 2 - Their First Assignment (1985).mkv", "Police Academy 2 - Their First Assignment", 1985),
	mv("10.000 BC (2008).mkv", "10.000 BC", 2008),
	mv("10,000 BC (2008).mkv", "10,000 BC", 2008),
	mv("28 Days Later (2002).mkv", "28 Days Later", 2002),
	mv("28.Days.Later.2002.1080p.BluRay.x264-GRP.mkv", "28 Days Later", 2002),
	mv("3.10.to.Yuma.2007.1080p.BluRay.x264-GRP.mkv", "3.10 to Yuma", 2007),
	mv("Ocean's.8.2018.1080p.BluRay.x264-GRP.mkv", "Ocean's 8", 2018),
	mv("Se7en.1995.1080p.BluRay.x264-GRP.mkv", "Se7en", 1995),
	// punctuation
	mv("S.W.A.T. (2003).mkv", "S.W.A.T.", 2003),
	mv("S.W.A.T.2003.1080p.BluRay.x264-GRP.mkv", "S.W.A.T.", 2003),
	mv("S.W.A.T. Firefight (2011).mkv", "S.W.A.T. Firefight", 2011),
	mv("M*A*S*H (1970).mkv", "M*A*S*H", 1970),
	mv("E.T. the Extra-Terrestrial (1982).mkv", "E.T. the Extra-Terrestrial", 1982),
	mv("WALL·E (2008).mkv", "WALL·E", 2008),
	mv("WALL-E (2008).mkv", "WALL-E", 2008),
	mv("Mr. & Mrs. Smith (2005).mkv", "Mr. & Mrs. Smith", 2005),
	mv("(500) Days of Summer (2009).mkv", "(500) Days of Summer", 2009),
	mv("(500) Days of Summer.mkv", "(500) Days of Summer", 0),
	mv("[REC] (2007).mkv", "[REC]", 2007),
	mv("[REC]² (2009).mkv", "[REC]²", 2009),
	mv("*batteries not included (1987).mkv", "*batteries not included", 1987),
	mv("Face-Off (1997).mkv", "Face-Off", 1997),
	mv("Face Off (1997).mkv", "Face Off", 1997),
	mv("Face⁄Off (1997).mkv", "Face⁄Off", 1997),
	mv("V.H.S. (2012).mkv", "V.H.S.", 2012),
	mv("V-H-S (2012).mkv", "V-H-S", 2012),
	mv("V⁄H⁄S (2012).mkv", "V⁄H⁄S", 2012),
	mv("L.A. Confidential (1997).mkv", "L.A. Confidential", 1997),
	mv("U.S. Marshals (1998).mkv", "U.S. Marshals", 1998),
	mv("A.I. Artificial Intelligence (2001).mkv", "A.I. Artificial Intelligence", 2001),
	mv("Dr. Strangelove or - How I Learned to Stop Worrying and Love the Bomb (1964).mkv", "Dr. Strangelove or - How I Learned to Stop Worrying and Love the Bomb", 1964),
	mv("Tron - Legacy (2010).mkv", "Tron - Legacy", 2010),
	mv("Tron: Legacy (2010).mkv", "Tron: Legacy", 2010),
	mv("Tron： Legacy (2010).mkv", "Tron: Legacy", 2010), // decision: fullwidth stand-ins map back to ASCII
	mv("Tron Legacy (2010) - 1080p.mkv", "Tron Legacy", 2010, "v=1080p"),
	mv("Mission: Impossible - Fallout (2018).mkv", "Mission: Impossible - Fallout", 2018),
	mv("Spider-Man (2002).mkv", "Spider-Man", 2002),
	mv("Spider-Man.2002.1080p.BluRay.x264-GRP.mkv", "Spider-Man", 2002),
	mv("X-Men (2000).mkv", "X-Men", 2000),
	mv("X-Men.Days.of.Future.Past.2014.1080p.BluRay.x264-GRP.mkv", "X-Men Days of Future Past", 2014),
	mv("Se7en (1995)-trailer.mkv", "Se7en", 1995, "x=trailer"),
	mv("Hot Fuzz (2007) (Unrated).mkv", "Hot Fuzz", 2007, "e=Unrated"),
	mv("Hot Fuzz (2007) [Unrated].mkv", "Hot Fuzz", 2007, "e=Unrated"),
	mv("Don't Look Up (2021).mkv", "Don't Look Up", 2021),
	mv("Don’t Look Up (2021).mkv", "Don’t Look Up", 2021),
	mv("What's Eating Gilbert Grape (1993).mkv", "What's Eating Gilbert Grape", 1993),
	mv("Whats.Eating.Gilbert.Grape.1993.mkv", "Whats Eating Gilbert Grape", 1993),
	mv("Crouching Tiger, Hidden Dragon (2000).mkv", "Crouching Tiger, Hidden Dragon", 2000),
	mv("Hello, My Name Is Doris (2015).mkv", "Hello, My Name Is Doris", 2015),
	mv("Who Framed Roger Rabbit? (1988).mkv", "Who Framed Roger Rabbit?", 1988),
	mv("Airplane! (1980).mkv", "Airplane!", 1980),
	mv("Moulin Rouge! (2001).mkv", "Moulin Rouge!", 2001),
	mv("Mr. Smith Goes to Washington (1939).mkv", "Mr. Smith Goes to Washington", 1939),
	mv("Mr.Smith.Goes.to.Washington.1939.mkv", "Mr Smith Goes to Washington", 1939),
	mv("Planes, Trains & Automobiles (1987).mkv", "Planes, Trains & Automobiles", 1987),
	mv("Guess Who's Coming to Dinner (1967) - 1080p.mkv", "Guess Who's Coming to Dinner", 1967, "v=1080p"),
	mv("The Good, the Bad and the Ugly (1966).mkv", "The Good, the Bad and the Ugly", 1966),
	mv("Eternal Sunshine of the Spotless Mind (2004).mkv", "Eternal Sunshine of the Spotless Mind", 2004),
	mv("Léon - The Professional (1994).mkv", "Léon - The Professional", 1994),
	mv("Amélie (2001).mkv", "Amélie", 2001), mv("Amélie.2001.1080p.BluRay.x264-GRP.mkv", "Amélie", 2001),
	mv("Amélie (2001) {tmdb-194}.mkv", "Amélie", 2001, "id=tmdb:194"),
	mv("千と千尋の神隠し (2001).mkv", "千と千尋の神隠し", 2001),
	mv("千と千尋の神隠し.2001.1080p.BluRay.x264-GRP.mkv", "千と千尋の神隠し", 2001),
	mv("千と千尋の神隠し (2001) - 4K.mkv", "千と千尋の神隠し", 2001, "v=4K"),
	mv("Пираты Карибского моря (2003).mkv", "Пираты Карибского моря", 2003),
	mv("Пираты.Карибского.моря.2003.1080p.BluRay.x264-GRP.mkv", "Пираты Карибского моря", 2003),
	mv("기생충 (2019).mkv", "기생충", 2019),
	mv("기생충.2019.1080p.BluRay.x264-GRP.mkv", "기생충", 2019),
	mv("مصر القديمة (2005).mkv", "مصر القديمة", 2005),
	mv("ישראל (2010).mkv", "ישראל", 2010),
	mv("ישראל.2010.1080p.mkv", "ישראל", 2010),
	mv("Zażółć gęślą jaźń (2011).mkv", "Zażółć gęślą jaźń", 2011),
	mv("Ελληνική ταινία (1999).mkv", "Ελληνική ταινία", 1999),
	mv("Ñandú (2008).mkv", "Ñandú", 2008),
	mv("Pokémon The First Movie (1998).mkv", "Pokémon The First Movie", 1998),
	mv("Le Fabuleux Destin d'Amélie Poulain (2001).mkv", "Le Fabuleux Destin d'Amélie Poulain", 2001),
	mv("Nosferatu, eine Symphonie des Grauens (1922).mkv", "Nosferatu, eine Symphonie des Grauens", 1922),
	mv("日本語 English Mixed (2012).mkv", "日本語 English Mixed", 2012),
	mv("🎬 Emoji Movie (2017).mkv", "🎬 Emoji Movie", 2017),
	// extension, case, whitespace oddities
	mv("MOVIE (2010).MKV", "MOVIE", 2010), mv("Movie (2010).MP4", "Movie", 2010),
	mv("Movie (2010).Mkv", "Movie", 2010), mv("Movie (2010).m2ts", "Movie", 2010),
	mv("Movie (2010).mkv.mkv", "Movie", 2010), mv("Movie (2010).avi.mkv", "Movie", 2010),
	mv("Movie (2010) .mkv", "Movie", 2010), mv("Movie (2010)..mkv", "Movie", 2010),
	mv("  Movie (2010).mkv", "Movie", 2010), mv("Movie  (2010)  -  1080p.mkv", "Movie", 2010, "v=1080p"),
	mv("Movie\t(2010).mkv", "Movie", 2010),
	mv("Movie_(2010).mkv", "Movie", 2010), mv("Movie_Title_(2010).mkv", "Movie Title", 2010),
	mv("Movie_Title_2010_1080p_BluRay_x264-GRP.mkv", "Movie Title", 2010),
	mv("movie title (2010).mkv", "movie title", 2010),
	mv("MOVIE.TITLE.2010.1080P.BLURAY.X264-GRP.MKV", "MOVIE TITLE", 2010),
	mv("movie.title.2010.1080p.bluray.x264-grp.mkv", "movie title", 2010),
	mv("Movie Title 2010 1080p BluRay x264-GRP.mkv", "Movie Title", 2010),
	mv("Movie-Title-2010-1080p-BluRay-x264-GRP.mkv", "Movie Title", 2010),
	mv("The Matrix (1999)/The Matrix (1999).mkv", "The Matrix", 1999),
	mv("Movies/The Matrix (1999)/The Matrix (1999) - 1080p.mkv", "The Matrix", 1999, "v=1080p"),
	mv("Movies/The Matrix (1999)/Trailers/The Matrix.mkv", "The Matrix", 0, "x=trailer"),
	mv("The Matrix (1999)/Extras/Interview.mkv", "Interview", 0, "x=other"),
	mv("The Matrix (1999)/extras/Making Of.mkv", "Making Of", 0, "x=other"),
	mv("The Matrix (1999)/Behind The Scenes/Making Of.mkv", "Making Of", 0, "x=behind_the_scenes"),
	mv("The Matrix (1999)/behind_the_scenes/Making Of.mkv", "Making Of", 0, "x=behind_the_scenes"),
	mv("The Matrix (1999)/Deleted Scenes/Scene 1.mkv", "Scene 1", 0, "x=deleted_scene"),
	mv("The Matrix (1999)/Featurettes/Making Of.mkv", "Making Of", 0, "x=featurette"),
	mv("The Matrix (1999)/Interviews/Cast.mkv", "Cast", 0, "x=interview"),
	mv("The Matrix (1999)/Scenes/Bullet Time.mkv", "Bullet Time", 0, "x=scene"),
	mv("The Matrix (1999)/Shorts/Short.mkv", "Short", 0, "x=short"),
	mv("The Matrix (1999)/Other/Stuff.mkv", "Stuff", 0, "x=other"),
	mv("The Matrix (1999)/Trailers/Teaser 2010.mkv", "Teaser", 2010, "x=trailer"),
	mv("The Matrix (1999)/Specials/x.mkv", "x", 0),
	mv("The Matrix (1999)/Season 1/x.mkv", "x", 0),
	mv("Extras/Movie (2010).mkv", "Movie", 2010, "x=other"),
	// extras by suffix
	mv("Movie (2010)-trailer.mkv", "Movie", 2010, "x=trailer"),
	mv("Movie (2010) - Trailer.mkv", "Movie", 2010, "x=trailer"),
	mv("Movie (2010).trailer.mkv", "Movie", 2010, "x=trailer"),
	mv("Movie (2010)_trailer.mkv", "Movie", 2010, "x=trailer"),
	mv("Movie (2010) trailer.mkv", "Movie", 2010, "x=trailer"),
	mv("Movie (2010)-trailer1.mkv", "Movie", 2010, "x=trailer"),
	mv("Movie (2010)-trailer2.mp4", "Movie", 2010, "x=trailer"),
	mv("Movie-TRAILER.mkv", "Movie", 0, "x=trailer"),
	mv("Movie.2010.1080p.BluRay.x264-GRP-trailer.mkv", "Movie", 2010, "x=trailer"),
	mv("trailer.mkv", "", 0, "x=trailer"), mv("Trailer.mp4", "", 0, "x=trailer"),
	mv("Movie (2010) - Behind the Scenes.mkv", "Movie", 2010, "x=behind_the_scenes"),
	mv("Movie (2010)-behindthescenes.mkv", "Movie", 2010, "x=behind_the_scenes"),
	mv("Movie (2010).behind.the.scenes.mkv", "Movie", 2010, "x=behind_the_scenes"),
	mv("Movie (2010)-deleted.mkv", "Movie", 2010, "x=deleted_scene"),
	mv("Movie (2010) - Deleted Scene.mkv", "Movie", 2010, "x=deleted_scene"),
	mv("Movie (2010) - Deleted Scenes.mkv", "Movie", 2010, "x=deleted_scene"),
	mv("Movie (2010) - Deleted Scene 2.mkv", "Movie", 2010, "x=deleted_scene"),
	mv("Movie (2010)-featurette.mkv", "Movie", 2010, "x=featurette"),
	mv("Movie (2010).featurette.mkv", "Movie", 2010, "x=featurette"),
	mv("Movie (2010)-interview.mkv", "Movie", 2010, "x=interview"),
	mv("Movie (2010)-scene.mkv", "Movie", 2010, "x=scene"),
	mv("Movie (2010)-short.mkv", "Movie", 2010, "x=short"),
	mv("Movie (2010)-other.mkv", "Movie", 2010, "x=other"),
	mv("Movie (2010)-extra.mkv", "Movie", 2010, "x=other"),
	// titles that must not become extras
	mv("The Interview (2014).mkv", "The Interview", 2014),
	mv("The Big Short (2015).mkv", "The Big Short", 2015),
	mv("A Short Film (2010).mkv", "A Short Film", 2010),
	mv("The Other (2001).mkv", "The Other", 2001),
	mv("Trailer Park Boys (2006).mkv", "Trailer Park Boys", 2006),
	mv("Trailer Park Boys - The Big Dirty (2010).mkv", "Trailer Park Boys - The Big Dirty", 2010),
	mv("The Scene (2015).mkv", "The Scene", 2015),
	mv("Mother (2009).mkv", "Mother", 2009),
	mv("Brother.mkv", "Brother", 0),
	mv("Another.mkv", "Another", 0),
	mv("Extra (2012).mkv", "Extra", 2012),
	mv("Extras.mkv", "Extras", 0),
	mv("Short.mkv", "Short", 0),
	mv("Interview.mkv", "Interview", 0),
	mv("Interview with the Vampire (1994).mkv", "Interview with the Vampire", 1994),
	mv("Deleted Scenes (2013).mkv", "Deleted Scenes", 2013),
	mv("Scene.mkv", "Scene", 0),
	mv("Celebrity Interview.mkv", "Celebrity Interview", 0),
	mv("The Making of Trailer.mkv", "The Making of Trailer", 0),
	// junk-only names must still give a non-empty title
	mv("1080p.mkv", "1080p", 0), mv("x264.mkv", "x264", 0), mv("WEB-DL.mkv", "WEB-DL", 0),
	// "The Proper Pride": "Proper" is a strong tag even mid-title, so the title is cut and the year lost
	mv("The Proper Pride (2012).mkv", "The Proper Pride", 2012),
	mv("The.Proper.Pride.2012.1080p.BluRay.x264-GRP.mkv", "The Proper Pride", 2012),
	mv("A Proper Education (2012).mkv", "A Proper Education", 2012),
	mv("[REC] (2007) [imdbid-tt1038988].mkv", "[REC]", 2007),
	mv("[REC].2007.1080p.BluRay.x264-GRP.mkv", "[REC]", 2007),
	// leading and trailing tag noise
	mv("www.UIndex.org    -    Movie Title 2010 1080p BluRay.mkv", "Movie Title", 2010),
	mv("[YTS.MX] Movie Title (2010) [1080p].mkv", "Movie Title", 2010),
	mv("Movie Title (2010) [1080p] [YTS.MX].mkv", "Movie Title", 2010),
	mv("[ BestMovies ] Movie Title (2010).mkv", "Movie Title", 2010),
	mv("Movie Title (2010) (Multi).mkv", "Movie Title", 2010),
	mv("Movie Title (2010) (1).mkv", "Movie Title", 2010),
	mv("Movie Title (2010) copy.mkv", "Movie Title", 2010),
	mv("Movie Title (2010) - Copy.mkv", "Movie Title", 2010),
}

func TestTTMovieFiles(t *testing.T) {
	var rows []mrow
	rows = append(rows, plainMovies...)
	for _, f := range famousMovies {
		scene := f.scene
		if scene == "" {
			scene = strings.ReplaceAll(f.title, " ", ".")
		}
		st := f.st
		if st == "" {
			st = f.title
		}
		y := itoa(f.year)
		sc := strings.TrimRight(scene, ".")
		ft := libTitle(f)
		rows = append(rows,
			mv(f.title+" ("+y+").mkv", ft, f.year),
			mv(f.title+" ("+y+") [imdbid-tt0133093].mkv", ft, f.year, "id=imdb:tt0133093"),
			mv(f.title+" ("+y+") {tmdb-603} - 1080p.mkv", ft, f.year, "id=tmdb:603", "v=1080p"),
			mv(sc+"."+y+".1080p.BluRay.x264-GRP.mkv", st, f.year, "r=1080p"),
			mv(sc+"."+y+".2160p.WEB-DL.DDP5.1.Atmos.DV.HDR.H.265-GRP.mkv", st, f.year, "r=2160p"),
			mv(f.title+" ("+y+") [Bluray-1080p][DTS 5.1][x264]-GRP.mkv", ft, f.year),
			mv(f.title+" ("+y+") {edition-Extended}.mkv", ft, f.year, "e=Extended"),
		)
	}
	for i, r := range rows {
		run(t, i, r.in, r.o, func(t *testing.T) { checkMovie(t, r) })
	}
	t.Logf("%d movie file rows", len(rows))
}

var movieFolders = []mrow{
	mvf("The Matrix (1999)", "The Matrix", 1999),
	mvf("The Matrix (1999) [imdbid-tt0133093]", "The Matrix", 1999, "id=imdb:tt0133093"),
	mvf("The Matrix (1999) {tmdb-603}", "The Matrix", 1999, "id=tmdb:603"),
	mvf("The Matrix (1999) [tmdbid-603]", "The Matrix", 1999, "id=tmdb:603"),
	mvf("The Matrix (1999) {imdb-tt0133093}", "The Matrix", 1999, "id=imdb:tt0133093"),
	mvf("The Matrix (1999) [imdbid-tt0133093] [tmdbid-603]", "The Matrix", 1999, "id=imdb:tt0133093,tmdb:603"),
	mvf("The.Matrix.1999.1080p.BluRay.x264-GRP", "The Matrix", 1999, "r=1080p"),
	mvf("The.Matrix.1999.REMASTERED.1080p.BluRay.x264-GRP", "The Matrix", 1999, "e=REMASTERED"),
	mvf("The Matrix", "The Matrix", 0),
	mvf("The Matrix ", "The Matrix", 0),
	mvf(" The Matrix (1999) ", "The Matrix", 1999),
	mvf("The Matrix (1999)/", "The Matrix", 1999),
	mvf("Movies/The Matrix (1999)", "The Matrix", 1999),
	mvf("Movies/The Matrix (1999)/", "The Matrix", 1999),
	mvf("1917 (2019)", "1917", 2019), mvf("1917", "1917", 0), mvf("2012 (2009)", "2012", 2009),
	mvf("Se7en (1995)", "Se7en", 1995), mvf("300 (2006)", "300", 2006),
	mvf("Blade Runner 2049 (2017)", "Blade Runner 2049", 2017),
	mvf("Wonder Woman 1984 (2020)", "Wonder Woman 1984", 2020),
	mvf("1984 (1984)", "1984", 1984), mvf("1984 (1956)", "1984", 1956),
	mvf("2001 - A Space Odyssey (1968)", "2001 - A Space Odyssey", 1968),
	mvf("Harry Potter and the Deathly Hallows Part 1 (2010)", "Harry Potter and the Deathly Hallows Part 1", 2010),
	mvf("Kill Bill Vol. 1 (2003)", "Kill Bill Vol. 1", 2003),
	mvf("Dune Part Two (2024)", "Dune Part Two", 2024),
	mvf("The Extended Family (2008)", "The Extended Family", 2008),
	mvf("The Extended Family", "The Extended Family", 0),
	mvf("Uncut Gems (2019)", "Uncut Gems", 2019),
	mvf("Trailer Park Boys The Movie (2006)", "Trailer Park Boys The Movie", 2006),
	mvf("Deleted Scenes (2013)", "Deleted Scenes", 2013),
	mvf("Deleted Scenes", "Deleted Scenes", 0),
	mvf("Trailers", "Trailers", 0),
	mvf("S.W.A.T. (2003)", "S.W.A.T.", 2003),
	mvf("(500) Days of Summer (2009)", "(500) Days of Summer", 2009),
	mvf("[REC] (2007)", "[REC]", 2007),
	mvf("Movie (2010) - Director's Cut", "Movie", 2010, "e=Director's Cut"),
	mvf("Movie (2010) {edition-Extended}", "Movie", 2010, "e=Extended"),
	mvf("Movie (2010) [1080p]", "Movie", 2010, "r=1080p"),
	mvf("Movie (2010) 1080p", "Movie", 2010, "r=1080p"),
	mvf("Amélie (2001)", "Amélie", 2001), mvf("千と千尋の神隠し (2001)", "千と千尋の神隠し", 2001),
	mvf("기생충 (2019)", "기생충", 2019), mvf("Пираты Карибского моря (2003)", "Пираты Карибского моря", 2003),
	mvf("Movie (2010) - 3D", "Movie", 2010),
	mvf("Movie.2010.3D.HSBS.1080p.BluRay.x264-GRP", "Movie", 2010),
	mvf("Movie (2010) [3D]", "Movie", 2010),
	mvf("The Interview (2014)", "The Interview", 2014),
	mvf("Mr. & Mrs. Smith (2005)", "Mr. & Mrs. Smith", 2005),
	mvf("Tron - Legacy (2010)", "Tron - Legacy", 2010),
	mvf("Spider-Man No Way Home (2021) [tmdbid-634649]", "Spider-Man No Way Home", 2021, "id=tmdb:634649"),
	mvf("Movie [2010]", "Movie", 2010),
	mvf("Movie (2010) (2160p)", "Movie", 2010, "r=2160p"),
	mvf("Movie (2010)[tmdbid-1]", "Movie", 2010, "id=tmdb:1"),
	mvf("Movie(2010)", "Movie", 2010),
	mvf("Movie.(2010)", "Movie", 2010),
	mvf("Movie (2010 )", "Movie", 2010),
	mvf("Movie (2010", "Movie", 2010),
	mvf("(2010)", "(2010)", 0),
	mvf("2010", "2010", 0),
	mvf("1080p", "1080p", 0),
}

func TestTTMovieFolders(t *testing.T) {
	for i, r := range movieFolders {
		run(t, i, r.in, r.o, func(t *testing.T) { checkMovie(t, r) })
	}
	t.Logf("%d movie folder rows", len(movieFolders))
}
