package api_test

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
)

// TestShareReadsCarryNames: a share's grantee carries the user's display
// name on create, get, list and patch, a share to everyone none; the
// shared-with-me entry carries the library's name and kind and the owner's
// name and nothing more of the library. All are read per request, so a
// rename shows, and none reaches the log.
func TestShareReadsCarryNames(t *testing.T) {
	w := newShareWorld(t)
	e := w.e
	f := w.newFixture()
	tid := w.target.User.ID
	grantee := func(m map[string]any) map[string]any { return m["grantee"].(map[string]any) }
	toT := w.share(w.owner, "library", f.lib, &tid, "view", nil)
	if g := grantee(toT); g["user_display_name"] != marker+"-target" {
		t.Errorf("create: %v", g)
	}
	all := w.share(w.owner, "library", f.lib, nil, "view", nil)
	if g := grantee(all); !reflect.DeepEqual(g, map[string]any{"kind": "everyone"}) {
		t.Errorf("create to everyone: %v", g)
	}

	renamed := marker + "-renamed"
	if _, err := e.auth.UpdateUser(context.Background(), tid, auth.UserPatch{DisplayName: &renamed}); err != nil {
		t.Fatal(err)
	}
	ownerName := marker + "-owner2"
	if _, err := e.auth.UpdateUser(context.Background(), w.owner.User.ID, auth.UserPatch{DisplayName: &ownerName}); err != nil {
		t.Fatal(err)
	}
	libName := marker + " Films"
	e.mustJSON(e.do("PATCH", "/core/v1/libraries/"+f.lib, w.owner.AccessToken, map[string]any{"name": libName}), 200, &map[string]any{})

	id := toT["id"].(string)
	for _, tok := range []tokens{w.owner, w.admin} {
		var got map[string]any
		e.mustJSON(e.do("GET", "/core/v1/shares/"+id, tok.AccessToken, nil), 200, &got)
		if grantee(got)["user_display_name"] != renamed {
			t.Errorf("get as %s: %v", tok.User.DisplayName, grantee(got))
		}
		var page struct{ Items []map[string]any }
		e.mustJSON(e.do("GET", "/core/v1/shares?library_id="+f.lib, tok.AccessToken, nil), 200, &page)
		for _, sh := range page.Items {
			g := grantee(sh)
			want := map[string]string{f.sLib: marker + "-vlib", f.sDL: marker + "-vdl", f.sTitle: marker + "-vtitle", id: renamed, all["id"].(string): ""}[sh["id"].(string)]
			if got, _ := g["user_display_name"].(string); got != want {
				t.Errorf("list as %s: %v, want %q", tok.User.DisplayName, g, want)
			}
		}
	}
	var patched map[string]any
	e.mustJSON(e.do("PATCH", "/core/v1/shares/"+id, w.owner.AccessToken, map[string]any{"revision": 1, "action": "download"}), 200, &patched)
	if grantee(patched)["user_display_name"] != renamed {
		t.Errorf("patch: %v", grantee(patched))
	}

	var mine struct{ Items []map[string]any }
	e.mustJSON(e.do("GET", "/core/v1/me/shared-with-me", w.vtitle.AccessToken, nil), 200, &mine)
	i := slices.IndexFunc(mine.Items, func(m map[string]any) bool { return m["share_id"] == f.sTitle })
	if i < 0 {
		t.Fatalf("title share missing: %v", mine.Items)
	}
	entry := mine.Items[i]
	keys := func(m map[string]any) []string {
		var ks []string
		for k := range m {
			ks = append(ks, k)
		}
		slices.Sort(ks)
		return ks
	}
	if k := keys(entry); !reflect.DeepEqual(k, []string{"action", "expires_at", "library", "owner", "resource", "share_id"}) {
		t.Errorf("entry fields: %v", k)
	}
	wantLib := map[string]any{"id": f.lib, "name": libName, "kind": "movies"}
	if !reflect.DeepEqual(entry["library"], wantLib) {
		t.Errorf("library: %v", entry["library"])
	}
	wantOwner := map[string]any{"id": w.owner.User.ID, "display_name": ownerName}
	if !reflect.DeepEqual(entry["owner"], wantOwner) {
		t.Errorf("owner: %v", entry["owner"])
	}
	if strings.Contains(w.logs.String(), marker) {
		t.Error("a name reached the log")
	}
}
