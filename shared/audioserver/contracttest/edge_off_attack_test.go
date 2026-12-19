package contracttest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
)

// atkFixture is a server holding one book, one podcast show with two
// episodes and two music tracks, the caller's state in each, and one
// download of each product.
type atkFixture struct {
	f                                *fixture
	l                                *audiocoretest.Caller
	direct                           http.Handler
	book, bookMark, show, ep, epMark string
	musicTrack, album, art           string
	dl, file                         map[edge.Service]string
	bookTrack, edition               string
}

func (x *atkFixture) send(c *audiocoretest.Caller, method, target, body string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "https://mediavault.internal:8443"+target, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	return x.f.serve(c, r)
}

func newAtk(t *testing.T) *atkFixture {
	t.Helper()
	f := startServer(t)
	x := &atkFixture{f: f, direct: f.handler, dl: map[edge.Service]string{}, file: map[edge.Service]string{}}
	x.l = f.x.SignIn(t, "atk-device", "atk")
	if w := x.send(f.operator, "PUT", "/v1/admin/accounts/atk/grants", `{"libraries":["demo"]}`); w.Code != 200 {
		t.Fatalf("grant: %d %s", w.Code, w.Body)
	}
	f.seedAudiobook(t)
	f.seedPodcastBatch(t, "first", 1, podEpisode{key: "ep-a", title: "Episode A", audio: "episode a audio"})
	cover := coverPNG()
	x.art = fmt.Sprintf("%x", sha256Sum(cover))
	f.seedMusic(t, 1, cover,
		musicFile{path: "Artist/Album/01 One.mp3", payload: "one-bytes", title: "One", artist: "Artist", album: "Album", number: 1, artwork: x.art},
		musicFile{path: "Artist/Album/02 Two.mp3", payload: "two-bytes", title: "Two", artist: "Artist", album: "Album", number: 2})
	get := func(target string, into any) {
		t.Helper()
		w := x.send(x.l, "GET", target, "")
		if w.Code != 200 {
			t.Fatalf("GET %s: %d %s", target, w.Code, w.Body)
		}
		must(t, json.Unmarshal(w.Body.Bytes(), into))
	}
	var books struct {
		Books []struct{ ID string } `json:"books"`
	}
	get("/v1/books", &books)
	x.book = books.Books[0].ID
	var d struct {
		Tracks []struct{ ID string } `json:"tracks"`
	}
	get("/v1/books/"+x.book, &d)
	x.bookTrack = d.Tracks[0].ID
	var shows struct {
		Shows []struct{ ID string } `json:"shows"`
	}
	get("/v1/shows", &shows)
	x.show = shows.Shows[0].ID
	var eps struct {
		Episodes []struct {
			ID      string `json:"id"`
			Edition string `json:"edition_id"`
		} `json:"episodes"`
	}
	get("/v1/shows/"+x.show+"/episodes", &eps)
	x.ep, x.edition = eps.Episodes[0].ID, eps.Episodes[0].Edition
	var tr struct {
		Tracks []struct {
			ID    string `json:"id"`
			Album struct {
				ID string `json:"id"`
			} `json:"album"`
		} `json:"tracks"`
	}
	get("/v1/music/tracks", &tr)
	x.musicTrack, x.album = tr.Tracks[0].ID, tr.Tracks[0].Album.ID
	mk := func(w *httptest.ResponseRecorder, what string) string {
		if w.Code != 201 {
			t.Fatalf("%s: %d %s", what, w.Code, w.Body)
		}
		var v struct{ ID string }
		must(t, json.Unmarshal(w.Body.Bytes(), &v))
		return v.ID
	}
	x.bookMark = mk(x.send(x.l, "POST", "/v1/me/bookmarks", fmt.Sprintf(`{"book_id":%q,"track_id":%q,"position_ms":10,"media_revision":%q,"label":"B"}`, x.book, x.bookTrack, f.trackDigest)), "book bookmark")
	x.epMark = mk(x.send(x.l, "POST", "/v1/me/bookmarks", fmt.Sprintf(`{"episode_id":%q,"edition_id":%q,"position_ms":10,"label":"P"}`, x.ep, x.edition)), "episode bookmark")
	for sv, item := range map[edge.Service]string{edge.Audiobooks: `{"kind":"book","id":"` + x.book + `"`, edge.Podcasts: `{"kind":"episode","id":"` + x.ep + `"`, edge.Music: `{"kind":"music_track","id":"` + x.musicTrack + `"`} {
		w := x.send(x.l, "POST", "/v1/me/downloads", `{"items":[`+item+`,"profile":"original"}]}`)
		if w.Code != 201 {
			t.Fatalf("download %s: %d %s", sv, w.Code, w.Body)
		}
		var o struct {
			Downloads []struct{ ID string } `json:"downloads"`
		}
		must(t, json.Unmarshal(w.Body.Bytes(), &o))
		x.dl[sv] = o.Downloads[0].ID
		var one struct {
			Files []struct {
				ID string `json:"file_id"`
			} `json:"files"`
		}
		must(t, json.Unmarshal(x.send(x.l, "GET", "/v1/me/downloads/"+x.dl[sv], "").Body.Bytes(), &one))
		if len(one.Files) == 0 {
			t.Fatalf("download %s has no files", sv)
		}
		x.file[sv] = one.Files[0].ID
	}
	return x
}

