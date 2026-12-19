package music

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
	"github.com/it-is-i-lobster-tail/mediavault/core/httprange"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

func modules() []audiocore.Module { return []audiocore.Module{New()} }

// lib is a test music library with files on disk and the manifest that
// describes them.
type lib struct {
	t     testing.TB
	f     *audiocoretest.Fixture
	h     http.Handler
	root  string
	id    string // the library
	gen   int64
	files map[string]catalog.MusicTrack
	// overflow and reports go into the next published manifest.
	overflow int
	reports  []catalog.FileError
	alice    *audiocoretest.Caller
	bob      *audiocoretest.Caller
}

func newLib(t testing.TB) *lib {
	t.Helper()
	f := audiocoretest.New(t, modules)

	l := &lib{t: t, f: f, h: f.Handler(), root: f.Config.MediaRoots["demo"], id: "demo", files: map[string]catalog.MusicTrack{}}
	l.alice, _ = f.Enroll(t, l.h, "alice-phone", "alice")
	l.bob, _ = f.Enroll(t, l.h, "bob-phone", "bob")
	l.grant("alice", "demo")
	l.grant("bob")
	return l
}

func (l *lib) grant(account string, libs ...string) {
	l.f.Share(l.t, account, libs...)
}

// add writes a file with payload and records its manifest entry.
func (l *lib) add(path string, payload string, t catalog.MusicTrack) {
	l.t.Helper()
	full := filepath.Join(l.root, path)
	if e := os.MkdirAll(filepath.Dir(full), 0700); e != nil {
		l.t.Fatal(e)
	}
	if e := os.WriteFile(full, []byte(payload), 0600); e != nil {
		l.t.Fatal(e)
	}
	l.stat(path, payload, t)
}

func (l *lib) stat(path, payload string, t catalog.MusicTrack) {
	s, e := os.Stat(filepath.Join(l.root, path))
	if e != nil {
		l.t.Fatal(e)
	}
	sum := sha256.Sum256([]byte(payload))
	t.Path, t.Digest, t.Size, t.MTimeNS = path, hex.EncodeToString(sum[:]), int64(len(payload)), s.ModTime().UnixNano()
	if t.Codec == "" {
		t.Codec, t.Container, t.BitrateKbps, t.SampleRate, t.Channels = "mp3", "mp3", 320, 44100, 2
	}
	if t.DurationMS == 0 {
		t.DurationMS = 1000
	}
	if t.Channels == 0 {
		t.Channels, t.SampleRate = 2, 48000
	}
	if t.Disc == 0 {
		t.Disc = 1
	}
	l.files[path] = t
}

func (l *lib) move(from, to string) {
	l.t.Helper()
	if e := os.MkdirAll(filepath.Dir(filepath.Join(l.root, to)), 0700); e != nil {
		l.t.Fatal(e)
	}
	if e := os.Rename(filepath.Join(l.root, from), filepath.Join(l.root, to)); e != nil {
		l.t.Fatal(e)
	}
	t := l.files[from]
	delete(l.files, from)
	t.Path = to
	l.files[to] = t
}

func (l *lib) remove(path string) {
	_ = os.Remove(filepath.Join(l.root, path))
	delete(l.files, path)
}

// publish writes the manifest, imports it and waits for the search index.
func (l *lib) publish() error {
	l.t.Helper()
	e := l.importManifest()
	l.catchUp()
	return e
}

// importManifest writes the manifest and imports it.
func (l *lib) importManifest() error {
	l.t.Helper()
	l.gen++
	m := catalog.Manifest{Version: 1, LibraryID: l.id, MediaKind: audiocore.KindMusic, Generation: l.gen, Complete: true, Tracks: []catalog.MusicTrack{}, Overflow: l.overflow, Errors: l.reports}
	for _, p := range sortedKeys(l.files) {
		m.Tracks = append(m.Tracks, l.files[p])
	}
	if e := m.Validate(); e != nil {
		l.t.Fatal(e)
	}
	b, _ := json.Marshal(m)
	if e := os.WriteFile(l.f.Config.ExchangeDir+"/"+l.id+".json", b, 0600); e != nil {
		l.t.Fatal(e)
	}
	return l.f.App.Import(context.Background(), l.id)
}

// catchUp waits until the search index holds every committed change.
func (l *lib) catchUp() {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if e := l.f.App.CatchUpSearch(ctx); e != nil {
		l.t.Fatal(e)
	}
}

func (l *lib) mustPublish() {
	l.t.Helper()
	if e := l.publish(); e != nil {
		l.t.Fatal(e)
	}
}

func (l *lib) do(who *audiocoretest.Caller, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	return audiocoretest.Serve(l.h, audiocoretest.Request(who, method, path, body, headers))
}

func (l *lib) get(who *audiocoretest.Caller, path string, want int, v any) *httptest.ResponseRecorder {
	l.t.Helper()
	w := l.do(who, "GET", path, "", nil)
	if w.Code != want {
		l.t.Fatalf("GET %s = %d %s", path, w.Code, w.Body)
	}
	if v != nil {
		if e := json.Unmarshal(w.Body.Bytes(), v); e != nil {
			l.t.Fatal(e)
		}
	}
	return w
}

func (l *lib) trackID(path string) string {
	l.t.Helper()
	var id string
	if e := l.f.App.Read().QueryRow("SELECT track_id FROM music_files WHERE path=?", path).Scan(&id); e != nil {
		l.t.Fatalf("%s: %v", path, e)
	}
	return id
}

const recA = "11111111-1111-4111-8111-111111111111"
const relA = "22222222-2222-4222-8222-222222222222"

func seed(l *lib) {
	l.add("Band/First Album/01 Opening.mp3", "opening-v1", catalog.MusicTrack{Title: "Opening", Artists: []string{"Band"}, Album: "First Album", Number: 1, Year: 2001, Genres: []string{"Rock"}})
	l.add("Band/First Album/02 Second.mp3", "second-v1", catalog.MusicTrack{Title: "Second", Artists: []string{"Band", "Guest"}, Album: "First Album", Number: 2, Year: 2001, Genres: []string{"Rock", "Pop"}})
	l.add("Band/First Album/03 Third.flac", "third-v1", catalog.MusicTrack{Title: "Third", Artists: []string{"Band"}, Album: "First Album", Number: 3, Year: 2001, Codec: "flac", Container: "flac", BitDepth: 16, Lossless: true, SampleRate: 44100, Channels: 2, BitrateKbps: 900,
		MusicBrainz: &catalog.MusicBrainzIDs{Recording: recA, Release: relA}})
	l.add("Various/Mix/01 One.ogg", "mix-one", catalog.MusicTrack{Title: "One", Artists: []string{"Alpha"}, Album: "Mix", Number: 1, Codec: "vorbis", Container: "ogg"})
	l.add("Various/Mix/02 Two.m4a", "mix-two", catalog.MusicTrack{Title: "Two", Artists: []string{"Beta"}, Album: "Mix", Number: 2, Codec: "aac", Container: "m4a"})
	l.add("Solo/Quiet/01 Hush.wav", "hush-hush", catalog.MusicTrack{Title: "Hush", Artists: []string{"Solo"}, Album: "Quiet", Number: 1, Codec: "pcm", Container: "wav", Lossless: true, BitDepth: 24})
	l.add("Solo/Quiet/02 Whisper.opus", "whisper", catalog.MusicTrack{Title: "Whisper", Artists: []string{"Solo"}, Album: "Quiet", Number: 2, Codec: "opus", Container: "ogg"})
}

