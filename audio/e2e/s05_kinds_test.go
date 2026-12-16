//go:build neptone_system

package e2e

import (
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(5, "kinds", parallel, s05Kinds) }

// mediaSync pages a full /v1/sync snapshot for kinds ("" = all) and returns
// every change and the final cursor.
func mediaSync(t testing.TB, c *harness.Client, kinds string) ([]harness.M, string) {
	t.Helper()
	var out []harness.M
	cursor := ""
	for i := 0; i < 200; i++ {
		q := url.Values{"limit": {"500"}}
		if kinds != "" {
			q.Set("kinds", kinds)
		}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		m := c.Get(t, "/v1/sync?"+q.Encode()).Want(200).M()
		out = append(out, m.Ms("changes")...)
		cursor = m.S("next_cursor")
		if !m.B("has_more") {
			return out, cursor
		}
	}
	t.Fatalf("sync did not finish in 200 pages")
	return nil, ""
}

// s05Kinds: one library with an audiobook root and a music root (plus the
// podcast library): every kind is listed, searched, synced and put on the
// home screen as itself, and ids never cross kinds. Items are discovered
// from the catalog, so it runs on the synthetic and the real corpus.
func s05Kinds(h *harness.H) {
	t := h.T
	synthetic := h.Env.FixtureSet == "synthetic"
	_, dev := h.Listener(t, "s05", "mixed", "music-main", "books-main", "podcasts")

	h.Step("the mixed library is reported with both kinds")
	me := dev.Get(t, "/v1/me").Want(200).M()
	var mixedKinds []string
	for _, g := range me.Ms("grants") {
		if g.S("library_id") == "mixed" {
			mixedKinds = sorted(strs(g.L("media_kinds")))
		}
	}
	if !slices.Equal(mixedKinds, []string{"audiobook", "music"}) {
		t.Errorf("/v1/me media_kinds for mixed %v, want [audiobook music]", mixedKinds)
	}

	h.Step("listings: each kind's routes list only that kind, per library")
	books := mediaLegacyPages(t, dev.Client, "/v1/books", "library=mixed", "books")
	albums := pages(t, dev.Client, "/v1/albums?library=mixed", "albums")
	mtracks := pages(t, dev.Client, "/v1/music/tracks?library=mixed", "tracks")
	if len(books) == 0 || len(albums) == 0 || len(mtracks) == 0 {
		t.Fatalf("mixed library: %d books, %d albums, %d music tracks; want some of each", len(books), len(albums), len(mtracks))
	}
	if synthetic && (len(books) != 1 || books[0].S("title") != bookMixed || len(albums) != 1 || albums[0].S("title") != albumMixedSingle || len(mtracks) != 1) {
		t.Errorf("synthetic mixed library: books %v albums %v, %d tracks", books, albums, len(mtracks))
	}
	book := dev.Get(t, "/v1/books/"+books[0].S("id")).Want(200).M()
	bookID, bookTitle, bookTrackID := book.S("id"), book.S("title"), book.S("tracks.0.id")
	album := albums[0]
	albumID, albumTitle := album.S("id"), album.S("title")
	var mtrack harness.M
	for _, tr := range mtracks {
		if tr.S("album.id") == albumID {
			mtrack = tr
			break
		}
	}
	if mtrack == nil {
		t.Fatalf("no music track of album %s in the mixed library", albumID)
	}
	musicTrackID, artistID := mtrack.S("id"), mtrack.S("artists.0.id")
	for _, a := range pages(t, dev.Client, "/v1/albums", "albums") {
		if a.S("id") == bookID {
			t.Errorf("a book is listed as an album: %v", a)
		}
	}
	for _, b := range mediaLegacyPages(t, dev.Client, "/v1/books", "", "books") {
		if b.S("id") == albumID {
			t.Errorf("music is listed as a book: %v", b)
		}
	}
	shows := mediaLegacyPages(t, dev.Client, "/v1/shows", "", "shows")
	var show, episode harness.M
	for _, sh := range shows {
		if eps := mediaLegacyPages(t, dev.Client, "/v1/shows/"+sh.S("id")+"/episodes", "", "episodes"); len(eps) > 0 {
			show, episode = sh, eps[0]
			break
		}
	}
	if show == nil {
		t.Fatalf("no podcast show with episodes (%d shows)", len(shows))
	}
	showID, episodeID := show.S("id"), episode.S("id")
	h.Logf("ids: book %s book-track %s album %s music-track %s artist %s show %s episode %s", bookID, bookTrackID, albumID, musicTrackID, artistID, showID, episodeID)

	h.Step("search: every kind is found as itself; a kind filter excludes the others")
	members := map[string]string{"artist": "artist", "album": "album", "music_track": "track", "genre": "genre", "book": "book", "show": "show", "episode": "episode", "playlist": "playlist"}
	search := func(q, kinds string) []harness.M {
		t.Helper()
		u := "/v1/search?q=" + url.QueryEscape(q)
		if kinds != "" {
			u += "&kinds=" + kinds
		}
		res := dev.Get(t, u).Want(200).M().Ms("results")
		for _, r := range res {
			member := members[r.S("kind")]
			if member == "" || r.O(member) == nil {
				t.Errorf("search result kind %q without its %q member: %v", r.S("kind"), member, r)
			}
			if kinds != "" && !slices.Contains(strings.Split(kinds, ","), r.S("kind")) {
				t.Errorf("search kinds=%s returned a %s", kinds, r.S("kind"))
			}
		}
		return res
	}
	has := func(res []harness.M, kind, id string) bool {
		for _, r := range res {
			if r.S("kind") == kind && r.S(members[kind]+".id") == id {
				return true
			}
		}
		return false
	}
	if res := search(albumTitle, "album,music_track"); !has(res, "album", albumID) {
		t.Errorf("search %q kinds=album,music_track lacks album %s: %v", albumTitle, albumID, mediaKindsOf(res))
	}
	if res := search(bookTitle, ""); !has(res, "book", bookID) {
		t.Errorf("search %q lacks book %s: kinds %v", bookTitle, bookID, mediaKindsOf(res))
	}
	if res := search(bookTitle, "book"); !has(res, "book", bookID) {
		t.Errorf("search %q kinds=book lacks book %s", bookTitle, bookID)
	}
	search(bookTitle, "show,episode")
	if res := search(show.S("title"), "show"); !has(res, "show", showID) {
		t.Errorf("search %q kinds=show lacks show %s", show.S("title"), showID)
	}
	if res := search(episode.S("title"), "episode"); !has(res, "episode", episodeID) {
		t.Errorf("search %q kinds=episode lacks episode %s", episode.S("title"), episodeID)
	}

	h.Step("home: a started book and a started episode are in continue_listening as themselves")
	dev.Put(t, "/v1/me/progress/"+bookID, map[string]any{"track_id": bookTrackID, "position_ms": 500, "media_revision": book.S("tracks.0.media_revision"), "completed": false},
		harness.IfNoneMatch("*"), harness.Idem(harness.UUID())).Want(200)
	dev.Put(t, "/v1/me/episodes/"+episodeID+"/progress", map[string]any{"edition_id": episode.S("edition_id"), "position_ms": 500, "completed": false},
		harness.IfNoneMatch("*"), harness.Idem(harness.UUID())).Want(200)
	home := dev.Get(t, "/v1/me/home?limit=50").Want(200).M()
	cont := map[string]harness.M{}
	for _, c := range home.Ms("continue_listening") {
		k := c.S("item.kind")
		cont[k+":"+c.S("item."+members[k]+".id")] = c
	}
	if c := cont["book:"+bookID]; c == nil || c.N("position_ms") != 500 || c.S("track_id") != bookTrackID {
		t.Errorf("home continue_listening lacks book %s at 500 ms: %v", bookID, keys(cont))
	}
	if c := cont["episode:"+episodeID]; c == nil || c.N("position_ms") != 500 || c.S("edition_id") != episode.S("edition_id") {
		t.Errorf("home continue_listening lacks episode %s at 500 ms: %v", episodeID, keys(cont))
	}
	for _, sec := range []string{"recently_added", "recently_played"} {
		for _, it := range home.Ms(sec) {
			if members[it.S("kind")] == "" || it.O(members[it.S("kind")]) == nil {
				t.Errorf("home %s item without its member: %v", sec, it)
			}
		}
	}

	h.Step("sync: every kind is in the snapshot as itself; kinds filter it; a cursor is bound to its kinds")
	changes, _ := mediaSync(t, dev.Client, "")
	seen := map[string]bool{}
	for _, c := range changes {
		kind := c.S("kind")
		if c.S("op") == "upsert" {
			if c.O("item") != nil && c.S("item.kind") != kind {
				t.Errorf("sync change kind %q carries a %q item", kind, c.S("item.kind"))
			}
			if kind == "library" && c.O("library") == nil {
				t.Errorf("library change without a library object: %v", c)
			}
		}
		seen[kind+":"+c.S("id")] = true
		if kind == "library" && c.S("id") == "mixed" {
			if media := sorted(strs(c.L("library.media"))); !slices.Equal(media, []string{"audiobook", "music"}) {
				t.Errorf("sync library mixed media %v, want [audiobook music]", media)
			}
		}
	}
	for _, want := range []string{"album:" + albumID, "music_track:" + musicTrackID, "artist:" + artistID, "library:mixed", "book:" + bookID,
		"show:" + showID, "episode:" + episodeID, "book_progress:" + bookID, "episode_progress:" + episodeID} {
		if !seen[want] {
			t.Errorf("full snapshot lacks %s", want)
		}
	}
	if seen["book:"+albumID] || seen["album:"+bookID] || seen["music_track:"+bookTrackID] || seen["music_track:"+bookID] || seen["book:"+showID] || seen["show:"+bookID] {
		t.Errorf("an id appears under another kind in sync")
	}
	trackChanges, trackCursor := mediaSync(t, dev.Client, "music_track,album")
	for _, c := range trackChanges {
		if c.S("kind") != "music_track" && c.S("kind") != "album" {
			t.Errorf("sync kinds=music_track,album returned %s", c.S("kind"))
		}
	}
	if len(trackChanges) == 0 {
		t.Errorf("sync kinds=music_track,album returned nothing")
	}
	dev.Get(t, "/v1/sync?kinds=book&cursor="+url.QueryEscape(trackCursor)).WantProblem(410, "cursor_expired")
	dev.Get(t, "/v1/sync?kinds=music_track,album&cursor="+url.QueryEscape(trackCursor)).Want(200)
	for _, kind := range []string{"book", "show", "episode"} {
		kc, _ := mediaSync(t, dev.Client, kind)
		if len(kc) == 0 {
			t.Errorf("sync kinds=%s returned nothing", kind)
		}
		for _, c := range kc {
			if c.S("kind") != kind {
				t.Errorf("sync kinds=%s returned %s", kind, c.S("kind"))
				break
			}
		}
	}

	h.Step("ids are not interchangeable between kinds")
	notFound := func(method, path string, body any) {
		t.Helper()
		var r *harness.Resp
		switch method {
		case "GET":
			r = dev.Get(t, path)
		case "PUT":
			r = dev.Put(t, path, body, harness.IfNoneMatch("*"))
		case "POST":
			r = dev.Post(t, path, body)
		}
		if r.Status != 404 || r.Code() != "not_found" {
			t.Errorf("%s %s with an id of another kind: %d %s, want 404 not_found", method, path, r.Status, r.Code())
		}
	}
	for _, p := range []string{"/v1/albums/" + bookID, "/v1/artists/" + bookID, "/v1/music/tracks/" + bookID, "/v1/shows/" + bookID, "/v1/episodes/" + bookID,
		"/v1/music/tracks/" + bookTrackID + "/audio", "/v1/episodes/" + bookTrackID + "/audio", "/v1/music/tracks/" + bookTrackID + "/representations",
		"/v1/books/" + albumID, "/v1/books/" + musicTrackID, "/v1/tracks/" + musicTrackID + "/audio", "/v1/books/" + musicTrackID + "/representations",
		"/v1/shows/" + albumID, "/v1/episodes/" + musicTrackID, "/v1/me/progress/" + albumID} {
		notFound("GET", p, nil)
	}
	for _, p := range []string{"/v1/books/" + episodeID, "/v1/music/tracks/" + episodeID, "/v1/tracks/" + episodeID + "/audio", "/v1/albums/" + showID} {
		notFound("GET", p, nil)
	}
	notFound("PUT", "/v1/me/progress/"+albumID, map[string]any{"track_id": musicTrackID, "position_ms": 1, "media_revision": mtracks[0].S("audio_version"), "completed": false})
	notFound("POST", "/v1/me/bookmarks", map[string]any{"book_id": albumID, "track_id": musicTrackID, "position_ms": 1, "media_revision": mtracks[0].S("audio_version"), "label": "x"})
	for _, item := range []map[string]any{
		{"kind": "book", "id": albumID, "profile": "original"},
		{"kind": "album", "id": bookID, "profile": "original"},
		{"kind": "music_track", "id": bookTrackID, "profile": "original"},
		{"kind": "episode", "id": musicTrackID, "profile": "original"},
	} {
		notFound("POST", "/v1/me/downloads", map[string]any{"items": []any{item}})
	}
	if r := dev.Put(t, "/v1/me/favourites/music_track/"+bookID, nil); r.Status != 404 {
		t.Errorf("favourite music_track with a book id: %d %s", r.Status, r.Code())
	}
}
