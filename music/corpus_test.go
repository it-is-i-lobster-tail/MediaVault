package music

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

// TestCorpus scans the fixture corpus's music-main root with the real
// scanner and local ffprobe/ffmpeg, imports it and checks it through the
// API. MEDIAVAULT_TEST_CORPUS names a libraries directory (default: the real corpus
// from `make fixtures`); the test skips when it is absent. `make test-corpus`
// runs it on Linux; FIXTURE_SET=synthetic uses the generated set.
func TestCorpus(t *testing.T) {
	dir := os.Getenv("MEDIAVAULT_TEST_CORPUS")
	if dir == "" {
		dir = "../shared/audiofixtures/cache/real/libraries"
	}
	root, e := filepath.Abs(filepath.Join(dir, "music-main"))
	if e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(filepath.Join(root, ".mediavault-library")); e != nil {
		t.Skipf("no corpus at %s (run make fixtures)", root)
	}
	ffprobe, e1 := exec.LookPath("ffprobe")
	ffmpeg, e2 := exec.LookPath("ffmpeg")
	if e1 != nil || e2 != nil {
		t.Skip("ffprobe and ffmpeg required")
	}
	f := audiocoretest.New(t, modules)
	const id = "music-main"
	f.App.C.Libraries[id] = root
	f.App.C.LibraryKinds = map[string]string{id: audiocore.KindMusic}
	f.App.C.FFmpeg = ffmpeg
	if e := f.App.Write(context.Background(), func(tx *sql.Tx) error {
		_, e := tx.Exec("INSERT INTO audio_libraries(id) VALUES(?)", id)
		return e
	}); e != nil {
		t.Fatal(e)
	}
	m, e := catalog.Scan(context.Background(), catalog.ScanOptions{LibraryID: id, Root: root, Exchange: f.Config.ExchangeDir, FFprobe: ffprobe, FFmpeg: ffmpeg, Kind: audiocore.KindMusic, Primary: true})
	if e != nil {
		t.Fatal(e)
	}
	for _, fe := range m.Errors {
		t.Errorf("scanner rejected %s: %s", fe.Path, fe.Code)
	}
	if e := f.App.Import(context.Background(), id); e != nil {
		t.Fatal(e)
	}
	h := f.Handler()
	listener, _ := f.Enroll(t, h, "corpus-phone", "listener")
	if w := f.Req(h, "PUT", "/v1/admin/accounts/listener/grants", `{"libraries":["`+id+`"]}`, nil); w.Code != 200 {
		t.Fatalf("grant %d", w.Code)
	}
	// all follows next_cursor and appends every page's list under key.
	all := func(route, key string, v any) {
		t.Helper()
		var items []json.RawMessage
		for cursor := ""; ; {
			target := route + "?limit=100"
			if cursor != "" {
				target += "&cursor=" + cursor
			}
			w := audiocoretest.Serve(h, audiocoretest.Request(listener, "GET", target, "", nil))
			var page map[string]json.RawMessage
			var got []json.RawMessage
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || json.Unmarshal(page[key], &got) != nil {
				t.Fatalf("%s: %d %s", target, w.Code, w.Body)
			}
			items = append(items, got...)
			if json.Unmarshal(page["next_cursor"], &cursor) != nil || cursor == "" {
				break
			}
		}
		b, _ := json.Marshal(items)
		if e := json.Unmarshal(b, v); e != nil {
			t.Fatal(e)
		}
	}
	var artists []Artist
	var albumList []Album
	var trackList []Track
	var genres []Genre
	all("/v1/artists", "artists", &artists)
	all("/v1/albums", "albums", &albumList)
	all("/v1/music/tracks", "tracks", &trackList)
	all("/v1/genres", "genres", &genres)
	albums := struct{ Albums []Album }{albumList}
	tracks := struct{ Tracks []Track }{trackList}
	t.Logf("corpus %s: %d files scanned, %d rejected; %d artists, %d albums, %d tracks, %d genres, %d artwork", root, len(m.Tracks)+len(m.Errors), len(m.Errors), len(artists), len(albums.Albums), len(tracks.Tracks), len(genres), len(m.Artwork))
	if len(tracks.Tracks) != len(m.Tracks) || len(albums.Albums) == 0 {
		t.Fatalf("imported %d of %d tracks into %d albums", len(tracks.Tracks), len(m.Tracks), len(albums.Albums))
	}
	byID := map[string]Album{}
	for _, a := range albums.Albums {
		byID[a.ID] = a
		t.Logf("  album %-60q by %-28q %2d tracks artwork=%v", a.Title, a.AlbumArtist.Name, a.TrackCount, a.Artwork != nil)
	}
	// Every track has a title and an album artist, plays and carries its
	// folder's artwork when the folder has a cover.
	discs := map[string]map[string]bool{} // compilation folder -> album ids
	for _, tr := range tracks.Tracks {
		if tr.Title == "" || tr.AlbumArtist.Name == "" || tr.DurationMS <= 0 {
			t.Errorf("incomplete track %s: %+v", tr.ID, tr)
		}
		w := audiocoretest.Serve(h, audiocoretest.Request(listener, "GET", "/v1/music/tracks/"+tr.ID+"/audio", "", map[string]string{"Range": "bytes=0-1023"}))
		if w.Code != 206 {
			t.Errorf("audio %s: %d", tr.ID, w.Code)
		}
		p := trackPath(t, f, tr.ID)
		if d := path.Dir(p); strings.HasPrefix(path.Base(d), "Disc ") {
			k := path.Dir(d)
			if discs[k] == nil {
				discs[k] = map[string]bool{}
			}
			discs[k][tr.Album.ID] = true
		}
		if _, e := os.Stat(filepath.Join(root, path.Dir(p), "cover.jpg")); e == nil && tr.Artwork == nil {
			t.Errorf("%s: folder cover not used", p)
		}
	}
	for folder, ids := range discs {
		if len(ids) != 1 {
			t.Errorf("multi-disc folder %s split into %d albums", folder, len(ids))
		}
		for a := range ids {
			if byID[a].DiscCount < 2 {
				t.Errorf("multi-disc album %q has %d discs", byID[a].Title, byID[a].DiscCount)
			}
		}
	}
	// Folder fallback names untagged rips; no "Unknown" placeholders when
	// folders say better.
	names := []string{}
	for _, a := range artists {
		names = append(names, a.Name)
	}
	sort.Strings(names)
	t.Logf("  artists: %s", strings.Join(names, "; "))
	for _, n := range names {
		if strings.EqualFold(n, "unknown artist") {
			t.Errorf("placeholder artist present: %v", names)
		}
	}
	// Artwork is served at every size for every hash in use.
	seen := map[string]bool{}
	for _, tr := range tracks.Tracks {
		if tr.Artwork == nil || seen[*tr.Artwork] {
			continue
		}
		seen[*tr.Artwork] = true
		for _, s := range audiocore.ArtworkSizes {
			w := audiocoretest.Serve(h, audiocoretest.Request(listener, "GET", "/v1/artwork/"+*tr.Artwork+"?size="+itoa(s), "", nil))
			if w.Code != 200 {
				t.Errorf("artwork %s@%d: %d", *tr.Artwork, s, w.Code)
			}
		}
	}
}

func trackPath(t *testing.T, f *audiocoretest.Fixture, id string) string {
	t.Helper()
	var p string
	if e := f.App.Read().QueryRow("SELECT path FROM music_tracks WHERE id=?", id).Scan(&p); e != nil {
		t.Fatal(e)
	}
	return p
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }
