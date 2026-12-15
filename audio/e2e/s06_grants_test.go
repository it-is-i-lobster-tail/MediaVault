//go:build neptone_system

package e2e

import (
	"net/url"
	"slices"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(6, "grants", parallel, s06Grants) }

// s06Grants: per-library isolation on a library that holds audiobooks and
// music, and grant changes propagating through /v1/sync and live streams.
func s06Grants(h *harness.H) {
	t := h.T

	h.Step("two accounts: A holds the mixed library, B only books-main")
	acctA, devA := h.Listener(t, "s06a", "mixed")
	acctB, devB := h.Listener(t, "s06b", "books-main")

	h.Step("A sees both media kinds of the mixed library")
	meA := devA.Get(t, "/v1/me").Want(200).M()
	if g := meA.Ms("grants"); len(g) != 1 || g[0].S("library_id") != "mixed" {
		t.Fatalf("A grants %v, want exactly mixed", meA.L("grants"))
	}
	if k := sorted(strs(meA.L("grants.0.media_kinds"))); !slices.Equal(k, []string{"audiobook", "music"}) {
		t.Errorf("/v1/me media_kinds for mixed %v, want [audiobook music]", k)
	}
	if libs := devA.Get(t, "/v1/libraries").Want(200).M().Ms("libraries"); len(libs) != 1 || libs[0].S("id") != "mixed" {
		t.Errorf("A /v1/libraries %v", libs)
	}
	// The first book and music track of mixed, whatever the fixture set.
	var book, track harness.M
	if bs := mediaLegacyPages(t, devA.Client, "/v1/books", "library=mixed", "books"); len(bs) > 0 {
		book = bs[0]
	}
	if ts := pages(t, devA.Client, "/v1/music/tracks?library=mixed", "tracks"); len(ts) > 0 {
		track = ts[0]
	}
	if book == nil || track == nil {
		t.Fatalf("A cannot see the mixed library's book (%v) or track (%v)", book != nil, track != nil)
	}
	bookID, trackID := book.S("id"), track.S("id")
	detail := devA.Get(t, "/v1/books/"+bookID).Want(200).M()
	bookTrack := detail.S("tracks.0.id")
	if bookTrack == "" {
		t.Fatalf("mixed book has no tracks: %v", detail)
	}
	devA.Get(t, "/v1/tracks/"+bookTrack+"/audio", harness.Range("bytes=0-99")).Want(206)
	devA.Get(t, "/v1/music/tracks/"+trackID+"/audio", harness.Range("bytes=0-99")).Want(206)

	h.Step("B cannot see, search, stream or write state for anything in mixed")
	for _, p := range []string{"/v1/books/" + bookID, "/v1/music/tracks/" + trackID, "/v1/tracks/" + bookTrack + "/audio",
		"/v1/music/tracks/" + trackID + "/audio", "/v1/books/" + bookID + "/representations", "/v1/music/tracks/" + trackID + "/representations",
		"/v1/me/progress/" + bookID, "/v1/albums/" + track.S("album.id")} {
		devB.Get(t, p).WantProblem(404, "not_found")
	}
	devB.Put(t, "/v1/me/progress/"+bookID, map[string]any{"track_id": bookTrack, "position_ms": 100, "media_revision": detail.S("tracks.0.media_revision"), "completed": false},
		harness.IfNoneMatch("*")).WantProblem(404, "not_found")
	devB.Put(t, "/v1/me/favourites/music_track/"+trackID, nil).WantProblem(404, "not_found")
	for _, q := range []string{book.S("title"), track.S("title")} {
		for _, r := range devB.Get(t, "/v1/search?q="+url.QueryEscape(q)).Want(200).M().Ms("results") {
			if r.S("book.id") == bookID || r.S("track.id") == trackID {
				t.Errorf("B's search for %q returns %s from an ungranted library", q, r.S("kind"))
			}
		}
	}
	for _, b := range mediaLegacyPages(t, devB.Client, "/v1/books", "", "books") {
		if b.S("id") == bookID {
			t.Errorf("B's book listing includes the mixed book")
		}
	}
	for _, tr := range pages(t, devB.Client, "/v1/music/tracks", "tracks") {
		if tr.S("id") == trackID {
			t.Errorf("B's track listing includes the mixed track")
		}
	}
	snapB := syncAll(t, devB.Client, "", "")
	if !snapB.Snapshot {
		t.Errorf("sync without a cursor is not a full snapshot")
	}
	if snapB.find("music_track", trackID) != nil || snapB.find("book", bookID) != nil || snapB.find("library", "mixed") != nil {
		t.Errorf("B's snapshot leaks mixed items")
	}
	if c := snapB.find("library", "books-main"); c == nil || c.S("op") != "upsert" {
		t.Errorf("B's snapshot lacks its own library grant: %v", c)
	}

	h.Step("granting B the mixed library propagates through sync")
	h.Grant(t, acctB, "books-main", "mixed")
	dB := syncAll(t, devB.Client, snapB.Cursor, "")
	if c := dB.find("library", "mixed"); c == nil || c.S("op") != "upsert" || c.S("reason") != "access_granted" {
		t.Errorf("B's delta after the grant: library change %v", c)
	}
	if c := dB.find("music_track", trackID); c == nil || c.S("op") != "upsert" || c.S("reason") != "access_granted" || c.S("item.track.id") != trackID {
		t.Errorf("B's delta after the grant: track change %v", c)
	}
	if c := dB.find("book", bookID); c == nil || c.S("op") != "upsert" || c.S("reason") != "access_granted" || c.S("item.book.id") != bookID {
		t.Errorf("B's delta after the grant: book change %v", c)
	}
	devB.Get(t, "/v1/books/"+bookID).Want(200)
	devB.Get(t, "/v1/music/tracks/"+trackID).Want(200)

	h.Step("removing A's grant cuts A's stream and removes the items through sync")
	snapA := syncAll(t, devA.Client, "", "")
	if snapA.find("music_track", trackID) == nil || snapA.find("book", bookID) == nil {
		t.Fatalf("A's snapshot lacks the mixed track or book")
	}
	cut, total, got := streamCut(t, devA.Client, "/v1/music/tracks/"+trackID+"/audio", func() { h.Grant(t, acctA) })
	h.Logf("stream during grant removal: %d of %d bytes, cut observed on the wire: %v", got, total, cut)
	if !cut && h.Env.Full && total > 8<<20 {
		t.Errorf("a %d-byte stream completed after the grant was removed", total)
	}
	devA.Get(t, "/v1/music/tracks/"+trackID+"/audio", harness.Range("bytes=100-199")).WantProblem(404, "not_found")
	devA.Get(t, "/v1/tracks/"+bookTrack+"/audio", harness.Range("bytes=100-199")).WantProblem(404, "not_found")
	devA.Get(t, "/v1/books/"+bookID).WantProblem(404, "not_found")
	if g := devA.Get(t, "/v1/me").Want(200).M().L("grants"); len(g) != 0 {
		t.Errorf("A still has grants %v", g)
	}
	dA := syncAll(t, devA.Client, snapA.Cursor, "")
	if c := dA.find("library", "mixed"); c == nil || c.S("op") != "delete" || c.S("reason") != "access_revoked" {
		t.Errorf("A's delta after revocation: library change %v", c)
	}
	if c := dA.find("music_track", trackID); c == nil || c.S("op") != "delete" || c.S("reason") != "access_revoked" || c.Has("item") {
		t.Errorf("A's delta after revocation: track tombstone %v", c)
	}
	if c := dA.find("book", bookID); c == nil || c.S("op") != "delete" || c.S("reason") != "access_revoked" || c.Has("item") {
		t.Errorf("A's delta after revocation: book tombstone %v", c)
	}
	if len(dA.upserts("music_track")) != 0 || len(dA.upserts("book")) != 0 {
		t.Errorf("A's delta still upserts tracks: %v", dA.upserts("music_track"))
	}

	h.Step("B is unaffected by A's grant change")
	devB.Get(t, "/v1/music/tracks/"+trackID+"/audio", harness.Range("bytes=0-99")).Want(206)
	if dB2 := syncAll(t, devB.Client, dB.Cursor, ""); dB2.find("music_track", trackID) != nil || dB2.find("book", bookID) != nil {
		t.Errorf("B received a change for the track after A's revocation: %v", dB2.find("music_track", trackID))
	}

	h.Step("grant changes are audited")
	n := 0
	for _, e := range auditEntries(h, t, "grants", 200) {
		if strings.Contains(e.S("target"), acctA) || strings.Contains(e.S("target"), acctB) {
			n++
		}
	}
	if n < 3 {
		t.Errorf("audit has %d grant entries for %s/%s, want >= 3", n, acctA, acctB)
	}
}
