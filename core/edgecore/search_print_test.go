package edgecore

import (
	"errors"
	"net/url"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
)

// TestSearchTextNeverPrinted: titles and other fields holding bytes of
// 0xa0 and up (accents, CJK, an emoji) reach the edge in the pages and
// nowhere else: not in the server's logs (every request is logged at
// debug) nor in a refusal's or a failure's body, on the snapshot and the
// change routes alike. Window-sized pieces count, raw or encoded.
func TestSearchTextNeverPrinted(t *testing.T) {
	e := newSearchEnv(t)
	lib := e.library("movies", "vault")
	e.setPolicy(func(p *edge.Policy) { p.Services.Video = searchEdge("") })
	title := "Ça\u00a0été\u4e16\u754c\U0001f3ac"
	other := "\u00ff\u00fe\u2028Überschrift\u00a0Æsir"
	needles := [][]byte{[]byte(title), []byte(other)}
	e.put(e.video, "movie", "a", lib, title, other, other, title)
	e.put(e.video, "movie", "b", lib, other, title)

	ok := func(path string) {
		t.Helper()
		if a := e.get(path, ""); a.status != 200 {
			t.Fatalf("%s: %d %s", path, a.status, a.body)
		}
	}
	ok("/edge/v1/search/video/snapshot")
	ok("/edge/v1/search/video/snapshot?limit=1")
	ok("/edge/v1/search/video/changes?after=0")

	var bodies []string
	refuse := func(path, inm string) {
		t.Helper()
		a := e.get(path, inm)
		if a.status == 200 {
			t.Fatalf("%s: %d %s", path, a.status, a.body)
		}
		bodies = append(bodies, string(a.body))
	}
	snap := e.get("/edge/v1/search/video/snapshot?limit=1", "")
	refuse("/edge/v1/search/video/snapshot", snap.header.Get("ETag"))
	refuse("/edge/v1/search/video/snapshot?cursor="+url.QueryEscape("not a cursor"), "")
	refuse("/edge/v1/search/video/changes?after=999999", "")
	refuse("/edge/v1/search/video/changes?after=-1", "")
	e.video.mu.Lock()
	e.video.fail = errors.New("the source failed")
	e.video.mu.Unlock()
	refuse("/edge/v1/search/video/snapshot", "")
	refuse("/edge/v1/search/video/changes?after=0", "")
	e.video.mu.Lock()
	e.video.fail, e.video.ready = nil, false
	e.video.mu.Unlock()
	refuse("/edge/v1/search/video/snapshot", "")
	refuse("/edge/v1/search/video/changes?after=0", "")

	logs := e.logs.String()
	if logs == "" {
		t.Fatal("nothing was logged: the check would prove nothing")
	}
	secrettest.NeverPrinted(t, "logs", logs, needles...)
	for i, b := range bodies {
		secrettest.NeverPrinted(t, "refusal "+string(rune('a'+i)), b, needles...)
	}
}
