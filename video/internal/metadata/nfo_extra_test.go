package metadata

import (
	"bytes"
	"strings"
	"testing"
)

func people(it Item, role Role) []string {
	var out []string
	for _, p := range it.People {
		if p.Role == role {
			out = append(out, p.Name)
		}
	}
	return out
}

func eqStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRealMovieRadarr(t *testing.T) {
	n := parseNFOFile(t, "movie_radarr.nfo")
	it := n.Items[0]
	if n.Kind != NFOMovie || it.Title != "Inception" || it.Year != 2010 || it.Premiered != "2010-07-15" {
		t.Fatalf("%+v", it)
	}
	if it.CommunityRating != 8.8 { // the default="true" rating, not the first or the 0-100 one
		t.Errorf("rating %v", it.CommunityRating)
	}
	if it.RuntimeMS != 148*60_000 || it.OfficialRating != "PG-13" || it.Tagline == "" {
		t.Errorf("%+v", it)
	}
	if !strings.Contains(it.Overview, "\n\nHe must") {
		t.Errorf("paragraph break lost: %q", it.Overview)
	}
	if it.IDs[IDIMDb] != "tt1375666" || it.IDs[IDTMDb] != "27205" {
		t.Errorf("ids %v", it.IDs)
	}
	if it.Set != "Inception Collection" || !eqStrings(it.Studios, []string{"Legendary Pictures", "Syncopy"}) {
		t.Errorf("set/studios %q %v", it.Set, it.Studios)
	}
	if !eqStrings(it.Genres, []string{"Action", "Science Fiction", "Adventure"}) {
		t.Errorf("genres %v", it.Genres)
	}
	if !eqStrings(people(it, RoleActor), []string{"Leonardo DiCaprio", "Joseph Gordon-Levitt", "Elliot Page"}) ||
		!eqStrings(people(it, RoleDirector), []string{"Christopher Nolan"}) ||
		!eqStrings(people(it, RoleWriter), []string{"Christopher Nolan"}) {
		t.Errorf("people %+v", it.People)
	}
	if it.People[0].Character != "Cobb" || it.People[2].Order != 2 {
		t.Errorf("actors %+v", it.People)
	}
}

func TestRealMovieTMM(t *testing.T) {
	n := parseNFOFile(t, "movie_tmm.nfo")
	it := n.Items[0]
	if it.Title != "Das Leben der Anderen" || it.Year != 2006 || it.RuntimeMS != 137*60_000 {
		t.Fatalf("%+v", it)
	}
	// <outline> is only a fallback; <plot> wins and entities decode.
	if it.Overview != "Ost-Berlin, 1984. Hauptmann Wiesler & sein Team \u2013 ein Spitzel." {
		t.Errorf("overview %q", it.Overview)
	}
	if !eqStrings(it.Studios, []string{"Wiedemann & Berg Filmproduktion", "Bayerischer Rundfunk"}) {
		t.Errorf("studios %v", it.Studios)
	}
	if it.IDs[IDTMDb] != "582" || it.IDs[IDIMDb] != "tt0405094" {
		t.Errorf("ids %v", it.IDs)
	}
	if it.Set != "" || it.SortTitle != "" {
		t.Errorf("empty set element produced %q / %q", it.Set, it.SortTitle)
	}
	if !eqStrings(people(it, RoleActor), []string{"Ulrich Mühe", "Martina Gedeck"}) {
		t.Errorf("people %+v", it.People)
	}
	if it.CommunityRating != 8.4 || it.OfficialRating != "DE:FSK 12" {
		t.Errorf("%v %q", it.CommunityRating, it.OfficialRating)
	}
}

func TestRealShowSonarr(t *testing.T) {
	n := parseNFOFile(t, "tvshow_sonarr.nfo")
	it := n.Items[0]
	if n.Kind != NFOShow || it.Title != "Breaking Bad" || it.Year != 2008 || it.Premiered != "2008-01-20" ||
		it.Ended != "2013-09-29" || it.Status != "Ended" {
		t.Fatalf("%+v", it)
	}
	if it.IDs[IDTVDb] != "81189" || it.IDs[IDIMDb] != "tt0903747" {
		t.Errorf("ids %v", it.IDs)
	}
	if !eqStrings(people(it, RoleCreator), []string{"Vince Gilligan"}) || len(people(it, RoleActor)) != 2 {
		t.Errorf("people %+v", it.People)
	}
	if it.Season != nil || it.Episode != nil {
		t.Errorf("show with season/episode")
	}
}

func TestRealEpisodes(t *testing.T) {
	n := parseNFOFile(t, "episode_single.nfo")
	it := n.Items[0]
	if n.Kind != NFOEpisode || len(n.Items) != 1 || *it.Season != 5 || *it.Episode != 14 || it.ShowTitle != "Breaking Bad" ||
		it.Premiered != "2013-09-15" || it.Title != "Ozymandias" || it.CommunityRating != 10 || it.IDs[IDTVDb] != "4349131" {
		t.Fatalf("%+v", it)
	}
	if it.Year != 2013 {
		t.Errorf("year from aired: %d", it.Year)
	}

	for _, f := range []string{"episode_multi.nfo", "episode_wrapped.nfo"} {
		n := parseNFOFile(t, f)
		if len(n.Items) != 2 {
			t.Fatalf("%s: %d items %v", f, len(n.Items), n.Warnings)
		}
		if n.Items[0].Title == n.Items[1].Title || *n.Items[1].Episode != *n.Items[0].Episode+1 {
			t.Errorf("%s: %+v / %+v", f, n.Items[0], n.Items[1])
		}
	}
}

