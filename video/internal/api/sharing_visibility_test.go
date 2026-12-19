package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
)

// TestShareVisibilityByRoute: seesShare decides GET, PATCH and DELETE of a
// share alike, live or expired, for its grantee, a stranger, the owner and
// an admin, at the instant of expiry and either side of it.
func TestShareVisibilityByRoute(t *testing.T) {
	w := newShareWorld(t)
	e := w.e
	ghost := "00000000-0000-4000-8000-0000000000aa"
	base := time.Now().UnixMilli()
	w.fixed.Store(base)
	tid := w.target.User.ID
	type st struct {
		status int
		code   string
	}
	do := func(m, id string, tok tokens, rev int) result {
		var body any
		if m == "PATCH" {
			body = map[string]any{"revision": rev, "action": "download"}
		}
		return e.do(m, "/core/v1/shares/"+id, tok.AccessToken, body)
	}
	check := func(label string, r result, want st) {
		t.Helper()
		if r.status != want.status || want.code != "" && codeOf(r.body) != want.code {
			t.Errorf("%s: %d %q, want %d %q: %s", label, r.status, codeOf(r.body), want.status, want.code, r.body)
		}
	}
	notOwner, nf := st{403, "not_owner"}, st{404, "not_found"}
	// Live shares: to one user, and to everyone.
	for _, kind := range []string{"user", "everyone"} {
		type cell struct {
			who          tokens
			get, patch   st
			deleteStatus st
		}
		cells := []cell{
			{w.target, st{200, ""}, notOwner, notOwner},
			{w.stranger, st{200, ""}, notOwner, notOwner},
			{w.owner, st{200, ""}, st{200, ""}, st{204, ""}},
			{w.admin, st{200, ""}, notOwner, st{204, ""}},
		}
		if kind == "user" {
			cells[1] = cell{w.stranger, nf, nf, nf}
		}
		for _, c := range cells {
			// A fresh share per cell: the owner's and admin's DELETE end it.
			f := w.newFixture()
			var grantee *string
			if kind == "user" {
				grantee = &tid
			}
			sid := w.share(w.owner, "library", f.lib, grantee, "view", map[string]any{"expires_at": base + 60_000})["id"].(string)
			label := kind + " as " + c.who.User.DisplayName
			check("live "+label+" GET", do("GET", sid, c.who, 1), c.get)
			check("live "+label+" PATCH", do("PATCH", sid, c.who, 1), c.patch)
			check("live "+label+" DELETE", do("DELETE", sid, c.who, 1), c.deleteStatus)
		}
	}
	// The instant of expiry.
	ghostBody := stripped(t, do("GET", ghost, w.target, 1).body)
	for _, d := range []int64{-1, 0, 1} {
		w.fixed.Store(base)
		f := w.newFixture()
		exp := base + 10_000
		id := w.share(w.owner, "library", f.lib, &tid, "view", map[string]any{"expires_at": exp})["id"].(string)
		w.fixed.Store(exp + d)
		live := d < 0
		for _, m := range []string{"GET", "PATCH", "DELETE"} {
			r := do(m, id, w.target, 1)
			if live {
				want := map[string]st{"GET": {200, ""}, "PATCH": notOwner, "DELETE": notOwner}[m]
				check("expires_at-1 "+m, r, want)
				continue
			}
			check("expired "+m, r, nf)
			if got := stripped(t, r.body); got != ghostBody {
				t.Errorf("expired %s body differs from a random id's: %s vs %s", m, got, ghostBody)
			}
		}
		// Owner and admin still see it after its end.
		check("owner GET after expiry", do("GET", id, w.owner, 1), st{200, ""})
		check("admin GET after expiry", do("GET", id, w.admin, 1), st{200, ""})
		if !live {
			check("admin DELETE after expiry", do("DELETE", id, w.admin, 1), st{204, ""})
		}
	}
	// An expired share to everyone is gone for every non-owner too.
	w.fixed.Store(base)
	f := w.newFixture()
	id := w.share(w.owner, "library", f.lib, nil, "view", map[string]any{"expires_at": base + 5_000})["id"].(string)
	w.fixed.Store(base + 5_000)
	for _, m := range []string{"GET", "PATCH", "DELETE"} {
		check("expired everyone "+m, do(m, id, w.stranger, 1), nf)
	}
	check("expired everyone, owner PATCH", do("PATCH", id, w.owner, 1), st{200, ""})
	// A grantee who is disabled, or deleted: the owner and an admin still read the share;
	// whatever becomes of it, never an error.
	w.fixed.Store(0)
	g := w.newFixture()
	for _, name := range []string{"off", "gone"} {
		u := e.signIn("sub-"+name, marker+"-"+name, "dev-"+name)
		uid := u.User.ID
		sid := w.share(w.owner, "library", g.lib, &uid, "view", nil)["id"].(string)
		if name == "off" {
			yes := true
			if _, err := e.auth.UpdateUser(context.Background(), uid, auth.UserPatch{Disabled: &yes}); err != nil {
				t.Fatal(err)
			}
			check("disabled grantee: owner GET", do("GET", sid, w.owner, 1), st{200, ""})
			check("disabled grantee: its own GET", do("GET", sid, u, 1), st{401, ""})
			check("disabled grantee: admin PATCH", do("PATCH", sid, w.admin, 1), notOwner)
			check("disabled grantee: owner PATCH", do("PATCH", sid, w.owner, 1), st{200, ""})
			check("disabled grantee: owner DELETE", do("DELETE", sid, w.owner, 1), st{204, ""})
			continue
		}
		if r := e.do("DELETE", "/api/v1/admin/users/"+uid, w.admin.AccessToken, nil); r.status != 204 {
			t.Fatalf("delete user: %d %s", r.status, r.body)
		}
		r := do("GET", sid, w.owner, 1)
		if r.status != 200 && r.status != 404 {
			t.Errorf("share of a deleted grantee: %d %s", r.status, r.body)
		}
		t.Logf("share of a deleted grantee, owner GET: %d", r.status)
	}
}

