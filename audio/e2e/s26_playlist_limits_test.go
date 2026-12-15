//go:build neptone_system

package e2e

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(26, "playlist_limits", parallel, s26PlaylistLimits) }

// s26PlaylistLimits: single-entry moves (items/move) and the per-route body
// limits sized to the documented maxima (a 5000-entry playlist reorder well
// over the default 16 KiB, a 1000-track music queue), with one over each
// bound refused. Tracks come from the catalog.
func s26PlaylistLimits(h *harness.H) {
	t := h.T
	_, dev := h.Listener(t, "s26", "music-main")
	tracks := pages(t, dev.Client, "/v1/music/tracks?library=music-main", "tracks")
	if len(tracks) < 4 {
		t.Fatalf("music-main has %d tracks, want at least 4", len(tracks))
	}
	ids := make([]string, 0, len(tracks))
	for _, tr := range tracks {
		ids = append(ids, tr.S("id"))
	}
	entryIDs := func(p harness.M) []string {
		var out []string
		for _, e := range p.Ms("entries") {
			out = append(out, e.S("entry_id"))
		}
		return out
	}

	h.Step("items/move: an entry moves before or after another; bad anchors are refused")
	small := dev.Post(t, "/v1/me/playlists", map[string]any{"name": harness.Unique("s26 move"), "track_ids": ids[:4]}).Want(201)
	pl, rev := small.M(), small.ETag()
	e := entryIDs(pl)
	move := func(body map[string]any, rev string) *harness.Resp {
		return dev.Post(t, "/v1/me/playlists/"+pl.S("id")+"/items/move", body, harness.IfMatch(rev), harness.Idem(harness.UUID()))
	}
	r := move(map[string]any{"entry_id": e[3], "before": e[0]}, rev).Want(200)
	if got, want := entryIDs(r.M()), []string{e[3], e[0], e[1], e[2]}; !slices.Equal(got, want) {
		t.Errorf("after moving the last entry before the first: %v, want %v", got, want)
	}
	r = move(map[string]any{"entry_id": e[3], "after": e[2]}, r.ETag()).Want(200)
	if got := entryIDs(r.M()); !slices.Equal(got, e) {
		t.Errorf("after moving it back after the third: %v, want %v", got, e)
	}
	if r.M().N("item_count") != 4 {
		t.Errorf("moves changed item_count to %v", r.M().N("item_count"))
	}
	cur := r.ETag()
	move(map[string]any{"entry_id": e[0], "after": e[1]}, rev).WantProblem(412, "stale_revision")
	move(map[string]any{"entry_id": e[0], "before": e[1], "after": e[2]}, cur).WantProblem(400, "invalid_request")
	move(map[string]any{"entry_id": e[0]}, cur).WantProblem(400, "invalid_request")
	move(map[string]any{"entry_id": e[0], "before": e[0]}, cur).WantProblem(400, "invalid_request")
	move(map[string]any{"entry_id": opaqueID(), "before": e[1]}, cur).WantProblem(409, "playlist_entry_missing")
	move(map[string]any{"entry_id": e[0], "before": opaqueID()}, cur).WantProblem(409, "playlist_entry_missing")
	if got := dev.Get(t, "/v1/me/playlists/"+pl.S("id")).Want(200); got.ETag() != cur || !slices.Equal(entryIDs(got.M()), e) {
		t.Errorf("refused moves changed the playlist: %v at %s", entryIDs(got.M()), got.ETag())
	}

	h.Step("a 5000-entry playlist: created and fully reordered in one request each (bodies far over 16 KiB)")
	const maxEntries = 5000
	big := make([]string, maxEntries)
	for i := range big {
		big[i] = ids[i%len(ids)]
	}
	cr := dev.Post(t, "/v1/me/playlists", map[string]any{"name": harness.Unique("s26 big"), "track_ids": big}).Want(201)
	bp := cr.M()
	if bp.N("item_count") != maxEntries || len(bp.Ms("entries")) != maxEntries {
		t.Fatalf("5000-entry playlist: item_count %v, %d entries", bp.N("item_count"), len(bp.Ms("entries")))
	}
	order := entryIDs(bp)
	slices.Reverse(order)
	body, _ := json.Marshal(map[string]any{"entry_ids": order})
	if len(body) <= 16<<10 {
		t.Fatalf("reorder body is only %d bytes", len(body))
	}
	h.Logf("reorder body %d bytes", len(body))
	ro := dev.Put(t, "/v1/me/playlists/"+bp.S("id")+"/items/order", map[string]any{"entry_ids": order}, harness.IfMatch(cr.ETag()), harness.Idem(harness.UUID())).Want(200)
	if got := entryIDs(ro.M()); !slices.Equal(got, order) {
		t.Errorf("reordered playlist differs from the order sent (first %v)", got[:3])
	}
	bigRev := ro.ETag()
	over := append(slices.Clone(order), opaqueID())
	dev.Put(t, "/v1/me/playlists/"+bp.S("id")+"/items/order", map[string]any{"entry_ids": over}, harness.IfMatch(bigRev), harness.Invalid()).WantProblem(400, "invalid_request")
	dev.Post(t, "/v1/me/playlists", map[string]any{"name": harness.Unique("s26 over"), "track_ids": append(slices.Clone(big), ids[0])}, harness.Invalid()).WantProblem(400, "invalid_request")
	// A body past the route's 256 KiB bound is refused even when its content is valid.
	padded := padJSON(t, map[string]any{"entry_ids": order}, 260<<10)
	dev.Put(t, "/v1/me/playlists/"+bp.S("id")+"/items/order", nil, harness.Raw(padded, "application/json"), harness.IfMatch(bigRev), harness.Invalid()).WantProblem(400, "invalid_request")
	if got := dev.Get(t, "/v1/me/playlists/"+bp.S("id")).Want(200); got.ETag() != bigRev {
		t.Errorf("refused reorders changed the playlist revision to %s", got.ETag())
	}
	// The default 16 KiB still applies elsewhere: a move padded past it.
	movePad := padJSON(t, map[string]any{"entry_id": order[0], "after": order[1]}, 17<<10)
	dev.Post(t, "/v1/me/playlists/"+bp.S("id")+"/items/move", nil, harness.Raw(movePad, "application/json"), harness.IfMatch(bigRev), harness.Invalid()).WantProblem(400, "invalid_request")
	dev.Delete(t, "/v1/me/playlists/"+bp.S("id"), harness.IfMatch(bigRev)).Want(200, 204)

	h.Step("a 1000-track music queue is stored; 1001 tracks or a body past 64 KiB is refused")
	queue := make([]string, 1000)
	for i := range queue {
		queue[i] = ids[i%len(ids)]
	}
	q := map[string]any{"track_ids": queue, "current_index": 999, "position_ms": 0, "shuffle": false, "repeat": "off"}
	qb, _ := json.Marshal(q)
	if len(qb) <= 16<<10 {
		t.Fatalf("queue body is only %d bytes", len(qb))
	}
	prev := dev.Get(t, "/v1/me/music-queue").Want(200)
	pre := harness.IfNoneMatch("*")
	if prev.ETag() != "" {
		pre = harness.IfMatch(prev.ETag())
	}
	qr := dev.Put(t, "/v1/me/music-queue", q, pre, harness.Idem(harness.UUID())).Want(200)
	if got := qr.M(); len(got.L("track_ids")) != 1000 || got.N("current_index") != 999 {
		t.Errorf("stored queue: %d tracks, current_index %v", len(got.L("track_ids")), got.N("current_index"))
	}
	qrev := qr.ETag()
	q1001 := map[string]any{"track_ids": append(slices.Clone(queue), ids[0]), "current_index": 0, "position_ms": 0, "shuffle": false, "repeat": "off"}
	dev.Put(t, "/v1/me/music-queue", q1001, harness.IfMatch(qrev), harness.Invalid()).WantProblem(400, "invalid_request")
	dev.Put(t, "/v1/me/music-queue", nil, harness.Raw(padJSON(t, q, 65<<10), "application/json"), harness.IfMatch(qrev), harness.Invalid()).WantProblem(400, "invalid_request")
	if got := dev.Get(t, "/v1/me/music-queue").Want(200); got.ETag() != qrev || len(got.M().L("track_ids")) != 1000 {
		t.Errorf("refused queue writes changed the queue: %s, %d tracks", got.ETag(), len(got.M().L("track_ids")))
	}
}

// padJSON encodes v and pads it with trailing spaces (valid JSON whitespace)
// to at least n bytes.
func padJSON(t interface{ Fatal(...any) }, v any, n int) []byte {
	b, e := json.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	var buf bytes.Buffer
	buf.Write(b)
	if len(b) < n {
		buf.WriteString(strings.Repeat(" ", n-len(b)))
	}
	return buf.Bytes()
}

// opaqueID is a random id in the server's OpaqueId format (unknown to it).
func opaqueID() string { return strings.ReplaceAll(harness.UUID(), "-", "") }