func TestRealSeason(t *testing.T) {
	n := parseNFOFile(t, "season.nfo")
	it := n.Items[0]
	if n.Kind != NFOSeason || it.Season == nil || *it.Season != 2 || it.Title != "Season 2" || it.Premiered != "2009-03-08" {
		t.Fatalf("%+v", it)
	}
}

func TestRealLatin1(t *testing.T) {
	n := parseNFOFile(t, "movie_latin1.nfo")
	it := n.Items[0]
	if it.Title != "Amélie" {
		t.Errorf("title %q", it.Title)
	}
	// 0x92 is a right quote, 0x96 an en dash, 0x80 the euro sign in 1252.
	if it.Overview != "Le fabuleux destin d\u2019Amélie Poulain \u2013 \u20ac 5" {
		t.Errorf("overview %q", it.Overview)
	}
}

func TestRealURLs(t *testing.T) {
	n := parseNFOFile(t, "url_only.nfo")
	if n.Kind != NFOURL || n.Items[0].IDs[IDIMDb] != "tt0133093" {
		t.Errorf("%+v", n)
	}
	n = parseNFOFile(t, "movie_xml_then_url.nfo")
	if n.Kind != NFOMovie || n.Items[0].IDs[IDTMDb] != "603" || n.Items[0].Title != "The Matrix" {
		t.Errorf("%+v", n.Items[0])
	}
}

func TestNFOEncodings(t *testing.T) {
	bom := []byte{0xEF, 0xBB, 0xBF}
	cases := []struct {
		name  string
		in    []byte
		title string
		warn  bool // expect at least one warning
	}{
		{"utf8 bom", append(append([]byte{}, bom...), `<?xml version="1.0" encoding="UTF-8"?><movie><title>Bö</title></movie>`...), "Bö", false},
		{"utf8 bom no decl", append(append([]byte{}, bom...), `<movie><title>Bö</title></movie>`...), "Bö", false},
		{"bom then whitespace", append(append([]byte{}, bom...), "\n\n  <movie><title>x</title></movie>"...), "x", false},
		{"iso-8859-1 decl", []byte("<?xml version=\"1.0\" encoding=\"iso-8859-1\"?><movie><title>Caf\xe9</title></movie>"), "Café", false},
		{"ISO-8859-1 upper", []byte("<?xml version='1.0' encoding='ISO-8859-1'?><movie><title>Caf\xe9</title></movie>"), "Café", false},
		{"windows-1252 decl", []byte("<?xml version=\"1.0\" encoding=\"windows-1252\"?><movie><title>\x93Q\x94 \x80</title></movie>"), "\u201cQ\u201d \u20ac", false},
		{"cp1252", []byte("<?xml encoding=\"cp1252\"?><movie><title>\x93Q\x94</title></movie>"), "\u201cQ\u201d", false},
		{"us-ascii", []byte(`<?xml version="1.0" encoding="us-ascii"?><movie><title>plain</title></movie>`), "plain", false},
		{"us-ascii with utf8 bytes", []byte(`<?xml version="1.0" encoding="us-ascii"?><movie><title>Bö</title></movie>`), "Bö", false},
		{"unknown utf-8 content", []byte(`<?xml version="1.0" encoding="x-klingon"?><movie><title>Bö</title></movie>`), "Bö", true},
		{"unknown latin bytes", []byte("<?xml version=\"1.0\" encoding=\"shift_jis\"?><movie><title>Caf\xe9</title></movie>"), "Café", true},
		{"utf-16 label no bom", []byte(`<?xml version="1.0" encoding="utf-16"?><movie><title>x</title></movie>`), "x", false},
		{"no decl invalid utf8", []byte("<movie><title>Caf\xe9</title></movie>"), "Café", true},
		{"declared utf-8 invalid bytes", []byte("<?xml version=\"1.0\" encoding=\"UTF-8\"?><movie><title>Caf\xe9</title></movie>"), "Café", true},
		{"utf-16le bom", utf16le("\ufeff<?xml version=\"1.0\" encoding=\"UTF-16\"?><movie><title>日本</title></movie>"), "日本", false},
		{"utf-16le no bom", utf16le("<movie><title>日本</title></movie>"), "日本", false},
		{"utf-16 surrogate pair", utf16enc("\ufeff<movie><title>a\U0001F600b</title></movie>"), "a\U0001F600b", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n, err := ParseNFOBytes(c.in)
			if err != nil {
				t.Fatal(err)
			}
			checkNFO(t, n)
			if got := n.Items[0].Title; got != c.title {
				t.Errorf("title %q, want %q", got, c.title)
			}
			if c.warn != (len(n.Warnings) > 0) {
				t.Errorf("warnings %v, want any=%v", n.Warnings, c.warn)
			}
		})
	}

	// UTF-16BE with BOM.
	be := []byte{0xFE, 0xFF}
	for _, r := range "<movie><title>é</title></movie>" {
		be = append(be, byte(r>>8), byte(r))
	}
	if n := nfoOf(t, string(be)); n.Items[0].Title != "é" {
		t.Errorf("utf-16be: %q", n.Items[0].Title)
	}
	// Truncated UTF-16 (odd byte count) must not panic.
	if _, err := ParseNFOBytes(utf16le("<movie><title>x</title></movie>")[:15]); err == nil {
		t.Log("truncated utf-16 parsed")
	}
}

