package music

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

// searchHit is one result as the client reads it.
type searchHit struct {
	Kind  string
	ID    string
	Title string
	Score float64
}

func (l *lib) search(who *audiocoretest.Caller, q string, extra ...string) []searchHit {
	l.t.Helper()
	var res struct {
		Results []map[string]json.RawMessage `json:"results"`
	}
	l.get(who, "/v1/search?scope=music&q="+url.QueryEscape(q)+strings.Join(extra, ""), 200, &res)
	out := []searchHit{}
	for _, r := range res.Results {
		var h searchHit
		_ = json.Unmarshal(r["kind"], &h.Kind)
		_ = json.Unmarshal(r["score"], &h.Score)
		member := map[string]string{"music_track": "track"}[h.Kind]
		if member == "" {
			member = h.Kind
		}
		var obj struct {
			ID    string `json:"id"`
			Title string `json:"title"`
			Name  string `json:"name"`
		}
		_ = json.Unmarshal(r[member], &obj)
		h.ID, h.Title = obj.ID, obj.Title+obj.Name
		if !(h.Score > 0 && h.Score <= 1) {
			l.t.Fatalf("%q: score %v out of (0, 1]", q, h.Score)
		}
		out = append(out, h)
	}
	return out
}

func titles(hs []searchHit) []string {
	var out []string
	for _, h := range hs {
		out = append(out, h.Kind+":"+h.Title)
	}
	return out
}

// addLibrary makes another music library, id, and reopens the App so
// it is configured; the search index is rebuilt from the database.
func (l *lib) addLibrary(id string) *lib {
	l.t.Helper()
	root := filepath.Join(filepath.Dir(l.root), id)
	if e := os.Mkdir(root, 0700); e != nil {
		l.t.Fatal(e)
	}
	if e := os.WriteFile(root+"/.mediavault-library", []byte(id), 0600); e != nil {
		l.t.Fatal(e)
	}
	l.f.Config.Libraries[id] = root
	l.f.Config.LibraryKinds = map[string]string{"demo": audiocore.KindMusic, id: audiocore.KindMusic}
	l.restart()
	return &lib{t: l.t, f: l.f, h: l.h, root: root, id: id, files: map[string]catalog.MusicTrack{}, alice: l.alice, bob: l.bob}
}

// restart closes the App and opens a fresh one on the same database.
func (l *lib) restart() {
	l.t.Helper()
	l.f.App.Close()
	l.f.App = l.f.Open(l.t)
	l.f.App.C.LibraryKinds = l.f.Config.LibraryKinds
	if l.f.App.C.LibraryKinds == nil {
		l.f.App.C.LibraryKinds = map[string]string{"demo": audiocore.KindMusic}
	}
	l.h = l.f.Handler()
	l.catchUp()
}