func TestCatalogBrowse(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	var albums struct {
		Albums []Album `json:"albums"`
		Next   string  `json:"next_cursor"`
	}
	l.get(l.alice, "/v1/albums", 200, &albums)
	if len(albums.Albums) != 3 || albums.Next != "" {
		t.Fatalf("albums %+v", albums)
	}
	names := map[string]Album{}
	for _, a := range albums.Albums {
		names[a.Title] = a
	}
	if mix := names["Mix"]; !mix.Compilation || mix.AlbumArtist.Name != "Various Artists" || mix.TrackCount != 2 {
		t.Fatalf("compilation %+v", mix)
	}
	first := names["First Album"]
	if first.TrackCount != 3 || first.AlbumArtist.Name != "Band" || *first.Year != 2001 || strings.Join(first.Genres, ",") != "Pop,Rock" {
		t.Fatalf("album %+v", first)
	}
	var detail struct {
		Album  Album   `json:"album"`
		Tracks []Track `json:"tracks"`
	}
	l.get(l.alice, "/v1/albums/"+first.ID, 200, &detail)
	if len(detail.Tracks) != 3 || detail.Tracks[1].Title != "Second" || len(detail.Tracks[1].Artists) != 2 || detail.Tracks[2].MusicBrainz.Recording == nil || *detail.Tracks[2].BitDepth != 16 {
		t.Fatalf("detail %+v", detail)
	}
	// Ungranted accounts see nothing and get 404 for known IDs.
	l.get(l.bob, "/v1/albums/"+first.ID, 404, nil)
	l.get(l.bob, "/v1/music/tracks/"+detail.Tracks[0].ID, 404, nil)
	l.do(l.bob, "GET", "/v1/music/tracks/"+detail.Tracks[0].ID+"/audio", "", nil)
	var none struct {
		Albums []Album `json:"albums"`
	}
	l.get(l.bob, "/v1/albums", 200, &none)
	if len(none.Albums) != 0 {
		t.Fatal("bob sees albums")
	}
	var artists struct {
		Artists []Artist `json:"artists"`
	}
	l.get(l.alice, "/v1/artists", 200, &artists)
	got := []string{}
	for _, a := range artists.Artists {
		got = append(got, fmt.Sprintf("%s:%d:%d", a.Name, a.AlbumCount, a.TrackCount))
	}
	if strings.Join(got, ",") != "Alpha:0:1,Band:1:3,Beta:0:1,Guest:0:1,Solo:1:2,Various Artists:1:0" {
		t.Fatalf("artists %v", got)
	}
	var band struct {
		Artist  Artist  `json:"artist"`
		Albums  []Album `json:"albums"`
		Appears []Album `json:"appears_on"`
	}
	for _, a := range artists.Artists {
		if a.Name == "Guest" {
			l.get(l.alice, "/v1/artists/"+a.ID, 200, &band)
		}
	}
	if len(band.Albums) != 0 || len(band.Appears) != 1 {
		t.Fatalf("guest %+v", band)
	}
	var genres struct {
		Genres []Genre `json:"genres"`
	}
	l.get(l.alice, "/v1/genres", 200, &genres)
	if len(genres.Genres) != 2 || genres.Genres[0].Name != "Pop" || genres.Genres[1].TrackCount != 2 {
		t.Fatalf("genres %+v", genres)
	}
	var tracks struct {
		Tracks []Track `json:"tracks"`
	}
	l.get(l.alice, "/v1/music/tracks?genre="+genres.Genres[1].ID+"&sort=-title", 200, &tracks)
	if len(tracks.Tracks) != 2 || tracks.Tracks[0].Title != "Second" {
		t.Fatalf("genre tracks %+v", tracks)
	}
	for _, bad := range []string{"?limit=0", "?limit=101", "?sort=bogus", "?sort=random", "?sort=-random&seed=1", "?cursor=zz", "?artist=nope", "?year=abc", "?favourite=yes"} {
		l.get(l.alice, "/v1/music/tracks"+bad, 400, nil)
	}
	// ETag revalidation.
	w := l.get(l.alice, "/v1/albums", 200, nil)
	if l.do(l.alice, "GET", "/v1/albums", "", map[string]string{"If-None-Match": w.Header().Get("ETag")}).Code != 304 {
		t.Fatal("no 304")
	}
}

func TestPaginationIsStable(t *testing.T) {
	l := newLib(t)
	for i := range 23 {
		l.add(fmt.Sprintf("A/B/%02d T.mp3", i), fmt.Sprintf("payload-%d", i), catalog.MusicTrack{Title: fmt.Sprintf("Track %02d", i%7), Artists: []string{"A"}, Album: "B", Number: i + 1, Year: 1990 + i%5})
	}
	l.mustPublish()
	for _, sort := range []string{"title", "-title", "year", "-added", "album", "artist", "random&seed=42"} {
		seen := map[string]bool{}
		var order []string
		cursor := ""
		for pages := 0; ; pages++ {
			var page struct {
				Tracks []Track `json:"tracks"`
				Next   string  `json:"next_cursor"`
			}
			l.get(l.alice, "/v1/music/tracks?limit=5&sort="+sort+"&cursor="+cursor, 200, &page)
			for _, tr := range page.Tracks {
				if seen[tr.ID] {
					t.Fatalf("%s: duplicate %s", sort, tr.ID)
				}
				seen[tr.ID] = true
				order = append(order, tr.ID)
			}
			if page.Next == "" {
				break
			}
			cursor = page.Next
			if pages > 10 {
				t.Fatal("runaway")
			}
		}
		if len(seen) != 23 {
			t.Fatalf("%s: %d tracks", sort, len(seen))
		}
		if sort == "random&seed=42" {
			var again []string
			cursor = ""
			for {
				var page struct {
					Tracks []Track `json:"tracks"`
					Next   string  `json:"next_cursor"`
				}
				l.get(l.alice, "/v1/music/tracks?limit=7&sort=random&seed=42&cursor="+cursor, 200, &page)
				for _, tr := range page.Tracks {
					again = append(again, tr.ID)
				}
				if cursor = page.Next; cursor == "" {
					break
				}
			}
			if strings.Join(again, ",") != strings.Join(order, ",") {
				t.Fatal("seeded order differs between page sizes")
			}
		}
	}
}

// The seed must decide the order: neighbouring seeds give unrelated orders
// (D10), the same seed always the same one.
func TestShuffleDependsOnSeed(t *testing.T) {
	l := newLib(t)
	for i := range 60 {
		l.add(fmt.Sprintf("A/B/%02d T.mp3", i), fmt.Sprintf("payload-%d", i), catalog.MusicTrack{Title: fmt.Sprintf("T%02d", i), Artists: []string{"A"}, Album: "B", Number: i + 1})
	}
	l.mustPublish()
	order := func(seed int) []string {
		var page struct {
			Tracks []Track `json:"tracks"`
		}
		l.get(l.alice, fmt.Sprintf("/v1/music/tracks?limit=100&sort=random&seed=%d", seed), 200, &page)
		var ids []string
		for _, tr := range page.Tracks {
			ids = append(ids, tr.ID)
		}
		return ids
	}
	base := order(1)
	if strings.Join(order(1), ",") != strings.Join(base, ",") {
		t.Fatal("same seed, different order")
	}
	for _, seed := range []int{0, 2, 3, 1000, 2147483647} {
		other, same := order(seed), 0
		for i := range base {
			if other[i] == base[i] {
				same++
			}
		}
		// Rank correlation near zero: count pairs ordered alike.
		pos := map[string]int{}
		for i, id := range other {
			pos[id] = i
		}
		alike, pairs := 0, 0
		for i := range base {
			for j := i + 1; j < len(base); j++ {
				pairs++
				if pos[base[i]] < pos[base[j]] {
					alike++
				}
			}
		}
		if same > 10 || alike < pairs*3/10 || alike > pairs*7/10 {
			t.Errorf("seed %d vs 1: %d fixed positions, %d/%d pairs alike", seed, same, alike, pairs)
		}
	}
}

func TestIdentityAcrossRescans(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	opening := l.trackID("Band/First Album/01 Opening.mp3")
	third := l.trackID("Band/First Album/03 Third.flac")
	// A rename keeps the logical ID.
	l.move("Band/First Album/01 Opening.mp3", "Band/First Album/01 Opening (renamed).mp3")
	l.mustPublish()
	if got := l.trackID("Band/First Album/01 Opening (renamed).mp3"); got != opening {
		t.Fatal("rename changed identity")
	}
	// A re-encode with the same MusicBrainz recording keeps the ID.
	t3 := l.files["Band/First Album/03 Third.flac"]
	l.remove("Band/First Album/03 Third.flac")
	t3.Codec, t3.Container, t3.Lossless, t3.BitDepth = "mp3", "mp3", false, 0
	l.add("Band/First Album/03 Third.mp3", "third-v2", t3)
	l.mustPublish()
	if got := l.trackID("Band/First Album/03 Third.mp3"); got != third {
		t.Fatal("re-encode changed identity")
	}
	// A retag in place keeps the ID by path.
	t1 := l.files["Band/First Album/01 Opening (renamed).mp3"]
	t1.Title = "Opening (Remaster)"
	l.add(t1.Path, "opening-v2", t1)
	l.mustPublish()
	if got := l.trackID(t1.Path); got != opening {
		t.Fatal("retag changed identity")
	}
	var tr Track
	l.get(l.alice, "/v1/music/tracks/"+opening, 200, &tr)
	if tr.Title != "Opening (Remaster)" {
		t.Fatalf("%+v", tr)
	}
	// Two copies with one recording are one track; the lossless copy is default.
	l.add("Band/First Album/03 Third.flac", "third-lossless", catalog.MusicTrack{Title: "Third", Artists: []string{"Band"}, Album: "First Album", Number: 3, Year: 2001, Codec: "flac", Container: "flac", Lossless: true, BitDepth: 24, SampleRate: 96000, Channels: 2, BitrateKbps: 2000,
		MusicBrainz: &catalog.MusicBrainzIDs{Recording: recA, Release: relA}})
	l.mustPublish()
	if l.trackID("Band/First Album/03 Third.flac") != third || l.trackID("Band/First Album/03 Third.mp3") != third {
		t.Fatal("copies not merged")
	}
	l.get(l.alice, "/v1/music/tracks/"+third, 200, &tr)
	if tr.Codec != "flac" || !tr.Lossless {
		t.Fatalf("default version %+v", tr)
	}
}

