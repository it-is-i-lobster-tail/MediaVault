package metadata

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

// hostileNFOs are 4 MiB shapes aimed at the decoder's allocations: tokens,
// open elements, attributes, buffered text, and the reader's rewrites.
func hostileNFOs() map[string]string {
	fill := func(prefix, unit, suffix string) string {
		n := (MaxNFOSize - len(prefix) - len(suffix)) / len(unit)
		return prefix + strings.Repeat(unit, n) + suffix
	}
	return map[string]string{
		"deep unterminated": fill("<movie><title>x</title>", "<a>", ""),
		"deep balanced":     "<movie>" + strings.Repeat("<a>", 700_000) + strings.Repeat("</a>", 300_000),
		"deep then root":    fill("", "<x>", "<movie><title>x</title></movie>"),
		"empty elements":    fill("<movie>", "<a/>", "</movie>"),
		"unknown attrs":     fill("<movie>", "<z a=\"1\" b=\"2\"/>", "</movie>"),
		"one huge tag":      fill("<movie><title ", "a=\"b\" ", ">x</title></movie>"),
		"bad refs":          fill("<movie><title>", "&#0;&#x1;", "</title></movie>"),
		"lt text":           fill("<movie><plot>", "a < b ", "</plot></movie>"),
		"cdata end text":    fill("<movie><plot>", "]]>", "</plot></movie>"),
		"stray decls":       fill("<movie><title>x</title>", "<?xml version=\"9\" encoding=\"klingon\"?>", "</movie>"),
		"actors":            fill("<episodedetails>", "<actor><name>n</name><role>r</role><type>GuestStar</type></actor>", "</episodedetails>"),
		"uniqueids":         fill("<movie>", "<uniqueid type=\"imdb\">tt1234567</uniqueid>", "</movie>"),
		"ratings":           fill("<movie><ratings>", "<rating max=\"10\" default=\"true\"><value>5</value></rating>", "</ratings></movie>"),
		"directive":         fill("<movie><!DOCTYPE x [", "<!ENTITY e \"x\">", "]><title>x</title></movie>"),
		"mismatched ends":   fill("<movie><title>x</title>", "</b>", "</movie>"),
		"latin1 text":       fill("<?xml version=\"1.0\" encoding=\"iso-8859-1\"?><movie><plot>", "\xe9", "</plot></movie>"),
		"comment soup":      fill("", "<!--", "<movie/>"),
		"pi soup":           fill("", "<?", "<movie/>"),
		"many episodes":     fill("", "<episodedetails><title>t</title><actor><name>a</name></actor></episodedetails>", ""),
	}
}

// TestNFOWorstCaseMemory pins the architect's target: well under 32 MiB
// allocated (cumulative, so an upper bound on the peak) for any input up to
// MaxNFOSize, including the 4 MiB input itself.
func TestNFOWorstCaseMemory(t *testing.T) {
	var worst uint64
	var worstName string
	for name, in := range hostileNFOs() {
		if len(in) > MaxNFOSize {
			t.Fatalf("%s: input %d over the cap", name, len(in))
		}
		var n *NFO
		var err error
		mem := allocated(func() {
			timed(t, name, func() { n, err = ParseNFOBytes([]byte(in)) })
		})
		if err == nil {
			checkNFO(t, n)
		}
		if mem > worst {
			worst, worstName = mem, name
		}
		if mem > 24<<20 {
			t.Errorf("%s: allocated %d MiB", name, mem>>20)
		}
		t.Logf("%-18s alloc=%5.1f MiB err=%v", name, float64(mem)/(1<<20), err)
	}
	t.Logf("worst: %s, %.1f MiB", worstName, float64(worst)/(1<<20))
}