func TestSearchIndex(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.add("Echo/Echo/01 Echo.mp3", "echo", catalog.MusicTrack{Title: "Echo", Artists: []string{"Echo"}, Album: "Echo", Number: 1, Genres: []string{"Ambient"}})
	l.mustPublish()

	// Equal scores: the artist, then the album, then the track.
	if got := titles(l.search(l.alice, "echo")); !slices.Equal(got, []string{"artist:Echo", "album:Echo", "music_track:Echo"}) {
		t.Fatalf("echo: %v", got)
	}
	hs := l.search(l.alice, "echo")
	if hs[0].Score != hs[1].Score || hs[1].Score != hs[2].Score || hs[0].Score != 1 {
		t.Fatalf("echo scores: %+v", hs)
	}
	// A name beats the extra text: the album Quiet, then its tracks, whose
	// extra text names it.
	if got := titles(l.search(l.alice, "quiet")); len(got) != 3 || got[0] != "album:Quiet" {
		t.Fatalf("quiet: %v", got)
	}
	// Prefix and typo.
	if got := titles(l.search(l.alice, "whis")); !slices.Equal(got, []string{"music_track:Whisper"}) {
		t.Fatalf("prefix: %v", got)
	}
	typo := l.search(l.alice, "whsiper")
	if len(typo) != 1 || typo[0].Title != "Whisper" || typo[0].Score >= 1 {
		t.Fatalf("typo: %+v", typo)
	}
	if got := titles(l.search(l.alice, "ambi")); !slices.Equal(got, []string{"genre:Ambient"}) {
		t.Fatalf("genre: %v", got)
	}
	if got := titles(l.search(l.alice, "echo", "&kinds=album,genre")); !slices.Equal(got, []string{"album:Echo"}) {
		t.Fatalf("kinds: %v", got)
	}
	if got := l.search(l.alice, "echo", "&limit=1"); len(got) != 1 || got[0].Kind != "artist" {
		t.Fatalf("limit: %+v", got)
	}

	// Playlists stay a database lookup, scored like the index: an exact
	// word of a two-word name is 0.95, behind the album named Quiet.
	if w := l.do(l.alice, "POST", "/v1/me/playlists", `{"name":"Quiet Evening"}`, nil); w.Code != 201 {
		t.Fatalf("playlist %d %s", w.Code, w.Body)
	}
	if hs := l.search(l.alice, "quiet"); len(hs) != 4 || hs[0].Title != "Quiet" || hs[1].Kind != "playlist" || hs[1].Score != 0.95 {
		t.Fatalf("playlist: %+v", hs)
	}
	if hs := l.search(l.bob, "quiet", "&kinds=playlist"); len(hs) != 0 {
		t.Fatalf("bob sees alice's playlist: %+v", hs)
	}

	// A rename, a new track and a removal reach the index without a
	// restart.
	tr := l.files["Solo/Quiet/02 Whisper.opus"]
	tr.Title = "Murmur"
	l.add(tr.Path, "whisper-2", tr)
	l.add("Solo/Quiet/03 Sigh.opus", "sigh", catalog.MusicTrack{Title: "Sigh", Artists: []string{"Solo"}, Album: "Quiet", Number: 3, Codec: "opus", Container: "ogg"})
	l.remove("Solo/Quiet/01 Hush.wav")
	l.mustPublish()
	if hs := l.search(l.alice, "whisper"); len(hs) != 0 {
		t.Fatalf("old title still found: %+v", hs)
	}
	for q, want := range map[string]string{"murmur": "music_track:Murmur", "sigh": "music_track:Sigh"} {
		if got := titles(l.search(l.alice, q)); !slices.Equal(got, []string{want}) {
			t.Fatalf("%s: %v", q, got)
		}
	}
	if hs := l.search(l.alice, "hush"); len(hs) != 0 {
		t.Fatalf("removed track still found: %+v", hs)
	}
	// An artist whose last track goes leaves the index; its album too.
	l.remove("Echo/Echo/01 Echo.mp3")
	l.mustPublish()
	if hs := l.search(l.alice, "echo"); len(hs) != 0 {
		t.Fatalf("echo after its removal: %+v", hs)
	}

	// A restart rebuilds the same results from the database.
	queries := []string{"band", "quiet", "murm", "sigh", "rock", "frist album", "mix"}
	before := map[string][]searchHit{}
	for _, q := range queries {
		before[q] = l.search(l.alice, q)
	}
	l.restart()
	for _, q := range queries {
		if got := l.search(l.alice, q); !slices.Equal(got, before[q]) {
			t.Errorf("%s after a restart: %+v, before %+v", q, got, before[q])
		}
	}
	if len(before["frist album"]) == 0 || len(before["band"]) < 3 {
		t.Fatalf("before the restart: %+v", before)
	}

	// Grants: the index answers only granted libraries, and an artist only
	// for a library that has music of theirs.
	if hs := l.search(l.bob, "band"); len(hs) != 0 {
		t.Fatalf("bob without grants: %+v", hs)
	}
	other := l.addLibrary("other")
	other.add("Lonely/Alone/01 Single.mp3", "single", catalog.MusicTrack{Title: "Single", Artists: []string{"Lonely"}, Album: "Alone", Number: 1, Genres: []string{"Rock"}})
	other.add("Band/Live/01 Encore.mp3", "encore", catalog.MusicTrack{Title: "Encore", Artists: []string{"Band"}, Album: "Live", Number: 1})
	other.mustPublish()
	l.h = other.h
	if hs := l.search(l.alice, "lonely"); len(hs) != 0 {
		t.Fatalf("alice sees an artist of a library she was not granted: %+v", hs)
	}
	l.grant("bob", "other")
	if got := titles(l.search(l.bob, "lonely")); !slices.Equal(got, []string{"artist:Lonely", "album:Alone", "music_track:Single"}) {
		t.Fatalf("bob lonely: %v", got)
	}
	if got := titles(l.search(l.bob, "band")); !slices.Equal(got, []string{"artist:Band", "album:Live", "music_track:Encore"}) {
		t.Fatalf("bob band: %v (the first library's albums and tracks are hidden)", got)
	}
	// Granted both, the artist found in both libraries is one hit.
	l.grant("alice", "demo", "other")
	n := 0
	for _, h := range l.search(l.alice, "band") {
		if h.Kind == "artist" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("band artist listed %d times", n)
	}
	l.grant("bob")
	if hs := l.search(l.bob, "lonely"); len(hs) != 0 {
		t.Fatalf("bob after the grant was revoked: %+v", hs)
	}
}