// TestSharePatchRevisionIsDecidedFirst: a missing, zero or negative
// revision is the same 400 whatever the share is, so it tells nothing about
// whether one exists.
func TestSharePatchRevisionIsDecidedFirst(t *testing.T) {
	w := newShareWorld(t)
	e := w.e
	base := time.Now().UnixMilli()
	w.fixed.Store(base)
	tid := w.target.User.ID
	f := w.newFixture()
	expired := w.share(w.owner, "library", f.lib, &tid, "view", map[string]any{"expires_at": base + 1000})["id"].(string)
	w.fixed.Store(base + 2000)
	ghost := "00000000-0000-4000-8000-0000000000bb"
	target := func(id string) string { return "/core/v1/shares/" + id }
	for _, rev := range []any{nil, 0, -1, -9223372036854775807} {
		var want string
		for i, c := range []struct {
			id  string
			tok tokens
		}{{f.sLib, w.owner}, {f.sLib, w.vlib}, {f.sLib, w.stranger}, {f.sDL, w.vlib}, {expired, w.target}, {expired, w.owner}, {expired, w.stranger}, {ghost, w.owner}, {ghost, w.stranger}, {f.sLib, w.admin}} {
			body := map[string]any{"action": "view"}
			if rev != nil {
				body["revision"] = rev
			}
			r := e.do("PATCH", target(c.id), c.tok.AccessToken, body)
			if r.status != 400 || codeOf(r.body) != "invalid_request" {
				t.Errorf("revision %v, case %d: %d %s", rev, i, r.status, r.body)
			}
			got := stripped(t, r.body)
			if i == 0 {
				want = got
			} else if got != want {
				t.Errorf("revision %v, case %d: body differs: %s vs %s", rev, i, got, want)
			}
		}
	}
	// A string or a fractional revision is the strict body's 400.
	for _, rev := range []any{"1", 1.5, true, nil} {
		for _, id := range []string{f.sLib, ghost} {
			r := e.do("PATCH", target(id), w.owner.AccessToken, map[string]any{"revision": rev, "action": "view"})
			if r.status != 400 {
				t.Errorf("revision %#v on %s: %d %s", rev, id, r.status, r.body)
			}
		}
	}
	// Unauthenticated is 401 first, with or without a revision, for a real id and a random one.
	for _, id := range []string{f.sLib, ghost} {
		for _, body := range []any{map[string]any{"action": "view"}, map[string]any{"revision": 0}, map[string]any{"revision": 1}} {
			if r := e.do("PATCH", target(id), "", body); r.status != 401 {
				t.Errorf("anonymous PATCH %v: %d %s", body, r.status, r.body)
			}
		}
	}
	// A valid revision still works and a wrong one is share_conflict.
	w.fixed.Store(0)
	e.problem(e.do("PATCH", target(f.sLib), w.owner.AccessToken, map[string]any{"revision": 7, "action": "view"}), 409, "share_conflict")
	e.mustJSON(e.do("PATCH", target(f.sLib), w.owner.AccessToken, map[string]any{"revision": 1, "action": "download"}), 200, nil)
	_ = strings.TrimSpace
}
