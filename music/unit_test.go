package music

import (
	"context"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/httprange"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

func mt(path string, artists []string, album string, f func(*catalog.MusicTrack)) catalog.MusicTrack {
	t := catalog.MusicTrack{Path: path, Title: filepath.Base(path), Artists: artists, Album: album, Disc: 1, Digest: strings.Repeat("0", 63) + fmt.Sprint(len(path)%10)}
	if f != nil {
		f(&t)
	}
	return t
}

func TestGroup(t *testing.T) {
	tracks := []catalog.MusicTrack{
		mt("A/Album/01.mp3", []string{"A"}, "Album", nil),
		mt("A/Album/02.mp3", []string{"A", "Guest"}, "Album", nil),
		mt("V/Mix/01.mp3", []string{"X"}, "Mix", nil),
		mt("V/Mix/02.mp3", []string{"Y"}, "Mix", nil),
		mt("C/Comp/01.mp3", []string{"Z"}, "Comp", func(t *catalog.MusicTrack) { t.Compilation = true }),
		mt("D/Tagged/01.mp3", []string{"Q"}, "Tagged", func(t *catalog.MusicTrack) { t.AlbumArtist = "Various Artists" }),
		mt("E/Same/Disc 1/01.mp3", []string{"E"}, "Same", nil),
		mt("E/Same/Disc 2/01.mp3", []string{"E"}, "Same", nil),
		mt("F/NoAlbum.mp3", []string{"F"}, "", nil),
	}
	g := Group("demo", tracks)
	if g[0].AlbumID != g[1].AlbumID || g[0].AlbumArtist.Name != "A" || g[0].Compilation {
		t.Fatalf("featured guest split album: %+v %+v", g[0], g[1])
	}
	if g[2].AlbumID != g[3].AlbumID || g[2].AlbumArtist.Name != "Various Artists" || !g[2].Compilation {
		t.Fatalf("various: %+v", g[2])
	}
	if !g[4].Compilation || g[4].AlbumArtist.Name != "Various Artists" || !g[5].Compilation {
		t.Fatalf("compilation flags: %+v %+v", g[4], g[5])
	}
	if g[6].AlbumID != g[7].AlbumID {
		t.Fatal("multi-disc album split")
	}
	if g[8].AlbumKey == "" || g[8].AlbumID == "" {
		t.Fatal("unknown album")
	}
	// Identifiers are deterministic and library-scoped.
	again := Group("demo", tracks)
	other := Group("other", tracks)
	if again[0].AlbumID != g[0].AlbumID || other[0].AlbumID == g[0].AlbumID || artistID("A", "") != g[0].AlbumArtist.idFor() {
		t.Fatal("ids not deterministic")
	}
	// Artist MBIDs distinguish namesakes; a name with an MBID elsewhere adopts it.
	mb := "11111111-2222-4333-8444-555555555555"
	if artistID("Same Name", mb) == artistID("Same Name", "") {
		t.Fatal("mbid ignored")
	}
	withMB := []catalog.MusicTrack{
		mt("S/A/01.mp3", []string{"Solo"}, "A", func(t *catalog.MusicTrack) { t.MusicBrainz = &catalog.MusicBrainzIDs{Artists: []string{mb}} }),
		mt("S/B/01.mp3", []string{"solo"}, "B", nil),
	}
	gm := Group("demo", withMB)
	if gm[0].Artists[0].MBID != mb || gm[1].Artists[0].MBID != mb {
		t.Fatalf("mbid not shared: %+v", gm)
	}
}

// An album artist sharing a performer's MusicBrainz ID under another name
// never renames that performer, and "Various Artists" (by name or by its
// MBID) is always the compilation artist (D4).
func TestArtistIdentityCollision(t *testing.T) {
	perf := "11111111-2222-4333-8444-555555555555"
	mbs := func(artist, album string) func(*catalog.MusicTrack) {
		return func(t *catalog.MusicTrack) {
			t.MusicBrainz = &catalog.MusicBrainzIDs{Artists: []string{artist}, AlbumArtists: []string{album}}
		}
	}
	tracks := []catalog.MusicTrack{
		// The tagger copied the performer's ID into the album artist ID.
		mt("VA/Mix/01.mp3", []string{"Performer"}, "Mix", func(t *catalog.MusicTrack) { t.AlbumArtist = "Various Artists"; mbs(perf, perf)(t) }),
		mt("P/Solo/01.mp3", []string{"Performer"}, "Solo", func(t *catalog.MusicTrack) { t.AlbumArtist = "Performer"; mbs(perf, perf)(t) }),
		// A duo credited with one member's ID.
		mt("D/Duo/01.mp3", []string{"Performer"}, "Duo", func(t *catalog.MusicTrack) { t.AlbumArtist = "Performer & Friend"; mbs(perf, perf)(t) }),
		// A spelling variant of the performer as a track artist.
		mt("P/Live/01.mp3", []string{"performer."}, "Live", mbs(perf, perf)),
		// MusicBrainz's Various Artists ID under another album artist name.
		mt("O/Odd/01.mp3", []string{"Other"}, "Odd", func(t *catalog.MusicTrack) { t.AlbumArtist = "VA"; mbs(perf, variousArtistsMBID)(t) }),
	}
	g := Group("demo", tracks)
	va := artistID(variousArtists, "")
	if g[0].AlbumArtist.idFor() != va || !g[0].Compilation || g[0].AlbumArtist.Name != variousArtists {
		t.Fatalf("named Various Artists: %+v", g[0].AlbumArtist)
	}
	if g[4].AlbumArtist.idFor() != va || !g[4].Compilation {
		t.Fatalf("Various Artists MBID: %+v", g[4].AlbumArtist)
	}
	if g[1].AlbumArtist.idFor() != artistID("", perf) || g[1].AlbumArtist.Name != "Performer" {
		t.Fatalf("performer: %+v", g[1].AlbumArtist)
	}
	if g[2].AlbumArtist.idFor() == artistID("", perf) || g[2].AlbumArtist.Name != "Performer & Friend" {
		t.Fatalf("duo took the performer's identity: %+v", g[2].AlbumArtist)
	}
	if g[3].Artists[0].idFor() != artistID("", perf) || g[3].Artists[0].Name != "Performer" {
		t.Fatalf("variant renamed the performer: %+v", g[3].Artists[0])
	}
	// Whatever the file order, every credit of the ID carries one name.
	for i := range tracks {
		rot := append(append([]catalog.MusicTrack{}, tracks[i:]...), tracks[:i]...)
		for _, x := range Group("demo", rot) {
			for _, c := range append([]Credit{x.AlbumArtist}, x.Artists...) {
				if c.MBID == perf && c.Name != "Performer" {
					t.Fatalf("rotation %d: %+v", i, c)
				}
			}
		}
	}
}

func (c Credit) idFor() string { return artistID(c.Name, c.MBID) }

func TestMatch(t *testing.T) {
	rec, rec2, rel, rel2 := "aaaaaaaa-0000-4000-8000-000000000001", "aaaaaaaa-0000-4000-8000-000000000002", "bbbbbbbb-0000-4000-8000-000000000001", "bbbbbbbb-0000-4000-8000-000000000002"
	d := func(n int) string { return fmt.Sprintf("%064d", n) }
	with := func(path string, digest string, rec, rel string) catalog.MusicTrack {
		t := catalog.MusicTrack{Path: path, Digest: digest}
		if rec != "" {
			t.MusicBrainz = &catalog.MusicBrainzIDs{Recording: rec, Release: rel}
		}
		return t
	}
	existing := []Existing{{ID: "T1", Recording: rec, Release: rel}, {ID: "T2"}, {ID: "T3", Recording: rec2}, {ID: "T4", Recording: rec2, Release: rel2}}
	files := []ExistingFile{{"a.mp3", d(1), "T1"}, {"b.mp3", d(2), "T2"}, {"c.mp3", d(3), "T3"}, {"d.mp3", d(4), "T4"}}
	cases := []struct {
		name string
		in   []catalog.MusicTrack
		want []string // "" = new
	}{
		{"unchanged", []catalog.MusicTrack{with("a.mp3", d(1), rec, rel)}, []string{"T1"}},
		{"renamed", []catalog.MusicTrack{with("moved/a.mp3", d(1), "", "")}, []string{"T1"}},
		{"re-encoded with recording+release", []catalog.MusicTrack{with("a.flac", d(9), rec, rel)}, []string{"T1"}},
		{"recording without release", []catalog.MusicTrack{with("x.flac", d(9), rec, "")}, []string{"T1"}},
		{"recording with other release", []catalog.MusicTrack{with("x.flac", d(9), rec, rel2)}, []string{""}},
		{"ambiguous recording", []catalog.MusicTrack{with("x.flac", d(9), rec2, "")}, []string{""}},
		{"recording picks release", []catalog.MusicTrack{with("x.flac", d(9), rec2, rel2)}, []string{"T4"}},
		{"retag in place", []catalog.MusicTrack{with("b.mp3", d(8), "", "")}, []string{"T2"}},
		{"path claimed by digest", []catalog.MusicTrack{with("b.mp3", d(1), "", ""), with("a.mp3", d(7), "", "")}, []string{"T1", ""}},
		{"new", []catalog.MusicTrack{with("z.mp3", d(9), "", "")}, []string{""}},
		{"copies merge", []catalog.MusicTrack{with("a.mp3", d(1), rec, rel), with("a.flac", d(9), rec, rel)}, []string{"T1", "T1"}},
		{"new copies merge", []catalog.MusicTrack{with("n1.mp3", d(11), "cccccccc-0000-4000-8000-000000000001", ""), with("n2.flac", d(12), "cccccccc-0000-4000-8000-000000000001", "")}, []string{"N1", "N1"}},
		{"duplicate digest", []catalog.MusicTrack{with("a.mp3", d(1), "", ""), with("a2.mp3", d(1), "", "")}, []string{"T1", "T1"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n := 0
			ids, fresh := Match(c.in, existing, files, func() string { n++; return fmt.Sprintf("N%d", n) })
			for i, w := range c.want {
				switch {
				case w == "" && !fresh[ids[i]]:
					t.Fatalf("%d: want new, got %s", i, ids[i])
				case w != "" && ids[i] != w:
					t.Fatalf("%d: want %s, got %s", i, w, ids[i])
				}
			}
		})
	}
}

func TestDefaultVersion(t *testing.T) {
	in := []catalog.MusicTrack{
		{Path: "b.mp3", BitrateKbps: 320},
		{Path: "a.mp3", BitrateKbps: 320},
		{Path: "c.flac", Lossless: true, BitDepth: 16, SampleRate: 44100},
		{Path: "d.flac", Lossless: true, BitDepth: 24, SampleRate: 44100},
		{Path: "e.flac", Lossless: true, BitDepth: 24, SampleRate: 96000},
	}
	for _, c := range []struct {
		idx  []int
		want int
	}{{[]int{0, 1}, 1}, {[]int{0, 2}, 2}, {[]int{2, 3}, 3}, {[]int{4, 3, 2, 1, 0}, 4}} {
		if got := DefaultVersion(in, c.idx); got != c.want {
			t.Errorf("%v: %d", c.idx, got)
		}
	}
}

// TestNoOtherMediaModules keeps music independent of the other media modules.
func TestNoOtherMediaModules(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		ast, e := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if e != nil {
			t.Fatal(e)
		}
		for _, i := range ast.Imports {
			for _, banned := range []string{"internal/audiobook", "internal/podcast", "internal/podfeed", "internal/server"} {
				if strings.Contains(i.Path.Value, banned) {
					t.Fatalf("%s imports %s", f, i.Path.Value)
				}
			}
		}
	}
}

