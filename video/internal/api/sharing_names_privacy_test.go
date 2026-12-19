package api_test

import (
	"context"
	"strings"
	"testing"
)

// TestShareNamesStayWithOwnerAndAdmin: a name sent in a create or patch
// sets nothing; a caller who may not read a share gets a bare 404 whose
// body, like every list they may read, holds no grantee name; a revoked
// share's grantee is gone from the owner's reads; nothing reaches the log.
func TestShareNamesStayWithOwnerAndAdmin(t *testing.T) {
	w := newShareWorld(t)
	e := w.e
	f := w.newFixture()
	tid := w.target.User.ID

	// A name in the request body is ignored, on create and on patch.
	body := map[string]any{
		"resource": map[string]any{"kind": "library", "id": f.lib},
		"grantee":  map[string]any{"kind": "user", "user_id": tid, "user_display_name": "Forged Name"},
		"action":   "view",
	}
	created := w.post(w.owner.AccessToken, "/core/v1/shares", body, 201)
	g := created["grantee"].(map[string]any)
	if g["user_display_name"] != marker+"-target" {
		t.Errorf("create took a sent name: %v", g)
	}
	id := created["id"].(string)
	// A patch has no grantee to set: the strict decoder refuses one, and
	// the refusal quotes the field name only.
	r := e.do("PATCH", "/core/v1/shares/"+id, w.owner.AccessToken, map[string]any{
		"revision": 1, "grantee": map[string]any{"kind": "user", "user_display_name": "Forged Two"},
	})
	if r.status != 400 || strings.Contains(string(r.body), "Forged") {
		t.Errorf("patch with a grantee: %d %s", r.status, r.body)
	}
	var patched map[string]any
	e.mustJSON(e.do("PATCH", "/core/v1/shares/"+id, w.owner.AccessToken, map[string]any{"revision": 1, "action": "download"}), 200, &patched)
	if g := patched["grantee"].(map[string]any); g["user_display_name"] != marker+"-target" {
		t.Errorf("patch: %v", g)
	}

	// Everyone carries no name and no user id.
	all := w.share(w.owner, "library", f.lib, nil, "view", nil)
	if g := all["grantee"].(map[string]any); len(g) != 1 || g["kind"] != "everyone" {
		t.Errorf("everyone grantee: %v", g)
	}

	// Readers who may not read the share: 404, and no name in any body.
	for _, who := range []tokens{w.stranger, w.vtitle, w.vlib} {
		for _, c := range []struct {
			method string
			body   any
		}{
			{"GET", nil},
			{"PATCH", map[string]any{"revision": 1, "action": "view"}},
			{"DELETE", nil},
		} {
			// vlib may read only its own share; others' shares are 404.
			r := e.do(c.method, "/core/v1/shares/"+f.sDL, who.AccessToken, c.body)
			if r.status != 404 {
				t.Errorf("%s %s as %s: status %d: %s", c.method, f.sDL, who.User.DisplayName, r.status, r.body)
			}
			if strings.Contains(string(r.body), marker) {
				t.Errorf("%s as %s leaked a name: %s", c.method, who.User.DisplayName, r.body)
			}
		}
		var page struct{ Items []map[string]any }
		r := e.do("GET", "/core/v1/shares?library_id="+f.lib, who.AccessToken, nil)
		e.mustJSON(r, 200, &page)
		if len(page.Items) != 0 || strings.Contains(string(r.body), marker) {
			t.Errorf("list as %s: %s", who.User.DisplayName, r.body)
		}
	}
	// The title grantee reads its own share, and that one only.
	var own map[string]any
	e.mustJSON(e.do("GET", "/core/v1/shares/"+f.sTitle, w.vtitle.AccessToken, nil), 200, &own)

	// A revoked share disappears from the owner's list; the grantee's
	// deleted account takes its shares, and no stale name remains.
	e.mustJSON(e.do("DELETE", "/core/v1/shares/"+id, w.owner.AccessToken, nil), 204, nil)
	if _, err := e.f.DB.ExecContext(context.Background(), `DELETE FROM users WHERE id = ?`, w.vlib.User.ID); err != nil {
		t.Fatal(err)
	}
	var page struct{ Items []map[string]any }
	r = e.do("GET", "/core/v1/shares?library_id="+f.lib, w.owner.AccessToken, nil)
	e.mustJSON(r, 200, &page)
	if strings.Contains(string(r.body), marker+"-vlib") || strings.Contains(string(r.body), "Forged") {
		t.Errorf("owner list after revoke/delete: %s", r.body)
	}
	if strings.Contains(w.logs.String(), marker) || strings.Contains(w.logs.String(), "Forged") {
		t.Error("a name reached the log")
	}
}