// TestNFOParseTimeIsLinear guards against super-linear paths: parsing 1 MiB
// must cost about four times 256 KiB, never sixteen.
func TestNFOParseTimeIsLinear(t *testing.T) {
	shapes := map[string][2]string{
		"genres":       {"<movie>", "<genre>a / b|c,d</genre>"},
		"comments":     {"<movie>", "<!-- <movie> -->"},
		"unterminated": {"", "<!--<?<![CDATA[<!DOCTYPE "},
		"refs":         {"<movie><plot>", "&#0;&#65;&amp;&#x110000;"},
		"lt":           {"", "<"},
		"text":         {"<movie><plot>", "word \u200b\n\n "},
		"credits":      {"<movie>", "<director>a / b / c</director><actor><name>x</name><role>y</role></actor>"},
		"tvdb":         {"", "thetvdb.com/?x"},
	}
	parse := func(prefix, unit string, size int) time.Duration {
		in := []byte(prefix + strings.Repeat(unit, size/len(unit)))
		best := time.Duration(1 << 62)
		for i := 0; i < 3; i++ {
			st := time.Now()
			_, _ = ParseNFOBytes(in)
			best = min(best, time.Since(st))
		}
		return best
	}
	for name, s := range shapes {
		small := parse(s[0], s[1], 256<<10)
		big := parse(s[0], s[1], 1<<20)
		if big > time.Second*raceSlowdown || big > 10*small+20*time.Millisecond {
			t.Errorf("%s: 256 KiB %v, 1 MiB %v: not linear", name, small, big)
		}
	}
}

func TestNFOReaderRepairs(t *testing.T) {
	cases := []struct {
		name, in, title, plot string
	}{
		{"forbidden refs", `<movie><title>a&#0;b&#x1F;c&#xFFFE;d&#xb;e</title></movie>`, "abcde", ""},
		{"forbidden ref in attribute", `<movie><title x="&#0;">t</title></movie>`, "t", ""},
		{"allowed refs", `<movie><title>&#65;&#x42;&#x1F600;</title></movie>`, "AB\U0001F600", ""},
		{"ref past max rune", `<movie><title>a&#x110000;b</title></movie>`, "a&#x110000;b", ""},
		{"long zero ref", "<movie><title>a&#" + strings.Repeat("0", 5000) + ";b</title></movie>", "ab", ""},
		{"lt in text", `<movie><plot>a < b</plot><title>t</title></movie>`, "t", "a < b"},
		{"cdata end in text", `<movie><plot>a ]]> b</plot></movie>`, "", "a ]]> b"},
		{"cdata kept", `<movie><plot><![CDATA[x <b> &#0; ]]></plot></movie>`, "", "x <b> &#0;"},
		{"stray decl with version", `<movie><title>t</title><?xml version="2.0" encoding="klingon"?></movie>`, "t", ""},
		{"comment and pi before root", `<!-- <tvshow> --><?pi <season>?><movie><title>t</title></movie>`, "t", ""},
		{"mismatched end", `<movie><title>t</titel><plot>p</plot></movie>`, "t", "p"},
		{"stray end", `<movie></x><title>t</title></movie>`, "t", ""},
		{"case of root end", `<Movie><title>t</title></movie>`, "t", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n := nfoOf(t, c.in)
			if it := n.Items[0]; it.Title != c.title || it.Overview != c.plot {
				t.Errorf("title %q plot %q, want %q %q (%v)", it.Title, it.Overview, c.title, c.plot, n.Warnings)
			}
		})
	}
}

func TestNFODepthLimit(t *testing.T) {
	ok := "<movie><title>x</title>" + strings.Repeat("<a>", maxNFODepth-2) + strings.Repeat("</a>", maxNFODepth-2) + "</movie>"
	if n := nfoOf(t, ok); n.Items[0].Title != "x" {
		t.Errorf("%+v", n.Items[0])
	}
	deep := "<movie><title>x</title>" + strings.Repeat("<a>", maxNFODepth) + strings.Repeat("</a>", maxNFODepth) + "</movie>"
	if _, err := ParseNFOBytes([]byte(deep)); err == nil || !strings.Contains(err.Error(), "deeper") {
		t.Errorf("deep: %v", err)
	}
	// A too-deep second episode costs only itself.
	n := nfoOf(t, "<episodedetails><title>a</title></episodedetails><episodedetails>"+strings.Repeat("<a>", 100)+"</episodedetails>")
	if len(n.Items) != 1 || len(n.Warnings) == 0 {
		t.Errorf("%+v", n)
	}
}