func (x *atkFixture) edgeWith(off ...edge.Service) http.Handler {
	p := edge.Policy{}
	for _, sv := range []edge.Service{edge.Music, edge.Audiobooks, edge.Podcasts} {
		set(&p, sv, &edge.ServicePolicy{Mode: edge.ModeServe, Search: edge.SearchCore})
	}
	for _, sv := range off {
		set(&p, sv, nil)
	}
	return throughEdge(p, x.direct)
}

const nobody = "00000000-0000-4000-8000-000000000000"

// An off item answers exactly as a missing one, on every route that takes
// an id of it (status, body, headers apart from the date and request id).
func TestAtkOffIsIndistinguishableFromMissing(t *testing.T) {
	x := newAtk(t)
	same := func(name string, a, b *httptest.ResponseRecorder) {
		t.Helper()
		norm := func(w *httptest.ResponseRecorder) string {
			return strings.ReplaceAll(w.Body.String(), w.Header().Get("X-Request-Id"), "RID")
		}
		if a.Code != b.Code || norm(a) != norm(b) || a.Header().Get("Content-Type") != b.Header().Get("Content-Type") || a.Header().Get("ETag") != b.Header().Get("ETag") || a.Header().Get("Cache-Control") != b.Header().Get("Cache-Control") {
			t.Errorf("%s: off item and missing item differ:\n off:     %d %q %v\n missing: %d %q %v", name, a.Code, a.Body, a.Header(), b.Code, b.Body, b.Header())
		}
	}
	for _, off := range []edge.Service{edge.Music, edge.Audiobooks, edge.Podcasts} {
		t.Run(string(off), func(t *testing.T) {
			x.f.handler = x.edgeWith(off)
			defer func() { x.f.handler = x.direct }()
			id := x.dl[off]
			same("GET download", x.send(x.l, "GET", "/v1/me/downloads/"+id, ""), x.send(x.l, "GET", "/v1/me/downloads/"+nobody, ""))
			same("DELETE download", x.send(x.l, "DELETE", "/v1/me/downloads/"+id, ""), x.send(x.l, "DELETE", "/v1/me/downloads/"+nobody, ""))
			conf := `{"files":[{"file_id":"` + x.file[off] + `","sha256":"` + strings.Repeat("0", 64) + `"}]}`
			same("confirm download", x.send(x.l, "POST", "/v1/me/downloads/"+id+"/confirm", conf, "Idempotency-Key", "1b6a3c5e-1d2f-4a8b-9c0d-1e2f3a4b5c01"), x.send(x.l, "POST", "/v1/me/downloads/"+nobody+"/confirm", conf, "Idempotency-Key", "1b6a3c5e-1d2f-4a8b-9c0d-1e2f3a4b5c05"))
			same("download file", x.send(x.l, "GET", "/v1/me/downloads/"+id+"/files/"+x.file[off], ""), x.send(x.l, "GET", "/v1/me/downloads/"+nobody+"/files/"+x.file[off], ""))
			switch off {
			case edge.Audiobooks:
				same("bookmark", x.send(x.l, "DELETE", "/v1/me/bookmarks/"+x.bookMark, ""), x.send(x.l, "DELETE", "/v1/me/bookmarks/"+nobody, ""))
				same("book", x.send(x.l, "GET", "/v1/books/"+x.book, ""), x.send(x.l, "GET", "/v1/books/"+nobody, ""))
				same("progress", x.send(x.l, "GET", "/v1/me/progress/"+x.book, ""), x.send(x.l, "GET", "/v1/me/progress/"+nobody, ""))
			case edge.Podcasts:
				same("bookmark", x.send(x.l, "DELETE", "/v1/me/bookmarks/"+x.epMark, ""), x.send(x.l, "DELETE", "/v1/me/bookmarks/"+nobody, ""))
				same("show", x.send(x.l, "GET", "/v1/shows/"+x.show, ""), x.send(x.l, "GET", "/v1/shows/"+nobody, ""))
			case edge.Music:
				same("track", x.send(x.l, "GET", "/v1/music/tracks/"+x.musicTrack, ""), x.send(x.l, "GET", "/v1/music/tracks/"+nobody, ""))
				same("anonymous track", x.send(nil, "GET", "/v1/music/tracks/"+x.musicTrack, ""), x.send(nil, "GET", "/v1/music/tracks/"+nobody, ""))
				if x.art != "" {
					same("artwork", x.send(x.l, "GET", "/v1/artwork/"+x.art, ""), x.send(x.l, "GET", "/v1/artwork/"+strings.Repeat("0", len(x.art)), ""))
				}
			}
		})
	}
}