// One change row per document an import changes, none for what it leaves
// alone.
func TestSearchChangesPerImport(t *testing.T) {
	l := newLib(t)
	seed(l)
	l.mustPublish()
	count := func() map[string]int {
		rows, e := l.f.App.Read().Query("SELECT kind,ref_id FROM search_changes WHERE index_name='music'")
		if e != nil {
			t.Fatal(e)
		}
		defer rows.Close()
		out := map[string]int{}
		for rows.Next() {
			var kind, id string
			if e = rows.Scan(&kind, &id); e != nil {
				t.Fatal(e)
			}
			out[kind+"/"+id]++
		}
		return out
	}
	first := count()
	// 7 tracks, 3 albums, artists Band, Guest, Alpha, Beta, Solo and
	// Various Artists, genres Rock and Pop: each once.
	kinds := map[string]int{}
	for k, n := range first {
		if n != 1 {
			t.Errorf("%s recorded %d times", k, n)
		}
		kinds[strings.SplitN(k, "/", 2)[0]]++
	}
	if fmt.Sprint(kinds) != "map[album:3 artist:6 genre:2 music_track:7]" {
		t.Fatalf("first import recorded %v", kinds)
	}
	// A retitled track is one change; nothing else moves.
	tr := l.files["Solo/Quiet/02 Whisper.opus"]
	tr.Title = "Murmur"
	l.add(tr.Path, "whisper-2", tr)
	l.mustPublish()
	after := count()
	var added []string
	for k, n := range after {
		if n != first[k] {
			added = append(added, k)
		}
	}
	if len(added) != 1 || added[0] != "music_track/"+l.trackID(tr.Path) {
		t.Fatalf("retitle recorded %v", added)
	}
}

func TestPlaylistScore(t *testing.T) {
	for _, c := range []struct {
		q, name string
		want    float64
	}{
		{"mix", "Mix", 1},
		{"mix", "Morning Mix", 0.95},
		{"mor", "Morning Mix", 0.8 * 0.95},
		{"orn", "Morning Mix", 0.5 * 0.95},
		{"morning mix", "Morning Mix", 0.95},
	} {
		if got := playlistScore(c.q, c.name); got < c.want-1e-9 || got > c.want+1e-9 {
			t.Errorf("playlistScore(%q, %q) = %v, want %v", c.q, c.name, got, c.want)
		}
	}
}