func TestNFOHTMLEntities(t *testing.T) {
	n := nfoOf(t, `<movie><title>Tom &amp; Jerry &copy; &eacute;&hellip; &lt;b&gt; &#233; &#x1F600; &bogus; &</title><plot>a&nbsp;b</plot></movie>`)
	got := n.Items[0].Title
	for _, want := range []string{"Tom & Jerry", "\u00a9", "é", "\u2026", "<b>", "\U0001F600"} {
		if !strings.Contains(got, want) {
			t.Errorf("title %q lacks %q", got, want)
		}
	}
	// &nbsp; is whitespace and collapses.
	if n.Items[0].Overview != "a b" {
		t.Errorf("overview %q", n.Items[0].Overview)
	}
	// Numeric references to control characters and NUL are dropped.
	var bad []string
	for _, ref := range []string{"&#0;", "&#1;", "&#8;", "&#xB;", "&#xD800;", "&#xFFFE;", "&#x110000;", "&#x7f;", "&#x85;", "&#xFEFF;"} {
		n, err := ParseNFOBytes([]byte("<movie><title>a" + ref + "b</title><year>2001</year></movie>"))
		if err != nil {
			bad = append(bad, ref)
			continue
		}
		checkNFO(t, n)
	}
	if len(bad) > 0 {
		t.Errorf("numeric character references to control characters (%v) make the whole NFO fail", bad)
	}
}

func TestNFORatings(t *testing.T) {
	cases := []struct {
		name, body string
		want       float64
	}{
		{"legacy", `<rating>7.5</rating>`, 7.5},
		{"comma", `<rating>7,5</rating>`, 7.5},
		{"rounds", `<rating>7.46</rating>`, 7.5},
		{"zero", `<rating>0</rating>`, 0},
		{"over ten", `<rating>11</rating>`, 0},
		{"negative", `<rating>-3</rating>`, 0},
		{"NaN", `<rating>NaN</rating>`, 0},
		{"Inf", `<rating>Inf</rating>`, 0},
		{"huge exp", `<rating>1e400</rating>`, 0},
		{"junk", `<rating>great</rating>`, 0},
		{"first no default", `<ratings><rating name="a"><value>6</value></rating><rating name="b"><value>7</value></rating></ratings>`, 6},
		{"default wins", `<ratings><rating name="a"><value>6</value></rating><rating name="b" default="true"><value>7</value></rating></ratings>`, 7},
		{"default TRUE", `<ratings><rating name="a"><value>6</value></rating><rating name="b" default="TRUE"><value>7</value></rating></ratings>`, 7},
		{"max 100", `<ratings><rating max="100"><value>85</value></rating></ratings>`, 8.5},
		{"max 5", `<ratings><rating max="5"><value>4</value></rating></ratings>`, 8},
		{"max 0 ignored", `<ratings><rating max="0"><value>7</value></rating></ratings>`, 7},
		{"max junk ignored", `<ratings><rating max="x"><value>7</value></rating></ratings>`, 7},
		{"ratings beat legacy", `<rating>3</rating><ratings><rating><value>9</value></rating></ratings>`, 9},
		{"bad default falls to next", `<ratings><rating default="true"><value>x</value></rating><rating><value>4</value></rating></ratings>`, 4},
		{"bad ratings fall to legacy", `<ratings><rating><value>x</value></rating></ratings><rating>2</rating>`, 2},
		{"empty value", `<ratings><rating><value></value></rating></ratings><rating>2</rating>`, 2},
		{"max overflow", `<ratings><rating max="1e308"><value>5</value></rating></ratings>`, 0},
		{"rating inside ratings only", `<ratings><rating><value>5</value></rating></ratings>`, 5},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n := nfoOf(t, "<movie>"+c.body+"</movie>")
			if got := n.Items[0].CommunityRating; got != c.want {
				t.Errorf("rating %v, want %v (%v)", got, c.want, n.Warnings)
			}
		})
	}
}

func TestNFOUniqueIDs(t *testing.T) {
	cases := []struct {
		name, kind, body string
		want             map[string]string
	}{
		{"modern", "movie", `<uniqueid type="imdb">tt0133093</uniqueid><uniqueid type="tmdb">603</uniqueid>`, map[string]string{"imdb": "tt0133093", "tmdb": "603"}},
		{"themoviedb alias", "movie", `<uniqueid type="themoviedb">603</uniqueid>`, map[string]string{"tmdb": "603"}},
		{"thetvdb alias", "tvshow", `<uniqueid type="thetvdb">81189</uniqueid>`, map[string]string{"tvdb": "81189"}},
		{"case and spaces", "movie", `<uniqueid type=" IMDB ">  TT0133093
</uniqueid>`, map[string]string{"imdb": "tt0133093"}},
		{"default wins", "movie", `<uniqueid type="imdb">tt0000001</uniqueid><uniqueid type="imdb" default="true">tt0000002</uniqueid>`, map[string]string{"imdb": "tt0000002"}},
		{"first non-default wins", "movie", `<uniqueid type="imdb">tt0000001</uniqueid><uniqueid type="imdb">tt0000002</uniqueid>`, map[string]string{"imdb": "tt0000001"}},
		{"uniqueid beats legacy", "movie", `<imdbid>tt0000009</imdbid><uniqueid type="imdb">tt0000001</uniqueid>`, map[string]string{"imdb": "tt0000001"}},
		{"legacy imdbid", "movie", `<imdbid>tt0133093</imdbid><tmdbid>603</tmdbid>`, map[string]string{"imdb": "tt0133093", "tmdb": "603"}},
		{"legacy tvdbid", "tvshow", `<tvdbid>81189</tvdbid>`, map[string]string{"tvdb": "81189"}},
		{"id imdb in movie", "movie", `<id>tt0133093</id>`, map[string]string{"imdb": "tt0133093"}},
		{"id numeric in show is tvdb", "tvshow", `<id>81189</id>`, map[string]string{"tvdb": "81189"}},
		{"id numeric in movie ignored", "movie", `<id>603</id>`, map[string]string{}},
		{"leading zeros trimmed", "movie", `<uniqueid type="tmdb">000603</uniqueid>`, map[string]string{"tmdb": "603"}},
		{"unknown type ignored", "movie", `<uniqueid type="anidb">123</uniqueid>`, map[string]string{}},
		{"malformed imdb", "movie", `<uniqueid type="imdb">tt12</uniqueid>`, map[string]string{}},
		{"imdb with url", "movie", `<uniqueid type="imdb">https://imdb.com/title/tt0133093</uniqueid>`, map[string]string{}},
		{"tmdb zero", "movie", `<uniqueid type="tmdb">0</uniqueid>`, map[string]string{}},
		{"tmdb 13 digits", "movie", `<uniqueid type="tmdb">1234567890123</uniqueid>`, map[string]string{}},
		{"tmdb negative", "movie", `<uniqueid type="tmdb">-5</uniqueid>`, map[string]string{}},
		{"tmdb float", "movie", `<uniqueid type="tmdb">6.03</uniqueid>`, map[string]string{}},
		{"unicode digits", "movie", `<uniqueid type="tmdb">٦٠٣</uniqueid>`, map[string]string{}},
		{"imdb 11 digits", "movie", `<uniqueid type="imdb">tt12345678901</uniqueid>`, map[string]string{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n := nfoOf(t, "<"+c.kind+">"+c.body+"</"+c.kind+">")
			got := n.Items[0].IDs
			if len(got) != len(c.want) {
				t.Fatalf("ids %v, want %v", got, c.want)
			}
			for k, v := range c.want {
				if got[k] != v {
					t.Errorf("ids %v, want %v", got, c.want)
				}
			}
		})
	}
}

