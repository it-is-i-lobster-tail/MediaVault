//go:build neptone_system

package e2e

import (
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(3, "audiobook", parallel, s03Audiobook) }

func s03Audiobook(h *harness.H) {
	t := h.T
	acct, a := h.Listener(t, "s03", "books-main")
	b := h.Enroll(t, acct, harness.Unique("s03-tablet"))
	synthetic := h.Env.FixtureSet == "synthetic"

	h.Step("list books, book detail with ordered tracks and chapters")
	books := mediaLegacyPages(t, a.Client, "/v1/books", "", "books")
	if len(books) == 0 {
		t.Fatal("no books")
	}
	for _, bk := range books {
		if bk.S("library_id") != "books-main" {
			t.Errorf("book from %q visible to a books-main-only account", bk.S("library_id"))
		}
	}
	var book harness.M
	if synthetic {
		book = mediaBook(t, a.Client, "", bookChaptered)
		two := a.Get(t, "/v1/books/"+mediaBook(t, a.Client, "", bookTwoPart).S("id")).Want(200).M()
		if len(two.Ms("tracks")) != 2 {
			t.Errorf("%s: %d tracks, want 2", bookTwoPart, len(two.Ms("tracks")))
		}
		hits := a.Get(t, "/v1/books?q=chap").Want(200).M().Ms("books")
		if len(hits) != 1 || hits[0].S("id") != book.S("id") {
			t.Errorf("books?q=chap: %v", hits)
		}
	} else {
		book = books[0]
	}
	bid := book.S("id")
	detail := a.Get(t, "/v1/books/"+bid).Want(200).M()
	tracks := detail.Ms("tracks")
	if len(tracks) == 0 {
		t.Fatalf("book %s has no tracks", bid)
	}
	tr := tracks[0]
	chapters := tr.Ms("chapters")
	if synthetic {
		if len(tracks) != 1 || tr.S("codec") != "aac" || len(chapters) != 2 ||
			chapters[0].N("start_ms") != 0 || chapters[0].N("end_ms") != 3000 || chapters[1].N("start_ms") != 3000 || chapters[1].N("end_ms") != 6000 {
			t.Errorf("%s: tracks %d codec %q chapters %v", bookChaptered, len(tracks), tr.S("codec"), chapters)
		}
	}
	for i, c := range chapters {
		if c.N("end_ms") < c.N("start_ms") || c.N("end_ms") > tr.N("duration_ms")+50 || (i > 0 && c.N("start_ms") < chapters[i-1].N("end_ms")) {
			t.Errorf("chapter %d out of order or past the track: %v (duration %v)", i, c, tr.N("duration_ms"))
		}
	}
	a.Get(t, "/v1/books/"+strings.Repeat("0", 32)).WantProblem(404, "not_found")

	h.Step("stream the track with ranges; bytes match media_revision")
	mediaCheckOriginal(t, a.Client, "/v1/tracks/"+tr.S("id")+"/audio", tr.S("media_revision"), map[bool]string{true: "m4b"}[synthetic])

	h.Step("progress: create on A, read on B, conflicting writes give 412, resolution by re-read")
	path := "/v1/me/progress/" + bid
	a.Get(t, path).WantProblem(404, "not_found")
	pos := func(ms int, done bool) map[string]any {
		return map[string]any{"track_id": tr.S("id"), "position_ms": ms, "media_revision": tr.S("media_revision"), "completed": done}
	}
	a.Put(t, path, pos(1000, false)).WantProblem(428, "precondition_required")
	a.Put(t, path, pos(1000, false), harness.IfNoneMatch("*"), harness.IfMatch(strings.Repeat("0", 32))).WantProblem(400, "invalid_request")
	c1 := a.Put(t, path, pos(1000, false), harness.IfNoneMatch("*")).Want(200)
	rev1 := c1.M().S("revision")
	if c1.ETag() != rev1 || c1.M().N("position_ms") != 1000 {
		t.Errorf("create progress: etag %q body %s", c1.Header.Get("ETag"), c1.Body)
	}
	a.Put(t, path, pos(1100, false), harness.IfNoneMatch("*")).WantProblem(412, "stale_revision")
	rb := b.Get(t, path).Want(200)
	if rb.ETag() != rev1 || rb.M().N("position_ms") != 1000 {
		t.Errorf("device B reads %s (etag %q), want position 1000 at %s", rb.Body, rb.ETag(), rev1)
	}
	rev2 := b.Put(t, path, pos(2500, false), harness.IfMatch(rev1)).Want(200).M().S("revision")
	if rev2 == rev1 {
		t.Errorf("revision did not change on write")
	}
	a.Put(t, path, pos(1200, false), harness.IfMatch(rev1)).WantProblem(412, "stale_revision")
	cur := a.Get(t, path).Want(200)
	if cur.ETag() != rev2 || cur.M().N("position_ms") != 2500 {
		t.Errorf("after the conflict A reads %s (etag %q)", cur.Body, cur.ETag())
	}
	rev3 := a.Put(t, path, pos(3500, false), harness.IfMatch(cur.ETag())).Want(200).M().S("revision")
	if got := b.Get(t, path).Want(200).M(); got.N("position_ms") != 3500 || got.S("revision") != rev3 {
		t.Errorf("B after the resolution: %v", got)
	}
	bad := pos(100, false)
	bad["media_revision"] = strings.Repeat("0", 64)
	a.Put(t, path, bad, harness.IfMatch(rev3)).WantProblem(409, "media_revision_changed")
	a.Put(t, path, pos(int(tr.N("duration_ms"))+60000, false), harness.IfMatch(rev3)).WantProblem(400, "invalid_request")
	a.Put(t, path, map[string]any{"track_id": tr.S("id"), "position_ms": 1, "media_revision": tr.S("media_revision"), "completed": false, "extra": 1}, harness.IfMatch(rev3), harness.Invalid()).WantProblem(400, "invalid_request")

	h.Step("continue listening names the chapter at the saved position")
	found := false
	for _, c := range a.Get(t, "/v1/me/continue").Want(200).M().Ms("books") {
		if c.S("book_id") == bid {
			found = true
			if c.N("position.position_ms") != 3500 || !c.B("available") {
				t.Errorf("continue entry: %v", c)
			}
			if synthetic && c.S("chapter") != chapters[1].S("title") {
				t.Errorf("continue chapter %q, want %q", c.S("chapter"), chapters[1].S("title"))
			}
		}
	}
	if !found {
		t.Errorf("book %s missing from /v1/me/continue", bid)
	}

	h.Step("bookmarks: create on A, list on B, validation, private to the account, delete")
	bm := map[string]any{"book_id": bid, "track_id": tr.S("id"), "position_ms": 4200, "media_revision": tr.S("media_revision"), "label": "S03 mark"}
	created := a.Post(t, "/v1/me/bookmarks", bm).Want(201).M()
	if created.S("book_id") != bid || created.N("position_ms") != 4200 || created.S("label") != "S03 mark" {
		t.Errorf("created bookmark: %v", created)
	}
	listed := false
	for _, x := range b.Get(t, "/v1/me/bookmarks").Want(200).M().Ms("bookmarks") {
		listed = listed || x.S("id") == created.S("id")
	}
	if !listed {
		t.Errorf("device B does not see A's bookmark")
	}
	blank := map[string]any{"book_id": bid, "track_id": tr.S("id"), "position_ms": 1, "media_revision": tr.S("media_revision"), "label": "   "}
	a.Post(t, "/v1/me/bookmarks", blank).WantProblem(400, "invalid_request")
	stale := map[string]any{"book_id": bid, "track_id": tr.S("id"), "position_ms": 1, "media_revision": strings.Repeat("0", 64), "label": "x"}
	a.Post(t, "/v1/me/bookmarks", stale).WantProblem(409, "media_revision_changed")
	_, stranger := h.Listener(t, "s03-other", "books-main")
	if l := stranger.Get(t, "/v1/me/bookmarks").Want(200).M().Ms("bookmarks"); len(l) != 0 {
		t.Errorf("another account sees bookmarks: %v", l)
	}
	stranger.Delete(t, "/v1/me/bookmarks/"+created.S("id")).WantProblem(404, "not_found")
	stranger.Get(t, path).WantProblem(404, "not_found")
	b.Delete(t, "/v1/me/bookmarks/"+created.S("id")).Want(204)
	a.Delete(t, "/v1/me/bookmarks/"+created.S("id")).WantProblem(404, "not_found")

	h.Step("book representations: spoken ladder and per-profile totals")
	reps := a.Get(t, "/v1/books/"+bid+"/representations").Want(200).M()
	var profiles []string
	for _, r := range reps.Ms("tracks.0.representations") {
		profiles = append(profiles, r.S("profile"))
		if r.S("profile") == "original" && (!r.B("ready") || r.S("sha256") != tr.S("media_revision")) {
			t.Errorf("original representation: %v", r)
		}
	}
	if len(profiles) == 0 || profiles[0] != "original" {
		t.Errorf("book representations %v do not start with original", profiles)
	}
	for _, p := range profiles {
		if p != "original" && p != "64" && p != "32" && p != "24" {
			t.Errorf("spoken representation with music profile %q", p)
		}
	}
	if len(reps.Ms("totals")) != len(profiles) {
		t.Errorf("totals %d for %d profiles", len(reps.Ms("totals")), len(profiles))
	}
}
