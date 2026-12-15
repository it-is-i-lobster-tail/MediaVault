package metadata

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

// allocated returns the bytes allocated (cumulative, not live) while f ran.
func allocated(f func()) uint64 {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	f()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

// endless is a reader that never ends and counts what was taken from it.
type endless struct{ n int64 }

func (e *endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	e.n += int64(len(p))
	return len(p), nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func TestNFOSizeCap(t *testing.T) {
	const doc = `<movie><title>Big</title></movie>`
	pad := func(n int) []byte {
		b := make([]byte, 0, n)
		b = append(b, doc...)
		return append(b, bytes.Repeat([]byte(" "), n-len(b))...)
	}
	if n, err := ParseNFOBytes(pad(MaxNFOSize)); err != nil || n.Items[0].Title != "Big" {
		t.Errorf("exactly the cap: %v", err)
	}
	if _, err := ParseNFOBytes(pad(MaxNFOSize + 1)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("cap+1 bytes: %v", err)
	}
	if n, err := ParseNFO(bytes.NewReader(pad(MaxNFOSize))); err != nil || n.Items[0].Title != "Big" {
		t.Errorf("reader at cap: %v", err)
	}
	if _, err := ParseNFO(bytes.NewReader(pad(MaxNFOSize + 1))); !errors.Is(err, ErrTooLarge) {
		t.Errorf("reader cap+1: %v", err)
	}
	e := &endless{}
	timed(t, "endless reader", func() {
		if _, err := ParseNFO(e); !errors.Is(err, ErrTooLarge) {
			t.Errorf("endless: %v", err)
		}
	})
	if e.n > MaxNFOSize+1<<16 {
		t.Errorf("read %d bytes from an endless reader, cap %d", e.n, MaxNFOSize)
	}
	if _, err := ParseNFO(errReader{}); err == nil || errors.Is(err, ErrTooLarge) {
		t.Errorf("read error: %v", err)
	}
}

func TestInfoJSONSizeCap(t *testing.T) {
	const doc = `{"id":"abc","title":"Big"}`
	pad := func(n int) []byte {
		return append([]byte(doc), bytes.Repeat([]byte(" "), n-len(doc))...)
	}
	if r, err := ParseInfoJSON(bytes.NewReader(pad(MaxInfoJSONSize))); err != nil || r.Video.Title != "Big" {
		t.Errorf("exactly the cap: %v", err)
	}
	if _, err := ParseInfoJSON(bytes.NewReader(pad(MaxInfoJSONSize + 1))); !errors.Is(err, ErrTooLarge) {
		t.Errorf("cap+1: %v", err)
	}
	e := &endless{}
	timed(t, "endless reader", func() {
		if _, err := ParseInfoJSON(e); !errors.Is(err, ErrTooLarge) {
			t.Errorf("endless: %v", err)
		}
	})
	if e.n > MaxInfoJSONSize+1<<16 {
		t.Errorf("read %d bytes from an endless reader", e.n)
	}
	if _, err := ParseInfoJSON(errReader{}); err == nil || errors.Is(err, ErrTooLarge) {
		t.Errorf("read error: %v", err)
	}
}

func TestNFOStringCaps(t *testing.T) {
	long := func(n int, r string) string { return strings.Repeat(r, n) }
	for _, unit := range []string{"a", "é", "日", "\U0001F600"} {
		doc := "<movie><title>" + long(10000, unit) + "</title><originaltitle>" + long(10000, unit) +
			"</originaltitle><sorttitle>" + long(10000, unit) + "</sorttitle><plot>" + long(100000, unit) +
			"</plot><tagline>" + long(5000, unit) + "</tagline><mpaa>" + long(5000, unit) +
			"</mpaa><set>" + long(5000, unit) + "</set><status>" + long(500, unit) + "</status>" +
			"<genre>" + long(500, unit) + "</genre><studio>" + long(500, unit) + "</studio><tag>" + long(500, unit) + "</tag>" +
			"<actor><name>" + long(500, unit) + "</name><role>" + long(500, unit) + "</role></actor>" +
			"<director>" + long(500, unit) + "</director></movie>"
		n := nfoOf(t, doc)
		it := n.Items[0]
		cases := []struct {
			name string
			got  string
			want int
		}{
			{"title", it.Title, maxTitle}, {"original", it.OriginalTitle, maxTitle}, {"sort", it.SortTitle, maxTitle},
			{"plot", it.Overview, maxOverview}, {"tagline", it.Tagline, maxTagline}, {"mpaa", it.OfficialRating, maxShort},
			{"set", it.Set, maxTitle}, {"status", it.Status, maxShort}, {"genre", it.Genres[0], maxShort},
			{"studio", it.Studios[0], maxShort}, {"tag", it.Tags[0], maxShort}, {"actor", it.People[0].Name, maxName},
			{"character", it.People[0].Character, maxName}, {"director", it.People[1].Name, maxName},
		}
		for _, c := range cases {
			if got := utf8.RuneCountInString(c.got); got != c.want {
				t.Errorf("%q %s: %d runes, want exactly the cap %d", unit, c.name, got, c.want)
			}
		}
	}
}

func TestNFOListCaps(t *testing.T) {
	var b strings.Builder
	b.WriteString("<movie>")
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&b, "<genre>g%d</genre><studio>s%d</studio><tag>t%d</tag><actor><name>a%d</name></actor><director>d%d</director><credits>w%d</credits><producer>p%d</producer><creator>c%d</creator>", i, i, i, i, i, i, i, i)
		fmt.Fprintf(&b, "<uniqueid type=\"imdb\">tt%07d</uniqueid>", i)
	}
	b.WriteString("</movie>")
	n := nfoOf(t, b.String())
	it := n.Items[0]
	if len(it.Genres) != maxGenres || len(it.Studios) != maxStudios || len(it.Tags) != maxTags {
		t.Errorf("genres %d studios %d tags %d", len(it.Genres), len(it.Studios), len(it.Tags))
	}
	if len(it.People) != maxPeople {
		t.Errorf("people %d", len(it.People))
	}
	// The first entries survive, not the last.
	if it.Genres[0] != "g0" || it.Tags[0] != "t0" {
		t.Errorf("%v %v", it.Genres[:1], it.Tags[:1])
	}
	if it.IDs[IDIMDb] != "tt0000000" {
		t.Errorf("first uniqueid should win: %v", it.IDs)
	}
}

