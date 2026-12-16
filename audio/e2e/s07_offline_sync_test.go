//go:build neptone_system

package e2e

import (
	"encoding/base64"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(7, "offline_sync", parallel, s07OfflineSync) }

// queued is one offline action: method, path, body, precondition and the
// Idempotency-Key persisted with it.
type queued struct {
	method, path string
	body         any
	pre          harness.Opt
	key          string
}

func (q queued) send(t testing.TB, c *harness.Client) *harness.Resp {
	t.Helper()
	opts := []harness.Opt{harness.Idem(q.key)}
	if q.body != nil {
		opts = append(opts, harness.JSON(q.body))
	}
	if q.pre != nil {
		opts = append(opts, q.pre)
	}
	return c.Do(t, q.method, q.path, opts...)
}

// s07OfflineSync: an offline client replays its queue with persisted
// Idempotency-Keys after lost responses, nothing applies twice, conflicts
// surface as 412, and an unusable cursor means resnapshot.
func s07OfflineSync(h *harness.H) {
	t := h.T
	acct, dev := h.Listener(t, "s07", "music-main", "books-main", "podcasts")

	h.Step("full snapshot, then an empty delta")
	snap := syncAll(t, dev.Client, "", "")
	if !snap.Snapshot {
		t.Errorf("first page without a cursor is not marked full_snapshot")
	}
	tracks := snap.upserts("music_track")
	if len(tracks) < 10 {
		t.Fatalf("snapshot has %d music tracks, want the whole music-main library", len(tracks))
	}
	for _, lib := range []string{"music-main", "books-main"} {
		if c := snap.find("library", lib); c == nil || c.S("op") != "upsert" {
			t.Errorf("snapshot lacks library %s: %v", lib, c)
		}
	}
	books := pages(t, dev.Client, "/v1/books", "books")
	if n := len(snap.upserts("book")); n != len(books) || n == 0 {
		t.Errorf("snapshot has %d book upserts, the account sees %d books", n, len(books))
	}
	shows := pages(t, dev.Client, "/v1/shows", "shows")
	if n := len(snap.upserts("show")); n != len(shows) || n == 0 {
		t.Errorf("snapshot has %d show upserts, the account sees %d shows", n, len(shows))
	}
	if len(snap.upserts("episode")) == 0 {
		t.Errorf("snapshot has no episodes")
	}
	d0 := syncAll(t, dev.Client, snap.Cursor, "")
	if len(d0.Changes) != 0 {
		t.Errorf("delta right after the snapshot: %d changes", len(d0.Changes))
	}
	if d0.Snapshot {
		t.Errorf("a delta page (cursor from a completed snapshot) is flagged full_snapshot")
	}
	var trackIDs []string
	for id := range tracks {
		trackIDs = append(trackIDs, id)
	}
	trackIDs = sorted(trackIDs)

	h.Step("offline: create a playlist and add tracks; every response is lost, the queue is replayed")
	name := harness.Unique("s07 offline")
	create := queued{method: "POST", path: "/v1/me/playlists", body: map[string]any{"name": name, "track_ids": trackIDs[:2]}, key: harness.UUID()}
	first := create.send(t, dev.Client).Want(201)
	pl := first.M()
	plID, rev := pl.S("id"), first.ETag()
	again := create.send(t, dev.Client).Want(201)
	if again.Header.Get("Idempotent-Replayed") != "true" || again.M().S("id") != plID || again.ETag() != rev {
		t.Errorf("replayed create: replayed=%q id %s etag %s, want the stored response for %s", again.Header.Get("Idempotent-Replayed"), again.M().S("id"), again.ETag(), plID)
	}
	add := queued{method: "POST", path: "/v1/me/playlists/" + plID + "/items", body: map[string]any{"track_ids": trackIDs[2:4]}, pre: harness.IfMatch(rev), key: harness.UUID()}
	r1 := add.send(t, dev.Client).Want(200)
	rev2 := r1.ETag()
	r2 := add.send(t, dev.Client).Want(200)
	if r2.Header.Get("Idempotent-Replayed") != "true" || r2.ETag() != rev2 {
		t.Errorf("replayed add (stale If-Match must not become 412): replayed=%q etag %s want %s", r2.Header.Get("Idempotent-Replayed"), r2.ETag(), rev2)
	}
	fav := queued{method: "PUT", path: "/v1/me/favourites/music_track/" + trackIDs[0], key: harness.UUID()}
	fav.send(t, dev.Client).Want(200, 201, 204)
	fav.send(t, dev.Client).Want(200, 201, 204)

	h.Step("the whole queue replayed once more after reconnecting applies nothing new")
	for _, q := range []queued{create, add, fav} {
		r := q.send(t, dev.Client)
		if r.Status >= 300 {
			t.Errorf("replay of %s %s: %s", q.method, q.path, r)
		}
	}
	got := dev.Get(t, "/v1/me/playlists/"+plID).Want(200)
	if got.M().N("item_count") != 4 || len(got.M().L("entries")) != 4 || got.ETag() != rev2 {
		t.Errorf("playlist after replays: %v items, revision %s; want 4 items at %s", got.M().N("item_count"), got.ETag(), rev2)
	}
	n := 0
	for _, p := range pages(t, dev.Client, "/v1/me/playlists", "playlists") {
		if p.S("name") == name {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d playlists named %q after replays, want 1", n, name)
	}

	h.Step("the same key with a different request is refused")
	reused := create
	reused.body = map[string]any{"name": name + " changed"}
	reused.send(t, dev.Client).WantProblem(422, "idempotency_key_reused")

	h.Step("plays: a replayed batch is stored once; the same play ids in a new batch are duplicates")
	now := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
	var plays []map[string]any
	for i := 0; i < 3; i++ {
		plays = append(plays, map[string]any{"play_id": harness.UUID(), "kind": "music_track", "item_id": trackIDs[i], "started_at": now,
			"played_ms": 2000, "completed": true, "profile": "original", "source": "download"})
	}
	batch := queued{method: "POST", path: "/v1/me/plays", body: map[string]any{"plays": plays}, key: harness.UUID()}
	b1 := batch.send(t, dev.Client).Want(200).M()
	if b1.N("accepted") != 3 || b1.N("duplicates") != 0 || len(b1.L("rejected")) != 0 {
		t.Errorf("first play batch: %v", b1)
	}
	b2 := batch.send(t, dev.Client).Want(200)
	if b2.Header.Get("Idempotent-Replayed") != "true" || b2.M().N("accepted") != 3 {
		t.Errorf("replayed play batch: replayed=%q %v", b2.Header.Get("Idempotent-Replayed"), b2.M())
	}
	fresh := batch
	fresh.key = harness.UUID()
	b3 := fresh.send(t, dev.Client).Want(200).M()
	if b3.N("accepted") != 0 || b3.N("duplicates") != 3 {
		t.Errorf("same plays under a new key: %v, want 0 accepted, 3 duplicates", b3)
	}
	changed := []map[string]any{{}}
	for k, v := range plays[0] {
		changed[0][k] = v
	}
	changed[0]["played_ms"] = 999
	b4 := dev.Post(t, "/v1/me/plays", map[string]any{"plays": changed}, harness.Idem(harness.UUID())).Want(200).M()
	if b4.N("accepted") != 0 || len(b4.Ms("rejected")) != 1 || b4.S("rejected.0.code") != "idempotency_key_reused" {
		t.Errorf("a play id reused with different content: %v", b4)
	}

	h.Step("book progress from two offline devices: the stale replay is a 412, never silently applied")
	dev2 := h.Enroll(t, acct, harness.Unique("s07-tablet"))
	book := dev.Get(t, "/v1/books/"+books[0].S("id")).Want(200).M()
	bt, rv := book.S("tracks.0.id"), book.S("tracks.0.media_revision")
	put := func(c *harness.Client, pos int, pre harness.Opt) *harness.Resp {
		return c.Put(t, "/v1/me/progress/"+book.S("id"), map[string]any{"track_id": bt, "position_ms": pos, "media_revision": rv, "completed": false}, pre, harness.Idem(harness.UUID()))
	}
	p0 := put(dev.Client, 500, harness.IfNoneMatch("*")).Want(200)
	base := p0.ETag()
	p1 := put(dev2.Client, 900, harness.IfMatch(base)).Want(200)
	put(dev.Client, 1500, harness.IfMatch(base)).WantProblem(412, "stale_revision")
	cur := dev.Get(t, "/v1/me/progress/"+book.S("id")).Want(200)
	if cur.M().N("position_ms") != 900 || cur.ETag() != p1.ETag() {
		t.Errorf("progress after the conflict: %v at %s, want 900 at %s", cur.M().N("position_ms"), cur.ETag(), p1.ETag())
	}
	put(dev.Client, 1500, harness.IfMatch(cur.ETag())).Want(200)

	h.Step("more offline state: a book bookmark, episode progress, a bookmark and the queue")
	bm := queued{method: "POST", path: "/v1/me/bookmarks", body: map[string]any{"book_id": book.S("id"), "track_id": bt, "position_ms": 700, "media_revision": rv, "label": "s07 mark"}, key: harness.UUID()}
	bmID := bm.send(t, dev.Client).Want(201).M().S("id")
	if again := bm.send(t, dev.Client).Want(201); again.M().S("id") != bmID {
		t.Errorf("replayed bookmark create made %s, want %s", again.M().S("id"), bmID)
	}
	var eps []harness.M
	for _, sh := range shows {
		if eps = pages(t, dev.Client, "/v1/shows/"+sh.S("id")+"/episodes", "episodes"); len(eps) > 0 {
			break
		}
	}
	if len(eps) == 0 {
		t.Fatalf("no podcast episodes visible")
	}
	ep := eps[0]
	queued{method: "PUT", path: "/v1/me/episodes/" + ep.S("id") + "/progress", body: map[string]any{"edition_id": ep.S("edition_id"), "position_ms": 1200, "completed": false},
		pre: harness.IfNoneMatch("*"), key: harness.UUID()}.send(t, dev.Client).Want(200)
	ebmID := dev.Post(t, "/v1/me/bookmarks", map[string]any{"episode_id": ep.S("id"), "edition_id": ep.S("edition_id"), "position_ms": 300, "label": "s07 episode mark"},
		harness.Idem(harness.UUID())).Want(201).M().S("id")
	dev.Put(t, "/v1/me/queue", map[string]any{"episode_ids": []string{ep.S("id")}}, harness.IfNoneMatch("*"), harness.Idem(harness.UUID())).Want(200)

	h.Step("the delta since the snapshot carries the account-state changes")
	delta := syncAll(t, dev.Client, snap.Cursor, "")
	h.Logf("delta after offline replay: %d changes", len(delta.Changes))
	if delta.Snapshot {
		t.Errorf("the delta is flagged full_snapshot")
	}
	if c := delta.find("book_progress", book.S("id")); c == nil || c.N("item.book_progress.position_ms") != 1500 {
		t.Errorf("delta book_progress for %s: %v, want position 1500", book.S("id"), c)
	}
	if c := delta.find("book_bookmark", bmID); c == nil || c.S("item.book_bookmark.label") != "s07 mark" {
		t.Errorf("delta book_bookmark %s: %v", bmID, c)
	}
	if c := delta.find("episode_progress", ep.S("id")); c == nil || c.N("item.episode_progress.position_ms") != 1200 {
		t.Errorf("delta episode_progress for %s: %v, want position 1200", ep.S("id"), c)
	}
	if c := delta.find("episode_bookmark", ebmID); c == nil || c.S("item.episode_bookmark.label") != "s07 episode mark" {
		t.Errorf("delta episode_bookmark %s: %v", ebmID, c)
	}
	if c := delta.find("episode_queue", "queue"); c == nil || !slices.Equal(strs(c.L("item.episode_queue.episode_ids")), []string{ep.S("id")}) {
		t.Errorf("delta episode_queue: %v", c)
	}
	for _, c := range delta.Changes {
		if c.S("op") == "upsert" && c.O("item") != nil && c.S("item.kind") != c.S("kind") {
			t.Errorf("delta change kind %q carries a %q item", c.S("kind"), c.S("item.kind"))
		}
	}
	dev.Delete(t, "/v1/me/bookmarks/"+bmID).Want(200, 204)
	if c := syncAll(t, dev.Client, delta.Cursor, "").find("book_bookmark", bmID); c == nil || c.S("op") != "delete" || c.S("reason") != "deleted" {
		t.Errorf("deleted bookmark in the next delta: %v, want a delete with reason deleted", c)
	}
	if c := delta.find("playlist", plID); c == nil || c.S("op") != "upsert" || c.S("item.playlist.id") != plID {
		t.Errorf("delta playlist %s: %v, want an upsert carrying the playlist", plID, c)
	}
	if c := delta.find("favourite", "music_track:"+trackIDs[0]); c == nil || c.S("op") != "upsert" || c.S("favourite.id") != trackIDs[0] {
		t.Errorf("delta favourite music_track:%s: %v, want an upsert carrying the favourite", trackIDs[0], c)
	}

	h.Step("410 cursor_expired for unusable cursors, then a resnapshot")
	dev.Get(t, "/v1/sync?kinds=music_track&cursor="+snap.Cursor).WantProblem(410, "cursor_expired")
	// A cursor belongs to the account that received it.
	_, other := h.Listener(t, "s07-other", "music-main", "books-main", "podcasts")
	other.Get(t, "/v1/sync?cursor="+snap.Cursor).WantProblem(410, "cursor_expired")
	dev.Get(t, "/v1/sync?cursor="+base64.RawURLEncoding.EncodeToString([]byte("{}"))).WantProblem(410, "cursor_expired")
	dev.Get(t, "/v1/sync?cursor=AAAA").WantProblem(410, "cursor_expired")
	// Cursors are authenticated: an altered or truncated one is expired.
	raw, e := base64.RawURLEncoding.DecodeString(snap.Cursor)
	if e != nil || len(raw) < 20 {
		t.Fatalf("sync cursor %q is not opaque base64url of a useful length", snap.Cursor)
	}
	for _, alter := range []func([]byte) []byte{
		func(b []byte) []byte { b[len(b)-2] ^= 1; return b }, // payload byte
		func(b []byte) []byte { b[0] ^= 1; return b },        // leading byte
		func(b []byte) []byte { return b[:len(b)/2] },        // truncated
	} {
		c := alter(append([]byte(nil), raw...))
		dev.Get(t, "/v1/sync?cursor="+base64.RawURLEncoding.EncodeToString(c)).WantProblem(410, "cursor_expired")
	}
	re := syncAll(t, dev.Client, "", "")
	if !re.Snapshot || len(re.upserts("music_track")) != len(tracks) {
		t.Errorf("resnapshot: snapshot=%v with %d tracks, want %d", re.Snapshot, len(re.upserts("music_track")), len(tracks))
	}
	k := syncAll(t, dev.Client, "", "music_track")
	for _, c := range k.Changes {
		if c.S("kind") != "music_track" {
			t.Errorf("kinds=music_track returned a %s change", c.S("kind"))
			break
		}
	}
	dev.Get(t, fmt.Sprintf("/v1/sync?kinds=music_track&cursor=%s", k.Cursor)).Want(200)
}