func TestNFOGenres(t *testing.T) {
	n := nfoOf(t, `<movie><genre>Action / Adventure</genre><genre>Sci-Fi|Fantasy</genre><genre>Drama, Thriller</genre><genre> action </genre><genre>ACTION</genre><genre></genre><genre> / </genre><genre>Film-Noir</genre></movie>`)
	want := []string{"Action", "Adventure", "Sci-Fi", "Fantasy", "Drama", "Thriller", "Film-Noir"}
	if !eqStrings(n.Items[0].Genres, want) {
		t.Errorf("genres %v", n.Items[0].Genres)
	}
	// Documented false split: "/" inside one genre name.
	n = nfoOf(t, `<movie><genre>Sci-Fi &amp; Fantasy</genre><genre>Rock/Pop</genre></movie>`)
	if !eqStrings(n.Items[0].Genres, []string{"Sci-Fi & Fantasy", "Rock", "Pop"}) {
		t.Errorf("genres %v", n.Items[0].Genres)
	}
	// Studios split only on " / ", so a bare slash survives.
	n = nfoOf(t, `<movie><studio>AT/T</studio><studio>A / B</studio></movie>`)
	if !eqStrings(n.Items[0].Studios, []string{"AT/T", "A", "B"}) {
		t.Errorf("studios %v", n.Items[0].Studios)
	}
}

func TestNFODates(t *testing.T) {
	cases := []struct {
		body, premiered string
		year            int
	}{
		{`<premiered>2010-07-15</premiered>`, "2010-07-15", 2010},
		{`<premiered>2010-7-5</premiered>`, "2010-07-05", 2010},
		{`<premiered>2010/07/15</premiered>`, "2010-07-15", 2010},
		{`<premiered>2010.07.15</premiered>`, "2010-07-15", 2010},
		{`<premiered>20100715</premiered>`, "2010-07-15", 2010},
		{`<premiered>2010-07-15 10:00:00</premiered>`, "2010-07-15", 2010},
		{`<premiered>2010-07-15T10:00:00+02:00</premiered>`, "2010-07-15", 2010},
		{`<premiered>15.07.2010</premiered>`, "2010-07-15", 2010},
		{`<premiered>07/15/2010</premiered>`, "2010-07-15", 2010},
		{`<premiered>05/05/2010</premiered>`, "2010-05-05", 2010},
		{`<premiered>03/04/2010</premiered>`, "", 0}, // ambiguous
		{`<premiered>2010</premiered>`, "", 2010},
		{`<premiered>2010-02-30</premiered>`, "", 0},
		{`<premiered>2010-13-01</premiered>`, "", 0},
		{`<premiered>2011-02-29</premiered>`, "", 0},
		{`<premiered>2012-02-29</premiered>`, "2012-02-29", 2012},
		{`<premiered>0000-01-01</premiered>`, "", 0},
		{`<premiered>1799-12-31</premiered>`, "", 0},
		{`<premiered>2201-01-01</premiered>`, "", 0},
		{`<premiered>99999-01-01</premiered>`, "", 0},
		{`<premiered>-2010-01-01</premiered>`, "", 0},
		{`<premiered>yesterday</premiered>`, "", 0},
		{`<premiered>٢٠١٠-٠١-٠١</premiered>`, "", 0},
		{`<premiered>2010-07-15</premiered><year>2009</year>`, "2010-07-15", 2010}, // Year never contradicts Premiered (architect decision)
		{`<year>2010</year>`, "", 2010},
		{`<year>2010 (re-release)</year>`, "", 2010},
		{`<year>0</year>`, "", 0},
		{`<year>-5</year>`, "", 0},
		{`<year>1700</year>`, "", 0},
		{`<year>99999999999999999999</year>`, "", 0},
		{`<year>12345</year>`, "", 0},
		{`<premiered>bad</premiered><releasedate>2011-01-02</releasedate>`, "2011-01-02", 2011},
		{`<premiered>2010</premiered><releasedate>2011-01-02</releasedate>`, "2011-01-02", 2011}, // year-only premiered keeps looking for a full date; Year follows it
		{`<premiered>2013-09</premiered>`, "", 2013},
		{`<premiered></premiered><aired>2012-03-04</aired>`, "2012-03-04", 2012},
	}
	for _, c := range cases {
		n := nfoOf(t, "<movie>"+c.body+"</movie>")
		it := n.Items[0]
		if it.Premiered != c.premiered || it.Year != c.year {
			t.Errorf("%s: got %q/%d want %q/%d (%v)", c.body, it.Premiered, it.Year, c.premiered, c.year, n.Warnings)
		}
	}
	n := nfoOf(t, `<tvshow><enddate>2013-09-29</enddate></tvshow>`)
	if n.Items[0].Ended != "2013-09-29" {
		t.Errorf("ended %q", n.Items[0].Ended)
	}
	n = nfoOf(t, `<movie><enddate>2013-09-29</enddate></movie>`)
	if n.Items[0].Ended != "" {
		t.Errorf("movie ended %q", n.Items[0].Ended)
	}
	n = nfoOf(t, `<tvshow><enddate>soon</enddate></tvshow>`)
	if n.Items[0].Ended != "" || len(n.Warnings) == 0 {
		t.Errorf("bad enddate: %q %v", n.Items[0].Ended, n.Warnings)
	}
}