// Small removals accumulate: once they reach a fifth of the library since
// the last approval, the next removal needs approval too (D16).
func TestCumulativeRemovalsNeedApproval(t *testing.T) {
	l := newLib(t)
	for i := range 20 {
		l.add(fmt.Sprintf("A/B/%02d.mp3", i), fmt.Sprintf("p%d", i), catalog.MusicTrack{Title: fmt.Sprintf("T%02d", i), Artists: []string{"A"}, Album: "B", Number: i + 1})
	}
	l.mustPublish()
	l.remove("A/B/00.mp3")
	l.remove("A/B/01.mp3")
	l.mustPublish() // 2 of 20
	l.remove("A/B/02.mp3")
	if l.publish() != nil {
		t.Fatal("3 of 20 needs no approval")
	}
	l.remove("A/B/03.mp3")
	if l.publish() == nil {
		t.Fatal("4 of 20 removed without approval")
	}
	b, _ := os.ReadFile(l.f.Config.ExchangeDir + "/demo.json")
	sum := sha256.Sum256(b)
	if e := l.exec("INSERT INTO removal_approvals VALUES('demo',?)", hex.EncodeToString(sum[:])); e != nil {
		t.Fatal(e)
	}
	if e := l.f.App.Import(context.Background(), "demo"); e != nil {
		t.Fatal(e)
	}
	// The approval resets the count: one more removal is accepted.
	l.remove("A/B/04.mp3")
	l.mustPublish()
}

// An overflowing manifest never removes what it leaves out; the scan
// status counts the overflow and the reports by code (D3).
func TestOverflowKeepsTracks(t *testing.T) {
	l := newLib(t)
	for i := range 10 {
		l.add(fmt.Sprintf("A/B/%02d.mp3", i), fmt.Sprintf("p%d", i), catalog.MusicTrack{Title: fmt.Sprintf("T%02d", i), Artists: []string{"A"}, Album: "B", Number: i + 1})
	}
	l.mustPublish()
	gone := l.files["A/B/09.mp3"]
	for i := 5; i < 10; i++ {
		delete(l.files, fmt.Sprintf("A/B/%02d.mp3", i))
	}
	l.overflow = 5
	l.reports = []catalog.FileError{{Path: "A/B/link.mp3", Code: "special_file"}, {Path: "A/\uFFFD.mp3", Code: "invalid_path"}, {Path: "A/B/x.wma", Code: "unsupported_codec"}}
	l.mustPublish()
	var page struct {
		Tracks []Track `json:"tracks"`
	}
	l.get(l.alice, "/v1/music/tracks?limit=50", 200, &page)
	if len(page.Tracks) != 10 {
		t.Fatalf("%d tracks after an overflowing scan", len(page.Tracks))
	}
	var scans struct {
		Scans []struct {
			Overflow int            `json:"overflow_files"`
			Codes    map[string]int `json:"file_error_codes"`
		} `json:"scans"`
	}
	l.f.Share(t, "admin", "demo")
	w := l.f.Req(l.h, "GET", "/v1/admin/scans", "", nil)
	if json.Unmarshal(w.Body.Bytes(), &scans) != nil || len(scans.Scans) != 1 || scans.Scans[0].Overflow != 5 ||
		!maps.Equal(scans.Scans[0].Codes, map[string]int{"special_file": 1, "invalid_path": 1, "unsupported_codec": 1}) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// A complete manifest again removes what is gone (5 of 10 needs approval).
	l.overflow, l.reports = 0, nil
	l.files[gone.Path] = gone
	if l.publish() == nil {
		t.Fatal("removal of 4 of 10 accepted without approval")
	}
}

// A folder the scanner could not list (unreadable_directory) removes none
// of the tracks known under it, and they do not count toward cumulative
// removals; a complete manifest without the report needs approval as usual.
func TestUnreadableDirectoryKeepsTracks(t *testing.T) {
	l := newLib(t)
	for i := range 10 {
		dir := "A/B"
		if i >= 5 {
			dir = "A/C"
		}
		l.add(fmt.Sprintf("%s/%02d.mp3", dir, i), fmt.Sprintf("p%d", i), catalog.MusicTrack{Title: fmt.Sprintf("T%02d", i), Artists: []string{"A"}, Album: dir, Number: i + 1})
	}
	l.mustPublish()
	gone := map[string]catalog.MusicTrack{}
	for i := 5; i < 10; i++ {
		p := fmt.Sprintf("A/C/%02d.mp3", i)
		gone[p] = l.files[p]
		delete(l.files, p)
	}
	l.reports = []catalog.FileError{{Path: "A/C", Code: catalog.UnreadableDirectory}}
	l.mustPublish()
	l.mustPublish() // repeated scans of the unreadable folder change nothing
	var page struct {
		Tracks []Track `json:"tracks"`
	}
	l.get(l.alice, "/v1/music/tracks?limit=50", 200, &page)
	available := 0
	for _, tr := range page.Tracks {
		if tr.Available {
			available++
		}
	}
	if len(page.Tracks) != 10 || available != 10 {
		t.Fatalf("%d tracks (%d available) after an unreadable folder", len(page.Tracks), available)
	}
	var scans struct {
		Scans []struct {
			Codes map[string]int `json:"file_error_codes"`
		} `json:"scans"`
	}
	l.f.Share(t, "admin", "demo")
	w := l.f.Req(l.h, "GET", "/v1/admin/scans", "", nil)
	if json.Unmarshal(w.Body.Bytes(), &scans) != nil || len(scans.Scans) != 1 || scans.Scans[0].Codes[catalog.UnreadableDirectory] != 1 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// Readable again: nothing changed.
	l.reports = nil
	maps.Copy(l.files, gone)
	l.mustPublish()
	// Gone for real: 5 of 10 needs approval.
	for p := range gone {
		delete(l.files, p)
	}
	if l.publish() == nil {
		t.Fatal("removal of 5 of 10 accepted without approval")
	}
}

func TestRemovalNeedsApproval(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	opening := l.trackID("Band/First Album/01 Opening.mp3")
	for _, p := range []string{"Band/First Album/01 Opening.mp3", "Band/First Album/02 Second.mp3", "Band/First Album/03 Third.flac"} {
		l.remove(p)
	}
	if e := l.publish(); e == nil {
		t.Fatal("mass removal accepted")
	}
	l.get(l.alice, "/v1/music/tracks/"+opening, 200, nil)
	var digest string
	b, _ := os.ReadFile(l.f.Config.ExchangeDir + "/demo.json")
	sum := sha256.Sum256(b)
	digest = hex.EncodeToString(sum[:])
	if e := l.exec("INSERT INTO removal_approvals VALUES('demo',?)", digest); e != nil {
		t.Fatal(e)
	}
	if e := l.f.App.Import(context.Background(), "demo"); e != nil {
		t.Fatal(e)
	}
	var tr Track
	l.get(l.alice, "/v1/music/tracks/"+opening, 200, &tr)
	if tr.Available {
		t.Fatal("removed track still available")
	}
	var albums struct {
		Albums []Album `json:"albums"`
	}
	l.get(l.alice, "/v1/albums", 200, &albums)
	if len(albums.Albums) != 2 {
		t.Fatalf("albums after removal %d", len(albums.Albums))
	}
}

func TestUnmatchedAndLink(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	hush := l.trackID("Solo/Quiet/01 Hush.wav")
	h := l.files["Solo/Quiet/01 Hush.wav"]
	l.remove("Solo/Quiet/01 Hush.wav")
	l.add("Solo/Quiet/01 Hush (new).wav", "hush-v2", h)
	l.mustPublish()
	fresh := l.trackID("Solo/Quiet/01 Hush (new).wav")
	if fresh == hush {
		t.Fatal("matched without evidence")
	}
	var un struct {
		Tracks []unmatched `json:"tracks"`
	}
	l.get(l.f.Admin, "/v1/admin/libraries/demo/unmatched", 404, nil)
	l.f.Share(t, "admin", "demo")
	l.get(l.f.Admin, "/v1/admin/libraries/demo/unmatched", 200, &un)
	if hs := l.search(l.alice, "hush", "&kinds=music_track"); len(hs) != 1 || hs[0].ID != fresh {
		t.Fatalf("search before the link: %+v", hs)
	}
	if len(un.Tracks) != 1 || un.Tracks[0].TrackID != fresh || len(un.Tracks[0].Candidates) == 0 || un.Tracks[0].Candidates[0].TrackID != hush || un.Tracks[0].Candidates[0].Score < .99 {
		t.Fatalf("unmatched %+v", un)
	}
	// A playlist naming the old track follows the link.
	w := l.do(l.alice, "POST", "/v1/me/playlists", `{"name":"Keep","track_ids":["`+hush+`"]}`, nil)
	if w.Code != 201 {
		t.Fatalf("create %d %s", w.Code, w.Body)
	}
	if w := l.do(l.alice, "POST", "/v1/admin/libraries/demo/links", `{"track_id":"`+fresh+`","replaces_track_id":"`+hush+`"}`, nil); w.Code != 403 {
		t.Fatalf("listener link %d", w.Code)
	}
	w = l.f.Req(l.h, "POST", "/v1/admin/libraries/demo/links", `{"track_id":"`+fresh+`","replaces_track_id":"`+hush+`"}`, nil)
	if w.Code != 200 {
		t.Fatalf("link %d %s", w.Code, w.Body)
	}
	if l.f.Req(l.h, "POST", "/v1/admin/libraries/demo/links", `{"track_id":"`+fresh+`","replaces_track_id":"`+hush+`"}`, nil).Code != 404 {
		t.Fatal("relink")
	}
	var tr Track
	l.get(l.alice, "/v1/music/tracks/"+hush, 200, &tr)
	if !tr.Available || l.trackID("Solo/Quiet/01 Hush (new).wav") != hush {
		t.Fatalf("link %+v", tr)
	}
	l.get(l.alice, "/v1/music/tracks/"+fresh, 404, nil)
	// The index follows the link: the surviving id, not the merged one.
	l.catchUp()
	if hs := l.search(l.alice, "hush", "&kinds=music_track"); len(hs) != 1 || hs[0].ID != hush {
		t.Fatalf("search after the link: %+v", hs)
	}
	// The next scan keeps the linked identity.
	l.mustPublish()
	if l.trackID("Solo/Quiet/01 Hush (new).wav") != hush {
		t.Fatal("link lost on rescan")
	}
}