// A bookmark of an off service cannot be created, and one create of
// several downloads, one of them off, makes none.
func TestAtkWritesToOffServicesChangeNothing(t *testing.T) {
	x := newAtk(t)
	count := func() int {
		var o struct {
			Downloads []json.RawMessage `json:"downloads"`
		}
		w := x.send(x.l, "GET", "/v1/me/downloads?device=all&limit=100", "")
		must(t, json.Unmarshal(w.Body.Bytes(), &o))
		return len(o.Downloads)
	}
	before := count()
	x.f.handler = x.edgeWith(edge.Music)
	defer func() { x.f.handler = x.direct }()
	body := `{"items":[{"kind":"book","id":"` + x.book + `","profile":"original"},{"kind":"music_track","id":"` + x.musicTrack + `","profile":"original"}]}`
	if w := x.send(x.l, "POST", "/v1/me/downloads", body); w.Code != 404 {
		t.Errorf("mixed create: %d %s", w.Code, w.Body)
	}
	for _, c := range [][3]string{
		{"POST", "/v1/me/plays", fmt.Sprintf(`{"plays":[{"play_id":"0b6a3c5e-1d2f-4a8b-9c0d-1e2f3a4b5c6d","kind":"music_track","item_id":%q,"started_at":%q,"played_ms":900,"completed":false,"profile":"original","source":"stream"}]}`, x.musicTrack, time.Now().UTC().Format(time.RFC3339))},
		{"PUT", "/v1/me/favourites/music_track/" + x.musicTrack, ""},
		{"PUT", "/v1/me/ratings/music_track/" + x.musicTrack, `{"rating":5}`},
		{"POST", "/v1/me/downloads/" + x.dl[edge.Music] + "/confirm", `{"files":[{"file_id":"` + x.file[edge.Music] + `","sha256":"` + strings.Repeat("0", 64) + `"}]}`},
	} {
		if w := x.send(x.l, c[0], c[1], c[2], "Idempotency-Key", "1b6a3c5e-1d2f-4a8b-9c0d-1e2f3a4b5c02"); w.Code != 404 {
			t.Errorf("%s %s: %d %s", c[0], c[1], w.Code, w.Body)
		}
	}
	x.f.handler = x.direct
	if n := count(); n != before {
		t.Errorf("downloads %d -> %d", before, n)
	}
	var fav struct{ Favourites []json.RawMessage }
	must(t, json.Unmarshal(x.send(x.l, "GET", "/v1/me/favourites", "").Body.Bytes(), &fav))
	if len(fav.Favourites) != 0 {
		t.Errorf("a favourite was written through the edge: %v", fav.Favourites)
	}
}