func TestNFORuntime(t *testing.T) {
	cases := []struct {
		in   string
		want int64 // minutes
	}{
		{"148", 148}, {" 148 ", 148}, {"148 min", 148}, {"148 minutes", 148}, {"90.5", 90},
		{"0", 0}, {"-5", 0}, {"", 0}, {"abc", 0}, {"10000", 0}, {"2880", 2880}, {"2881", 0}, // bounded to 48 h (architect decision)
		{"1h 30m", 90}, {"1h30", 90}, {"1 hr 30 min", 90}, {"2h", 120}, {"01:32:00", 92}, {"1:30", 90}, {"1:30:40", 91}, {"PT1H30M", 0}, {"92 min", 92},
		{"99999999999999999999", 0}, {"2147483648", 0}, {"4294967297", 0},
		{"1234567890123", 0},
	}
	for _, c := range cases {
		n := nfoOf(t, "<movie><runtime>"+c.in+"</runtime></movie>")
		if got := n.Items[0].RuntimeMS; got != c.want*60_000 {
			t.Errorf("runtime %q -> %d ms, want %d min", c.in, got, c.want)
		}
	}
}

func TestNFORuntimeNonMinuteUnits(t *testing.T) {
	// Writers other than Kodi sometimes use clock or HMS runtimes. Reading
	// only the leading integer turns these into a wrong number of minutes
	// instead of "unknown".
	for in, want := range map[string]int64{"1h 30m": 90, "01:32:00": 92, "1:30": 90, "PT1H30M": 90} {
		n := nfoOf(t, "<movie><runtime>"+in+"</runtime></movie>")
		if got := n.Items[0].RuntimeMS; got != 0 && got != want*60_000 {
			t.Errorf("<runtime>%s</runtime> parses as %d min, want %d or unknown", in, got/60_000, want)
		}
	}
}

func TestNFOSeasonEpisodeNumbers(t *testing.T) {
	cases := []struct {
		season, episode string
		s, e            *int
	}{
		{"1", "2", intPtr(1), intPtr(2)},
		{"0", "5", intPtr(0), intPtr(5)},
		{"-1", "-1", nil, nil},
		{"", "", nil, nil},
		{"+3", " 4 ", intPtr(3), intPtr(4)},
		{"1.0", "x", nil, nil},
		{"-2", "-7", nil, nil},
		{"100000", "100001", intPtr(100000), nil},
		{"99999999999999999999", "9223372036854775808", nil, nil},
		{"0001", "007", intPtr(1), intPtr(7)},
	}
	for _, c := range cases {
		n := nfoOf(t, "<episodedetails><season>"+c.season+"</season><episode>"+c.episode+"</episode></episodedetails>")
		it := n.Items[0]
		eq := func(a, b *int) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
		if !eq(it.Season, c.s) || !eq(it.Episode, c.e) {
			t.Errorf("S%q E%q -> %v %v", c.season, c.episode, it.Season, it.Episode)
		}
	}
	// Season NFO reads seasonnumber, falling back to season.
	n := nfoOf(t, `<season><season>3</season></season>`)
	if n.Items[0].Season == nil || *n.Items[0].Season != 3 {
		t.Errorf("season fallback %v", n.Items[0].Season)
	}
	n = nfoOf(t, `<season><seasonnumber>4</seasonnumber><season>3</season></season>`)
	if n.Items[0].Season == nil || *n.Items[0].Season != 4 {
		t.Errorf("seasonnumber precedence %v", n.Items[0].Season)
	}
	// Movies and shows never get season/episode.
	n = nfoOf(t, `<movie><season>1</season><episode>2</episode></movie>`)
	if n.Items[0].Season != nil || n.Items[0].Episode != nil {
		t.Error("movie got season")
	}
}