func TestAudioRanges(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	want := map[string]string{"mp3": "audio/mpeg", "flac": "audio/flac", "ogg": "audio/ogg", "m4a": "audio/mp4", "wav": "audio/wav", "opus": "audio/ogg"}
	for path, tr := range l.files {
		id := l.trackID(path)
		payload, _ := os.ReadFile(filepath.Join(l.root, path))
		w := l.do(l.alice, "GET", "/v1/music/tracks/"+id+"/audio", "", map[string]string{"Range": "bytes=2-4"})
		if w.Code != 206 || w.Body.String() != string(payload[2:5]) {
			t.Fatalf("%s: %d %q", path, w.Code, w.Body)
		}
		if ct := w.Header().Get("Content-Type"); ct != want[strings.TrimPrefix(filepath.Ext(path), ".")] {
			t.Fatalf("%s: content type %s", path, ct)
		}
		if w.Header().Get("X-MediaVault-Profile") != "original" || w.Header().Get("ETag") == "" {
			t.Fatalf("%s: headers %v", path, w.Header())
		}
		if w := l.do(l.alice, "GET", "/v1/music/tracks/"+id+"/audio?version="+tr.Digest, "", nil); w.Code != 200 || w.Body.String() != string(payload) {
			t.Fatalf("%s: version %d", path, w.Code)
		}
		if w := l.do(l.alice, "GET", "/v1/music/tracks/"+id+"/audio?version="+strings.Repeat("0", 64), "", nil); w.Code != 409 {
			t.Fatalf("%s: stale version %d", path, w.Code)
		}
		if w := l.do(l.alice, "GET", "/v1/music/tracks/"+id+"/audio?profile=aac-256", "", nil); w.Code != 409 || !strings.Contains(w.Body.String(), "profile_unavailable") {
			t.Fatalf("%s: profile %d %s", path, w.Code, w.Body)
		}
		if w := l.do(l.bob, "GET", "/v1/music/tracks/"+id+"/audio", "", nil); w.Code != 404 {
			t.Fatalf("%s: bob %d", path, w.Code)
		}
		if w := l.do(l.alice, "GET", "/v1/music/tracks/"+id+"/audio", "", map[string]string{"Range": "bytes=-0"}); w.Code != 416 || !strings.Contains(w.Body.String(), "range_not_satisfiable") {
			t.Fatalf("%s: zero suffix %d %s", path, w.Code, w.Body)
		}
	}
}

func TestPlaylists(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	a, b, c := l.trackID("Band/First Album/01 Opening.mp3"), l.trackID("Band/First Album/02 Second.mp3"), l.trackID("Solo/Quiet/01 Hush.wav")
	w := l.do(l.alice, "POST", "/v1/me/playlists", `{"name":"Mine","description":"d","track_ids":["`+a+`","`+b+`"]}`, nil)
	if w.Code != 201 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var pl Playlist
	_ = json.Unmarshal(w.Body.Bytes(), &pl)
	path := "/v1/me/playlists/" + pl.ID
	if pl.ItemCount != 2 || len(*pl.Entries) != 2 || w.Header().Get("Location") != path {
		t.Fatalf("%+v", pl)
	}
	// Other accounts cannot see or change it.
	l.get(l.bob, path, 404, nil)
	if l.do(l.bob, "DELETE", path, "", map[string]string{"If-Match": httprange.ETag(pl.Revision)}).Code != 404 {
		t.Fatal("bob deleted")
	}
	// Preconditions.
	if w := l.do(l.alice, "POST", path+"/items", `{"track_ids":["`+c+`"]}`, nil); w.Code != 428 {
		t.Fatalf("no precondition %d", w.Code)
	}
	if w := l.do(l.alice, "POST", path+"/items", `{"track_ids":["`+c+`"]}`, map[string]string{"If-Match": httprange.ETag(audiocore.NewID())}); w.Code != 412 {
		t.Fatalf("stale %d", w.Code)
	}
	w = l.do(l.alice, "POST", path+"/items", `{"track_ids":["`+c+`"],"index":0}`, map[string]string{"If-Match": httprange.ETag(pl.Revision)})
	if w.Code != 200 {
		t.Fatalf("add %d %s", w.Code, w.Body)
	}
	_ = json.Unmarshal(w.Body.Bytes(), &pl)
	es := *pl.Entries
	if es[0].TrackID != c || es[1].TrackID != a || es[2].TrackID != b {
		t.Fatalf("order %+v", es)
	}
	// Bob's tracks cannot be added: no grant, 404.
	l.grant("alice")
	if w := l.do(l.alice, "POST", path+"/items", `{"track_ids":["`+c+`"]}`, map[string]string{"If-Match": httprange.ETag(pl.Revision)}); w.Code != 404 {
		t.Fatalf("ungranted add %d", w.Code)
	}
	var hidden Playlist
	l.get(l.alice, path, 200, &hidden)
	if hidden.Entries == nil || len(*hidden.Entries) != 0 || hidden.ItemCount != 0 || len(hidden.Artwork) != 0 || hidden.DurationMS != 0 {
		t.Fatalf("revoked entries %+v", hidden)
	}
	l.grant("alice", "demo")
	// Reorder must name every entry.
	order := fmt.Sprintf(`{"entry_ids":["%s","%s"]}`, es[2].ID, es[1].ID)
	if w := l.do(l.alice, "PUT", path+"/items/order", order, map[string]string{"If-Match": httprange.ETag(pl.Revision)}); w.Code != 409 {
		t.Fatalf("partial order %d", w.Code)
	}
	order = fmt.Sprintf(`{"entry_ids":["%s","%s","%s"]}`, es[2].ID, es[1].ID, es[0].ID)
	w = l.do(l.alice, "PUT", path+"/items/order", order, map[string]string{"If-Match": httprange.ETag(pl.Revision)})
	if w.Code != 200 {
		t.Fatalf("order %d %s", w.Code, w.Body)
	}
	_ = json.Unmarshal(w.Body.Bytes(), &pl)
	if (*pl.Entries)[0].TrackID != b {
		t.Fatalf("reordered %+v", pl.Entries)
	}
	w = l.do(l.alice, "POST", path+"/items/remove", `{"entry_ids":["`+es[1].ID+`"]}`, map[string]string{"If-Match": httprange.ETag(pl.Revision)})
	_ = json.Unmarshal(w.Body.Bytes(), &pl)
	if w.Code != 200 || pl.ItemCount != 2 {
		t.Fatalf("remove %d %+v", w.Code, pl)
	}
	w = l.do(l.alice, "PUT", path, `{"name":"Renamed","description":""}`, map[string]string{"If-Match": httprange.ETag(pl.Revision)})
	_ = json.Unmarshal(w.Body.Bytes(), &pl)
	if w.Code != 200 || pl.Name != "Renamed" || pl.ItemCount != 2 {
		t.Fatalf("put %d %+v", w.Code, pl)
	}
	var list struct {
		Playlists []Playlist `json:"playlists"`
	}
	l.get(l.alice, "/v1/me/playlists", 200, &list)
	if len(list.Playlists) != 1 || list.Playlists[0].Entries != nil {
		t.Fatalf("list %+v", list)
	}
	if w := l.do(l.alice, "DELETE", path, "", map[string]string{"If-Match": httprange.ETag(pl.Revision)}); w.Code != 204 {
		t.Fatalf("delete %d %s", w.Code, w.Body)
	}
	l.get(l.alice, path, 404, nil)
	for _, bad := range []string{`{}`, `{"name":""}`, `{"name":"x","extra":1}`, `{"name":"` + strings.Repeat("x", 201) + `"}`, `{"name":"x","track_ids":["nope"]}`} {
		if w := l.do(l.alice, "POST", "/v1/me/playlists", bad, nil); w.Code != 400 && w.Code != 404 {
			t.Fatalf("%s: %d", bad, w.Code)
		}
	}
}

