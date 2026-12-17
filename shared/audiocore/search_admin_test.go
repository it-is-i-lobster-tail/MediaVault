package audiocore_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search/feed"
)

type indexStatus struct {
	Index       string  `json:"index"`
	State       string  `json:"state"`
	Ready       bool    `json:"ready"`
	Documents   int64   `json:"documents"`
	Bytes       int64   `json:"bytes"`
	Lag         int64   `json:"lag"`
	BuiltAt     *string `json:"built_at"`
	BuildMS     int64   `json:"build_duration_ms"`
	LastError   *string `json:"last_error"`
	LastErrorAt *string `json:"last_error_at"`
}

// TestSearchIndexAdmin: the status and rebuild routes are for admins
// only, report a building and a ready index, and a rebuild leaves searches
// answering from the old content until the new build is in.
func TestSearchIndexAdmin(t *testing.T) {
	var made []*indexed
	x := audiocoretest.New(t, func() []audiocore.Module {
		m := &indexed{gate: make(chan struct{}), docs: map[feed.Key]string{
			{Kind: "artist", ID: "a1"}: "Ambient Works",
			{Kind: "album", ID: "b1"}:  "Ambient",
		}}
		made = append(made, m)
		return []audiocore.Module{m, &listed{scope: audiocore.ScopeAudiobooks, kinds: []string{"book"}}}
	})
	var mod *indexed
	for _, m := range made {
		if m.app == x.App {
			mod = m
		}
	}
	h := x.Handler()
	listener := x.SignIn(t, "phone", "listener")
	const list = "/v1/admin/system/search-indexes"
	rebuild := func(index string) string { return list + "/" + index + "/rebuild" }
	do := func(c *audiocoretest.Caller, method, target string, code int, out any) {
		t.Helper()
		w := audiocoretest.Serve(h, audiocoretest.Request(c, method, target, "", nil))
		if w.Code != code {
			t.Fatalf("%s %s: %d %s", method, target, w.Code, w.Body)
		}
		if out != nil {
			if e := json.Unmarshal(w.Body.Bytes(), out); e != nil {
				t.Fatalf("%s %s: %v", method, target, e)
			}
		}
	}
	statuses := func() []indexStatus {
		t.Helper()
		var v struct{ Indexes []indexStatus }
		do(x.Admin, "GET", list, 200, &v)
		return v.Indexes
	}
	gauges := func() map[string]int64 {
		t.Helper()
		var v struct{ Gauges map[string]int64 }
		do(x.Admin, "GET", "/v1/admin/metrics", 200, &v)
		return v.Gauges
	}

	// Access: anonymous, a listener, an admin.
	for _, r := range []struct{ method, target string }{{"GET", list}, {"POST", rebuild("music")}} {
		do(nil, r.method, r.target, http.StatusUnauthorized, nil)
		do(listener, r.method, r.target, http.StatusForbidden, nil)
	}
	do(x.Admin, "GET", list+"?limit=1", http.StatusBadRequest, nil)

	// Building: only the scope that runs an index is listed.
	st := statuses()
	if len(st) != 1 || st[0].Index != "music" || st[0].State != "building" || st[0].Ready || st[0].BuiltAt != nil || st[0].LastError != nil {
		t.Fatalf("while building: %+v", st)
	}
	if g := gauges(); g["search_music_ready"] != 0 || g["search_music_building"] != 1 {
		t.Fatalf("gauges while building: %v", g)
	}

	// A scope without an index, and one that does not exist.
	for _, s := range []string{"audiobooks", "podcasts", "video"} {
		do(x.Admin, "POST", rebuild(s), http.StatusNotFound, nil)
	}

	close(mod.gate)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if e := x.App.CatchUpSearch(ctx); e != nil {
		t.Fatal(e)
	}
	st = statuses()
	if len(st) != 1 || st[0].State != "ready" || !st[0].Ready || st[0].Documents != 2 || st[0].Bytes <= 0 || st[0].BuiltAt == nil {
		t.Fatalf("when built: %+v", st)
	}
	if _, e := time.Parse(time.RFC3339, *st[0].BuiltAt); e != nil || len(*st[0].BuiltAt) != len("2026-12-12T09:30:00Z") {
		t.Fatalf("built_at %q", *st[0].BuiltAt)
	}
	if g := gauges(); g["search_music_ready"] != 1 || g["search_music_building"] != 0 || g["search_music_documents"] != 2 || g["search_music_bytes"] != st[0].Bytes {
		t.Fatalf("gauges when built: %v", g)
	}

	// A document the index has not seen, found only by a rebuild, which is
	// held until the gate opens.
	mod.mu.Lock()
	mod.docs[feed.Key{Kind: "album", ID: "b2"}] = "Ambient Two"
	mod.mu.Unlock()
	mod.gate = make(chan struct{})
	var accepted indexStatus
	do(x.Admin, "POST", rebuild("music"), http.StatusAccepted, &accepted)
	if accepted.Index != "music" || !accepted.Ready {
		t.Fatalf("202 body: %+v", accepted)
	}
	deadline := time.Now().Add(10 * time.Second)
	for statuses()[0].State != "building" {
		if time.Now().After(deadline) {
			t.Fatal("the rebuild never started")
		}
		time.Sleep(time.Millisecond)
	}
	var r searchResult
	do(listener, "GET", "/v1/search?scope=music&q=ambient", 200, &r)
	if len(r.Results) != 2 {
		t.Fatalf("search during the rebuild: %+v", r.Results)
	}
	if g := gauges(); g["search_music_ready"] != 1 || g["search_music_building"] != 1 {
		t.Fatalf("gauges during the rebuild: %v", g)
	}
	close(mod.gate)
	if e := x.App.CatchUpSearch(ctx); e != nil {
		t.Fatal(e)
	}
	do(listener, "GET", "/v1/search?scope=music&q=ambient", 200, &r)
	if len(r.Results) != 3 {
		t.Fatalf("search after the rebuild: %+v", r.Results)
	}
	if st := statuses(); st[0].State != "ready" || st[0].Documents != 3 {
		t.Fatalf("after the rebuild: %+v", st)
	}
}