func TestNFOCrewStarvedByActors(t *testing.T) {
	var b strings.Builder
	b.WriteString("<movie>")
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&b, "<actor><name>actor %d</name></actor>", i)
	}
	b.WriteString("<director>The Director</director></movie>")
	n := nfoOf(t, b.String())
	if len(people(n.Items[0], RoleDirector)) == 0 {
		t.Error("with 200+ actors the directors are crowded out")
	}
}

func TestNFOEpisodeCap(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 250; i++ {
		fmt.Fprintf(&b, "<episodedetails><title>e%d</title><season>1</season><episode>%d</episode></episodedetails>\n", i, i)
	}
	n := nfoOf(t, b.String())
	if len(n.Items) != maxEpisodes || *n.Items[99].Episode != 99 {
		t.Errorf("%d items", len(n.Items))
	}
	found := false
	for _, w := range n.Warnings {
		found = found || strings.Contains(w, "more than")
	}
	if !found {
		t.Errorf("no cap warning: %v", n.Warnings)
	}
}

func TestNFOControlAndInvalidBytes(t *testing.T) {
	for _, in := range []string{
		"<movie><title>a\x00b</title></movie>",
		"<movie><title>a\x01\x02\x03\x1fb</title></movie>",
		"<movie><title>a\x7fb\x85c</title></movie>",
		"<movie><title>a\xffb</title></movie>",
		"<movie><title>a\xc3</title></movie>",
		"<movie><title>\xed\xa0\x80</title></movie>",
		"<movie><title>\xf4\x90\x80\x80</title></movie>",
		"<movie><title>a\xef\xbf\xbe\xef\xbf\xbfb</title></movie>",
		"<movie><title>a\xef\xbf\xbdb</title></movie>",
		"<movie>\x00<title>x</title>\x00</movie>",
		"<mov\x00ie><title>x</title></movie>",
		"<movie><ti\x00tle>x</title></movie>",
		"<movie><title>x</title\x00></movie>",
		"<movie><title a=\"\x00\">x</title></movie>",
		"\x00<movie><title>x</title></movie>",
	} {
		n, err := ParseNFOBytes([]byte(in))
		if err != nil {
			t.Logf("%q: %v", in, err)
			continue
		}
		checkNFO(t, n)
	}
	// NULs inside tag names are removed before parsing, so this is a movie.
	n, err := ParseNFOBytes([]byte("<mov\x00ie><title>x</title></movie>"))
	if err != nil || n.Items[0].Title != "x" {
		t.Errorf("%v", err)
	}
	// Clean text keeps the good characters around the bad.
	n = nfoOf(t, "<movie><title>a\x00b\x01c</title></movie>")
	if n.Items[0].Title != "abc" {
		t.Errorf("%q", n.Items[0].Title)
	}
}

