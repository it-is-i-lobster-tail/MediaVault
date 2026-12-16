package metadata

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

const movieNFO = `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<movie>
  <title>The Matrix</title>
  <originaltitle>The Matrix</originaltitle>
  <sorttitle>Matrix</sorttitle>
  <ratings>
    <rating name="themoviedb" max="10"><value>8.1</value><votes>20000</votes></rating>
    <rating name="imdb" max="10" default="true"><value>8.7</value><votes>1900000</votes></rating>
  </ratings>
  <rating>5.0</rating>
  <plot>Set in the 22nd century,&nbsp;The Matrix tells the story of a computer hacker.</plot>
  <outline>short</outline>
  <tagline>Welcome to the Real World.</tagline>
  <runtime>136</runtime>
  <mpaa>Rated R</mpaa>
  <uniqueid type="tmdb">603</uniqueid>
  <uniqueid type="imdb" default="true">tt0133093</uniqueid>
  <genre>Action / Science Fiction</genre>
  <genre>action</genre>
  <studio>Warner Bros. Pictures</studio>
  <studio>Village Roadshow Pictures</studio>
  <tag>cyberpunk</tag>
  <set><name>The Matrix Collection</name><overview></overview></set>
  <credits>Lilly Wachowski / Lana Wachowski</credits>
  <director>Lana Wachowski</director>
  <premiered>1999-03-31</premiered>
  <actor><name>Keanu Reeves</name><role>Neo</role><order>0</order><thumb>x.jpg</thumb></actor>
  <actor><name>Carrie-Anne Moss</name><role>Trinity</role><order>2</order></actor>
  <actor><name>Keanu Reeves</name><role>Neo</role></actor>
</movie>
`

func mustNFO(t *testing.T, s string) *NFO {
	t.Helper()
	n, err := ParseNFOBytes([]byte(s))
	if err != nil {
		t.Fatalf("ParseNFOBytes: %v", err)
	}
	return n
}

func TestMovieNFO(t *testing.T) {
	n := mustNFO(t, movieNFO)
	if n.Kind != NFOMovie || len(n.Items) != 1 {
		t.Fatalf("kind %q items %d", n.Kind, len(n.Items))
	}
	it := n.Items[0]
	check := func(name string, got, want any) {
		t.Helper()
		if got != want {
			t.Errorf("%s = %#v, want %#v", name, got, want)
		}
	}
	check("title", it.Title, "The Matrix")
	check("sorttitle", it.SortTitle, "Matrix")
	check("overview", it.Overview, "Set in the 22nd century, The Matrix tells the story of a computer hacker.")
	check("tagline", it.Tagline, "Welcome to the Real World.")
	check("year", it.Year, 1999)
	check("premiered", it.Premiered, "1999-03-31")
	check("runtime", it.RuntimeMS, int64(136*60000))
	check("rating", it.OfficialRating, "R")
	check("community", it.CommunityRating, 8.7)
	check("imdb", it.IDs[IDIMDb], "tt0133093")
	check("tmdb", it.IDs[IDTMDb], "603")
	check("set", it.Set, "The Matrix Collection")
	check("genres", strings.Join(it.Genres, "|"), "Action|Science Fiction")
	check("studios", len(it.Studios), 2)
	check("tags", strings.Join(it.Tags, "|"), "cyberpunk")
	var actors, writers, directors int
	for _, p := range it.People {
		switch p.Role {
		case RoleActor:
			actors++
		case RoleWriter:
			writers++
		case RoleDirector:
			directors++
		}
	}
	check("actors", actors, 2)
	check("writers", writers, 2)
	check("directors", directors, 1)
	check("character", it.People[0].Character, "Neo")
	check("order", it.People[1].Order, 2)
	if len(n.Warnings) != 0 {
		t.Errorf("warnings: %v", n.Warnings)
	}
}

func TestShowNFOLegacyID(t *testing.T) {
	n := mustNFO(t, `<tvshow><title>Breaking Bad</title><id>81189</id><premiered>2008-01-20</premiered>
<enddate>2013-09-29</enddate><status>Ended</status><genre>Drama</genre><rating>9.5</rating>
<plot></plot><outline>A teacher turns to crime.</outline></tvshow>`)
	it := n.Items[0]
	if n.Kind != NFOShow || it.IDs[IDTVDb] != "81189" || it.Ended != "2013-09-29" || it.Status != "Ended" ||
		it.CommunityRating != 9.5 || it.Overview != "A teacher turns to crime." || it.Year != 2008 {
		t.Fatalf("%+v", it)
	}
}

