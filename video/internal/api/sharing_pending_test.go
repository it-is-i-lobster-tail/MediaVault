package api_test

import (
	"testing"
	"time"
)

// TestSharePatchWithoutRevisionIs400: the spec requires revision.
func TestSharePatchWithoutRevisionIs400(t *testing.T) {
	w := newShareWorld(t)
	f := w.newFixture()
	if r := w.e.do("PATCH", "/core/v1/shares/"+f.sLib, w.owner.AccessToken, map[string]any{"action": "view"}); r.status != 400 {
		t.Errorf("patch without a revision: %d %s", r.status, r.body)
	}
}

// TestExpiredUserShareIsGoneForItsGrantee: after its end a share to one user
// is a 404 for that user on every route, as GET already answers.
func TestExpiredUserShareIsGoneForItsGrantee(t *testing.T) {
	w := newShareWorld(t)
	e := w.e
	f := w.newFixture()
	// The same for a share to one user: after its end the grantee is told
	// nothing, not even that it was not theirs to change.
	tid := w.target.User.ID
	u := w.share(w.owner, "library", f.lib, &tid, "view", map[string]any{"expires_at": time.Now().Add(3 * time.Hour).UnixMilli()})["id"].(string)
	w.offset.Store(int64(4 * time.Hour / time.Millisecond))
	for _, c := range []struct {
		m    string
		body any
	}{{"GET", nil}, {"PATCH", map[string]any{"revision": 1, "action": "download"}}, {"DELETE", nil}} {
		if r := e.do(c.m, "/core/v1/shares/"+u, w.target.AccessToken, c.body); r.status != 404 {
			t.Errorf("expired share to a user, %s by its grantee: %d %s", c.m, r.status, r.body)
		}
	}
}