func TestNFOTokenCapKeepsItem(t *testing.T) {
	in := "<movie><title>Kept</title>" + strings.Repeat("<z/>", maxNFOTokens) + "<year>2001</year></movie>"
	n := nfoOf(t, in)
	if n.Items[0].Title != "Kept" || n.Items[0].Year != 0 || len(n.Warnings) == 0 {
		t.Errorf("%+v %v", n.Items[0], n.Warnings)
	}
}

func TestNFOPeopleCapsAndGuests(t *testing.T) {
	var b strings.Builder
	b.WriteString("<movie>")
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&b, "<actor><name>actor %d</name></actor><director>dir %d</director>", i, i)
	}
	b.WriteString("</movie>")
	it := nfoOf(t, b.String()).Items[0]
	if a, d := len(people(it, RoleActor)), len(people(it, RoleDirector)); a != maxActors || d != maxCrew {
		t.Errorf("actors %d directors %d", a, d)
	}

	ep := `<episodedetails><actor><name>G</name><role>Villain</role><type>gueststar</type></actor><actor><name>R</name><type>Actor</type></actor></episodedetails>`
	it = nfoOf(t, ep).Items[0]
	if len(it.People) != 2 || it.People[0].Role != RoleGuest || it.People[0].Character != "Villain" || it.People[1].Role != RoleActor {
		t.Errorf("%+v", it.People)
	}
	// Outside an episode the marker means nothing.
	it = nfoOf(t, `<movie><actor><name>G</name><type>GuestStar</type></actor></movie>`).Items[0]
	if it.People[0].Role != RoleActor {
		t.Errorf("%+v", it.People)
	}
}