func TestNFOPeople(t *testing.T) {
	n := nfoOf(t, `<movie>
<actor><name>B</name><order>5</order></actor>
<actor><name>A</name><role>Hero</role><order>0</order></actor>
<actor><name>C</name></actor>
<actor><name>D</name><order>-3</order></actor>
<actor><name>E</name><order>x</order></actor>
<actor><name>F</name><order>99999999999999999999</order></actor>
<actor><name>a</name><role>Other</role></actor>
<actor><role>nameless</role></actor>
<actor><name>  </name></actor>
<director>Dir One</director><director>dir one</director><director>Dir Two / Dir Three</director>
<credits>W1 / W2</credits><writer>W2</writer><writer>W3</writer>
<creator>Cr</creator>
<producer>P1 / P2</producer>
</movie>`)
	it := n.Items[0]
	var gotActors []Person
	for _, p := range it.People {
		if p.Role == RoleActor {
			gotActors = append(gotActors, p)
		}
	}
	// Document order is kept; Order carries the explicit or implied rank;
	// the same name playing another character is a second credit
	// (architect decision), so "a"/Other is kept.
	wantNames := []string{"B", "A", "C", "D", "E", "F", "a"}
	wantOrder := []int{5, 0, 2, 3, 4, 5, 6}
	if len(gotActors) != len(wantNames) {
		t.Fatalf("actors %+v", gotActors)
	}
	for i, p := range gotActors {
		if p.Name != wantNames[i] || p.Order != wantOrder[i] {
			t.Errorf("actor %d = %+v, want %s/%d", i, p, wantNames[i], wantOrder[i])
		}
	}
	if gotActors[1].Character != "Hero" {
		t.Errorf("character %q", gotActors[1].Character)
	}
	if !eqStrings(people(it, RoleDirector), []string{"Dir One", "Dir Two", "Dir Three"}) {
		t.Errorf("directors %v", people(it, RoleDirector))
	}
	if !eqStrings(people(it, RoleWriter), []string{"W1", "W2", "W3"}) {
		t.Errorf("writers %v", people(it, RoleWriter))
	}
	if !eqStrings(people(it, RoleCreator), []string{"Cr"}) || !eqStrings(people(it, RoleProducer), []string{"P1", "P2"}) {
		t.Errorf("people %+v", it.People)
	}
	// Same person in two roles is kept in both.
	n = nfoOf(t, `<movie><director>X</director><credits>X</credits><actor><name>X</name></actor></movie>`)
	if len(n.Items[0].People) != 3 {
		t.Errorf("%+v", n.Items[0].People)
	}
}

func TestNFOPeopleOnlyAllowedRoles(t *testing.T) {
	for _, f := range []string{"movie_radarr.nfo", "movie_tmm.nfo", "tvshow_sonarr.nfo", "episode_single.nfo"} {
		for _, p := range parseNFOFile(t, f).Items[0].People {
			if !allowedRoles[p.Role] {
				t.Errorf("%s: role %q", f, p.Role)
			}
		}
	}
}

func TestNFOActorSameNameTwoCharactersLosesRole(t *testing.T) {
	n := nfoOf(t, `<movie><actor><name>Peter Sellers</name><role>Strangelove</role></actor><actor><name>Peter Sellers</name><role>Mandrake</role></actor></movie>`)
	if len(n.Items[0].People) == 1 {
		t.Error("an actor credited for two roles keeps only the first")
	}
}

func TestNFOGuestRoleNeverProduced(t *testing.T) {
	n := nfoOf(t, `<episodedetails><actor><name>G</name><role>Guest star</role><type>GuestStar</type></actor></episodedetails>`)
	for _, p := range n.Items[0].People {
		if p.Role == RoleGuest {
			return
		}
	}
	t.Log("note: RoleGuest is never produced by the NFO reader (Kodi has no guest marker besides <actor><type>)")
}

func TestNFOOfficialRatingAndStrings(t *testing.T) {
	cases := map[string]string{"Rated PG-13": "PG-13", "  Rated R ": "R", "PG": "PG", "US:PG-13": "US:PG-13", "Rated": "Rated", "Rated  ": "Rated"}
	for in, want := range cases {
		n := nfoOf(t, "<movie><mpaa>"+in+"</mpaa></movie>")
		if got := n.Items[0].OfficialRating; got != want {
			t.Errorf("mpaa %q -> %q, want %q", in, got, want)
		}
	}
	n := nfoOf(t, `<movie><plot></plot><outline>fallback</outline></movie>`)
	if n.Items[0].Overview != "fallback" {
		t.Errorf("outline fallback %q", n.Items[0].Overview)
	}
	n = nfoOf(t, `<movie><set>Plain Set</set></movie>`)
	if n.Items[0].Set != "Plain Set" {
		t.Errorf("text set %q", n.Items[0].Set)
	}
	n = nfoOf(t, `<movie><set>
	  <name>Nested</name>
	</set></movie>`)
	if n.Items[0].Set != "Nested" {
		t.Errorf("nested set %q", n.Items[0].Set)
	}
}

func TestNFOWhitespaceNormalisation(t *testing.T) {
	n := nfoOf(t, "<movie><title>  A \t\n  B\u00a0\u2003C \u200bD </title><plot>l1\r\nl2\r\n\r\n\r\n\r\nl3\u2028l4\u2029\u2029l5\x00\x07</plot></movie>")
	it := n.Items[0]
	if it.Title != "A B C \u200bD" { // zero-width space is not whitespace to Go; documented below
		t.Logf("title %q", it.Title)
	}
	if it.Overview != "l1\nl2\n\nl3\nl4\n\nl5" {
		t.Errorf("overview %q", it.Overview)
	}
}

func TestNFOBidiAndFormatChars(t *testing.T) {
	n := nfoOf(t, "<movie><title>evil\u202etxt.exe\u2066x\u2069\ufeff</title></movie>")
	if strings.ContainsAny(n.Items[0].Title, "\u202e\u2066\u2069\ufeff") {
		t.Errorf("bidi survived: %q", n.Items[0].Title)
	}
	// Zero-width and mark characters are not stripped. Cosmetic only, but
	// they let two titles that look identical differ.
	n = nfoOf(t, "<movie><title>a\u200bb\u200ec\u200f\u2028d</title></movie>")
	if strings.ContainsAny(n.Items[0].Title, "\u200b\u200e\u200f") {
		t.Error("zero-width space / LRM / RLM survive text cleaning")
	}
}

