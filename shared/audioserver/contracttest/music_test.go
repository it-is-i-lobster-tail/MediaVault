package contracttest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/url"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
)

func coverPNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	for x := range 64 {
		for y := range 48 {
			img.Set(x, y, color.RGBA{uint8(x * 4), uint8(y * 5), 90, 255})
		}
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

// musicScenarios drives the music catalog, playlists, queue, favourites,
// ratings, plays, search, sync, home, artwork and the unmatched/link admin
// operations through success and error paths.
func musicScenarios(s *suite, listener *audiocoretest.Caller) {
	t, f, op := s.t, s.f, s.f.operator
	hex0 := strings.Repeat("0", 32)
	hdr := func(kv ...string) map[string]string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	art := coverPNG()
	hash := fmt.Sprintf("%x", sha256Sum(art))
	files := []musicFile{
		{path: "Artist/Album/01 Opening.mp3", payload: "opening-bytes", title: "Opening", artist: "Artist", album: "Album", number: 1, artwork: hash},
		{path: "Artist/Album/02 Middle.mp3", payload: "middle-bytes", title: "Middle", artist: "Artist", album: "Album", number: 2, artwork: hash},
		{path: "Artist/Album/03 Closing.mp3", payload: "closing-bytes", title: "Closing", artist: "Artist", album: "Album", number: 3, artwork: hash},
	}
	f.seedMusic(t, 1, art, files...)

	// Sync snapshot before any change, to read deltas later.
	// The snapshot pages all say full_snapshot; the delta that follows
	// does not (a client honouring the flag would otherwise wipe its
	// mirror on every sync). Small pages walk libraries and every music
	// kind; audiobooks and podcasts publish no change feed yet.
	type syncPage struct {
		Changes []struct {
			Kind string `json:"kind"`
		} `json:"changes"`
		Next     string `json:"next_cursor"`
		More     bool   `json:"has_more"`
		Snapshot bool   `json:"full_snapshot"`
	}
	var snap syncPage
	kinds := map[string]bool{}
	for cursor, pages := "", 0; ; pages++ {
		target := "/v1/sync?limit=3"
		if cursor != "" {
			target += "&cursor=" + cursor
		}
		snap = decode[syncPage](t, s.do(call{cert: listener, method: "GET", target: target}, 200))
		if len(cursor) > 512 {
			t.Fatalf("sync cursor of %d bytes exceeds the contract", len(cursor))
		}
		if !snap.Snapshot {
			t.Fatalf("snapshot page %d without full_snapshot", pages)
		}
		for _, c := range snap.Changes {
			kinds[c.Kind] = true
		}
		cursor = snap.Next
		if !snap.More || pages > 200 {
			break
		}
	}
	for _, k := range []string{"library", "artist", "album", "genre", "music_track"} {
		if !kinds[k] {
			t.Errorf("snapshot lacks %s: %v", k, kinds)
		}
	}
	if d := decode[syncPage](t, s.do(call{cert: listener, method: "GET", target: "/v1/sync?cursor=" + snap.Next}, 200)); d.Snapshot || len(d.Changes) != 0 {
		t.Errorf("idle delta: %+v", d)
	}
	s.do(call{cert: listener, method: "GET", target: "/v1/sync?cursor=" + url.QueryEscape("bm90LWEtY3Vyc29y")}, 410)
	s.do(call{cert: listener, method: "GET", target: "/v1/sync?cursor=e30"}, 410) // {}
	s.do(call{cert: op, method: "GET", target: "/v1/sync?cursor=" + snap.Next}, 410)
	s.do(call{cert: listener, method: "GET", target: "/v1/sync?limit=0", invalid: true}, 400)

	// Catalog.
	artists := decode[struct {
		Artists []struct{ ID string } `json:"artists"`
	}](t, s.do(call{cert: listener, method: "GET", target: "/v1/artists?sort=name"}, 200)).Artists
	if len(artists) != 1 {
		t.Fatalf("artists %+v", artists)
	}
	s.do(call{cert: listener, method: "GET", target: "/v1/artists?limit=0", invalid: true}, 400)
	s.do(call{cert: listener, method: "GET", target: "/v1/artists/" + artists[0].ID}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/artists/" + hex0}, 404)
	albums := decode[struct {
		Albums []struct{ ID string } `json:"albums"`
	}](t, s.do(call{cert: listener, method: "GET", target: "/v1/albums?sort=-year&limit=10"}, 200)).Albums
	if len(albums) != 1 {
		t.Fatalf("albums %+v", albums)
	}
	album := albums[0].ID
	s.do(call{cert: listener, method: "GET", target: "/v1/albums?sort=bogus", invalid: true}, 400)
	w := s.do(call{cert: listener, method: "GET", target: "/v1/albums/" + album}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/albums/" + album, headers: hdr("If-None-Match", w.Header().Get("ETag"))}, 304)
	s.do(call{cert: listener, method: "GET", target: "/v1/albums/" + hex0}, 404)
	genres := decode[struct {
		Genres []struct{ ID string } `json:"genres"`
	}](t, s.do(call{cert: listener, method: "GET", target: "/v1/genres"}, 200)).Genres
	s.do(call{cert: listener, method: "GET", target: "/v1/genres?limit=501", invalid: true}, 400)
	tracks := decode[struct {
		Tracks []struct {
			ID      string `json:"id"`
			Version string `json:"audio_version"`
		} `json:"tracks"`
	}](t, s.do(call{cert: listener, method: "GET", target: "/v1/music/tracks?album=" + album + "&genre=" + genres[0].ID + "&sort=title"}, 200)).Tracks
	if len(tracks) != 3 {
		t.Fatalf("tracks %+v", tracks)
	}
	// A text cursor must use the same case folding as its sort expression.
	type trackPage struct {
		Tracks []struct{ ID string } `json:"tracks"`
		Next   string                `json:"next_cursor"`
	}
	cursor := ""
	for i, expected := range tracks {
		path := "/v1/music/tracks?sort=title&limit=1"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		page := decode[trackPage](t, s.do(call{cert: listener, method: "GET", target: path}, 200))
		if len(page.Tracks) != 1 || page.Tracks[0].ID != expected.ID || (i+1 < len(tracks)) != (page.Next != "") {
			t.Fatalf("wrong music cursor page %d", i)
		}
		cursor = page.Next
	}
	a, b, c := tracks[2].ID, tracks[1].ID, tracks[0].ID // Opening, Middle, Closing
	s.do(call{cert: listener, method: "GET", target: "/v1/music/tracks?ids=" + a + "," + b}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/music/tracks?random=1&sort=random", invalid: true}, 400)
	s.do(call{cert: listener, method: "GET", target: "/v1/music/tracks/" + a}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/music/tracks/" + hex0}, 404)

	// Audio.
	audio := "/v1/music/tracks/" + a + "/audio"
	full := s.do(call{cert: listener, method: "GET", target: audio}, 200)
	if full.Body.String() != "opening-bytes" || full.Header().Get("X-MediaVault-Profile") != "original" {
		t.Errorf("music audio: %q %v", full.Body, full.Header())
	}
	tag := full.Header().Get("ETag")
	s.do(call{cert: listener, method: "GET", target: audio + "?version=" + tracks[2].Version + "&profile=original", headers: hdr("Range", "bytes=2-4")}, 206)
	s.do(call{cert: listener, method: "GET", target: audio, headers: hdr("If-None-Match", tag)}, 304)
	s.do(call{cert: listener, method: "GET", target: audio, headers: hdr("If-Match", `"stale"`)}, 412)
	s.do(call{cert: listener, method: "GET", target: audio, headers: hdr("Range", "bytes=90-99")}, 416)
	s.do(call{cert: listener, method: "GET", target: audio + "?version=" + strings.Repeat("e", 64)}, 409)
	s.do(call{cert: listener, method: "GET", target: audio + "?profile=320"}, 409)
	s.do(call{cert: listener, method: "GET", target: "/v1/music/tracks/" + hex0 + "/audio"}, 404)
	s.do(call{cert: listener, method: "HEAD", target: audio}, 200)
	s.do(call{cert: listener, method: "HEAD", target: audio, headers: hdr("Range", "bytes=0-3")}, 206)
	s.do(call{cert: listener, method: "HEAD", target: "/v1/music/tracks/" + hex0 + "/audio"}, 404)

	// Artwork.
	if f.cfg.FFmpeg != "" {
		s.do(call{cert: listener, method: "GET", target: "/v1/artwork/" + hash + "?size=300"}, 200)
		s.do(call{cert: listener, method: "GET", target: "/v1/artwork/" + hash, headers: hdr("If-None-Match", `"`+hash+`-1200"`)}, 304)
	} else {
		t.Error("ffmpeg not found: artwork renditions cannot be produced")
	}
	s.do(call{cert: listener, method: "GET", target: "/v1/artwork/" + hash + "?size=301", invalid: true}, 400)
	s.do(call{cert: listener, method: "GET", target: "/v1/artwork/" + strings.Repeat("f", 64)}, 404)

	// Playlists, with an idempotency key.
	key := "6f9619ff-8b86-4011-b42d-00cf4fc964ff"
	body := fmt.Sprintf(`{"name":"Mix","description":"d","track_ids":[%q,%q]}`, a, b)
	durable := call{cert: listener, method: "POST", target: "/v1/me/durable/playlists", body: body, headers: hdr("Idempotency-Key", "4278c2b3-7ce8-4ee8-95cc-1ae20297cb3f")}
	first := s.do(durable, 201)
	if replay := s.do(durable, 201); replay.Header().Get("Location") != first.Header().Get("Location") {
		t.Error("durable playlist identity changed")
	}
	s.do(call{cert: listener, method: "DELETE", target: first.Header().Get("Location"), headers: hdr("If-Match", first.Header().Get("ETag"))}, 204)
	s.do(durable, 410)
	w = s.do(call{cert: listener, method: "POST", target: "/v1/me/playlists", body: body, headers: hdr("Idempotency-Key", key)}, 201)
	if r := s.do(call{cert: listener, method: "POST", target: "/v1/me/playlists", body: body, headers: hdr("Idempotency-Key", key)}, 201); r.Header().Get("Idempotent-Replayed") != "true" || r.Body.String() != w.Body.String() {
		t.Errorf("idempotent replay: %v", r.Header())
	}
	s.do(call{cert: listener, method: "POST", target: "/v1/me/playlists", body: `{"name":"Other"}`, headers: hdr("Idempotency-Key", key)}, 422)
	s.do(call{cert: listener, method: "POST", target: "/v1/me/playlists", body: `{"name":""}`, invalid: true}, 400)
	s.do(call{cert: listener, method: "POST", target: "/v1/me/playlists", body: fmt.Sprintf(`{"name":"x","track_ids":[%q]}`, hex0)}, 404)
	type entry struct {
		ID string `json:"entry_id"`
	}
	type playlist struct {
		ID       string  `json:"id"`
		Revision string  `json:"revision"`
		Entries  []entry `json:"entries"`
	}
	pl := decode[playlist](t, w)
	path := "/v1/me/playlists/" + pl.ID
	ifm := func() map[string]string { return hdr("If-Match", `"`+pl.Revision+`"`) }
	s.do(call{cert: listener, method: "GET", target: "/v1/me/playlists?sort=-updated"}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/me/playlists?limit=0", invalid: true}, 400)
	w = s.do(call{cert: listener, method: "GET", target: path}, 200)
	s.do(call{cert: listener, method: "GET", target: path, headers: hdr("If-None-Match", w.Header().Get("ETag"))}, 304)
	s.do(call{cert: listener, method: "GET", target: "/v1/me/playlists/" + hex0}, 404)
	s.do(call{cert: listener, method: "POST", target: path + "/items", body: fmt.Sprintf(`{"track_ids":[%q]}`, c)}, 428)
	s.do(call{cert: listener, method: "POST", target: path + "/items", body: fmt.Sprintf(`{"track_ids":[%q]}`, c), headers: hdr("If-Match", `"`+hex0+`"`)}, 412)
	s.do(call{cert: listener, method: "POST", target: path + "/items", body: fmt.Sprintf(`{"track_ids":[%q]}`, hex0), headers: ifm()}, 404)
	pl = decode[playlist](t, s.do(call{cert: listener, method: "POST", target: path + "/items", body: fmt.Sprintf(`{"track_ids":[%q],"index":0}`, c), headers: ifm()}, 200))
	s.do(call{cert: listener, method: "PUT", target: path + "/items/order", body: fmt.Sprintf(`{"entry_ids":[%q]}`, pl.Entries[0].ID), headers: ifm()}, 409)
	pl = decode[playlist](t, s.do(call{cert: listener, method: "PUT", target: path + "/items/order", body: fmt.Sprintf(`{"entry_ids":[%q,%q,%q]}`, pl.Entries[2].ID, pl.Entries[1].ID, pl.Entries[0].ID), headers: ifm()}, 200))
	pl = decode[playlist](t, s.do(call{cert: listener, method: "POST", target: path + "/items/move", body: fmt.Sprintf(`{"entry_id":%q,"after":%q}`, pl.Entries[0].ID, pl.Entries[2].ID), headers: ifm()}, 200))
	s.do(call{cert: listener, method: "POST", target: path + "/items/move", body: fmt.Sprintf(`{"entry_id":%q,"before":%q}`, hex0, pl.Entries[0].ID), headers: ifm()}, 409)
	s.do(call{cert: listener, method: "POST", target: path + "/items/move", body: fmt.Sprintf(`{"entry_id":%q}`, pl.Entries[0].ID), headers: ifm(), invalid: true}, 400)
	s.do(call{cert: listener, method: "POST", target: path + "/items/remove", body: `{"entry_ids":[]}`, headers: ifm(), invalid: true}, 400)
	pl = decode[playlist](t, s.do(call{cert: listener, method: "POST", target: path + "/items/remove", body: fmt.Sprintf(`{"entry_ids":[%q]}`, pl.Entries[0].ID), headers: ifm()}, 200))
	s.do(call{cert: listener, method: "PUT", target: path, body: `{"name":"Renamed","description":""}`}, 428)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/playlists/" + hex0, body: `{"name":"Renamed","description":""}`, headers: ifm()}, 404)
	pl = decode[playlist](t, s.do(call{cert: listener, method: "PUT", target: path, body: `{"name":"Renamed","description":""}`, headers: ifm()}, 200))

	// Favourites and ratings.
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/favourites/music_track/" + a}, 204)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/favourites/album/" + album}, 204)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/favourites/artist/" + hex0}, 404)
	s.do(call{cert: listener, method: "GET", target: "/v1/me/favourites?kind=music_track"}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/me/favourites"}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/me/favourites?kind=bogus", invalid: true}, 400)
	s.do(call{cert: listener, method: "DELETE", target: "/v1/me/favourites/album/" + album}, 204)
	s.do(call{cert: listener, method: "DELETE", target: "/v1/me/favourites/album/" + hex0}, 204)
	s.do(call{cert: listener, method: "DELETE", target: "/v1/me/favourites/bogus/" + hex0, invalid: true}, 400)
	s.do(call{cert: listener, method: "GET", target: "/v1/me/ratings/music_track/" + a}, 200)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/ratings/music_track/" + a, body: `{"rating":4}`}, 200)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/ratings/album/" + album, body: `{"rating":null}`}, 200)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/ratings/music_track/" + a, body: `{"rating":9}`, invalid: true}, 400)
	s.do(call{cert: listener, method: "GET", target: "/v1/me/ratings/album/" + hex0}, 404)

	// Queue.
	s.do(call{cert: listener, method: "GET", target: "/v1/me/music-queue"}, 200)
	s.do(call{method: "GET", target: "/v1/me/music-queue"}, 401)
	q := fmt.Sprintf(`{"track_ids":[%q,%q],"current_index":1,"position_ms":400,"shuffle":false,"repeat":"all","context":{"kind":"playlist","id":%q}}`, a, b, pl.ID)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/music-queue", body: q}, 428)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/music-queue", body: `{"track_ids":[],"current_index":null,"position_ms":0,"shuffle":false,"repeat":"loop"}`, headers: hdr("If-None-Match", "*"), invalid: true}, 400)
	w = s.do(call{cert: listener, method: "PUT", target: "/v1/me/music-queue", body: q, headers: hdr("If-None-Match", "*")}, 200)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/music-queue", body: q, headers: hdr("If-None-Match", "*")}, 412)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/music-queue", body: strings.Replace(q, a, hex0, 1), headers: hdr("If-Match", w.Header().Get("ETag"))}, 404)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/music-queue", body: q, headers: hdr("If-Match", w.Header().Get("ETag"))}, 200)

	// Plays and home.
	now := time.Now().UTC().Format(time.RFC3339)
	plays := fmt.Sprintf(`{"plays":[{"play_id":"0b6a3c5e-1d2f-4a8b-9c0d-1e2f3a4b5c6d","kind":"music_track","item_id":%q,"started_at":%q,"played_ms":900,"completed":true,"profile":"original","source":"stream"}]}`, b, now)
	s.do(call{cert: listener, method: "POST", target: "/v1/me/plays", body: plays}, 200)
	s.do(call{cert: listener, method: "POST", target: "/v1/me/plays", body: `{"plays":[]}`, invalid: true}, 400)
	home := s.do(call{cert: listener, method: "GET", target: "/v1/me/home"}, 200).Body.String()
	if !strings.Contains(home, `"continue_listening":[{`) || !strings.Contains(home, `"track_id":"`+b+`"`) {
		t.Errorf("home lacks the queue's current track: %s", truncate(home))
	}
	s.do(call{method: "GET", target: "/v1/me/home"}, 401)

	// Search: one product per request. Music answers artists, albums,
	// tracks, genres and playlists, from an index the imports above feed.
	if e := f.app.CatchUpSearch(context.Background()); e != nil {
		t.Fatal(e)
	}
	res := s.do(call{cert: listener, method: "GET", target: "/v1/search?scope=music&q=ambient"}, 200).Body.String()
	if !strings.Contains(res, `"kind":"genre"`) {
		t.Errorf("genre search: %s", truncate(res))
	}
	res = s.do(call{cert: listener, method: "GET", target: "/v1/search?scope=music&q=renam&kinds=playlist"}, 200).Body.String()
	if !strings.Contains(res, `"kind":"playlist"`) {
		t.Errorf("playlist search: %s", truncate(res))
	}
	s.do(call{cert: listener, method: "GET", target: "/v1/search?scope=music&q=open&kinds=music_track,album&limit=5"}, 200)
	for _, target := range []string{
		"/v1/search?q=x",                              // no scope
		"/v1/search?scope=video&q=x",                  // unknown scope
		"/v1/search?scope=music,podcasts&q=x",         // one value only
		"/v1/search?scope=music&scope=podcasts&q=x",   // one value only
		"/v1/search?scope=music&q=x&kinds=bogus",      // unknown kind
		"/v1/search?scope=music&q=x&kinds=book",       // a kind of another product
		"/v1/search?scope=audiobooks&q=x&kinds=album", // a kind of another product
		"/v1/search?scope=podcasts&q=x&kinds=book",    // a kind of another product
	} {
		s.do(call{cert: listener, method: "GET", target: target, invalid: true}, 400)
	}
	// "Fixture" names the seeded book and show; a music playlist of that
	// name makes a music search match too. Each product lists only its own
	// kinds, best first, every result with a score.
	s.do(call{cert: listener, method: "POST", target: "/v1/me/playlists", body: `{"name":"Fixture episode mix"}`,
		headers: hdr("Idempotency-Key", "6f1d1c2a-3b4c-4d5e-8f60-718293a4b5c6")}, 201)
	type scored struct {
		Results []struct {
			Kind  string   `json:"kind"`
			Score *float64 `json:"score"`
		} `json:"results"`
	}
	searchKinds := func(target string) map[string]bool {
		got := decode[scored](t, s.do(call{cert: listener, method: "GET", target: target}, 200))
		kinds := map[string]bool{}
		prev := 1.0
		for _, r := range got.Results {
			if r.Score == nil || *r.Score < 0 || *r.Score > prev {
				t.Errorf("%s: score missing, out of range or out of order: %+v", target, got.Results)
				break
			}
			prev = *r.Score
			kinds[r.Kind] = true
		}
		return kinds
	}
	for _, q := range []string{"fixture", "episode"} {
		got := searchKinds("/v1/search?scope=music&q=" + q)
		if !got["playlist"] || got["book"] || got["show"] || got["episode"] {
			t.Errorf("music search %q lists %v", q, got)
		}
	}
	if got := searchKinds("/v1/search?scope=audiobooks&q=fixture"); !got["book"] || len(got) != 1 {
		t.Errorf("audiobooks search lists %v", got)
	}
	if got := searchKinds("/v1/search?scope=podcasts&q=fixture"); !got["show"] || got["playlist"] || got["book"] {
		t.Errorf("podcasts search lists %v", got)
	}
	if got := searchKinds("/v1/search?scope=podcasts&q=episode&kinds=episode"); !got["episode"] || len(got) != 1 {
		t.Errorf("podcasts episode search lists %v", got)
	}

	// Unmatched and link: Closing is replaced by a new file the scanner
	// cannot prove is the same recording.
	replaced := files[:2:2]
	replaced = append(replaced, musicFile{path: "Artist/Album/03 Closing (remaster).mp3", payload: "closing-remaster", title: "Closing", artist: "Artist", album: "Album", number: 3, artwork: hash})
	f.seedMusic(t, 2, art, replaced...)
	un := decode[struct {
		Tracks []struct {
			ID string `json:"track_id"`
		} `json:"tracks"`
	}](t, s.do(call{cert: op, method: "GET", target: "/v1/admin/libraries/music/unmatched?limit=10"}, 200)).Tracks
	if len(un) != 1 {
		t.Fatalf("unmatched %+v", un)
	}
	s.do(call{cert: listener, method: "GET", target: "/v1/admin/libraries/music/unmatched"}, 403)
	s.do(call{cert: op, method: "GET", target: "/v1/admin/libraries/nope/unmatched"}, 404)
	s.do(call{cert: op, method: "GET", target: "/v1/admin/libraries/music/unmatched?cursor=zz", invalid: true}, 400)
	link := fmt.Sprintf(`{"track_id":%q,"replaces_track_id":%q}`, un[0].ID, c)
	s.do(call{cert: op, method: "POST", target: "/v1/admin/libraries/music/links", body: fmt.Sprintf(`{"track_id":%q,"replaces_track_id":%q}`, un[0].ID, a)}, 409)
	s.do(call{cert: op, method: "POST", target: "/v1/admin/libraries/music/links", body: `{"track_id":"x"}`, invalid: true}, 400)
	s.do(call{cert: op, method: "POST", target: "/v1/admin/libraries/music/links", body: fmt.Sprintf(`{"track_id":%q,"replaces_track_id":%q}`, hex0, c)}, 404)
	s.do(call{cert: op, method: "POST", target: "/v1/admin/libraries/music/links", body: link}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/music/tracks/" + c + "/audio"}, 200)

	// The delta since the snapshot carries the relink.
	deltaW := s.do(call{cert: listener, method: "GET", target: "/v1/sync?limit=500&cursor=" + snap.Next}, 200)
	delta := deltaW.Body.String()
	if d := decode[syncPage](t, deltaW); d.Snapshot {
		t.Error("delta marked full_snapshot")
	}
	if !strings.Contains(delta, `"id":"`+c+`"`) {
		t.Errorf("sync delta lacks the relinked track: %s", truncate(delta))
	}
	s.do(call{cert: op, method: "GET", target: "/v1/admin/scans"}, 200)
	scans := decode[struct {
		Scans []map[string]any `json:"scans"`
	}](t, s.do(call{cert: op, method: "GET", target: "/v1/admin/scans"}, 200)).Scans
	found := false
	for _, x := range scans {
		found = found || (x["root"] == "primary" && x["library_id"] == "music" && x["media_kind"] == "music" && x["last_generation"].(float64) == 2)
	}
	if !found {
		b, _ := json.Marshal(scans)
		t.Errorf("admin scans lack the music root: %s", b)
	}
	s.do(call{cert: listener, method: "DELETE", target: path, headers: ifm()}, 204)
	s.do(call{cert: listener, method: "DELETE", target: path, headers: ifm()}, 404)
}

func sha256Sum(b []byte) [32]byte { return sha256.Sum256(b) }