func TestIdempotencyKey(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	key := "0b6a3c5e-1d2f-4a8b-9c0d-1e2f3a4b5c6d"
	body := `{"name":"Once"}`
	h := map[string]string{"Idempotency-Key": key}
	first := l.do(l.alice, "POST", "/v1/me/playlists", body, h)
	second := l.do(l.alice, "POST", "/v1/me/playlists", body, h)
	if first.Code != 201 || second.Code != 201 || first.Body.String() != second.Body.String() || second.Header().Get("Idempotent-Replayed") != "true" || second.Header().Get("Location") != first.Header().Get("Location") {
		t.Fatalf("replay %d %d %v", first.Code, second.Code, second.Header())
	}
	if w := l.do(l.alice, "POST", "/v1/me/playlists", `{"name":"Other"}`, h); w.Code != 422 {
		t.Fatalf("reuse %d", w.Code)
	}
	// Keys are per account.
	if w := l.do(l.bob, "POST", "/v1/me/playlists", body, h); w.Code != 201 || w.Header().Get("Idempotent-Replayed") != "" {
		t.Fatalf("bob %d", w.Code)
	}
	var list struct {
		Playlists []Playlist `json:"playlists"`
	}
	l.get(l.alice, "/v1/me/playlists", 200, &list)
	if len(list.Playlists) != 1 {
		t.Fatalf("created %d", len(list.Playlists))
	}
	if w := l.do(l.alice, "POST", "/v1/me/playlists", body, map[string]string{"Idempotency-Key": "NOT-A-UUID"}); w.Code != 400 {
		t.Fatalf("bad key %d", w.Code)
	}
}

// A 204 answer replays as 204 with no body under the same key.
func TestIdempotentNoContentReplay(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	id := l.trackID("Band/First Album/01 Opening.mp3")
	l.do(l.alice, "PUT", "/v1/me/favourites/music_track/"+id, "", nil)
	h := map[string]string{"Idempotency-Key": "1b6a3c5e-1d2f-4a8b-9c0d-1e2f3a4b5c6d"}
	first := l.do(l.alice, "DELETE", "/v1/me/favourites/music_track/"+id, "", h)
	second := l.do(l.alice, "DELETE", "/v1/me/favourites/music_track/"+id, "", h)
	if first.Code != 204 || second.Code != 204 || second.Body.Len() != 0 || second.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatalf("%d %d %q %v", first.Code, second.Code, second.Body, second.Header())
	}
}

// A favourite track whose files are gone stays listed, flagged
// unavailable (D13).
func TestFavouriteOfUnavailableTrack(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	id := l.trackID("Band/First Album/01 Opening.mp3")
	if w := l.do(l.alice, "PUT", "/v1/me/favourites/music_track/"+id, "", nil); w.Code != 204 {
		t.Fatalf("%d", w.Code)
	}
	l.remove("Band/First Album/01 Opening.mp3")
	l.mustPublish()
	var favs struct {
		Favourites []struct {
			ID   string `json:"id"`
			Item struct {
				Track Track `json:"track"`
			} `json:"item"`
		} `json:"favourites"`
	}
	l.get(l.alice, "/v1/me/favourites?kind=music_track", 200, &favs)
	if len(favs.Favourites) != 1 || favs.Favourites[0].ID != id || favs.Favourites[0].Item.Track.ID != id || favs.Favourites[0].Item.Track.Available {
		t.Fatalf("%+v", favs)
	}
	// Not visible to an account without the grant.
	l.get(l.bob, "/v1/me/favourites", 200, &favs)
	if len(favs.Favourites) != 0 {
		t.Fatal("bob sees alice's favourites")
	}
}

// The documented maxima are reachable: 5000-entry playlists reorder and
// lose 500 entries in one request, a 1000-entry queue saves, ids= takes
// 100 ids, and one entry moves by id (D6, D7, D8).
func TestDocumentedMaximaFit(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	id := l.trackID("Band/First Album/01 Opening.mp3")
	ids := make([]string, 5000)
	for i := range ids {
		ids[i] = id
	}
	b, _ := json.Marshal(map[string]any{"name": "Big", "track_ids": ids})
	w := l.do(l.alice, "POST", "/v1/me/playlists", string(b), nil)
	if w.Code != 201 {
		t.Fatalf("create 5000: %d %s", w.Code, w.Body)
	}
	var pl Playlist
	_ = json.Unmarshal(w.Body.Bytes(), &pl)
	entries := func() []string {
		var out []string
		for _, e := range *pl.Entries {
			out = append(out, e.ID)
		}
		return out
	}
	send := func(method, path string, body any, want int) {
		t.Helper()
		b, _ := json.Marshal(body)
		w := l.do(l.alice, method, "/v1/me/playlists/"+pl.ID+path, string(b), map[string]string{"If-Match": httprange.ETag(pl.Revision)})
		if w.Code != want {
			t.Fatalf("%s %s (%d bytes): %d %s", method, path, len(b), w.Code, w.Body)
		}
		if want == 200 {
			pl = Playlist{}
			_ = json.Unmarshal(w.Body.Bytes(), &pl)
		}
	}
	order := entries()
	slices.Reverse(order)
	send("PUT", "/items/order", map[string][]string{"entry_ids": order}, 200)
	if got := entries(); got[0] != order[0] || got[4999] != order[4999] {
		t.Fatal("reorder not applied")
	}
	send("POST", "/items/remove", map[string][]string{"entry_ids": order[:500]}, 200)
	if pl.ItemCount != 4500 {
		t.Fatalf("%d after removing 500", pl.ItemCount)
	}
	// Move the first entry after the third, then the last before the first.
	es := entries()
	send("POST", "/items/move", map[string]string{"entry_id": es[0], "after": es[2]}, 200)
	if got := entries(); got[0] != es[1] || got[1] != es[2] || got[2] != es[0] || got[3] != es[3] {
		t.Fatalf("move after: %v", got[:4])
	}
	es = entries()
	send("POST", "/items/move", map[string]string{"entry_id": es[4499], "before": es[0]}, 200)
	if got := entries(); got[0] != es[4499] || got[1] != es[0] || len(got) != 4500 {
		t.Fatal("move before")
	}
	send("POST", "/items/move", map[string]string{"entry_id": es[0], "before": es[0]}, 400)
	send("POST", "/items/move", map[string]string{"entry_id": es[0], "before": es[1], "after": es[2]}, 400)
	send("POST", "/items/move", map[string]string{"entry_id": audiocore.NewID(), "before": es[1]}, 409)
	// Bodies stay bounded per route.
	big := make([]string, 8000)
	for i := range big {
		big[i] = id
	}
	send("PUT", "/items/order", map[string][]string{"entry_ids": big}, 400)
	// A full queue.
	b, _ = json.Marshal(map[string]any{"track_ids": ids[:1000], "current_index": 999, "position_ms": 0, "shuffle": false, "repeat": "off"})
	if w := l.do(l.alice, "PUT", "/v1/me/music-queue", string(b), map[string]string{"If-None-Match": "*"}); w.Code != 200 {
		t.Fatalf("queue 1000: %d %s", w.Code, w.Body)
	}
	// 100 ids in one query.
	q := make([]string, 100)
	for i := range q {
		q[i] = audiocore.NewID()
	}
	q[0] = id
	var page struct {
		Tracks []Track `json:"tracks"`
	}
	l.get(l.alice, "/v1/music/tracks?ids="+strings.Join(q, ","), 200, &page)
	if len(page.Tracks) != 1 {
		t.Fatalf("%d tracks", len(page.Tracks))
	}
	// 500 plays in one report.
	var plays []map[string]any
	for i := range 500 {
		plays = append(plays, map[string]any{"play_id": fmt.Sprintf("9b2f1c4e-0a1b-4c2d-8e3f-%012d", i), "kind": "music_track", "item_id": id, "track_id": id,
			"started_at": time.Now().UTC().Format(time.RFC3339), "played_ms": 1000, "completed": true, "profile": "original", "source": "stream",
			"context": map[string]string{"kind": "playlist", "id": pl.ID}})
	}
	b, _ = json.Marshal(map[string]any{"plays": plays})
	if w := l.do(l.alice, "POST", "/v1/me/plays", string(b), nil); w.Code != 200 {
		t.Fatalf("500 plays (%d bytes): %d %s", len(b), w.Code, w.Body)
	}
	// Other routes keep the default 2048-byte query bound.
	l.get(l.alice, "/v1/albums?q="+strings.Repeat("a", 2100), 400, nil)
}

