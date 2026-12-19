package contracttest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
)

// throughEdge stands in for the core's edge gate (core/edgecore.Enforce,
// proved on the real binaries in core/edgetest): what the policy lets
// through reaches the handler marked as through the edge with its entry.
func throughEdge(p edge.Policy, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !edge.Allows(&p, r.Method, r.URL.Path, r.URL.Query()) {
			w.WriteHeader(http.StatusTeapot) // never asked for below
			return
		}
		next.ServeHTTP(w, r.WithContext(edge.WithEntry(edge.WithVia(r.Context()), edge.Entry{Policy: p})))
	})
}

// set gives an audio service its member of the policy.
func set(p *edge.Policy, sv edge.Service, sp *edge.ServicePolicy) {
	switch sv {
	case edge.Music:
		p.Services.Music = sp
	case edge.Audiobooks:
		p.Services.Audiobooks = sp
	case edge.Podcasts:
		p.Services.Podcasts = sp
	}
}

// TestSharedRoutesDropServicesOffAtTheEdge: with each audio service off
// at the edge in turn, the routes that span services (classed
// audio_shared) show nothing of it through the edge, neither items nor
// kinds nor ids in cursors, page as if it did not exist, refuse writes to
// it, and keep everything of the other services; directly they are
// unchanged. Every answer is checked against the contract.
func TestSharedRoutesDropServicesOffAtTheEdge(t *testing.T) {
	c := loadContract(t)
	f := startServer(t)
	s := &suite{t: t, c: c, f: f}
	direct := f.handler
	hdr := func(kv ...string) map[string]string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	l := f.x.SignIn(t, "edge-listener", "listener")
	s.do(call{cert: f.operator, method: "PUT", target: "/v1/admin/accounts/listener/grants", body: `{"libraries":["demo"]}`}, 200)

	// One library holding all three products, and the caller's state in each.
	f.seedAudiobook(t)
	f.seedPodcastBatch(t, "first", 1, podEpisode{key: "ep-a", title: "Episode A", audio: "episode a audio"}, podEpisode{key: "ep-b", title: "Episode B", audio: "episode b audio"})
	f.seedMusic(t, 1, nil,
		musicFile{path: "Artist/Album/01 One.mp3", payload: "one-bytes", title: "One", artist: "Artist", album: "Album", number: 1},
		musicFile{path: "Artist/Album/02 Two.mp3", payload: "two-bytes", title: "Two", artist: "Artist", album: "Album", number: 2})
	ids := map[edge.Service][]string{}
	add := func(sv edge.Service, id string) {
		if id == "" {
			t.Fatalf("%s: an empty id", sv)
		}
		ids[sv] = append(ids[sv], id)
	}
	id := func(w interface{ Bytes() []byte }) string {
		var v struct{ ID string }
		must(t, json.Unmarshal(w.Bytes(), &v))
		return v.ID
	}

	var books struct {
		Books []struct{ ID string } `json:"books"`
	}
	must(t, json.Unmarshal(s.do(call{cert: l, method: "GET", target: "/v1/books"}, 200).Body.Bytes(), &books))
	book := books.Books[0].ID
	var detail struct {
		Tracks []struct{ ID string } `json:"tracks"`
	}
	must(t, json.Unmarshal(s.do(call{cert: l, method: "GET", target: "/v1/books/" + book}, 200).Body.Bytes(), &detail))
	bookTrack := detail.Tracks[0].ID
	add(edge.Audiobooks, book)
	s.do(call{cert: l, method: "PUT", target: "/v1/me/progress/" + book, headers: hdr("If-None-Match", "*"),
		body: fmt.Sprintf(`{"track_id":%q,"position_ms":700,"media_revision":%q,"completed":false}`, bookTrack, f.trackDigest)}, 200)
	bookMark := id(s.do(call{cert: l, method: "POST", target: "/v1/me/bookmarks",
		body: fmt.Sprintf(`{"book_id":%q,"track_id":%q,"position_ms":10,"media_revision":%q,"label":"Book mark"}`, book, bookTrack, f.trackDigest)}, 201).Body)
	add(edge.Audiobooks, bookMark)

	var shows struct {
		Shows []struct{ ID string } `json:"shows"`
	}
	must(t, json.Unmarshal(s.do(call{cert: l, method: "GET", target: "/v1/shows"}, 200).Body.Bytes(), &shows))
	show := shows.Shows[0].ID
	add(edge.Podcasts, show)
	var eps struct {
		Episodes []struct {
			ID      string `json:"id"`
			Edition string `json:"edition_id"`
		} `json:"episodes"`
	}
	must(t, json.Unmarshal(s.do(call{cert: l, method: "GET", target: "/v1/shows/" + show + "/episodes"}, 200).Body.Bytes(), &eps))
	for _, e := range eps.Episodes {
		add(edge.Podcasts, e.ID)
	}
	ep := eps.Episodes[0]
	s.do(call{cert: l, method: "PUT", target: "/v1/me/follows/" + show}, 204)
	s.do(call{cert: l, method: "PUT", target: "/v1/me/episodes/" + ep.ID + "/progress", headers: hdr("If-None-Match", "*"),
		body: fmt.Sprintf(`{"edition_id":%q,"position_ms":100,"completed":false,"accept_edition_change":false}`, ep.Edition)}, 200)
	epMark := id(s.do(call{cert: l, method: "POST", target: "/v1/me/bookmarks",
		body: fmt.Sprintf(`{"episode_id":%q,"edition_id":%q,"position_ms":10,"label":"Pod mark"}`, ep.ID, ep.Edition)}, 201).Body)
	add(edge.Podcasts, epMark)

	var tracks struct {
		Tracks []struct {
			ID    string `json:"id"`
			Album struct {
				ID string `json:"id"`
			} `json:"album"`
			Artists []struct {
				ID string `json:"id"`
			} `json:"artists"`
		} `json:"tracks"`
	}
	must(t, json.Unmarshal(s.do(call{cert: l, method: "GET", target: "/v1/music/tracks"}, 200).Body.Bytes(), &tracks))
	for _, x := range tracks.Tracks {
		add(edge.Music, x.ID)
	}
	musicTrack := tracks.Tracks[0].ID
	album := tracks.Tracks[0].Album.ID
	add(edge.Music, album)
	add(edge.Music, tracks.Tracks[0].Artists[0].ID)
	s.do(call{cert: l, method: "PUT", target: "/v1/me/favourites/music_track/" + musicTrack}, 204)
	s.do(call{cert: l, method: "POST", target: "/v1/me/plays", body: fmt.Sprintf(`{"plays":[{"play_id":"0b6a3c5e-1d2f-4a8b-9c0d-1e2f3a4b5c6d","kind":"music_track","item_id":%q,"started_at":%q,"played_ms":900,"completed":false,"profile":"original","source":"stream"}]}`,
		musicTrack, time.Now().UTC().Format(time.RFC3339))}, 200)

	// A download of each product, made directly, then two more books'
	// worth of paging: one download per page below.
	downloads := map[edge.Service]string{}
	for sv, item := range map[edge.Service]string{edge.Audiobooks: `{"kind":"book","id":"` + book + `"`, edge.Podcasts: `{"kind":"episode","id":"` + ep.ID + `"`, edge.Music: `{"kind":"music_track","id":"` + musicTrack + `"`} {
		var out struct {
			Downloads []struct{ ID string } `json:"downloads"`
		}
		must(t, json.Unmarshal(s.do(call{cert: l, method: "POST", target: "/v1/me/downloads", body: `{"items":[` + item + `,"profile":"original"}]}`}, 201).Body.Bytes(), &out))
		downloads[sv] = out.Downloads[0].ID
		add(sv, downloads[sv])
	}

	// get sends a GET and returns its body; sync follows the feed to its
	// end in small pages and returns the bodies and the decoded cursors.
	get := func(target string, want int) string {
		t.Helper()
		return s.do(call{cert: l, method: "GET", target: target}, want).Body.String()
	}
	type syncPage struct {
		Changes []json.RawMessage `json:"changes"`
		Next    string            `json:"next_cursor"`
		More    bool              `json:"has_more"`
	}
	sync := func() (bodies []string, last string) {
		t.Helper()
		target := "/v1/sync?limit=2"
		for range 100 {
			w := s.do(call{cert: l, method: "GET", target: target}, 200)
			var p syncPage
			must(t, json.Unmarshal(w.Body.Bytes(), &p))
			raw, e := base64.RawURLEncoding.DecodeString(p.Next)
			must(t, e)
			bodies = append(bodies, w.Body.String(), string(raw[16:]))
			if p.More && len(p.Changes) == 0 {
				t.Fatalf("sync: an empty page with more to come")
			}
			if !p.More {
				return bodies, p.Next
			}
			target = "/v1/sync?limit=2&cursor=" + p.Next
		}
		t.Fatal("sync never ended")
		return
	}
	// pages walks the caller's downloads one per page.
	pages := func() (bodies []string, n int) {
		t.Helper()
		target := "/v1/me/downloads?device=all&limit=1"
		for range 10 {
			var p struct {
				Downloads []json.RawMessage `json:"downloads"`
				Next      string            `json:"next_cursor"`
			}
			b := get(target, 200)
			must(t, json.Unmarshal([]byte(b), &p))
			if p.Next != "" && len(p.Downloads) != 1 {
				t.Fatalf("downloads: a short page %s", b)
			}
			bodies, n = append(bodies, b), n+len(p.Downloads)
			if p.Next == "" {
				return bodies, n
			}
			target = "/v1/me/downloads?device=all&limit=1&cursor=" + p.Next
		}
		t.Fatal("downloads never ended")
		return
	}
	shared := func() string {
		t.Helper()
		out := []string{get("/v1/libraries", 200), get("/v1/me", 200), get("/v1/me/continue", 200), get("/v1/me/bookmarks", 200), get("/v1/me/home", 200)}
		b, _ := sync()
		out = append(out, b...)
		b, _ = pages()
		return strings.Join(append(out, b...), "\n")
	}

	// Directly, every product shows: the check below can see each id.
	all := shared() + get("/v1/me/favourites", 200)
	for sv, list := range ids {
		for _, x := range list {
			if !strings.Contains(all, x) {
				t.Fatalf("%s id %s is not on any shared route directly", sv, x)
			}
		}
	}
	_, directCursor := sync()

	modules := map[edge.Service]string{edge.Music: "music", edge.Audiobooks: "audiobook", edge.Podcasts: "podcast"}
	kinds := map[edge.Service][]string{
		edge.Music:      {"artist", "album", "music_track", "genre", "playlist"},
		edge.Audiobooks: {"book", "book_progress", "book_bookmark"},
		edge.Podcasts:   {"show", "episode", "episode_progress", "episode_bookmark", "episode_queue"},
	}
	audio := []edge.Service{edge.Music, edge.Audiobooks, edge.Podcasts}
	for _, off := range audio {
		t.Run(string(off)+" off", func(t *testing.T) {
			s.t = t
			defer func() { s.t, f.handler = t, direct }()
			p := edge.Policy{}
			on := &edge.ServicePolicy{Mode: edge.ModeServe, Search: edge.SearchCore}
			for _, sv := range audio {
				if sv != off {
					set(&p, sv, on)
				}
			}
			f.handler = throughEdge(p, direct)

			got := shared()
			for _, x := range ids[off] {
				if strings.Contains(got, x) {
					t.Errorf("an id of %s shows through the edge", off)
				}
			}
			for _, k := range kinds[off] {
				if strings.Contains(got, `"kind":"`+k+`"`) {
					t.Errorf("kind %s shows through the edge", k)
				}
			}
			if strings.Contains(got, `"`+modules[off]+`"`) && !strings.Contains(got, `"o":["`+modules[off]+`"]`) {
				t.Errorf("%s is named through the edge", modules[off])
			}
			for _, sv := range audio {
				for _, x := range ids[sv] {
					if sv != off && !strings.Contains(got, x) {
						t.Errorf("%s off: an id of %s is missing", off, sv)
					}
				}
			}
			if _, n := pages(); n != 2 {
				t.Errorf("downloads through the edge: %d, want 2", n)
			}

			// Nothing of it is reached or changed by id.
			s.do(call{cert: l, method: "GET", target: "/v1/me/downloads/" + downloads[off]}, 404)
			s.do(call{cert: l, method: "DELETE", target: "/v1/me/downloads/" + downloads[off]}, 404)
			for sv, d := range downloads {
				if sv != off {
					s.do(call{cert: l, method: "GET", target: "/v1/me/downloads/" + d}, 200)
				}
			}
			switch off {
			case edge.Music:
				s.do(call{cert: l, method: "GET", target: "/v1/me/favourites"}, 404)
				s.do(call{cert: l, method: "PUT", target: "/v1/me/favourites/music_track/" + musicTrack}, 404)
				s.do(call{cert: l, method: "GET", target: "/v1/me/ratings/music_track/" + musicTrack}, 404)
				s.do(call{cert: l, method: "POST", target: "/v1/me/downloads", body: `{"items":[{"kind":"album","id":"` + album + `","profile":"original"}]}`}, 404)
			case edge.Audiobooks:
				s.do(call{cert: l, method: "DELETE", target: "/v1/me/bookmarks/" + bookMark}, 404)
				s.do(call{cert: l, method: "POST", target: "/v1/me/downloads", body: `{"items":[{"kind":"book","id":"` + book + `","profile":"original"}]}`}, 404)
			case edge.Podcasts:
				s.do(call{cert: l, method: "DELETE", target: "/v1/me/bookmarks/" + epMark}, 404)
				s.do(call{cert: l, method: "POST", target: "/v1/me/downloads", body: `{"items":[{"kind":"episode","id":"` + ep.ID + `","profile":"original"}]}`}, 404)
			}

			// A cursor belongs to the services it was issued with.
			s.do(call{cert: l, method: "GET", target: "/v1/sync?cursor=" + directCursor}, 410)
			_, edgeCursor := sync()
			f.handler = direct
			s.do(call{cert: l, method: "GET", target: "/v1/sync?cursor=" + edgeCursor}, 410)
		})
	}
	s.t = t

	// With every service on, the edge answers as the core does, and the
	// direct answers did not change.
	p := edge.Policy{}
	for _, sv := range audio {
		set(&p, sv, &edge.ServicePolicy{Mode: edge.ModePass, Search: edge.SearchCore})
	}
	f.handler = throughEdge(p, direct)
	s.do(call{cert: l, method: "GET", target: "/v1/sync?cursor=" + directCursor}, 200)
	if n := len(shared()); n == 0 {
		t.Fatal("nothing through the edge with every service on")
	}
	f.handler = direct
	again := shared() + get("/v1/me/favourites", 200)
	for sv, list := range ids {
		for _, x := range list {
			if !strings.Contains(again, x) {
				t.Errorf("%s id %s is gone directly", sv, x)
			}
		}
	}
}