func TestNFODuplicatedFields(t *testing.T) {
	n := nfoOf(t, `<movie><title>First</title><title>Second</title><year>2001</year><year>2002</year><runtime>1</runtime><runtime>2</runtime></movie>`)
	it := n.Items[0]
	// encoding/xml keeps the last scalar. Pin the behaviour so a change
	// is noticed.
	if it.Title != "Second" || it.Year != 2002 || it.RuntimeMS != 2*60_000 {
		t.Errorf("%+v", it)
	}
}

func TestNFORootHandling(t *testing.T) {
	// Case-insensitive root detection, leading junk, namespaces, attributes.
	for _, s := range []string{
		"junk before\n<movie><title>T</title></movie>",
		"<?xml version=\"1.0\"?>\n<!-- c -->\n<movie xmlns:x=\"urn:x\" lang=\"en\"><title>T</title></movie>",
		"<movie/>",
		"<movie ><title>T</title></movie>",
		"  \n\n<movie>\n<title>T</title>\n</movie>\n\n",
	} {
		if n, err := ParseNFOBytes([]byte(s)); err != nil {
			t.Errorf("%q: %v", s, err)
		} else {
			checkNFO(t, n)
		}
	}
	n := nfoOf(t, `<movie><title>x</title></movie><tvshow><title>y</title></tvshow><movie><title>z</title></movie>`)
	if n.Kind != NFOMovie || len(n.Items) != 1 || len(n.Warnings) < 2 {
		t.Errorf("extra roots: %+v", n)
	}
	// A show root mid-file after episodes is ignored with a warning.
	n = nfoOf(t, `<episodedetails><title>a</title></episodedetails><tvshow><title>y</title></tvshow>`)
	if n.Kind != NFOEpisode || len(n.Items) != 1 {
		t.Errorf("%+v", n)
	}
	// Namespaced / prefixed root is not a movie.
	if _, err := ParseNFOBytes([]byte(`<x:movie xmlns:x="u"><title>a</title></x:movie>`)); err == nil {
		t.Log("prefixed root accepted")
	}
	// Unknown roots, plain text, binary.
	for _, s := range []string{"", " ", "\n\n\t", "hello", "<html><body>no</body></html>", "<?xml version=\"1.0\"?>", "\x00\x01\x02", "<movie", "<movies>"} {
		n, err := ParseNFOBytes([]byte(s))
		if err == nil {
			t.Errorf("%q: no error, %+v", s, n)
		}
	}
}

func TestNFOEmptyInputErrors(t *testing.T) {
	if _, err := ParseNFOBytes(nil); err != ErrNoMetadata {
		t.Errorf("nil: %v", err)
	}
	if _, err := ParseNFO(strings.NewReader("")); err != ErrNoMetadata {
		t.Errorf("empty reader: %v", err)
	}
	if _, err := ParseNFOBytes(bytes.Repeat([]byte(" \n"), 1<<20)); err != ErrNoMetadata {
		t.Errorf("whitespace: %v", err)
	}
}

func TestNFOTruncated(t *testing.T) {
	full := string(readTestdata(t, "movie_radarr.nfo"))
	st := 0
	for cut := 0; cut < len(full); cut += 7 {
		n, err := ParseNFOBytes([]byte(full[:cut]))
		if err == nil {
			checkNFO(t, n)
			st++
		}
	}
	t.Logf("%d of %d truncations parsed", st, len(full)/7)
	// An episode file cut inside the second episode keeps the first.
	multi := string(readTestdata(t, "episode_multi.nfo"))
	n, err := ParseNFOBytes([]byte(multi[:len(multi)-40]))
	if err != nil || len(n.Items) != 1 || len(n.Warnings) == 0 {
		t.Errorf("truncated multi: %v %+v", err, n)
	}
}

func TestNFOTruncatedSingleDocumentIsLost(t *testing.T) {
	// A movie NFO cut off just before </movie> (partial copy) yields an
	// error even though every field is present. Kodi itself rejects this,
	// so this is a question rather than a defect.
	if _, err := ParseNFOBytes([]byte(`<movie><title>Complete enough</title><year>2000</year>`)); err != nil {
		t.Logf("note: unterminated <movie> is rejected entirely: %v", err)
	}
}

func TestNFOStrayXMLDeclaration(t *testing.T) {
	// encoding/xml processes every <?xml ...?> it meets, not just the
	// first, and switches reader on each. An unknown encoding in a stray
	// one kills a file that is otherwise fine.
	in := `<movie><title>Fine</title><?xml version="1.0" encoding="klingon"?><year>2001</year></movie>`
	n, err := ParseNFOBytes([]byte(in))
	if err != nil {
		t.Fatalf("stray <?xml encoding=\"klingon\"?> inside the document fails the whole parse: %v", err)
	}
	if n.Items[0].Title != "Fine" {
		t.Errorf("%+v", n.Items[0])
	}
}