func TestFavouritesRatingsQueuePlays(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	a := l.trackID("Band/First Album/01 Opening.mp3")
	var tr Track
	l.get(l.alice, "/v1/music/tracks/"+a, 200, &tr)
	album := tr.Album.ID
	for _, p := range []string{"/v1/me/favourites/music_track/" + a, "/v1/me/favourites/album/" + album, "/v1/me/favourites/artist/" + tr.AlbumArtist.ID} {
		if w := l.do(l.alice, "PUT", p, "", nil); w.Code != 204 {
			t.Fatalf("%s %d %s", p, w.Code, w.Body)
		}
		if w := l.do(l.bob, "PUT", p, "", nil); w.Code != 404 {
			t.Fatalf("bob %s %d", p, w.Code)
		}
	}
	var favs struct {
		Favourites []struct {
			Kind string         `json:"kind"`
			ID   string         `json:"id"`
			Item map[string]any `json:"item"`
		} `json:"favourites"`
	}
	l.get(l.alice, "/v1/me/favourites", 200, &favs)
	if len(favs.Favourites) != 3 || favs.Favourites[0].Item == nil {
		t.Fatalf("favs %+v", favs)
	}
	l.get(l.alice, "/v1/music/tracks/"+a, 200, &tr)
	if !tr.Favourite {
		t.Fatal("favourite flag")
	}
	var only struct {
		Tracks []Track `json:"tracks"`
	}
	l.get(l.alice, "/v1/music/tracks?favourite=true", 200, &only)
	if len(only.Tracks) != 1 {
		t.Fatal("favourite filter")
	}
	if w := l.do(l.alice, "DELETE", "/v1/me/favourites/music_track/"+a, "", nil); w.Code != 204 {
		t.Fatal(w.Code)
	}
	// Ratings 1-5, null clears.
	for body, want := range map[string]int{`{"rating":0}`: 400, `{"rating":6}`: 400, `{}`: 400, `{"rating":4}`: 200} {
		if w := l.do(l.alice, "PUT", "/v1/me/ratings/music_track/"+a, body, nil); w.Code != want {
			t.Fatalf("%s %d", body, w.Code)
		}
	}
	l.get(l.alice, "/v1/music/tracks/"+a, 200, &tr)
	if tr.Rating == nil || *tr.Rating != 4 {
		t.Fatal("rating")
	}
	var r rating
	if w := l.do(l.alice, "PUT", "/v1/me/ratings/music_track/"+a, `{"rating":null}`, nil); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil || r.Rating != nil {
		t.Fatalf("clear %d %s", w.Code, w.Body)
	}
	if w := l.do(l.alice, "PUT", "/v1/me/ratings/artist/"+tr.AlbumArtist.ID, `{"rating":3}`, nil); w.Code != 400 {
		t.Fatalf("artist rating %d", w.Code)
	}
	// Queue.
	var q queueView
	l.get(l.alice, "/v1/me/music-queue", 200, &q)
	if q.Revision != "" || len(q.TrackIDs) != 0 {
		t.Fatalf("empty queue %+v", q)
	}
	body := `{"track_ids":["` + a + `","` + a + `"],"current_index":1,"position_ms":5,"shuffle":false,"repeat":"all","context":{"kind":"album","id":"` + album + `"}}`
	if w := l.do(l.alice, "PUT", "/v1/me/music-queue", body, nil); w.Code != 428 {
		t.Fatalf("queue precondition %d", w.Code)
	}
	w := l.do(l.alice, "PUT", "/v1/me/music-queue", body, map[string]string{"If-None-Match": "*"})
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &q) != nil || q.Revision == "" || *q.CurrentIndex != 1 || q.UpdatedBy == "" {
		t.Fatalf("queue %d %s", w.Code, w.Body)
	}
	if w := l.do(l.alice, "PUT", "/v1/me/music-queue", body, map[string]string{"If-None-Match": "*"}); w.Code != 412 {
		t.Fatalf("recreate %d", w.Code)
	}
	if w := l.do(l.alice, "PUT", "/v1/me/music-queue", body, map[string]string{"If-Match": httprange.ETag(q.Revision)}); w.Code != 200 {
		t.Fatalf("update %d", w.Code)
	}
	if w := l.do(l.bob, "PUT", "/v1/me/music-queue", body, map[string]string{"If-None-Match": "*"}); w.Code != 404 {
		t.Fatalf("bob queue %d", w.Code)
	}
	for _, bad := range []string{`{"track_ids":[],"current_index":0,"position_ms":0,"shuffle":false,"repeat":"off"}`, `{"track_ids":[],"current_index":null,"position_ms":0,"shuffle":false,"repeat":"loop"}`} {
		if w := l.do(l.alice, "PUT", "/v1/me/music-queue", bad, map[string]string{"If-Match": httprange.ETag(q.Revision)}); w.Code != 400 {
			t.Fatalf("%s %d", bad, w.Code)
		}
	}
	// Plays are deduplicated by play_id.
	now := audiocore.Timestamp(nowNS())
	plays := `{"plays":[{"play_id":"9b2f1c4e-0a1b-4c2d-8e3f-4a5b6c7d8e9f","kind":"music_track","item_id":"` + a + `","started_at":"` + now + `","played_ms":1000,"completed":true,"profile":"original","source":"stream"},
 {"play_id":"8b2f1c4e-0a1b-4c2d-8e3f-4a5b6c7d8e9f","kind":"book","item_id":"` + a + `","started_at":"` + now + `","played_ms":1,"completed":false,"profile":"original","source":"stream"},
 {"play_id":"7b2f1c4e-0a1b-4c2d-8e3f-4a5b6c7d8e9f","kind":"music_track","item_id":"` + a + `","started_at":"2001-01-01T00:00:00Z","played_ms":1,"completed":false,"profile":"original","source":"stream"}]}`
	var res struct {
		Accepted   int `json:"accepted"`
		Duplicates int `json:"duplicates"`
		Rejected   []struct {
			Code string `json:"code"`
		} `json:"rejected"`
	}
	w = l.do(l.alice, "POST", "/v1/me/plays", plays, nil)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Accepted != 2 || len(res.Rejected) != 1 || res.Rejected[0].Code != "invalid_request" {
		t.Fatalf("plays %d %s", w.Code, w.Body)
	}
	w = l.do(l.alice, "POST", "/v1/me/plays", plays, nil)
	if json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Accepted != 0 || res.Duplicates != 2 {
		t.Fatalf("replayed plays %s", w.Body)
	}
	// Any age is accepted (a device may be offline indefinitely); a start
	// more than an hour in the future is invalid.
	future := audiocore.Timestamp(nowNS() + int64(2*time.Hour))
	w = l.do(l.alice, "POST", "/v1/me/plays", `{"plays":[{"play_id":"6b2f1c4e-0a1b-4c2d-8e3f-4a5b6c7d8e9f","kind":"music_track","item_id":"`+a+`","started_at":"`+future+`","played_ms":1,"completed":false,"profile":"original","source":"stream"}]}`, nil)
	if json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Accepted != 0 || len(res.Rejected) != 1 || res.Rejected[0].Code != "invalid_request" {
		t.Fatalf("future play %s", w.Body)
	}
	var home struct {
		Sections map[string]any `json:"-"`
	}
	hw := l.get(l.alice, "/v1/me/home", 200, &home)
	if !strings.Contains(hw.Body.String(), a) {
		t.Fatalf("home %s", hw.Body)
	}
}

func TestSearch(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	var res struct {
		Results []map[string]json.RawMessage `json:"results"`
	}
	l.get(l.alice, "/v1/search?scope=music&q=whisp", 200, &res)
	if len(res.Results) != 1 || string(res.Results[0]["kind"]) != `"music_track"` || res.Results[0]["track"] == nil {
		t.Fatalf("search %+v", res)
	}
	l.get(l.alice, "/v1/search?scope=music&q=band", 200, &res)
	kinds := map[string]bool{}
	for _, r := range res.Results {
		kinds[string(r["kind"])] = true
	}
	if !kinds[`"artist"`] || !kinds[`"album"`] || !kinds[`"music_track"`] {
		t.Fatalf("band %v", kinds)
	}
	l.get(l.bob, "/v1/search?scope=music&q=band", 200, &res)
	if len(res.Results) != 0 {
		t.Fatal("bob found music")
	}
	l.get(l.alice, `/v1/search?scope=music&q=%22%29%28*+OR+NEAR`, 200, nil)
}

func TestSyncFeed(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	type change struct {
		Op     string         `json:"op"`
		Kind   string         `json:"kind"`
		ID     string         `json:"id"`
		Reason string         `json:"reason"`
		Item   map[string]any `json:"item"`
	}
	type page struct {
		Changes []change `json:"changes"`
		Next    string   `json:"next_cursor"`
		More    bool     `json:"has_more"`
		Full    bool     `json:"full_snapshot"`
	}
	// Every page of a snapshot (no cursor) says full_snapshot; every page
	// after it, including grant-change re-adds and removals, does not (D2).
	drain := func(who *audiocoretest.Caller, cursor string) ([]change, string) {
		var all []change
		full := cursor == ""
		for range 100 {
			var p page
			l.get(who, "/v1/sync?limit=4&cursor="+cursor, 200, &p)
			if p.Full != full {
				t.Fatalf("full_snapshot %v on a page of a %s", p.Full, map[bool]string{true: "snapshot", false: "delta"}[full])
			}
			all = append(all, p.Changes...)
			cursor = p.Next
			if !p.More {
				return all, cursor
			}
		}
		t.Fatal("sync did not settle")
		return nil, ""
	}
	count := func(cs []change, op, kind string) int {
		n := 0
		for _, c := range cs {
			if c.Op == op && c.Kind == kind {
				n++
			}
		}
		return n
	}
	snap, cur := drain(l.alice, "")
	if count(snap, "upsert", "music_track") != 7 || count(snap, "upsert", "album") != 3 || count(snap, "upsert", "artist") != 6 || count(snap, "upsert", "genre") != 2 {
		t.Fatalf("snapshot %+v", snap)
	}
	if again, _ := drain(l.alice, cur); len(again) != 0 {
		t.Fatalf("idle %+v", again)
	}
	// A retag yields the track, its album, artist and genre.
	tr := l.files["Solo/Quiet/02 Whisper.opus"]
	tr.Title = "Whisper (Live)"
	l.add(tr.Path, "whisper-live", tr)
	l.mustPublish()
	delta, cur2 := drain(l.alice, cur)
	if count(delta, "upsert", "music_track") != 1 || count(delta, "upsert", "album") != 0 || len(delta) > 3 {
		t.Fatalf("delta %+v", delta)
	}
	// Bob gains access: a full add of the library under access_granted.
	_, bobCur := drain(l.bob, "")
	l.grant("bob", "demo")
	granted, bobCur := drain(l.bob, bobCur)
	if count(granted, "upsert", "music_track") != 7 || granted[len(granted)-1].Reason != "access_granted" {
		t.Fatalf("granted %+v", granted)
	}
	l.grant("bob")
	revoked, _ := drain(l.bob, bobCur)
	if count(revoked, "delete", "music_track") != 7 || count(revoked, "upsert", "music_track") != 0 || revoked[0].Reason != "access_revoked" {
		t.Fatalf("revoked %+v", revoked)
	}
	// Another account's cursor and an empty cursor object are 410 (D11).
	_, fresh := drain(l.alice, "")
	l.get(l.bob, "/v1/sync?cursor="+fresh, 410, nil)
	l.get(l.alice, "/v1/sync?cursor=e30", 410, nil)
	l.get(l.alice, "/v1/sync?cursor="+fresh, 200, nil)
	// Expired and malformed cursors are 410.
	if e := l.exec("UPDATE music_feed SET pruned_through=1000000"); e != nil {
		t.Fatal(e)
	}
	l.get(l.alice, "/v1/sync?cursor="+cur2, 410, nil)
	l.get(l.alice, "/v1/sync?cursor=garbage", 410, nil)
}