// FuzzPlaylistOps applies random playlist mutations and checks the playlist
// always equals a model kept in memory.
func FuzzPlaylistOps(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9})
	f.Add([]byte{1, 1, 1, 2, 2, 3, 3, 0, 0})
	l := newLib(f)
	seed(l)
	if e := l.publish(); e != nil {
		f.Fatal(e)
	}
	var tracks []string
	for _, p := range sortedKeys(l.files) {
		tracks = append(tracks, l.trackID(p))
	}
	f.Fuzz(func(t *testing.T, ops []byte) {
		// The request limiter belongs to a handler: a fresh one per input.
		l.t, l.h = t, l.f.Handler()
		w := l.do(l.alice, "POST", "/v1/me/playlists", `{"name":"fuzz"}`, nil)
		if w.Code != 201 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		var pl Playlist
		_ = json.Unmarshal(w.Body.Bytes(), &pl)
		path := "/v1/me/playlists/" + pl.ID
		defer func() {
			if w := l.do(l.alice, "DELETE", path, "", map[string]string{"If-Match": httprange.ETag(pl.Revision)}); w.Code != 204 {
				t.Fatalf("delete %d", w.Code)
			}
		}()
		var model []string // track IDs in order
		for i := 0; i+1 < len(ops) && i < 40; i += 2 {
			op, arg := ops[i]%4, int(ops[i+1])
			es := *pl.Entries
			var body, url, method string
			next := append([]string{}, model...)
			switch op {
			case 0:
				tr := tracks[arg%len(tracks)]
				idx := arg % (len(model) + 1)
				body, url, method = fmt.Sprintf(`{"track_ids":["%s"],"index":%d}`, tr, idx), path+"/items", "POST"
				next = append(next[:idx], append([]string{tr}, next[idx:]...)...)
			case 1:
				if len(es) == 0 {
					continue
				}
				k := arg % len(es)
				body, url, method = fmt.Sprintf(`{"entry_ids":["%s"]}`, es[k].ID), path+"/items/remove", "POST"
				next = append(next[:k], next[k+1:]...)
			case 2:
				// Reverse.
				ids := make([]string, len(es))
				for j := range es {
					ids[len(es)-1-j] = es[j].ID
					next[len(es)-1-j] = model[j]
				}
				b, _ := json.Marshal(map[string][]string{"entry_ids": ids})
				body, url, method = string(b), path+"/items/order", "PUT"
			case 3:
				body, url, method = fmt.Sprintf(`{"name":"n%d","description":"d"}`, arg), path, "PUT"
			}
			w := l.do(l.alice, method, url, body, map[string]string{"If-Match": httprange.ETag(pl.Revision)})
			if w.Code != 200 {
				t.Fatalf("op %d: %d %s", op, w.Code, w.Body)
			}
			_ = json.Unmarshal(w.Body.Bytes(), &pl)
			model = next
			got := []string{}
			for _, e := range *pl.Entries {
				got = append(got, e.TrackID)
			}
			if strings.Join(got, ",") != strings.Join(model, ",") || pl.ItemCount != len(model) {
				t.Fatalf("after op %d: %v want %v", op, got, model)
			}
		}
	})
}

