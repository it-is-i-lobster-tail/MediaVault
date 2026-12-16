//go:build neptone_system

package e2e

import (
	"bytes"
	"fmt"
	"image/jpeg"
	"net/url"
	"slices"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(2, "music", parallel, s02Music) }

func s02Music(h *harness.H) {
	t := h.T
	acct, dev := h.Listener(t, "s02", "music-main")
	synthetic := h.Env.FixtureSet == "synthetic"

	h.Step("browse: artists, albums, genres, tracks; strong ETags with 304")
	artists := pages(t, dev.Client, "/v1/artists", "artists")
	albums := pages(t, dev.Client, "/v1/albums", "albums")
	genres := pages(t, dev.Client, "/v1/genres", "genres")
	tracks := pages(t, dev.Client, "/v1/music/tracks", "tracks")
	if len(artists) == 0 || len(albums) == 0 || len(tracks) == 0 {
		t.Fatalf("empty music catalog: %d artists %d albums %d tracks", len(artists), len(albums), len(tracks))
	}
	h.Logf("catalog: %d artists, %d albums, %d genres, %d tracks", len(artists), len(albums), len(genres), len(tracks))
	sum := 0
	for _, a := range albums {
		if a.S("library_id") != "music-main" {
			t.Errorf("album %s from library %q leaked into a music-main-only account", a.S("id"), a.S("library_id"))
		}
		sum += int(a.N("track_count"))
	}
	if sum != len(tracks) {
		t.Errorf("album track counts sum to %d, track list has %d", sum, len(tracks))
	}
	first := dev.Get(t, "/v1/albums?limit=2").Want(200)
	if first.ETag() == "" {
		t.Errorf("catalog list without a strong ETag")
	} else {
		dev.Get(t, "/v1/albums?limit=2", harness.IfNoneMatch(first.ETag())).Want(304)
	}
	if next := first.M().S("next_cursor"); next != "" && len(albums) > 2 {
		second := dev.Get(t, "/v1/albums?limit=2&cursor="+url.QueryEscape(next)).Want(200).M()
		if len(second.Ms("albums")) == 0 || second.S("albums.0.id") == first.M().S("albums.0.id") {
			t.Errorf("second page repeats the first")
		}
	}
	dev.Get(t, "/v1/albums?limit=2&cursor=not-a-cursor!", harness.Invalid()).WantProblem(400, "invalid_request")

	var matrix harness.M
	if synthetic {
		matrix = mediaAlbum(t, dev.Client, "", albumFormatMatrix)
		comp := mediaAlbum(t, dev.Client, "compilation=true", albumCompilation)
		if !comp.B("compilation") || comp.S("album_artist.name") != "Various Artists" || comp.N("disc_count") != 2 {
			t.Errorf("compilation album: %v", comp)
		}
		if matrix.N("track_count") != 7 || matrix.S("musicbrainz.release_id") != "00000000-0000-4000-8000-0000000000a1" || matrix.IsNull("artwork_hash") {
			t.Errorf("format matrix album: %v", matrix)
		}
	} else {
		matrix = albums[0]
	}
	detail := dev.Get(t, "/v1/albums/"+matrix.S("id")).Want(200)
	dev.Get(t, "/v1/albums/"+matrix.S("id"), harness.IfNoneMatch(detail.ETag())).Want(304)
	dm := detail.M()
	albumTracks := dm.Ms("tracks")
	for i := 1; i < len(albumTracks); i++ {
		a, b := albumTracks[i-1], albumTracks[i]
		if a.N("disc_number") > b.N("disc_number") || (a.N("disc_number") == b.N("disc_number") && a.N("track_number") > b.N("track_number")) {
			t.Errorf("album tracks not in disc/track order at %d", i)
		}
	}
	artistID := dm.S("album.album_artist.id")
	ad := dev.Get(t, "/v1/artists/"+artistID).Want(200).M()
	found := false
	for _, a := range ad.Ms("albums") {
		found = found || a.S("id") == matrix.S("id")
	}
	if !found {
		t.Errorf("artist %s does not list album %s", artistID, matrix.S("id"))
	}
	byAlbum := pages(t, dev.Client, "/v1/music/tracks?album="+matrix.S("id"), "tracks")
	if len(byAlbum) != len(albumTracks) {
		t.Errorf("tracks?album= returned %d, album detail %d", len(byAlbum), len(albumTracks))
	}
	one := dev.Get(t, "/v1/music/tracks/"+albumTracks[0].S("id")).Want(200).M()
	if one.S("audio_version") != albumTracks[0].S("audio_version") || one.S("album.id") != matrix.S("id") {
		t.Errorf("track detail disagrees with album detail: %v", one)
	}
	dev.Get(t, "/v1/music/tracks/"+strings.Repeat("0", 32)).WantProblem(404, "not_found")

	h.Step("search: tracks, albums and artists by FTS prefix, filtered by kind")
	q := "Ton"
	if !synthetic {
		q = strings.Fields(albumTracks[0].S("title"))[0]
	}
	res := dev.Get(t, "/v1/search?q="+url.QueryEscape(q)+"&kinds=music_track").Want(200).M().Ms("results")
	if len(res) == 0 {
		t.Errorf("search %q found no tracks", q)
	}
	for _, r := range res {
		// Real names: FTS also matches album and artist fields, so only the
		// synthetic set (unique words per title) checks the title itself.
		if r.S("kind") != "music_track" || (synthetic && !strings.Contains(strings.ToLower(r.S("track.title")), strings.ToLower(q))) {
			t.Errorf("search %q kinds=music_track returned %s %q", q, r.S("kind"), r.S("track.title"))
		}
	}
	albumQ := strings.Fields(matrix.S("title"))[0]
	ar := dev.Get(t, "/v1/search?q="+url.QueryEscape(albumQ)+"&kinds=album,artist").Want(200).M().Ms("results")
	hit := false
	for _, r := range ar {
		if r.S("kind") != "album" && r.S("kind") != "artist" {
			t.Errorf("kinds=album,artist returned %s", r.S("kind"))
		}
		hit = hit || r.S("album.id") == matrix.S("id")
	}
	if !hit {
		t.Errorf("search %q did not find album %q", albumQ, matrix.S("title"))
	}
	dev.Get(t, "/v1/search?q=", harness.Invalid()).WantProblem(400, "invalid_request")

	h.Step("artwork at every size: immutable, content-addressed, never upscaled")
	art := matrix.S("artwork_hash")
	if art == "" {
		for _, a := range albums {
			if a.S("artwork_hash") != "" {
				art = a.S("artwork_hash")
				break
			}
		}
	}
	if art == "" {
		t.Errorf("no album carries artwork")
	} else {
		prev := 1 << 30
		for _, size := range []int{1200, 600, 300, 96} {
			r := dev.Get(t, fmt.Sprintf("/v1/artwork/%s?size=%d", art, size)).Want(200)
			if r.Header.Get("Content-Type") != "image/jpeg" || r.ETag() != fmt.Sprintf("%s-%d", art, size) || !strings.Contains(r.Header.Get("Cache-Control"), "immutable") {
				t.Errorf("artwork %d: type %q etag %q cache %q", size, r.Header.Get("Content-Type"), r.Header.Get("ETag"), r.Header.Get("Cache-Control"))
			}
			cfg, e := jpeg.DecodeConfig(bytes.NewReader(r.Body))
			if e != nil {
				t.Errorf("artwork %d is not a JPEG: %v", size, e)
				continue
			}
			edge := max(cfg.Width, cfg.Height)
			if edge > size || edge > prev {
				t.Errorf("artwork size=%d is %dx%d", size, cfg.Width, cfg.Height)
			}
			prev = edge
			dev.Get(t, fmt.Sprintf("/v1/artwork/%s?size=%d", art, size), harness.IfNoneMatch(r.ETag())).Want(304)
		}
		dev.Get(t, "/v1/artwork/"+art+"?size=500", harness.Invalid()).WantProblem(400, "invalid_request")
		dev.Get(t, "/v1/artwork/"+strings.Repeat("ab", 32)).WantProblem(404, "not_found")
		_, books := h.Listener(t, "s02-books", "books-main")
		books.Get(t, "/v1/artwork/"+art).WantProblem(404, "not_found")
	}

	h.Step("ranged playback of every codec, bytes identical to the library file")
	byCodec := map[string]harness.M{}
	for _, tr := range tracks {
		if _, ok := byCodec[tr.S("codec")]; !ok || (synthetic && tr.S("album.id") == matrix.S("id")) {
			byCodec[tr.S("codec")] = tr
		}
	}
	if synthetic {
		for _, c := range []string{"flac", "mp3", "vorbis", "opus", "aac", "alac", "pcm"} {
			if byCodec[c] == nil {
				t.Errorf("no %s track in the catalog (codecs %v)", c, keys(byCodec))
			}
		}
	}
	files := map[string]string{"flac": "01 Tone FLAC.flac", "mp3": "02 Tone MP3.mp3", "vorbis": "03 Tone Vorbis.ogg", "opus": "04 Tone Opus.opus", "aac": "05 Tone AAC.m4a", "alac": "06 Tone ALAC.m4a", "pcm": "07 Tone WAV.wav"}
	for _, codec := range keys(byCodec) {
		tr := byCodec[codec]
		container := map[string]string{"flac": "flac", "mp3": "mp3", "vorbis": "ogg", "opus": "ogg", "aac": "m4a", "alac": "m4a", "pcm": "wav"}[codec]
		path := "/v1/music/tracks/" + tr.S("id") + "/audio"
		body := mediaCheckOriginal(t, dev.Client, path, tr.S("audio_version"), container)
		if synthetic && tr.S("album.id") == matrix.S("id") {
			disk := h.FileSHA256(h.MediaPath("music-main/Synthetic Artist/Format Matrix/" + files[codec]))
			if sha(body) != disk {
				t.Errorf("%s: served bytes differ from the library file", codec)
			}
		}
		dev.Get(t, path+"?version="+tr.S("audio_version"), harness.Range("bytes=0-0")).Want(206)
		dev.Get(t, path+"?version="+strings.Repeat("0", 64)).WantProblem(409, "media_revision_changed")
	}

	h.Step("playlists: create, add, stale writes, reorder, remove, rename, idempotent replay, delete")
	ids := make([]string, 0, len(albumTracks))
	for _, tr := range albumTracks {
		ids = append(ids, tr.S("id"))
	}
	if len(ids) < 3 && !synthetic {
		for _, tr := range pages(t, dev.Client, "/v1/music/tracks?library=music-main", "tracks") {
			if len(ids) < 3 && !slices.Contains(ids, tr.S("id")) {
				ids = append(ids, tr.S("id"))
			}
		}
	}
	if len(ids) < 3 {
		t.Fatalf("need three tracks for the playlist steps, have %d", len(ids))
	}
	name := "S02 " + harness.Unique("list")
	cr := dev.Post(t, "/v1/me/playlists", map[string]any{"name": name, "description": "system test", "track_ids": ids[:2]}).Want(201)
	pl := cr.M()
	pid, rev0 := pl.S("id"), pl.S("revision")
	if cr.Header.Get("Location") == "" || cr.ETag() != rev0 || pl.N("item_count") != 2 || len(pl.Ms("entries")) != 2 {
		t.Errorf("created playlist: location %q etag %q body %v", cr.Header.Get("Location"), cr.Header.Get("ETag"), pl)
	}
	dev.Post(t, "/v1/me/playlists/"+pid+"/items", map[string]any{"track_ids": ids[2:3]}).WantProblem(428, "precondition_required")
	add := dev.Post(t, "/v1/me/playlists/"+pid+"/items", map[string]any{"track_ids": ids[2:3], "index": 0}, harness.IfMatch(rev0)).Want(200).M()
	rev1 := add.S("revision")
	if rev1 == rev0 || len(add.Ms("entries")) != 3 || add.S("entries.0.track_id") != ids[2] {
		t.Errorf("insert at index 0: %v", add)
	}
	dev.Post(t, "/v1/me/playlists/"+pid+"/items", map[string]any{"track_ids": ids[:1]}, harness.IfMatch(rev0)).WantProblem(412, "stale_revision")
	entries := add.Ms("entries")
	eids := []string{entries[2].S("entry_id"), entries[0].S("entry_id"), entries[1].S("entry_id")}
	dev.Put(t, "/v1/me/playlists/"+pid+"/items/order", map[string]any{"entry_ids": eids[:2]}, harness.IfMatch(rev1)).WantProblem(409, "playlist_order_mismatch")
	ord := dev.Put(t, "/v1/me/playlists/"+pid+"/items/order", map[string]any{"entry_ids": eids}, harness.IfMatch(rev1)).Want(200).M()
	var got []string
	for _, e := range ord.Ms("entries") {
		got = append(got, e.S("entry_id"))
	}
	if !slices.Equal(got, eids) {
		t.Errorf("reorder: %v, want %v", got, eids)
	}
	rev2 := ord.S("revision")
	key := harness.UUID()
	rm := dev.Post(t, "/v1/me/playlists/"+pid+"/items/remove", map[string]any{"entry_ids": eids[:1]}, harness.IfMatch(rev2), harness.Idem(key)).Want(200)
	rev3 := rm.M().S("revision")
	replay := dev.Post(t, "/v1/me/playlists/"+pid+"/items/remove", map[string]any{"entry_ids": eids[:1]}, harness.IfMatch(rev2), harness.Idem(key)).Want(200)
	if replay.Header.Get("Idempotent-Replayed") != "true" || replay.M().S("revision") != rev3 {
		t.Errorf("idempotent replay: header %q revision %q want %q", replay.Header.Get("Idempotent-Replayed"), replay.M().S("revision"), rev3)
	}
	dev.Post(t, "/v1/me/playlists/"+pid+"/items/remove", map[string]any{"entry_ids": eids[1:2]}, harness.IfMatch(rev3), harness.Idem(key)).WantProblem(422, "idempotency_key_reused")
	cur := dev.Get(t, "/v1/me/playlists/"+pid).Want(200)
	if cur.ETag() != rev3 || len(cur.M().Ms("entries")) != 2 {
		t.Errorf("playlist after one remove (replayed): etag %q entries %d", cur.ETag(), len(cur.M().Ms("entries")))
	}
	ren := dev.Put(t, "/v1/me/playlists/"+pid, map[string]any{"name": name + " renamed", "description": "renamed"}, harness.IfMatch(rev3)).Want(200).M()
	if ren.S("name") != name+" renamed" || len(ren.Ms("entries")) != 2 {
		t.Errorf("rename: %v", ren)
	}
	listed := false
	for _, p := range pages(t, dev.Client, "/v1/me/playlists?sort=updated", "playlists") {
		listed = listed || (p.S("id") == pid && p.S("revision") == ren.S("revision"))
	}
	if !listed {
		t.Errorf("playlist %s not listed with its latest revision", pid)
	}
	sr := dev.Get(t, "/v1/search?q="+url.QueryEscape("renamed")+"&kinds=playlist").Want(200).M().Ms("results")
	if len(sr) == 0 || sr[0].S("playlist.id") != pid {
		t.Errorf("own playlist not found by search: %v", sr)
	}
	_, other := h.Listener(t, "s02-other", "music-main")
	other.Get(t, "/v1/me/playlists/"+pid).WantProblem(404, "not_found")
	if r := other.Get(t, "/v1/search?q=renamed&kinds=playlist").Want(200).M().Ms("results"); len(r) != 0 {
		t.Errorf("another account's search sees the playlist: %v", r)
	}
	dev.Delete(t, "/v1/me/playlists/"+pid, harness.IfMatch(ren.S("revision"))).Want(204)
	dev.Get(t, "/v1/me/playlists/"+pid).WantProblem(404, "not_found")
	_ = acct
}