// Playlists and favourites reach /v1/sync: in the snapshot, as upserts and
// tombstones in deltas, filtered by kind, per account, following grants.
func TestSyncAccountState(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	track := l.trackID("Band/First Album/01 Opening.mp3")
	type change struct {
		Op        string         `json:"op"`
		Kind      string         `json:"kind"`
		ID        string         `json:"id"`
		Reason    string         `json:"reason"`
		Item      map[string]any `json:"item"`
		Favourite map[string]any `json:"favourite"`
	}
	drain := func(who *audiocoretest.Caller, cursor, kinds string) (map[string]change, string) {
		all := map[string]change{}
		for range 100 {
			var p struct {
				Changes []change `json:"changes"`
				Next    string   `json:"next_cursor"`
				More    bool     `json:"has_more"`
			}
			l.get(who, "/v1/sync?limit=3"+kinds+"&cursor="+cursor, 200, &p)
			for _, c := range p.Changes {
				all[c.Kind+"/"+c.ID] = c
			}
			if cursor = p.Next; !p.More {
				return all, cursor
			}
		}
		t.Fatal("sync did not settle")
		return nil, ""
	}
	w := l.do(l.alice, "POST", "/v1/me/playlists", `{"name":"First","track_ids":["`+track+`"]}`, nil)
	var first Playlist
	_ = json.Unmarshal(w.Body.Bytes(), &first)
	l.do(l.alice, "PUT", "/v1/me/favourites/music_track/"+track, "", nil)
	fav := "music_track:" + track

	snap, cur := drain(l.alice, "", "")
	if c := snap["playlist/"+first.ID]; c.Op != "upsert" || c.Item["kind"] != "playlist" || c.Item["playlist"].(map[string]any)["item_count"] != float64(1) {
		t.Fatalf("snapshot playlist: %+v", c)
	}
	if _, ok := snap["playlist/"+first.ID].Item["playlist"].(map[string]any)["entries"]; ok {
		t.Fatal("sync playlist carries entries (PlaylistSummary has none)")
	}
	if c := snap["favourite/"+fav]; c.Op != "upsert" || c.Favourite["id"] != track || c.Favourite["kind"] != "music_track" || c.Favourite["item"] == nil || c.Item != nil {
		t.Fatalf("snapshot favourite: %+v", c)
	}
	// Steady state: the music cursor does not repeat the grant list.
	raw, _ := base64.RawURLEncoding.DecodeString(cur)
	var outer struct {
		M map[string]string `json:"m"`
	}
	_ = json.Unmarshal(raw[16:], &outer) // after the 16-byte tag
	if inner, _ := base64.RawURLEncoding.DecodeString(outer.M["music"]); !strings.Contains(string(inner), `"a":true`) || strings.Contains(string(inner), "demo") {
		t.Fatalf("music cursor %s", inner)
	}
	if again, _ := drain(l.alice, cur, ""); len(again) != 0 {
		t.Fatalf("idle delta %+v", again)
	}

	// Changes: a new playlist, an entry added to the first (bumps it), the
	// favourite removed, then the new playlist deleted.
	w = l.do(l.alice, "POST", "/v1/me/playlists", `{"name":"Second"}`, nil)
	var second Playlist
	_ = json.Unmarshal(w.Body.Bytes(), &second)
	l.do(l.alice, "POST", "/v1/me/playlists/"+first.ID+"/items", `{"track_ids":["`+track+`"]}`, map[string]string{"If-Match": httprange.ETag(first.Revision)})
	l.do(l.alice, "DELETE", "/v1/me/favourites/music_track/"+track, "", nil)
	delta, cur2 := drain(l.alice, cur, "")
	if c := delta["playlist/"+first.ID]; c.Op != "upsert" || c.Item["playlist"].(map[string]any)["item_count"] != float64(2) {
		t.Fatalf("bumped playlist: %+v", delta)
	}
	if c := delta["playlist/"+second.ID]; c.Op != "upsert" {
		t.Fatalf("new playlist: %+v", delta)
	}
	if c := delta["favourite/"+fav]; c.Op != "delete" || c.Reason != "deleted" || c.Favourite != nil {
		t.Fatalf("favourite tombstone: %+v", delta)
	}
	l.do(l.alice, "DELETE", "/v1/me/playlists/"+second.ID, "", map[string]string{"If-Match": httprange.ETag(second.Revision)})
	delta, cur3 := drain(l.alice, cur2, "")
	if c := delta["playlist/"+second.ID]; c.Op != "delete" || c.Reason != "deleted" || len(delta) != 1 {
		t.Fatalf("playlist tombstone: %+v", delta)
	}
	// Kind filters, and other accounts never see alice's state.
	only, _ := drain(l.alice, "", "&kinds=favourite,playlist")
	for k := range only {
		if !strings.HasPrefix(k, "playlist/") && !strings.HasPrefix(k, "favourite/") {
			t.Fatalf("kinds filter let %s through", k)
		}
	}
	if len(only) != 1 {
		t.Fatalf("filtered snapshot %+v", only)
	}
	bob, _ := drain(l.bob, "", "")
	for k := range bob {
		if strings.HasPrefix(k, "playlist/") || strings.HasPrefix(k, "favourite/") {
			t.Fatalf("bob sees %s", k)
		}
	}
	// Grants: a favourite in a revoked library becomes access_revoked and
	// returns with the grant.
	l.do(l.alice, "PUT", "/v1/me/favourites/music_track/"+track, "", nil)
	_, cur3 = drain(l.alice, cur3, "")
	l.grant("alice")
	revoked, cur4 := drain(l.alice, cur3, "")
	if c := revoked["favourite/"+fav]; c.Op != "delete" || c.Reason != "access_revoked" {
		t.Fatalf("revoked favourite: %+v", revoked["favourite/"+fav])
	}
	if c := revoked["playlist/"+first.ID]; c.Op != "upsert" {
		t.Fatalf("playlist after revocation: %+v", c)
	}
	l.grant("alice", "demo")
	back, _ := drain(l.alice, cur4, "")
	if c := back["favourite/"+fav]; c.Op != "upsert" {
		t.Fatalf("favourite after re-grant: %+v", c)
	}
}

// Sync cursors are authenticated: anything but a cursor this server issued
// to the same account is 410, and the key survives a restart.
func TestSyncCursorAuthenticated(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	type page struct {
		Changes []json.RawMessage `json:"changes"`
		Next    string            `json:"next_cursor"`
		More    bool              `json:"has_more"`
	}
	var p page
	l.get(l.alice, "/v1/sync?limit=2", 200, &p)
	if !p.More || len(p.Changes) != 2 {
		t.Fatalf("first page %+v", p)
	}
	raw, e := base64.RawURLEncoding.DecodeString(p.Next)
	if e != nil || len(raw) <= 16 {
		t.Fatalf("cursor %q", p.Next)
	}
	tag, payload := raw[:16], raw[16:]
	var outer map[string]any
	if e := json.Unmarshal(payload, &outer); e != nil {
		t.Fatalf("payload %s: %v", payload, e)
	}
	reseal := func(tag []byte, v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(append(append([]byte{}, tag...), b...))
	}
	forged := map[string]any{}
	for k, v := range outer {
		forged[k] = v
	}
	forged["g"] = []string{"demo", "zz-other"}
	flipped := append([]byte{}, raw...)
	flipped[0] ^= 1
	for name, c := range map[string]string{
		"forged library list": reseal(tag, forged),
		"altered tag":         base64.RawURLEncoding.EncodeToString(flipped),
		"truncated tag":       base64.RawURLEncoding.EncodeToString(raw[:10]),
		"tag only":            base64.RawURLEncoding.EncodeToString(tag),
		"old format":          base64.RawURLEncoding.EncodeToString(payload),
	} {
		if w := l.do(l.alice, "GET", "/v1/sync?limit=2&cursor="+c, "", nil); w.Code != 410 || !strings.Contains(w.Body.String(), "cursor_expired") {
			t.Errorf("%s: %d %s, want 410 cursor_expired", name, w.Code, w.Body)
		}
	}
	// Another account's cursor, even though its own grants would decode.
	l.get(l.bob, "/v1/sync?limit=2&cursor="+p.Next, 410, nil)

	// Normal paging still works, also after a restart (persisted key).
	l.get(l.alice, "/v1/sync?limit=2&cursor="+p.Next, 200, &p)
	l.f.App.Close()
	l.f.App = l.f.Open(t)
	l.h = l.f.Handler()
	for range 100 {
		l.get(l.alice, "/v1/sync?limit=50&cursor="+p.Next, 200, &p)
		if !p.More {
			break
		}
	}
	if len(p.Next) > 400 {
		t.Fatalf("steady-state cursor is %d characters", len(p.Next))
	}
}