const bombDoc = `<?xml version="1.0"?>
<!DOCTYPE lolz [
 <!ENTITY lol "lol">
 <!ELEMENT lolz (#PCDATA)>
 <!ENTITY lol1 "&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;&lol;">
 <!ENTITY lol2 "&lol1;&lol1;&lol1;&lol1;&lol1;&lol1;&lol1;&lol1;&lol1;&lol1;">
 <!ENTITY lol3 "&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;&lol2;">
 <!ENTITY lol4 "&lol3;&lol3;&lol3;&lol3;&lol3;&lol3;&lol3;&lol3;&lol3;&lol3;">
 <!ENTITY lol5 "&lol4;&lol4;&lol4;&lol4;&lol4;&lol4;&lol4;&lol4;&lol4;&lol4;">
 <!ENTITY lol6 "&lol5;&lol5;&lol5;&lol5;&lol5;&lol5;&lol5;&lol5;&lol5;&lol5;">
 <!ENTITY lol7 "&lol6;&lol6;&lol6;&lol6;&lol6;&lol6;&lol6;&lol6;&lol6;&lol6;">
 <!ENTITY lol8 "&lol7;&lol7;&lol7;&lol7;&lol7;&lol7;&lol7;&lol7;&lol7;&lol7;">
 <!ENTITY lol9 "&lol8;&lol8;&lol8;&lol8;&lol8;&lol8;&lol8;&lol8;&lol8;&lol8;">
 <!ENTITY xxe SYSTEM "file:///etc/passwd">
 <!ENTITY xxe2 SYSTEM "http://127.0.0.1:1/x">
 <!ENTITY % pe SYSTEM "http://127.0.0.1:1/x.dtd">
]>
<movie><title>&lol9;</title><plot>&xxe; &xxe2; &lol9; %pe;</plot><tagline>&lol1;</tagline><genre>&lol9;</genre></movie>`

func TestNFOEntityBomb(t *testing.T) {
	var n *NFO
	var err error
	mem := allocated(func() {
		timed(t, "entity bomb", func() { n, err = ParseNFOBytes([]byte(bombDoc)) })
	})
	if err != nil {
		t.Fatal(err)
	}
	checkNFO(t, n)
	it := n.Items[0]
	if strings.Contains(it.Title, "lollol") || strings.Contains(it.Overview, "root:") || strings.Contains(it.Overview, "lollol") {
		t.Errorf("entity expanded: %.80q %.80q", it.Title, it.Overview)
	}
	if mem > 8<<20 {
		t.Errorf("bomb allocated %d MiB", mem>>20)
	}
}

func TestNFOEntityBombBigInternalSubset(t *testing.T) {
	// A 4 MiB DOCTYPE of entity declarations before the root.
	var b strings.Builder
	b.WriteString("<!DOCTYPE x [\n")
	for b.Len() < MaxNFOSize-200 {
		b.WriteString("<!ENTITY e \"&e;&e;&e;&e;\">\n")
	}
	b.WriteString("]>\n<movie><title>&e;</title></movie>")
	var n *NFO
	var err error
	timed(t, "big doctype", func() { n, err = ParseNFOBytes([]byte(b.String())) })
	if err != nil {
		t.Fatal(err)
	}
	checkNFO(t, n)
}

func TestNFODeepNesting(t *testing.T) {
	for _, depth := range []int{1000, 10000, 100000, 1_300_000} {
		doc := "<movie><title>x</title>" + strings.Repeat("<a>", depth)
		unterminated := doc
		balanced := "<movie><title>x</title>" + strings.Repeat("<a>", depth) + strings.Repeat("</a>", depth) + "</movie>"
		if len(balanced) > MaxNFOSize {
			balanced = balanced[:0]
		}
		for _, in := range []string{unterminated, balanced} {
			if in == "" {
				continue
			}
			var n *NFO
			var err error
			mem := allocated(func() {
				timed(t, fmt.Sprintf("depth %d", depth), func() { n, err = ParseNFOBytes([]byte(in)) })
			})
			if err == nil {
				checkNFO(t, n)
			}
			// Input is at most 4 MiB; nesting is bounded, so allocation
			// stays well under 32 MiB (architect target).
			if mem > 32<<20 {
				t.Errorf("a %d KiB NFO nested %d deep allocates %d MiB", len(in)>>10, depth, mem>>20)
			}
		}
	}
}