func TestMultiEpisodeNFO(t *testing.T) {
	n := mustNFO(t, `<?xml version="1.0" encoding="UTF-8"?>
<episodedetails><title>Pilot</title><showtitle>Show</showtitle><season>1</season><episode>1</episode>
<aired>2008-01-20</aired><uniqueid type="tvdb" default="true">349232</uniqueid><director>V. Gilligan</director></episodedetails>
<episodedetails><title>Cat's in the Bag...</title><season>1</season><episode>2</episode><displayepisode>9</displayepisode></episodedetails>
`)
	if n.Kind != NFOEpisode || len(n.Items) != 2 {
		t.Fatalf("kind %q items %d", n.Kind, len(n.Items))
	}
	a, b := n.Items[0], n.Items[1]
	if *a.Season != 1 || *a.Episode != 1 || a.ShowTitle != "Show" || a.Premiered != "2008-01-20" || a.IDs[IDTVDb] != "349232" {
		t.Errorf("first: %+v", a)
	}
	if *b.Episode != 2 || b.Title != "Cat's in the Bag..." {
		t.Errorf("second: %+v", b)
	}
}

func TestSeasonNFO(t *testing.T) {
	n := mustNFO(t, `<season><title>Season One</title><seasonnumber>1</seasonnumber><plot>p</plot></season>`)
	if n.Kind != NFOSeason || *n.Items[0].Season != 1 || n.Items[0].Title != "Season One" {
		t.Fatalf("%+v", n)
	}
}

func TestNFOTolerances(t *testing.T) {
	cases := []struct {
		name, in, title string
	}{
		{"bom", "\xef\xbb\xbf<movie><title>BOM</title></movie>", "BOM"},
		{"junk", "garbage line < here\n<movie><title>Junk</title></movie>", "Junk"},
		{"latin1 decl", "<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?><movie><title>Am\xe9lie</title></movie>", "Amélie"},
		{"cp1252 decl", "<?xml version=\"1.0\" encoding=\"windows-1252\"?><movie><title>\x93Q\x94</title></movie>", "“Q”"},
		{"ascii decl", "<?xml version=\"1.0\" encoding=\"us-ascii\"?><movie><title>Plain</title></movie>", "Plain"},
		{"undeclared latin1", "<movie><title>Caf\xe9</title></movie>", "Café"},
		{"utf16le", string(utf16le("<movie><title>Wide</title></movie>")), "Wide"},
		{"controls", "<movie><title> A\x01\u202eB\n  C </title></movie>", "AB C"},
		{"unknown entity", "<movie><title>A &foo; B</title></movie>", "A &foo; B"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n := mustNFO(t, c.in)
			if got := n.Items[0].Title; got != c.title {
				t.Errorf("title %q, want %q (warnings %v)", got, c.title, n.Warnings)
			}
		})
	}
}

func utf16le(s string) []byte {
	b := []byte{0xFF, 0xFE}
	for _, r := range s {
		b = append(b, byte(r), byte(r>>8))
	}
	return b
}

func TestURLNFO(t *testing.T) {
	n := mustNFO(t, "https://www.imdb.com/title/tt0133093/\r\n")
	if n.Kind != NFOURL || n.Items[0].IDs[IDIMDb] != "tt0133093" {
		t.Fatalf("%+v", n)
	}
	n = mustNFO(t, "https://www.themoviedb.org/movie/603-the-matrix")
	if n.Items[0].IDs[IDTMDb] != "603" {
		t.Fatalf("%+v", n)
	}
	if _, err := ParseNFOBytes([]byte("just some text")); !errors.Is(err, ErrNoMetadata) {
		t.Fatalf("err %v", err)
	}
}

func TestNFOTrailingURL(t *testing.T) {
	n := mustNFO(t, "<movie><title>X</title><uniqueid type=\"tmdb\">5</uniqueid></movie>\nhttps://www.imdb.com/title/tt0000001/\nhttps://www.themoviedb.org/movie/99\n")
	ids := n.Items[0].IDs
	if ids[IDIMDb] != "tt0000001" || ids[IDTMDb] != "5" {
		t.Fatalf("%v", ids)
	}
}