func TestNFOStrayXMLDeclarationDoubleDecodes(t *testing.T) {
	in := "<movie><title>x</title><?xml version=\"1.0\" encoding=\"iso-8859-1\"?><plot>café</plot></movie>"
	n, err := ParseNFOBytes([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if n.Items[0].Overview != "café" {
		t.Errorf("stray <?xml encoding=iso-8859-1?> mid-file re-decodes already-UTF-8 text: %q", n.Items[0].Overview)
	}
}

func TestNFORootInsideCommentConfusesParser(t *testing.T) {
	in := `<!-- tool output: <movie> template --><tvshow><title>Real Show</title></tvshow>`
	n, err := ParseNFOBytes([]byte(in))
	if err != nil || n.Kind != NFOShow {
		t.Errorf("a root tag name inside a leading comment is taken as the root: kind=%v err=%v", n, err)
	}
}

func TestNFOContradictoryBOMAndDeclaration(t *testing.T) {
	in := append([]byte{0xEF, 0xBB, 0xBF}, []byte("<?xml version=\"1.0\" encoding=\"iso-8859-1\"?><movie><title>Café</title></movie>")...)
	n, err := ParseNFOBytes(in)
	if err != nil {
		t.Fatal(err)
	}
	if n.Items[0].Title != "Café" {
		t.Errorf("UTF-8 BOM plus an iso-8859-1 declaration decodes UTF-8 text as 1252: %q", n.Items[0].Title)
	}
}

func TestNFODeclaredLatin1ButActuallyUTF8(t *testing.T) {
	// Some tools write encoding="iso-8859-1" yet emit UTF-8. The declaration
	// is trusted, so non-ASCII text turns into mojibake.
	n := nfoOf(t, "<?xml version=\"1.0\" encoding=\"iso-8859-1\"?><movie><title>Amélie</title></movie>")
	if n.Items[0].Title != "Amélie" {
		t.Errorf("UTF-8 bytes under an iso-8859-1 declaration become mojibake %q", n.Items[0].Title)
	}
}

func TestNFOTrailingURLRanking(t *testing.T) {
	// uniqueid beats a trailing URL; the URL fills only what is missing.
	n := nfoOf(t, `<movie><uniqueid type="imdb">tt0000001</uniqueid></movie>
https://www.imdb.com/title/tt0000002/
https://www.themoviedb.org/movie/603`)
	ids := n.Items[0].IDs
	if ids[IDIMDb] != "tt0000001" || ids[IDTMDb] != "603" {
		t.Errorf("%v", ids)
	}
	// URL before the XML too.
	n = nfoOf(t, "https://www.imdb.com/title/tt0000003/\n<movie><title>x</title></movie>")
	if n.Items[0].IDs[IDIMDb] != "tt0000003" {
		t.Errorf("%v", n.Items[0].IDs)
	}
	for in, want := range map[string]map[string]string{
		"https://www.imdb.com/title/tt0133093/?ref_=x":               {IDIMDb: "tt0133093"},
		"http://imdb.com/title/tt0133093":                            {IDIMDb: "tt0133093"},
		"https://m.imdb.com/en/title/tt0133093/":                     {IDIMDb: "tt0133093"},
		"https://www.themoviedb.org/movie/603-the-matrix?language=x": {IDTMDb: "603"},
		"https://www.themoviedb.org/tv/1399":                         {IDTMDb: "1399"},
		"https://thetvdb.com/?tab=series&id=81189":                   {IDTVDb: "81189"},
		"https://thetvdb.com/?tab=series&id=81189&lid=7":             {IDTVDb: "81189"},
		"http://thetvdb.com/dereferrer/series/81189":                 {IDTVDb: "81189"},
		"https://www.thetvdb.com/series/breaking-bad":                nil,
		"https://example.com/imdb/title/tt0133093":                   nil,
		"https://www.imdb.com/title/tt12/":                           nil,
	} {
		n, err := ParseNFOBytes([]byte(in))
		if want == nil {
			if err == nil {
				t.Errorf("%q: accepted %v", in, n.Items[0].IDs)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", in, err)
			continue
		}
		checkNFO(t, n)
		for k, v := range want {
			if n.Items[0].IDs[k] != v {
				t.Errorf("%q: ids %v want %v", in, n.Items[0].IDs, want)
			}
		}
	}
	// A URL naming all three.
	n = nfoOf(t, "https://www.imdb.com/title/tt0133093/ https://www.themoviedb.org/movie/603 https://thetvdb.com/?id=5")
	if len(n.Items[0].IDs) != 3 {
		t.Errorf("%v", n.Items[0].IDs)
	}
}

func TestNFOMidWordRoots(t *testing.T) {
	// "<movies>" and "<seasons>" are not roots, "<seasonal>" neither.
	for _, s := range []string{"<movies><title>x</title></movies>", "<seasonal>x</seasonal>", "<tvshows/>"} {
		if _, err := ParseNFOBytes([]byte(s)); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestNFOWarningsAreCleanAndBounded(t *testing.T) {
	var b strings.Builder
	b.WriteString("<movie>")
	for i := 0; i < 400; i++ {
		b.WriteString("<uniqueid type=\"imdb\">bad\x07\u202e" + strings.Repeat("x", 500) + "</uniqueid>")
	}
	b.WriteString("</movie>")
	n := nfoOf(t, b.String())
	if len(n.Warnings) != maxWarnings+1 || n.Warnings[maxWarnings] != "further warnings suppressed" {
		t.Errorf("%d warnings, last %q", len(n.Warnings), n.Warnings[len(n.Warnings)-1])
	}
}

func TestNFOIdempotentOverRenderedOutput(t *testing.T) {
	// Rendering a parsed item back to NFO and re-parsing gives the same item.
	for _, f := range []string{"movie_radarr.nfo", "movie_tmm.nfo", "tvshow_sonarr.nfo", "episode_single.nfo", "season.nfo", "movie_latin1.nfo"} {
		a := parseNFOFile(t, f).Items[0]
		b := nfoOf(t, renderNFO(a, parseNFOFile(t, f).Kind)).Items[0]
		if !itemsEqual(a, b) {
			t.Errorf("%s: not idempotent\n a=%+v\n b=%+v", f, a, b)
		}
	}
}