func TestParseRuntime(t *testing.T) {
	for in, want := range map[string]int{
		"92": 92, "92 min": 92, "92 mins": 92, "92 Minutes": 92, "92m": 92, "90.5": 90,
		"1h 30m": 90, "1h30": 90, "1H30M": 90, "1 hr 30 min": 90, "2 hours": 120, "2h": 120,
		"01:32:00": 92, "1:30": 90, "0:59:31": 60, "48:00": 2880,
		"48:01": 0, "2881": 0, "0": 0, "0:00:20": 0, "-1": 0, "PT1H30M": 0, "1h 60m": 0, "92 sec": 0, "1:2": 0, "abc": 0, "": 0,
	} {
		got, ok := parseRuntime(in)
		if !ok {
			got = 0
		}
		if got != want {
			t.Errorf("parseRuntime(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestCleanInvariants(t *testing.T) {
	inputs := []string{
		"", " ", "a", "a b", " a\n\n\nb \n", "x\u200by\u200dz\u2060w\ufeffv\u202ex\u2066y", "a\u2028\u2029b",
		strings.Repeat("ab \n", 10), "\u00e9\u65e5 \U0001F600\n\n x", "\t\r\n\u0085a\u00a0b", "a\x00\xff\x7fb",
	}
	for _, s := range inputs {
		for max := 0; max <= 12; max++ {
			for name, f := range map[string]func(string, int) string{"line": cleanLine, "text": cleanText} {
				out := f(s, max)
				if utf8.RuneCountInString(out) > max {
					t.Errorf("%s(%q,%d) = %q over cap", name, s, max, out)
				}
				if f(out, max) != out {
					t.Errorf("%s(%q,%d) = %q not idempotent", name, s, max, out)
				}
				if out != "" && (unicode.IsSpace(firstRune(out)) || unicode.IsSpace(lastRune(out))) {
					t.Errorf("%s(%q,%d) = %q has edge whitespace", name, s, max, out)
				}
				for _, r := range out {
					if badRune(r) && r != '\n' {
						t.Errorf("%s(%q,%d) = %q keeps %U", name, s, max, out, r)
					}
				}
			}
		}
	}
}

func TestMergeYearFromPremiered(t *testing.T) {
	d := Item{Premiered: "2011-05-05"}
	Merge(&d, Item{Year: 2010})
	if d.Year != 2011 {
		t.Errorf("year %d", d.Year)
	}
	// dst wins; a contradiction between layers is left as it is.
	d = Item{Year: 2009}
	Merge(&d, Item{Year: 2010, Premiered: "2010-01-01"})
	if d.Year != 2009 || d.Premiered != "2010-01-01" {
		t.Errorf("%+v", d)
	}
}

func TestYearMonthDates(t *testing.T) {
	if it := tagsOf(t, "date", "2013-09"); it.Year != 2013 || it.Premiered != "" {
		t.Errorf("tags: %+v", it)
	}
	if it := nfoOf(t, `<movie><premiered>2013-09</premiered></movie>`).Items[0]; it.Year != 2013 || it.Premiered != "" {
		t.Errorf("nfo: %+v", it)
	}
}

func TestInfoJSONExactKeysNullsAndWrongTypes(t *testing.T) {
	r := infoOf(t, `{"id":"dQw4w9WgXcQ","Title":"No","title":"Yes","TITLE":"No","title2":"x","view_count":null,"like_count":"7","playlist_index":null,"duration":null,"timestamp":null,"uploader":null,"tags":null}`)
	v := r.Video
	if v.Title != "Yes" || v.ViewCount != nil || v.LikeCount != nil || v.PlaylistIndex != nil || v.DurationMS != 0 || len(r.Warnings) != 0 {
		t.Errorf("%+v %v", v, r.Warnings)
	}
	// An escaped key still matches.
	if r := infoOf(t, `{"id":"a","title":"Esc"}`); r.Video.Title != "Esc" {
		t.Errorf("%q", r.Video.Title)
	}
	// A wrong-typed string field warns; null does not.
	if r := infoOf(t, `{"id":"a","title":5}`); len(r.Warnings) != 1 {
		t.Errorf("%v", r.Warnings)
	}
	if r := infoOf(t, "\xef\xbb\xbf"+`{"id":"a"}`); r.Video.ID != "a" {
		t.Errorf("%+v", r.Video)
	}
	for _, s := range []string{`{"id":"a",}`, `{"id":"a" "b":1}`, `{"id":"a","x":[1 2]}`, `{"id":"a","x":tru}`} {
		if _, err := ParseInfoJSON(strings.NewReader(s)); err == nil || errors.Is(err, ErrNoMetadata) {
			t.Errorf("%s: %v", s, err)
		}
	}
}

func TestInfoJSONURLRules(t *testing.T) {
	for u, ok := range map[string]bool{
		"https://example.com/x": true, "http://example.com": true,
		"https://user@example.com/": false, "https://u:p@example.com/": false, "https://example.com/a\tb": false,
		"https://example.com/a b": false, "https://example.com/a\u00a0b": false, "ftp://example.com/": false, "https:///x": false,
	} {
		r := infoOf(t, fmt.Sprintf(`{"id":"a","webpage_url":%q}`, u))
		if (r.Video.WebpageURL != "") != ok {
			t.Errorf("%q: kept=%q", u, r.Video.WebpageURL)
		}
	}
}

// TestInfoJSONMaxSizeMemory: a 16 MiB info.json costs about its own size.
func TestInfoJSONMaxSizeMemory(t *testing.T) {
	in := bigInfo(MaxInfoJSONSize - 100)
	var err error
	mem := allocated(func() { _, err = ParseInfoJSON(bytes.NewReader(in)) })
	if err != nil {
		t.Fatal(err)
	}
	if mem > uint64(len(in))+4<<20 {
		t.Errorf("%d MiB input allocated %.1f MiB", len(in)>>20, float64(mem)/(1<<20))
	}
	t.Logf("%.1f MiB input: %.1f MiB allocated", float64(len(in))/(1<<20), float64(mem)/(1<<20))
}