func TestNFOBillionLaughs(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><!DOCTYPE lolz [<!ENTITY lol "lol">`)
	b.WriteString(`<!ENTITY lol1 "&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;">`)
	for i := 2; i <= 9; i++ {
		b.WriteString(`<!ENTITY lol` + string(rune('0'+i)) + ` "` + strings.Repeat("&lol"+string(rune('0'+i-1))+";", 10) + `">`)
	}
	b.WriteString(`<!ENTITY xxe SYSTEM "file:///etc/passwd">]><movie><title>&lol9;</title><plot>&xxe;</plot></movie>`)
	start := time.Now()
	n := mustNFO(t, b.String())
	if time.Since(start) > 2*time.Second {
		t.Fatal("too slow")
	}
	it := n.Items[0]
	if len(it.Title) > 20 || strings.Contains(it.Overview, "root:") {
		t.Fatalf("entities expanded: %q %q", it.Title, it.Overview)
	}
}

func TestNFOBounds(t *testing.T) {
	var b strings.Builder
	b.WriteString("<movie><title>" + strings.Repeat("x", 5000) + "</title>")
	for i := 0; i < 2000; i++ {
		b.WriteString("<genre>g" + strings.Repeat("y", i%7) + string(rune('a'+i%26)) + "</genre><actor><name>n" + strings.Repeat("z", i) + "</name></actor>")
	}
	b.WriteString("<year>abc</year><premiered>03/04/2010</premiered><runtime>-5</runtime></movie>")
	n := mustNFO(t, b.String())
	it := n.Items[0]
	if len([]rune(it.Title)) != maxTitle || len(it.Genres) > maxGenres || len(it.People) > maxPeople {
		t.Fatalf("title %d genres %d people %d", len(it.Title), len(it.Genres), len(it.People))
	}
	if it.Year != 0 || it.Premiered != "" || it.RuntimeMS != 0 || len(n.Warnings) < 3 {
		t.Fatalf("%+v %v", it, n.Warnings)
	}
	if _, err := ParseNFOBytes(make([]byte, MaxNFOSize+1)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err %v", err)
	}
}

func TestParseDate(t *testing.T) {
	for in, want := range map[string]string{
		"2010-05-01": "2010-05-01", "2010/5/1": "2010-05-01", "20100501": "2010-05-01",
		"2010-05-01T12:00:00Z": "2010-05-01", "25/12/2010": "2010-12-25", "12/25/2010": "2010-12-25",
		"03/04/2010": "", "2010-02-30": "", "garbage": "", "0000-00-00": "",
	} {
		if got, _, _ := parseDate(in); got != want {
			t.Errorf("parseDate(%q) = %q, want %q", in, got, want)
		}
	}
	if d, y, ok := parseDate("1999"); !ok || y != 1999 || d != "" {
		t.Errorf("year only: %q %d %v", d, y, ok)
	}
}

const videoJSON = `{"id": "dQw4w9WgXcQ", "title": "Never Gonna Give You Up", "fulltitle": "full",
"formats": [{"format_id": "18", "url": "https://x"}], "description": "The official video\nline two",
"upload_date": "20091025", "timestamp": 1256453463, "duration": 212.091, "uploader": "Rick Astley",
"uploader_id": "@RickAstleyYT", "channel": "Rick Astley", "channel_id": "UCuAXFkgsw1L7xaCfnd5JJOw",
"channel_url": "https://www.youtube.com/channel/UCuAXFkgsw1L7xaCfnd5JJOw",
"webpage_url": "https://www.youtube.com/watch?v=dQw4w9WgXcQ", "extractor": "youtube", "extractor_key": "Youtube",
"categories": ["Music"], "tags": ["rick", "astley", 5, "rick"], "view_count": 1500000000, "like_count": "x",
"playlist": "Hits", "playlist_index": 3, "comments": [{"text": "lol"}], "thumbnail": "https://i.ytimg.com/x.jpg"}`

func TestInfoJSONVideo(t *testing.T) {
	r, err := ParseInfoJSON(strings.NewReader(videoJSON))
	if err != nil {
		t.Fatal(err)
	}
	v := r.Video
	if r.Kind != InfoVideo || v == nil {
		t.Fatalf("%+v", r)
	}
	if v.Title != "Never Gonna Give You Up" || v.UploadDate != "2009-10-25" || v.DurationMS != 212091 ||
		v.ChannelID != "UCuAXFkgsw1L7xaCfnd5JJOw" || *v.PlaylistIndex != 3 || *v.ViewCount != 1500000000 ||
		v.LikeCount != nil || strings.Join(v.Tags, ",") != "rick,astley" || v.TimestampMS != 1256453463000 {
		t.Fatalf("%+v", v)
	}
	if len(r.Warnings) != 0 {
		t.Errorf("warnings %v", r.Warnings)
	}
	it := v.Item()
	if it.IDs[IDYouTube] != "dQw4w9WgXcQ" || it.Year != 2009 || it.Overview != "The official video\nline two" || it.Genres[0] != "Music" {
		t.Fatalf("%+v", it)
	}
}

func TestInfoJSONPlaylist(t *testing.T) {
	r, err := ParseInfoJSON(strings.NewReader(`{"_type": "playlist", "id": "UCuAXFkgsw1L7xaCfnd5JJOw",
"title": "Rick Astley - Videos", "channel": "Rick Astley", "channel_id": "UCuAXFkgsw1L7xaCfnd5JJOw",
"uploader": "Rick Astley", "description": "d", "entries": [], "channel_url": "javascript:alert(1)"}`))
	if err != nil {
		t.Fatal(err)
	}
	p := r.Playlist
	if r.Kind != InfoPlaylist || p.Title != "Rick Astley - Videos" || p.Channel != "Rick Astley" || p.ChannelURL != "" || len(r.Warnings) != 1 {
		t.Fatalf("%+v %v", p, r.Warnings)
	}
}

func TestInfoJSONErrors(t *testing.T) {
	for _, in := range []string{`{`, `[]`, `{}`, `"x"`, `{"_type": "weird", "id": "a"}`} {
		if _, err := ParseInfoJSON(strings.NewReader(in)); err == nil {
			t.Errorf("%q: no error", in)
		}
	}
	big := bytes.Repeat([]byte(" "), MaxInfoJSONSize+1)
	if _, err := ParseInfoJSON(bytes.NewReader(big)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("err %v", err)
	}
}

func TestFromTags(t *testing.T) {
	it := FromTags(map[string]string{
		"title": "Ozymandias", "show": "Breaking Bad", "season_number": "5", "episode_sort": "14",
		"date": "2013-09-15", "synopsis": "Long\x00 text", "description": "short", "genre": "Drama;Crime",
		"comment": "encoded by x", "creation_time": "2020-01-01T00:00:00.000000Z",
	})
	if it.Title != "Ozymandias" || it.ShowTitle != "Breaking Bad" || *it.Season != 5 || *it.Episode != 14 ||
		it.Premiered != "2013-09-15" || it.Year != 2013 || it.Overview != "Long text" || len(it.Genres) != 2 {
		t.Fatalf("%+v", it)
	}
	for _, junk := range []string{"Movie.Name.2010.1080p.BluRay.x264-GRP", "www.example.com", "Encoded by HandBrake", "movie.mkv"} {
		if FromTags(map[string]string{"title": junk}).Title != "" {
			t.Errorf("junk title %q kept", junk)
		}
	}
	it = FromTags(map[string]string{"episode_id": "S02E07", "year": "2001"})
	if *it.Season != 2 || *it.Episode != 7 || it.Year != 2001 {
		t.Fatalf("%+v", it)
	}
}

func TestMerge(t *testing.T) {
	dst := Item{Title: "NFO", IDs: map[string]string{IDIMDb: "tt1"}}
	src := Item{Title: "tags", Overview: "o", Year: 2000, Genres: []string{"g"},
		IDs: map[string]string{IDIMDb: "tt2", IDTMDb: "3"}, Season: intPtr(1)}
	Merge(&dst, src)
	if dst.Title != "NFO" || dst.Overview != "o" || dst.Year != 2000 || dst.IDs[IDIMDb] != "tt1" ||
		dst.IDs[IDTMDb] != "3" || *dst.Season != 1 {
		t.Fatalf("%+v", dst)
	}
	src.Genres[0] = "changed"
	*src.Season = 9
	if dst.Genres[0] != "g" || *dst.Season != 1 {
		t.Fatal("merge aliased src")
	}
}
