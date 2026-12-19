package contracttest

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
)

// A plain Idempotency-Key replay through the edge of a response that
// holds something of a service that is off there answers as for a
// missing item; directly, and through the edge with the service on, it
// replays as before.
func TestAtkIdempotentReplayThroughEdge(t *testing.T) {
	x := newAtk(t)
	defer func() { x.f.handler = x.direct }()
	for _, tc := range []struct {
		off          edge.Service
		target, body string
		key          string
	}{
		{edge.Music, "/v1/me/downloads", `{"items":[{"kind":"music_track","id":"` + x.musicTrack + `","profile":"original"}]}`, "1b6a3c5e-1d2f-4a8b-9c0d-1e2f3a4b5c03"},
		{edge.Audiobooks, "/v1/me/bookmarks", fmt.Sprintf(`{"book_id":%q,"track_id":%q,"position_ms":11,"media_revision":%q,"label":"R"}`, x.book, x.bookTrack, x.f.trackDigest), "1b6a3c5e-1d2f-4a8b-9c0d-1e2f3a4b5c04"},
	} {
		x.f.handler = x.direct
		first := x.send(x.l, "POST", tc.target, tc.body, "Idempotency-Key", tc.key)
		if first.Code != 201 {
			t.Fatalf("%s directly: %d %s", tc.target, first.Code, first.Body)
		}
		x.f.handler = x.edgeWith(tc.off)
		if w := x.send(x.l, "POST", tc.target, tc.body, "Idempotency-Key", tc.key); w.Code != 404 || w.Header().Get("Idempotent-Replayed") != "" {
			t.Errorf("%s replayed through the edge with %s off: %d %s", tc.target, tc.off, w.Code, w.Body)
		}
		for _, h := range []http.Handler{x.direct, x.edgeWith()} {
			x.f.handler = h
			if w := x.send(x.l, "POST", tc.target, tc.body, "Idempotency-Key", tc.key); w.Code != 201 || w.Header().Get("Idempotent-Replayed") != "true" || w.Body.String() != first.Body.String() {
				t.Errorf("%s replayed with every service on: %d %s", tc.target, w.Code, w.Body)
			}
		}
	}
}