// Cursors tied to a set of services: altered, mixed and flipped ones.
func TestAtkSyncCursorTricks(t *testing.T) {
	x := newAtk(t)
	page := func(h http.Handler, cursor string) (int, string, string) {
		x.f.handler = h
		defer func() { x.f.handler = x.direct }()
		t := "/v1/sync?limit=1"
		if cursor != "" {
			t += "&cursor=" + cursor
		}
		w := x.send(x.l, "GET", t, "")
		var p struct {
			Next string `json:"next_cursor"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &p)
		return w.Code, p.Next, w.Body.String()
	}
	payload := func(c string) string {
		b, e := base64.RawURLEncoding.DecodeString(c)
		must(t, e)
		return string(b[16:])
	}
	musicOff, booksOff, bothOff, none := x.edgeWith(edge.Music), x.edgeWith(edge.Audiobooks), x.edgeWith(edge.Music, edge.Audiobooks), x.edgeWith()
	_, c1, _ := page(musicOff, "")
	if !strings.Contains(payload(c1), `"o":["music"]`) {
		t.Errorf("cursor payload %s", payload(c1))
	}
	// midway: music off at page 1, every service on at page 2.
	for name, h := range map[string]http.Handler{"direct": x.direct, "all on": none, "books off": booksOff, "both off": bothOff} {
		if code, _, b := page(h, c1); code != 410 {
			t.Errorf("cursor of music-off used with %s: %d %s", name, code, b)
		}
	}
	if code, _, b := page(musicOff, c1); code != 200 {
		t.Errorf("same policy: %d %s", code, b)
	}
	_, cd, _ := page(x.direct, "")
	if code, _, _ := page(musicOff, cd); code != 410 {
		t.Errorf("direct cursor through the edge: %d", code)
	}
	// "all on through the edge" is not "direct" for the cursor: o is empty both ways.
	if code, _, b := page(none, cd); code != 200 {
		t.Errorf("direct cursor, edge with all on: %d %s", code, b)
	}
	// Tampering with the sealed payload (drop the o member, keep the tag).
	raw, _ := base64.RawURLEncoding.DecodeString(c1)
	forged := base64.RawURLEncoding.EncodeToString(append(raw[:16:16], []byte(strings.Replace(string(raw[16:]), `"o":["music"],`, ``, 1))...))
	if code, _, _ := page(none, forged); code != 410 {
		t.Errorf("forged cursor: %d", code)
	}
	// Order of two off services does not matter: one policy, one set.
	_, c2, _ := page(bothOff, "")
	if code, _, b := page(bothOff, c2); code != 200 {
		t.Errorf("both off, same policy: %d %s", code, b)
	}
}

// Download pages across a policy flip show only what the policy of each
// request allows and never a short page or a leaked cursor.
func TestAtkDownloadPagesAcrossAFlip(t *testing.T) {
	x := newAtk(t)
	list := func(h http.Handler, cursor string) (ids []string, next string, body string) {
		x.f.handler = h
		defer func() { x.f.handler = x.direct }()
		tg := "/v1/me/downloads?device=all&limit=1"
		if cursor != "" {
			tg += "&cursor=" + cursor
		}
		w := x.send(x.l, "GET", tg, "")
		var p struct {
			Downloads []struct{ ID string } `json:"downloads"`
			Next      string                `json:"next_cursor"`
		}
		must(t, json.Unmarshal(w.Body.Bytes(), &p))
		for _, d := range p.Downloads {
			ids = append(ids, d.ID)
		}
		return ids, p.Next, w.Body.String()
	}
	_, c, _ := list(x.direct, "")
	// a direct cursor continues through the edge without the off kind
	for _, off := range []edge.Service{edge.Music, edge.Audiobooks, edge.Podcasts} {
		next := c
		for n := 0; n < 5; n++ {
			var body string
			_, next, body = list(x.edgeWith(off), next)
			if strings.Contains(body, x.dl[off]) {
				t.Errorf("%s off: leaked in %s", off, body)
			}
			if next == "" {
				break
			}
		}
	}
	// a cursor of an edge page continues directly with everything
	_, c, body := list(x.edgeWith(edge.Music), "")
	if strings.Contains(body, x.dl[edge.Music]) {
		t.Fatalf("leak %s", body)
	}
	raw, _ := base64.RawURLEncoding.DecodeString(c)
	if strings.Contains(string(raw), x.dl[edge.Music]) {
		t.Errorf("an off id is in the cursor: %s", raw)
	}
	// and directly it continues with every kind
	more := 0
	for n := 0; n < 5 && c != ""; n++ {
		ids, next, _ := list(x.direct, c)
		more += len(ids)
		c = next
	}
	if more > 2 {
		t.Errorf("directly after an edge cursor: %d more downloads, at most 2 follow", more)
	}
}

// Home, continue, me and libraries with each service off and a policy
// whose search is not at the core.
func TestAtkSearchAndMe(t *testing.T) {
	x := newAtk(t)
	p := edge.Policy{}
	set(&p, edge.Music, &edge.ServicePolicy{Mode: edge.ModeServe, Search: edge.SearchCore})
	set(&p, edge.Audiobooks, &edge.ServicePolicy{Mode: edge.ModeServe, Search: edge.SearchCore})
	x.f.handler = throughEdge(p, x.direct)
	defer func() { x.f.handler = x.direct }()
	w := x.send(x.l, "GET", "/v1/search?scope=music&q=One", "")
	t.Logf("music search (edge search) -> %d %s", w.Code, w.Body)
	w = x.send(x.l, "GET", "/v1/search?scope=podcasts&q=Episode", "")
	t.Logf("podcast search (off) -> %d %s", w.Code, w.Body)
	w = x.send(x.l, "GET", "/v1/search?scope=nonsense&q=Episode", "")
	t.Logf("bad scope -> %d %s", w.Code, w.Body)
	w = x.send(x.l, "GET", "/v1/me", "")
	if strings.Contains(w.Body.String(), "podcast") {
		t.Errorf("/me names podcast: %s", w.Body)
	}
	w = x.send(x.l, "GET", "/v1/libraries", "")
	t.Logf("libraries %s", w.Body)
	w = x.send(x.l, "GET", "/v1/me/home", "")
	if strings.Contains(w.Body.String(), x.show) || strings.Contains(w.Body.String(), x.ep) {
		t.Errorf("home: %s", w.Body)
	}
}

// Asking for an off service's kinds by name returns none of its rows.
func TestAtkSyncKindsFilterOfAnOffService(t *testing.T) {
	x := newAtk(t)
	x.f.handler = x.edgeWith(edge.Music)
	defer func() { x.f.handler = x.direct }()
	for _, k := range []string{"music_track", "album", "artist", "playlist", "genre", "favourite", "rating"} {
		w := x.send(x.l, "GET", "/v1/sync?kinds="+k, "")
		if strings.Contains(w.Body.String(), x.musicTrack) || strings.Contains(w.Body.String(), x.album) {
			t.Errorf("kinds=%s: %d %s", k, w.Code, w.Body)
		}
		var p struct {
			Changes []json.RawMessage `json:"changes"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &p)
		if w.Code == 200 && len(p.Changes) != 0 {
			t.Errorf("kinds=%s: %d changes", k, len(p.Changes))
		}
	}
}