// TestImportWhileServing runs imports concurrently with reads and writes
// (run with -race).
func TestImportWhileServing(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	id := l.trackID("Band/First Album/01 Opening.mp3")
	var wg sync.WaitGroup
	errs := make(chan string, 100)
	report := func(s string) {
		select {
		case errs <- s:
		default: // enough reported; never block the workers
		}
	}
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Each round across the four workers issues 28 reads and two writes.
			// Keep the workload below the 600 requests per device per minute limit
			// even when publishing the eight imports takes longer than usual.
			for range 16 {
				for _, p := range []string{"/v1/albums", "/v1/artists", "/v1/music/tracks?sort=random&seed=3", "/v1/music/tracks/" + id, "/v1/search?scope=music&q=band", "/v1/sync"} {
					if c := l.do(l.alice, "GET", p, "", nil).Code; c != 200 {
						report(fmt.Sprintf("%s %d", p, c))
					}
				}
				if w == 0 {
					l.do(l.alice, "PUT", "/v1/me/favourites/music_track/"+id, "", nil)
					l.do(l.alice, "POST", "/v1/me/playlists", `{"name":"r","track_ids":["`+id+`"]}`, nil)
				}
				if c := l.do(l.alice, "GET", "/v1/music/tracks/"+id+"/audio", "", map[string]string{"Range": "bytes=0-1"}).Code; c != 206 {
					report(fmt.Sprintf("audio %d", c))
				}
			}
		}()
	}
	for i := range 8 {
		tr := l.files["Solo/Quiet/02 Whisper.opus"]
		tr.Title = fmt.Sprintf("Whisper %d", i)
		l.add(tr.Path, fmt.Sprintf("whisper-%d", i), tr)
		if e := l.publish(); e != nil {
			t.Error(e)
		}
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

// TestMixedLibrary serves music from an additional root of an audiobook
// library: the primary manifest stays the audiobook one.
func TestMixedLibrary(t *testing.T) {
	l := newLib(t)
	l.f.App.C.LibraryKinds = nil
	extra := filepath.Join(filepath.Dir(l.root), "music")
	if e := os.Mkdir(extra, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(extra, ".mediavault-library"), []byte("demo"), 0600); e != nil {
		t.Fatal(e)
	}
	l.f.App.C.LibraryRoots = map[string]map[string]string{"demo": {audiocore.KindMusic: extra}}
	l.root = extra
	seed(l)
	l.gen++
	m := catalog.Manifest{Version: 1, LibraryID: "demo", MediaKind: audiocore.KindMusic, Generation: l.gen, Complete: true}
	for _, p := range sortedKeys(l.files) {
		m.Tracks = append(m.Tracks, l.files[p])
	}
	b, _ := json.Marshal(m)
	if e := os.WriteFile(filepath.Join(l.f.Config.ExchangeDir, catalog.ManifestFile("demo", audiocore.KindMusic, false)), b, 0600); e != nil {
		t.Fatal(e)
	}
	// This test registers no audiobook importer; music still imports.
	if e := l.f.App.Import(context.Background(), "demo"); e == nil || !strings.Contains(e.Error(), "no importer") || strings.Count(e.Error(), "\n") != 0 {
		t.Fatal(e)
	}
	var albums struct {
		Albums []Album `json:"albums"`
	}
	l.get(l.alice, "/v1/albums", 200, &albums)
	if len(albums.Albums) != 3 {
		t.Fatalf("albums %d", len(albums.Albums))
	}
	id := l.trackID("Solo/Quiet/01 Hush.wav")
	if w := l.do(l.alice, "GET", "/v1/music/tracks/"+id+"/audio", "", nil); w.Code != 200 || w.Body.String() != "hush-hush" {
		t.Fatalf("audio %d %s", w.Code, w.Body)
	}
	var kind string
	if e := l.f.App.Read().QueryRow("SELECT count(*) FROM audio_scans").Scan(&kind); e != nil || kind != "0" {
		t.Fatalf("music wrote the primary scan row: %v %s", e, kind)
	}
}
