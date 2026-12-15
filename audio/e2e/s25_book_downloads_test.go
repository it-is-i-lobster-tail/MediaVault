//go:build neptone_system

package e2e

import (
	"fmt"
	"slices"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(25, "book_downloads", parallel, s25BookDownloads) }

// s25BookDownloads: a multi-track book has representations for every track
// and downloads as one file per track in play order; a downloads request is
// all or nothing (one bad item creates nothing) and repeated items answer
// the same download. Items are discovered from the catalog, so it runs on
// either fixture set.
func s25BookDownloads(h *harness.H) {
	t := h.T
	_, dev := h.Listener(t, "s25", "music-main", "books-main")

	h.Step("discover a multi-track book and an album from the catalog")
	var book harness.M
	for _, b := range mediaLegacyPages(t, dev.Client, "/v1/books", "", "books") {
		if b.N("track_count") >= 2 && b.B("available") && (book == nil || b.N("track_count") > book.N("track_count")) {
			book = b
		}
	}
	if book == nil {
		t.Fatal("no available book with two or more tracks in books-main")
	}
	detail := dev.Get(t, "/v1/books/"+book.S("id")).Want(200).M()
	tracks := detail.Ms("tracks")
	n := int(book.N("track_count"))
	if len(tracks) != n {
		t.Fatalf("book %q: track_count %d, detail lists %d tracks", book.S("title"), n, len(tracks))
	}
	var trackIDs []string
	for _, tr := range tracks {
		trackIDs = append(trackIDs, tr.S("id"))
	}
	albums := pages(t, dev.Client, "/v1/albums?library=music-main", "albums")
	if len(albums) == 0 {
		t.Fatal("music-main has no albums")
	}
	album := albums[0]
	h.Logf("book %q (%d tracks), album %q", book.S("title"), n, album.S("title"))

	h.Step("book representations: every track, in play order, with per-profile totals")
	reps := dev.Get(t, "/v1/books/"+book.S("id")+"/representations").Want(200).M()
	if reps.S("book_id") != book.S("id") {
		t.Errorf("representations book_id %q", reps.S("book_id"))
	}
	var repTracks []string
	offered := map[string]int{}
	for _, tr := range reps.Ms("tracks") {
		repTracks = append(repTracks, tr.S("track_id"))
		var profiles []string
		for _, r := range tr.Ms("representations") {
			profiles = append(profiles, r.S("profile"))
			offered[r.S("profile")]++
			if r.S("profile") == "original" && (!r.B("ready") || r.S("sha256") != tr.S("media_revision")) {
				t.Errorf("track %s original: ready %v sha256 %s, want ready with the media revision %s", tr.S("track_id"), r.B("ready"), r.S("sha256"), tr.S("media_revision"))
			}
		}
		if !slices.Contains(profiles, "original") || !slices.Contains(profiles, "24") {
			t.Errorf("track %s profiles %v, want original and 24 at least", tr.S("track_id"), profiles)
		}
	}
	if !slices.Equal(repTracks, trackIDs) {
		t.Errorf("representation tracks %v, want the book's tracks in play order %v", repTracks, trackIDs)
	}
	totals := map[string]harness.M{}
	for _, tot := range reps.Ms("totals") {
		totals[tot.S("profile")] = tot
	}
	for p, cnt := range offered {
		tot := totals[p]
		if tot == nil {
			t.Errorf("no total for profile %s", p)
			continue
		}
		if int(tot.N("total_tracks")) != cnt {
			t.Errorf("total %s: total_tracks %v, %d tracks offer it", p, tot.N("total_tracks"), cnt)
		}
	}
	if o := totals["original"]; o == nil || int(o.N("ready_tracks")) != n {
		t.Errorf("original total %v, want %d ready tracks", o, n)
	}

	h.Step("a downloads request with one unknown item creates nothing")
	before := s25Downloads(h, dev)
	bogus := []map[string]any{
		{"kind": "book", "id": book.S("id"), "profile": "24"},
		{"kind": "album", "id": album.S("id"), "profile": "24"},
		{"kind": "album", "id": fmt.Sprintf("%032x", time.Now().UnixNano()), "profile": "24"},
	}
	dev.Post(t, "/v1/me/downloads", map[string]any{"items": bogus}).WantProblem(404, "not_found")
	// An item of the wrong kind (a book id as an album) is refused the same way.
	dev.Post(t, "/v1/me/downloads", map[string]any{"items": []map[string]any{bogus[0], {"kind": "album", "id": book.S("id"), "profile": "24"}}}).WantProblem(404, "not_found")
	after := s25Downloads(h, dev)
	if len(after) != len(before) {
		t.Errorf("a refused request changed the device's downloads: %d before, %d after", len(before), len(after))
	}
	for _, d := range after {
		if (d.S("item_id") == book.S("id") || d.S("item_id") == album.S("id")) && d.S("profile") == "24" {
			t.Errorf("a refused request left a download behind: %v", d)
		}
	}

	h.Step("a valid request: repeated items answer one download; the book expands to one file per track")
	items := []map[string]any{bogus[0], bogus[1], bogus[0]}
	created := dev.Post(t, "/v1/me/downloads", map[string]any{"items": items}, harness.Idem(harness.UUID())).Want(201).M().Ms("downloads")
	if len(created) != 3 {
		t.Fatalf("created %d downloads for 3 items", len(created))
	}
	if created[0].S("id") != created[2].S("id") || created[0].S("id") == created[1].S("id") {
		t.Errorf("repeated item ids %s, %s, %s: want the first and third equal, the second different", created[0].S("id"), created[1].S("id"), created[2].S("id"))
	}
	bd := created[0]
	if bd.S("kind") != "book" || int(bd.N("files_total")) != n || len(bd.Ms("files")) != n {
		t.Fatalf("book download: kind %s, files_total %v, %d files, want %d", bd.S("kind"), bd.N("files_total"), len(bd.Ms("files")), n)
	}
	var fileItems []string
	for i, f := range bd.Ms("files") {
		fileItems = append(fileItems, f.S("item_id"))
		if f.S("kind") != "book_track" || int(f.N("ordinal")) != i {
			t.Errorf("book file %d: kind %s ordinal %v", i, f.S("kind"), f.N("ordinal"))
		}
	}
	if !slices.Equal(fileItems, trackIDs) {
		t.Errorf("book download files %v, want the tracks in play order %v", fileItems, trackIDs)
	}
	ready := mediaWaitDownload(t, dev.Client, bd.S("id"), 4*time.Minute, "ready", mediaReady)
	var total int64
	for _, f := range ready.Ms("files") {
		r := dev.Get(t, f.S("url")).Want(200)
		if sha(r.Body) != f.S("sha256") || int64(f.N("bytes")) != int64(len(r.Body)) {
			t.Errorf("book file %s: sha %s bytes %d, plan says %s %v", f.S("file_id"), sha(r.Body), len(r.Body), f.S("sha256"), f.N("bytes"))
		}
		total += int64(len(r.Body))
	}
	if int64(ready.N("bytes")) != total {
		t.Errorf("book download bytes %v, files sum to %d", ready.N("bytes"), total)
	}

	h.Step("clean up")
	for _, id := range []string{created[0].S("id"), created[1].S("id")} {
		dev.Delete(t, "/v1/me/downloads/"+id).Want(200, 204)
	}
}

// s25Downloads lists every download of the calling device.
func s25Downloads(h *harness.H, dev *harness.Device) []harness.M {
	return pages(h.T, dev.Client, "/v1/me/downloads", "downloads")
}
