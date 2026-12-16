package metadata

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// slow is the generous wall-clock bound for every "returns quickly" case.
const slow = 5 * time.Second * raceSlowdown

func readTestdata(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func parseNFOFile(t *testing.T, name string) *NFO {
	t.Helper()
	n, err := ParseNFOBytes(readTestdata(t, name))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	checkNFO(t, n)
	return n
}

func nfoOf(t *testing.T, s string) *NFO {
	t.Helper()
	n, err := ParseNFOBytes([]byte(s))
	if err != nil {
		t.Fatalf("ParseNFOBytes(%.80q): %v", s, err)
	}
	checkNFO(t, n)
	return n
}

// timed runs f and fails when it takes longer than slow.
func timed(t testing.TB, what string, f func()) time.Duration {
	t.Helper()
	st := time.Now()
	f()
	d := time.Since(st)
	if d > slow {
		t.Errorf("%s took %v, want < %v", what, d, slow)
	}
	return d
}

var (
	reDateOut = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	reIDOut   = map[string]*regexp.Regexp{
		IDIMDb:    regexp.MustCompile(`^tt\d{7,10}$`),
		IDTMDb:    regexp.MustCompile(`^[1-9]\d{0,11}$`),
		IDTVDb:    regexp.MustCompile(`^[1-9]\d{0,11}$`),
		IDYouTube: regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`),
	}
)

// checkStr asserts the output-string invariants: valid UTF-8, no control or
// bidi characters, at most max runes, no leading whitespace and (unless
// prose) no trailing whitespace.
func checkStr(t testing.TB, field, s string, max int, prose bool) {
	t.Helper()
	if !utf8.ValidString(s) {
		t.Errorf("%s: invalid UTF-8: %q", field, s)
		return
	}
	if prose {
		// cleanText may overrun its cap by up to two runes; see
		// TestCleanTextCapOverrun.
		max += 2
	}
	if n := utf8.RuneCountInString(s); n > max {
		t.Errorf("%s: %d runes > cap %d", field, n, max)
	}
	for _, r := range s {
		if badRune(r) && !(prose && r == '\n') {
			t.Errorf("%s: bad rune %U in %.60q", field, r, s)
			return
		}
		if r == '\r' || r == '\t' || r == '\v' || r == '\f' {
			t.Errorf("%s: whitespace %U in %.60q", field, r, s)
			return
		}
	}
	if s != "" && unicode.IsSpace(firstRune(s)) {
		t.Errorf("%s: leading space %.60q", field, s)
	}
	if !prose && s != "" && unicode.IsSpace(lastRune(s)) {
		t.Errorf("%s: trailing space %.60q", field, s)
	}
	if !prose && strings.Contains(s, "\n") {
		t.Errorf("%s: newline in single-line field %.60q", field, s)
	}
}

func checkList(t testing.TB, field string, l []string, maxItems, maxLen int) {
	t.Helper()
	if len(l) > maxItems {
		t.Errorf("%s: %d items > cap %d", field, len(l), maxItems)
	}
	seen := map[string]bool{}
	for _, s := range l {
		checkStr(t, field, s, maxLen, false)
		if s == "" {
			t.Errorf("%s: empty entry", field)
		}
		if seen[strings.ToLower(s)] {
			t.Errorf("%s: duplicate %q", field, s)
		}
		seen[strings.ToLower(s)] = true
	}
}

func checkDate(t testing.TB, field, d string) {
	t.Helper()
	if d == "" {
		return
	}
	if !reDateOut.MatchString(d) {
		t.Errorf("%s: %q is not YYYY-MM-DD", field, d)
		return
	}
	tm, err := time.Parse("2006-01-02", d)
	if err != nil || tm.Format("2006-01-02") != d {
		t.Errorf("%s: %q is not a real date", field, d)
	}
}

func checkYear(t testing.TB, field string, y int) {
	t.Helper()
	if y != 0 && !validYear(y) {
		t.Errorf("%s: year %d out of range", field, y)
	}
}

func checkNum(t testing.TB, field string, p *int) {
	t.Helper()
	if p != nil && (*p < 0 || *p > 100000) {
		t.Errorf("%s: %d out of range", field, *p)
	}
}

var allowedRoles = map[Role]bool{RoleActor: true, RoleDirector: true, RoleWriter: true, RoleProducer: true, RoleCreator: true, RoleGuest: true}

// checkItem asserts every output invariant of Item.
func checkItem(t testing.TB, it Item) {
	t.Helper()
	checkStr(t, "Title", it.Title, maxTitle, false)
	checkStr(t, "OriginalTitle", it.OriginalTitle, maxTitle, false)
	checkStr(t, "SortTitle", it.SortTitle, maxTitle, false)
	checkStr(t, "ShowTitle", it.ShowTitle, maxTitle, false)
	checkStr(t, "Overview", it.Overview, maxOverview, true)
	checkStr(t, "Tagline", it.Tagline, maxTagline, false)
	checkStr(t, "OfficialRating", it.OfficialRating, maxShort, false)
	checkStr(t, "Status", it.Status, maxShort, false)
	checkStr(t, "Set", it.Set, maxTitle, false)
	checkDate(t, "Premiered", it.Premiered)
	checkDate(t, "Ended", it.Ended)
	checkYear(t, "Year", it.Year)
	if it.RuntimeMS < 0 || it.RuntimeMS > 30*24*3600*1000 {
		t.Errorf("RuntimeMS %d out of range", it.RuntimeMS)
	}
	if !(it.CommunityRating >= 0 && it.CommunityRating <= 10) {
		t.Errorf("CommunityRating %v out of range", it.CommunityRating)
	}
	checkList(t, "Genres", it.Genres, maxGenres, maxShort)
	checkList(t, "Studios", it.Studios, maxStudios, maxShort)
	checkList(t, "Tags", it.Tags, maxTags, maxShort)
	if len(it.People) > maxPeople {
		t.Errorf("%d people > cap", len(it.People))
	}
	for _, p := range it.People {
		if !allowedRoles[p.Role] {
			t.Errorf("role %q not allowed", p.Role)
		}
		checkStr(t, "Person.Name", p.Name, maxName, false)
		if p.Name == "" {
			t.Errorf("empty person name")
		}
		checkStr(t, "Person.Character", p.Character, maxName, false)
		if p.Character != "" && p.Role != RoleActor && p.Role != RoleGuest {
			t.Errorf("character %q on role %q", p.Character, p.Role)
		}
		if p.Order < 0 || p.Order >= 100000 {
			t.Errorf("order %d", p.Order)
		}
	}
	for k, v := range it.IDs {
		re, ok := reIDOut[k]
		if !ok {
			t.Errorf("unknown id key %q", k)
			continue
		}
		if !re.MatchString(v) {
			t.Errorf("id %s=%q malformed", k, v)
		}
	}
	checkNum(t, "Season", it.Season)
	checkNum(t, "Episode", it.Episode)
}

func checkWarnings(t testing.TB, w []string) {
	t.Helper()
	if len(w) > maxWarnings+1 {
		t.Errorf("%d warnings > cap", len(w))
	}
	for _, s := range w {
		checkStr(t, "warning", s, 300, false)
	}
}

func checkNFO(t testing.TB, n *NFO) {
	t.Helper()
	if n == nil {
		t.Error("nil NFO")
		return
	}
	switch n.Kind {
	case NFOMovie, NFOShow, NFOSeason, NFOURL:
		if len(n.Items) != 1 {
			t.Errorf("kind %s with %d items", n.Kind, len(n.Items))
		}
	case NFOEpisode:
		if len(n.Items) < 1 || len(n.Items) > maxEpisodes {
			t.Errorf("episode kind with %d items", len(n.Items))
		}
	default:
		t.Errorf("kind %q", n.Kind)
	}
	for _, it := range n.Items {
		checkItem(t, it)
	}
	checkWarnings(t, n.Warnings)
}

func checkInfo(t testing.TB, r *InfoJSON) {
	t.Helper()
	if r == nil {
		t.Error("nil InfoJSON")
		return
	}
	checkWarnings(t, r.Warnings)
	idOK := func(f, s string) {
		if s != "" && !reSafeID.MatchString(s) {
			t.Errorf("%s: unsafe id %q", f, s)
		}
	}
	urlOK := func(f, s string) {
		if s == "" {
			return
		}
		checkStr(t, f, s, maxURL, false)
		if l := strings.ToLower(s); !strings.HasPrefix(l, "http://") && !strings.HasPrefix(l, "https://") {
			t.Errorf("%s: %q not http(s)", f, s)
		}
	}
	switch r.Kind {
	case InfoVideo:
		v := r.Video
		if v == nil || r.Playlist != nil {
			t.Fatalf("video kind with Video=%v Playlist=%v", v, r.Playlist)
		}
		idOK("ID", v.ID)
		idOK("UploaderID", v.UploaderID)
		idOK("ChannelID", v.ChannelID)
		idOK("PlaylistID", v.PlaylistID)
		checkStr(t, "Title", v.Title, maxTitle, false)
		checkStr(t, "Description", v.Description, maxOverview, true)
		checkStr(t, "Uploader", v.Uploader, maxName, false)
		checkStr(t, "Channel", v.Channel, maxName, false)
		checkStr(t, "Extractor", v.Extractor, maxShort, false)
		checkStr(t, "ExtractorKey", v.ExtractorKey, maxShort, false)
		checkStr(t, "Playlist", v.Playlist, maxTitle, false)
		urlOK("ChannelURL", v.ChannelURL)
		urlOK("WebpageURL", v.WebpageURL)
		checkList(t, "Categories", v.Categories, maxGenres, maxShort)
		checkList(t, "Tags", v.Tags, maxTags, maxShort)
		checkDate(t, "UploadDate", v.UploadDate)
		if v.TimestampMS < 0 || v.DurationMS < 0 {
			t.Errorf("negative ts/duration %d %d", v.TimestampMS, v.DurationMS)
		}
		if v.DurationMS > 30*24*3600*1000 {
			t.Errorf("duration %d too big", v.DurationMS)
		}
		for _, p := range []*int64{v.ViewCount, v.LikeCount} {
			if p != nil && *p < 0 {
				t.Errorf("negative count")
			}
		}
		if v.PlaylistIndex != nil && *v.PlaylistIndex < 1 {
			t.Errorf("playlist index %d", *v.PlaylistIndex)
		}
		checkItem(t, v.Item())
	case InfoPlaylist:
		p := r.Playlist
		if p == nil || r.Video != nil {
			t.Fatalf("playlist kind with Video=%v Playlist=%v", r.Video, p)
		}
		idOK("ID", p.ID)
		idOK("ChannelID", p.ChannelID)
		idOK("UploaderID", p.UploaderID)
		checkStr(t, "Title", p.Title, maxTitle, false)
		checkStr(t, "Description", p.Description, maxOverview, true)
		checkStr(t, "Channel", p.Channel, maxName, false)
		checkStr(t, "Uploader", p.Uploader, maxName, false)
		checkStr(t, "Extractor", p.Extractor, maxShort, false)
		urlOK("ChannelURL", p.ChannelURL)
		urlOK("WebpageURL", p.WebpageURL)
	default:
		t.Errorf("kind %q", r.Kind)
	}
}

func esc(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// renderNFO writes it back as an NFO of the given kind, using only
// constructs the reader understands.
func renderNFO(it Item, kind NFOKind) string {
	var b strings.Builder
	root := map[NFOKind]string{NFOMovie: "movie", NFOShow: "tvshow", NFOEpisode: "episodedetails", NFOSeason: "season"}[kind]
	el := func(name, v string) {
		if v != "" {
			fmt.Fprintf(&b, "<%s>%s</%s>\n", name, esc(v), name)
		}
	}
	fmt.Fprintf(&b, "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<%s>\n", root)
	el("title", it.Title)
	el("originaltitle", it.OriginalTitle)
	el("sorttitle", it.SortTitle)
	el("showtitle", it.ShowTitle)
	el("plot", it.Overview)
	el("tagline", it.Tagline)
	if it.Year != 0 {
		el("year", fmt.Sprint(it.Year))
	}
	el("premiered", it.Premiered)
	el("enddate", it.Ended)
	if it.RuntimeMS != 0 {
		el("runtime", fmt.Sprint(it.RuntimeMS/60_000))
	}
	el("mpaa", it.OfficialRating)
	if it.CommunityRating != 0 {
		el("rating", fmt.Sprint(it.CommunityRating))
	}
	for _, g := range it.Genres {
		el("genre", g)
	}
	for _, g := range it.Studios {
		el("studio", g)
	}
	for _, g := range it.Tags {
		el("tag", g)
	}
	for _, p := range it.People {
		switch p.Role {
		case RoleActor:
			fmt.Fprintf(&b, "<actor><name>%s</name><role>%s</role><order>%d</order></actor>\n", esc(p.Name), esc(p.Character), p.Order)
		case RoleGuest:
			fmt.Fprintf(&b, "<actor><name>%s</name><role>%s</role><order>%d</order><type>GuestStar</type></actor>\n", esc(p.Name), esc(p.Character), p.Order)
		default:
			el(map[Role]string{RoleDirector: "director", RoleWriter: "writer", RoleCreator: "creator", RoleProducer: "producer"}[p.Role], p.Name)
		}
	}
	for k, v := range it.IDs {
		fmt.Fprintf(&b, "<uniqueid type=\"%s\">%s</uniqueid>\n", k, esc(v))
	}
	if it.Season != nil {
		el(map[NFOKind]string{NFOSeason: "seasonnumber"}[kind]+map[bool]string{true: "", false: "season"}[kind == NFOSeason], fmt.Sprint(*it.Season))
	}
	if it.Episode != nil {
		el("episode", fmt.Sprint(*it.Episode))
	}
	el("status", it.Status)
	el("set", it.Set)
	fmt.Fprintf(&b, "</%s>\n", root)
	return b.String()
}

func itemsEqual(a, b Item) bool { return reflect.DeepEqual(a, b) }

// utf16enc encodes s as UTF-16LE with surrogate pairs, without adding a BOM.
func utf16enc(s string) []byte {
	var out []byte
	for _, u := range utf16.Encode([]rune(s)) {
		out = append(out, byte(u), byte(u>>8))
	}
	return out
}

func firstRune(s string) rune { r, _ := utf8.DecodeRuneInString(s); return r }
func lastRune(s string) rune  { r, _ := utf8.DecodeLastRuneInString(s); return r }
