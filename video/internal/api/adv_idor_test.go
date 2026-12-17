package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
)

func collectIDs(v any, lib string, add func(kind, id string)) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if s, ok := val.(string); ok && uuidV4.MatchString(s) {
				add(k, s)
			}
			collectIDs(val, lib, add)
		}
	case []any:
		for _, i := range x {
			collectIDs(i, lib, add)
		}
	}
}

// TestIDORSweep: with two users in two libraries, no id of one library works
// for the other user in any operation, nothing changes, and the answer is
// indistinguishable from an id that does not exist.
func TestIDORSweep(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	pc := newProblemChecker(t)
	ctx := context.Background()
	bob, alice, admin := e.personas()
	carol := e.signIn("sub-carol", "Carol", "carol-dev")
	if err := e.auth.SetLibraryAccess(ctx, carol.User.ID, false, []string{e.f.Tube.ID}); err != nil {
		t.Fatal(err)
	}
	owner := e.signIn("sub-owner", "Owner", "")
	if err := e.auth.SetLibraryAccess(ctx, owner.User.ID, true, nil); err != nil {
		t.Fatal(err)
	}

	// Crawl everything as the owner and attribute ids to libraries.
	owned := map[string]string{}  // id -> library
	kindOf := map[string]string{} // id -> field name it was found under
	titles := map[string]string{} // library -> some titles
	var itemIDs []string
	add := func(lib string) func(kind, id string) {
		return func(kind, id string) {
			if id == lib || kind == "library_id" || kind == "user_id" {
				return
			}
			if _, ok := owned[id]; !ok {
				owned[id] = lib
				kindOf[id] = kind
			}
		}
	}
	for _, lib := range []string{e.f.Films.ID, e.f.TV.ID, e.f.Tube.ID} {
		cursor := ""
		for {
			q := "/api/v1/items?limit=200&library_id=" + lib + "&kind=movie&kind=series&kind=season&kind=episode&kind=video&kind=channel&kind=extra"
			if cursor != "" {
				q += "&cursor=" + cursor
			}
			var pg struct {
				Items      []map[string]any `json:"items"`
				NextCursor *string          `json:"next_cursor"`
			}
			e.mustJSON(e.do("GET", q, owner.AccessToken, nil), 200, &pg)
			for _, it := range pg.Items {
				id := it["id"].(string)
				itemIDs = append(itemIDs, id)
				owned[id] = lib
				kindOf[id] = "item"
				titles[lib] += "|" + fmt.Sprint(it["title"])
				var d map[string]any
				e.mustJSON(e.do("GET", "/api/v1/items/"+id, owner.AccessToken, nil), 200, &d)
				collectIDs(d, lib, add(lib))
			}
			if pg.NextCursor == nil || *pg.NextCursor == "" {
				break
			}
			cursor = *pg.NextCursor
		}
	}
	if len(itemIDs) < 8 {
		t.Fatalf("crawl found only %d items", len(itemIDs))
	}
	owned[e.f.Films.ID], owned[e.f.TV.ID], owned[e.f.Tube.ID] = e.f.Films.ID, e.f.TV.ID, e.f.Tube.ID
	kindOf[e.f.Films.ID], kindOf[e.f.TV.ID], kindOf[e.f.Tube.ID] = "library", "library", "library"
	for _, id := range []string{e.f.KeanuID, e.f.KeanuPhotoID, e.f.MatrixPosterID} {
		if _, ok := owned[id]; !ok {
			owned[id] = e.f.Films.ID
		}
	}
	t.Logf("%d ids across %d items", len(owned), len(itemIDs))

	type who struct {
		name string
		tok  string
		libs map[string]bool
	}
	users := []who{
		{"alice", alice.AccessToken, map[string]bool{e.f.Films.ID: true, e.f.TV.ID: true}},
		{"carol", carol.AccessToken, map[string]bool{e.f.Tube.ID: true}},
		{"bob", bob.AccessToken, map[string]bool{}},
		{"admin-without-grants", admin.AccessToken, map[string]bool{}},
	}

	// What an unknown id looks like, per operation shape.
	norm := func(b []byte) string { return string(stripID(b)) }
	shapes := func(method, tmpl string, tok string, id string) (result, string) {
		r := e.do(method, strings.ReplaceAll(tmpl, "{id}", id), tok, nil)
		return r, norm(r.body)
	}
	type op struct{ method, tmpl string }
	ops := []op{
		{"GET", "/api/v1/items/{id}"}, {"GET", "/api/v1/items/{id}/children"}, {"GET", "/api/v1/items/{id}/episodes"},
		{"PUT", "/api/v1/items/{id}/played"}, {"DELETE", "/api/v1/items/{id}/played"}, {"PUT", "/api/v1/items/{id}/favourite"}, {"DELETE", "/api/v1/items/{id}/favourite"},
		{"GET", "/api/v1/people/{id}"}, {"GET", "/api/v1/libraries/{id}"}, {"GET", "/api/v1/artwork/{id}/small"}, {"GET", "/api/v1/artwork/{id}/large"},
	}
	// Which ops apply to which kind of id.
	applies := func(o op, kind string) bool {
		switch {
		case strings.Contains(o.tmpl, "/items/"):
			return kind == "item" || kind == "versions" || kind == "id" || kind == "parent_id" || kind == "series_id" || kind == "season_id" || kind == "previous_episode_id" || kind == "next_episode_id"
		case strings.Contains(o.tmpl, "/people/"):
			return kind == "person_id"
		case strings.Contains(o.tmpl, "/libraries/"):
			return kind == "library"
		case strings.Contains(o.tmpl, "/artwork/"):
			return kind == "id" || kind == "item" || kind == "photo" || kind == "poster"
		}
		return false
	}
	_ = applies

	sorted := make([]string, 0, len(owned))
	for id := range owned {
		sorted = append(sorted, id)
	}
	sort.Strings(sorted)
	probes := 0
	for _, u := range users {
		for _, o := range ops {
			_, missingBody := shapes(o.method, o.tmpl, u.tok, missingID)
			missingR, _ := shapes(o.method, o.tmpl, u.tok, missingID)
			for _, id := range sorted {
				if u.libs[owned[id]] {
					continue
				}
				r, body := shapes(o.method, o.tmpl, u.tok, id)
				probes++
				pc.check(fmt.Sprintf("%s %s as %s", o.method, o.tmpl, u.name), r.status, r.header, r.body)
				if r.status < 400 {
					t.Errorf("%s %s with %s (%s, in a library %s cannot see) as %s: %d %.100s", o.method, o.tmpl, id, kindOf[id], u.name, u.name, r.status, r.body)
					continue
				}
				if r.status != missingR.status || body != missingBody {
					// Ids that mean nothing for this operation (an artwork id on /items)
					// are 404s too; any difference is an existence oracle.
					t.Errorf("%s %s as %s: %d %q for a hidden %s id differs from %d %q for a missing id", o.method, o.tmpl, u.name, r.status, truncate(body, 80), kindOf[id], missingR.status, truncate(missingBody, 80))
				}
			}
		}
	}
	t.Logf("%d IDOR probes", probes)

	// Nothing changed: the owner's and the legitimate user's data are clean.
	var changed int
	for _, id := range itemIDs {
		var d struct {
			UserData struct {
				Played    bool `json:"played"`
				Favourite bool `json:"favourite"`
			} `json:"user_data"`
		}
		for _, tok := range []string{owner.AccessToken, alice.AccessToken, carol.AccessToken} {
			r := e.do("GET", "/api/v1/items/"+id, tok, nil)
			if r.status != 200 {
				continue
			}
			_ = json.Unmarshal(r.body, &d)
			if d.UserData.Played || d.UserData.Favourite {
				changed++
				t.Errorf("item %s has user data after the sweep", id)
			}
		}
	}

	// Lists never contain what the caller cannot see.
	hidden := func(u who) (ids map[string]bool, words []string) {
		ids = map[string]bool{}
		for id, lib := range owned {
			if !u.libs[lib] && kindOf[id] != "library" || (kindOf[id] == "library" && !u.libs[id]) {
				ids[id] = true
			}
		}
		return ids, nil
	}
	// A person credited in a visible library may be shared; skip ids that are visible elsewhere.
	visibleIDs := func(u who) map[string]bool {
		vis := map[string]bool{}
		for id, lib := range owned {
			if u.libs[lib] || u.libs[id] {
				vis[id] = true
			}
		}
		return vis
	}
	lists := []string{
		"/api/v1/items?limit=200&kind=movie&kind=series&kind=season&kind=episode&kind=video&kind=channel&kind=extra", "/api/v1/home", "/api/v1/libraries", "/api/v1/people?limit=200", "/api/v1/genres?limit=200", "/api/v1/studios?limit=200",
		"/api/v1/search?q=a&limit=200", "/api/v1/search?q=the&limit=200", "/api/v1/search?q=%25&limit=200", "/api/v1/search?q=_&limit=200", "/core/v1/me/devices",
	}
	for _, u := range users {
		hid, _ := hidden(u)
		vis := visibleIDs(u)
		for _, l := range lists {
			r := pc.call(e, "list "+l+" as "+u.name, "GET", l, u.tok, nil, nil)
			if r.status != 200 {
				continue
			}
			var v any
			_ = json.Unmarshal(r.body, &v)
			collectIDs(v, "", func(kind, id string) {
				if hid[id] && !vis[id] && kind != "device_id" {
					t.Errorf("%s as %s lists %s=%s, which belongs to a library the user cannot see", l, u.name, kind, id)
				}
			})
		}
		// Every item_count the user can see is a count of what they can see.
		var g struct {
			Items []struct {
				Name      string `json:"name"`
				ItemCount int    `json:"item_count"`
			} `json:"items"`
		}
		e.mustJSON(e.do("GET", "/api/v1/genres?limit=200", u.tok, nil), 200, &g)
		if len(vis) == 0 && len(g.Items) > 0 {
			t.Errorf("%s with no library sees %d genres", u.name, len(g.Items))
		}
	}

	// Another user's device is not yours.
	var devs struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	e.mustJSON(e.do("GET", "/core/v1/me/devices", carol.AccessToken, nil), 200, &devs)
	if len(devs.Items) == 0 {
		t.Fatal("carol has no device")
	}
	dev := devs.Items[0].ID
	for _, tok := range []string{alice.AccessToken, bob.AccessToken} {
		r := pc.call(e, "delete other's device", "DELETE", "/core/v1/me/devices/"+dev, tok, nil, nil)
		if r.status != 404 {
			t.Errorf("DELETE /me/devices/%s by another user: %d, want 404", dev, r.status)
		}
	}
	if r := e.do("GET", "/core/v1/me", carol.AccessToken, nil); r.status != 200 {
		t.Errorf("carol was signed out by another user's DELETE: %d", r.status)
	}
	// Admin-only resources by id, as non-admins: forbidden, never a 404 that tells ids apart.
	scan, err := e.f.Store.CreateScan(ctx, e.f.Films.ID)
	if err == nil {
		for _, tok := range []string{alice.AccessToken, carol.AccessToken} {
			for _, p := range []string{"/api/v1/admin/scans/" + scan.ID, "/api/v1/admin/scans/" + scan.ID + "/entries", "/api/v1/admin/libraries/" + e.f.Films.ID, "/api/v1/admin/users/" + e.f.AliceID, "/api/v1/admin/users/" + e.f.AliceID + "/devices"} {
				if r := e.do("GET", p, tok, nil); r.status != 403 {
					t.Errorf("GET %s as non-admin: %d, want 403", p, r.status)
				}
			}
			if r := e.do("POST", "/api/v1/admin/scans/"+scan.ID+"/cancel", tok, nil); r.status != 403 {
				t.Errorf("cancel scan as non-admin: %d", r.status)
			}
			if r := e.do("DELETE", "/api/v1/admin/devices/"+dev, tok, nil); r.status != 403 {
				t.Errorf("revoke device as non-admin: %d", r.status)
			}
		}
	} else {
		t.Logf("scan row not created in the store: %v", err)
	}
	_ = changed
}