func TestNFOOneElementFileOfMaxSize(t *testing.T) {
	cases := map[string]string{
		"title text":   "<movie><title>" + strings.Repeat("A", MaxNFOSize-40) + "</title></movie>",
		"empty genres": "<movie>" + strings.Repeat("<genre/>", (MaxNFOSize-20)/8) + "</movie>",
		"genres":       "<movie>" + strings.Repeat("<genre>x</genre>", (MaxNFOSize-20)/16) + "</movie>",
		"distinct genre": func() string {
			var b strings.Builder
			b.WriteString("<movie>")
			for i := 0; b.Len() < MaxNFOSize-100; i++ {
				fmt.Fprintf(&b, "<genre>g%d</genre>", i)
			}
			return b.String() + "</movie>"
		}(),
		"actors":      "<movie>" + strings.Repeat("<actor><name>n</name></actor>", (MaxNFOSize-20)/29) + "</movie>",
		"unknown":     "<movie>" + strings.Repeat("<zz a=\"1\"/>", (MaxNFOSize-20)/11) + "</movie>",
		"attrs":       "<movie><title " + strings.Repeat("a=\"b\" ", (MaxNFOSize-40)/6) + ">x</title></movie>",
		"comments":    "<movie>" + strings.Repeat("<!--c-->", (MaxNFOSize-20)/8) + "<title>x</title></movie>",
		"cdata":       "<movie><plot><![CDATA[" + strings.Repeat("<>&", (MaxNFOSize-60)/3) + "]]></plot></movie>",
		"entities":    "<movie><plot>" + strings.Repeat("&amp;", (MaxNFOSize-40)/5) + "</plot></movie>",
		"episodes":    strings.Repeat("<episodedetails/>", MaxNFOSize/17),
		"extra roots": strings.Repeat("<movie/>", MaxNFOSize/8),
		"spaces":      "<movie><title>" + strings.Repeat(" a", (MaxNFOSize-40)/2) + "</title></movie>",
		"newlines":    "<movie><plot>" + strings.Repeat("a\n\n\n", (MaxNFOSize-40)/4) + "</plot></movie>",
		"pi":          "<movie>" + strings.Repeat("<?x y?>", (MaxNFOSize-20)/7) + "</movie>",
		"url text":    strings.Repeat("https://www.imdb.com/title/tt0000001/ ", MaxNFOSize/39),
		"no url":      strings.Repeat("http://imdb.com/title/tt", MaxNFOSize/24),
		"imdb-ish":    strings.Repeat("imdb.", MaxNFOSize/5),
		"tvdb-ish":    strings.Repeat("thetvdb.com/", MaxNFOSize/12),
		"movie-ish":   strings.Repeat("<movie", MaxNFOSize/6),
		"lt":          strings.Repeat("<", MaxNFOSize),
		"nul":         strings.Repeat("\x00", MaxNFOSize),
		"high bytes":  "<movie><title>" + strings.Repeat("\xe9", MaxNFOSize-40) + "</title></movie>",
		"utf16":       string(utf16enc("<movie><title>" + strings.Repeat("é", MaxNFOSize/2-40) + "</title></movie>")),
	}
	for name, in := range cases {
		if len(in) > MaxNFOSize {
			in = in[:MaxNFOSize]
		}
		t.Run(name, func(t *testing.T) {
			var n *NFO
			var err error
			mem := allocated(func() {
				timed(t, name, func() { n, err = ParseNFOBytes([]byte(in)) })
			})
			if err == nil {
				checkNFO(t, n)
			}
			// All of these fit in a 4 MiB input; the architect's target is
			// well under 32 MiB including the input itself.
			if mem > 32<<20 {
				t.Errorf("allocated %d MiB for a %d KiB input", mem>>20, len(in)>>10)
			}
			t.Logf("%s: err=%v alloc=%dMiB", name, err, mem>>20)
		})
	}
}

func TestNFOMemoryRatioOnRealisticFile(t *testing.T) {
	in := readTestdata(t, "movie_radarr.nfo")
	mem := allocated(func() {
		for i := 0; i < 100; i++ {
			if _, err := ParseNFOBytes(in); err != nil {
				t.Fatal(err)
			}
		}
	})
	if per := mem / 100; per > 256<<10 {
		t.Errorf("%d bytes allocated per parse of a %d byte file", per, len(in))
	}
}

func TestNFOWholeCorpusIsBounded(t *testing.T) {
	// Each realistic document, repeated to the size cap in every plausible
	// way, still parses within bounds.
	for _, f := range []string{"movie_radarr.nfo", "tvshow_sonarr.nfo", "episode_single.nfo", "season.nfo"} {
		b := readTestdata(t, f)
		in := bytes.Repeat(b, MaxNFOSize/len(b))
		var n *NFO
		var err error
		timed(t, f, func() { n, err = ParseNFOBytes(in) })
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		checkNFO(t, n)
	}
}

func TestNFOReaderVsBytesAgree(t *testing.T) {
	for _, f := range []string{"movie_radarr.nfo", "movie_tmm.nfo", "episode_multi.nfo", "url_only.nfo"} {
		b := readTestdata(t, f)
		a, err1 := ParseNFOBytes(b)
		c, err2 := ParseNFO(io.NopCloser(bytes.NewReader(b)))
		if err1 != nil || err2 != nil || !reflect.DeepEqual(a, c) {
			t.Errorf("%s: %v %v", f, err1, err2)
		}
	}
}