func TestArtwork(t *testing.T) {
	ffmpeg := "/usr/bin/ffmpeg"
	if _, e := os.Stat(ffmpeg); e != nil {
		if ffmpeg = "/opt/homebrew/bin/ffmpeg"; func() bool { _, e := os.Stat(ffmpeg); return e != nil }() {
			t.Skip("no ffmpeg")
		}
	}
	l := newLib(t)
	l.f.App.C.FFmpeg = ffmpeg
	png := tinyPNG()
	sum := sha256.Sum256(png)
	hash := hex.EncodeToString(sum[:])
	if e := os.MkdirAll(filepath.Join(l.root, "A/B"), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(l.root, "A/B/cover.png"), png, 0600); e != nil {
		t.Fatal(e)
	}
	s, _ := os.Stat(filepath.Join(l.root, "A/B/cover.png"))
	l.add("A/B/01 T.mp3", "t", catalog.MusicTrack{Title: "T", Artists: []string{"A"}, Album: "B", Number: 1, Artwork: hash})
	l.gen++
	m := catalog.Manifest{Version: 1, LibraryID: "demo", MediaKind: audiocore.KindMusic, Generation: l.gen, Complete: true, Tracks: []catalog.MusicTrack{l.files["A/B/01 T.mp3"]},
		Artwork: []catalog.Artwork{{Hash: hash, Path: "A/B/cover.png", Digest: hash, Size: int64(len(png)), MTimeNS: s.ModTime().UnixNano()}}}
	if e := m.Validate(); e != nil {
		t.Fatal(e)
	}
	b, _ := json.Marshal(m)
	_ = os.WriteFile(l.f.Config.ExchangeDir+"/"+l.id+".json", b, 0600)
	if e := l.f.App.Import(context.Background(), "demo"); e != nil {
		t.Fatal(e)
	}
	w := l.get(l.alice, "/v1/artwork/"+hash+"?size=300", 200, nil)
	if w.Header().Get("Content-Type") != "image/jpeg" || !strings.Contains(w.Header().Get("Cache-Control"), "immutable") || w.Body.Len() < 100 {
		t.Fatalf("artwork %v %d", w.Header(), w.Body.Len())
	}
	if l.do(l.alice, "GET", "/v1/artwork/"+hash+"?size=300", "", map[string]string{"If-None-Match": w.Header().Get("ETag")}).Code != 304 {
		t.Fatal("artwork 304")
	}
	// Artwork is always whole: Range is ignored, never 206 or 416 (D14).
	for _, rg := range []string{"bytes=0-9", "bytes=-0", "bytes=999999-"} {
		if r := l.do(l.alice, "GET", "/v1/artwork/"+hash+"?size=300", "", map[string]string{"Range": rg}); r.Code != 200 || r.Body.Len() != w.Body.Len() {
			t.Fatalf("%s: %d %d bytes", rg, r.Code, r.Body.Len())
		}
	}
	l.get(l.alice, "/v1/artwork/"+hash+"?size=301", 400, nil)
	l.get(l.bob, "/v1/artwork/"+hash+"?size=300", 404, nil)
	var tr Track
	l.get(l.alice, "/v1/music/tracks/"+l.trackID("A/B/01 T.mp3"), 200, &tr)
	if tr.Artwork == nil || *tr.Artwork != hash {
		t.Fatalf("track artwork %+v", tr)
	}
}

func (l *lib) exec(q string, args ...any) error {
	return l.f.App.Write(context.Background(), func(tx *sql.Tx) error { _, e := tx.Exec(q, args...); return e })
}

func nowNS() int64 { return time.Now().UnixNano() }

func tinyPNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 40, 30))
	for x := range 40 {
		for y := range 30 {
			img.Set(x, y, color.RGBA{uint8(x * 6), uint8(y * 8), 128, 255})
		}
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

func TestHiddenPlaylistEntry(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	a, b, h := l.trackID("Band/First Album/01 Opening.mp3"), l.trackID("Band/First Album/02 Second.mp3"), l.trackID("Solo/Quiet/01 Hush.wav")
	w := l.do(l.alice, "POST", "/v1/me/playlists", fmt.Sprintf(`{"name":"Mine","track_ids":["%s","%s","%s"]}`, a, h, b), nil)
	var pl Playlist
	if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &pl) != nil {
		t.Fatal(w.Code)
	}
	path := "/v1/me/playlists/" + pl.ID
	es := slices.Clone(*pl.Entries)
	l.grant("alice")
	var album string
	if e := l.f.DB.QueryRow("SELECT album_id FROM music_tracks WHERE id=?", a).Scan(&album); e != nil {
		t.Fatal(e)
	}
	if _, e := l.f.App.Access.Share(context.Background(), access.Actor{UserID: accesstest.OwnerID}, access.ShareInput{GranteeID: "alice", Kind: access.KindTitle, Action: access.View, ResourceID: album}); e != nil {
		t.Fatal(e)
	}
	check := func(ids ...string) {
		t.Helper()
		l.get(l.alice, path, 200, &pl)
		if pl.ItemCount != len(ids) || len(*pl.Entries) != len(ids) {
			t.Fatal("wrong item count")
		}
		for i, id := range ids {
			if (*pl.Entries)[i].TrackID != id {
				t.Fatalf("wrong track at %d", i)
			}
		}
	}
	send := func(method, suffix, body string, status int) {
		t.Helper()
		w := l.do(l.alice, method, path+suffix, body, map[string]string{"If-Match": httprange.ETag(pl.Revision)})
		if w.Code != status {
			t.Fatalf("%s returned %d", suffix, w.Code)
		}
		if status == 200 {
			if strings.Contains(w.Body.String(), h) || json.Unmarshal(w.Body.Bytes(), &pl) != nil {
				t.Fatal("unsafe playlist")
			}
		}
	}
	check(a, b)
	send("PUT", "/items/order", fmt.Sprintf(`{"entry_ids":["%s","%s"]}`, es[2].ID, es[0].ID), 200)
	check(b, a)
	send("POST", "/items", fmt.Sprintf(`{"index":2,"track_ids":["%s"]}`, b), 200)
	check(b, a, b)
	send("POST", "/items/move", fmt.Sprintf(`{"entry_id":"%s","before":"%s"}`, es[0].ID, es[2].ID), 200)
	check(a, b, b)
	for _, id := range []string{es[1].ID, audiocore.NewID()} {
		send("POST", "/items/move", fmt.Sprintf(`{"entry_id":"%s","before":"%s"}`, id, es[2].ID), 409)
		send("POST", "/items/move", fmt.Sprintf(`{"entry_id":"%s","after":"%s"}`, es[0].ID, id), 409)
		send("PUT", "/items/order", fmt.Sprintf(`{"entry_ids":["%s","%s","%s"]}`, es[0].ID, id, es[2].ID), 409)
		send("POST", "/items/remove", fmt.Sprintf(`{"entry_ids":["%s"]}`, id), 200)
	}
	for _, id := range []string{h, audiocore.NewID()} {
		send("PUT", "", fmt.Sprintf(`{"name":"Mine","description":"","track_ids":["%s"]}`, id), 404)
	}
	send("PUT", "", fmt.Sprintf(`{"name":"Mine","description":"","track_ids":["%s","%s"]}`, b, a), 200)
	check(b, a)
	l.grant("alice", "demo")
	check(b, h, a)
	if (*pl.Entries)[1].ID != es[1].ID {
		t.Fatal("hidden entry replaced")
	}
}

func TestHiddenMusicQueue(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	a := l.trackID("Band/First Album/01 Opening.mp3")
	const path = "/v1/me/music-queue"
	w := l.do(l.alice, "PUT", path, fmt.Sprintf(`{"track_ids":[%q],"repeat":"off"}`, a), map[string]string{"If-None-Match": "*"})
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	l.grant("alice")
	headers := map[string]string{"If-Match": w.Header().Get("ETag")}
	for _, id := range []string{a, audiocore.NewID()} {
		if got := l.do(l.alice, "PUT", path, fmt.Sprintf(`{"track_ids":[%q],"repeat":"off"}`, id), headers); got.Code != 404 {
			t.Fatal(got.Code)
		}
	}
	if got := l.do(l.alice, "PUT", path, `{"track_ids":[],"repeat":"off"}`, headers); got.Code != 200 {
		t.Fatal(got.Code)
	}
	l.grant("alice", "demo")
	var q queueView
	l.get(l.alice, path, 200, &q)
	if !slices.Equal(q.TrackIDs, []string{a}) {
		t.Fatal("hidden queue entry lost")
	}
}
