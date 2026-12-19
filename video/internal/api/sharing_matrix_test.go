package api_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
)

// The sharing contract through HTTP: who sees, shares, changes and deletes a
// library, for every kind of caller, on whichever database the suite runs.

// shareWorld is a server with one persona of every kind, a title resolver
// and a controllable access clock.
type shareWorld struct {
	e      *env
	logs   *xSyncBuf
	offset atomic.Int64 // added to the access service's clock, in ms
	// fixed, when not 0, is the access clock in unix ms.
	fixed atomic.Int64

	owner, vlib, vdl, vtitle, stranger, admin, disabled, target tokens

	mu     sync.Mutex
	titles map[string]string // title id -> library id
	seq    atomic.Int64
}

const marker = "Zq9Marker"

func newShareWorld(t *testing.T) *shareWorld {
	t.Helper()
	w := &shareWorld{titles: map[string]string{}, logs: &xSyncBuf{}}
	w.e = newAdvEnv(t, advOpts{
		limits: noLimits(), logger: slog.New(slog.NewJSONHandler(w.logs, nil)),
		clock: func() time.Time {
			if f := w.fixed.Load(); f != 0 {
				return time.UnixMilli(f)
			}
			return time.Now().Add(time.Duration(w.offset.Load()) * time.Millisecond)
		},
		wire: func(a *access.Service) {
			a.RegisterTitles([]string{"movies", "shows", "youtube"}, func(_ context.Context, id string) (string, error) {
				w.mu.Lock()
				defer w.mu.Unlock()
				if lib, ok := w.titles[id]; ok {
					return lib, nil
				}
				return "", access.ErrNotFound
			})
		},
	})
	e := w.e
	in := func(name string) tokens { return e.signIn("sub-"+name, marker+"-"+name, "dev-"+name) }
	w.owner, w.vlib, w.vdl, w.vtitle = in("owner"), in("vlib"), in("vdl"), in("vtitle")
	w.stranger, w.admin, w.disabled, w.target = in("stranger"), in("admin"), in("disabled"), in("target")
	ctx := context.Background()
	yes := true
	if _, err := e.auth.UpdateUser(ctx, w.admin.User.ID, auth.UserPatch{IsAdmin: &yes}); err != nil {
		t.Fatal(err)
	}
	for _, u := range []tokens{w.owner} {
		if _, err := e.f.DB.ExecContext(ctx, `UPDATE users SET may_create_libraries = 1 WHERE id = ?`, u.User.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.auth.UpdateUser(ctx, w.disabled.User.ID, auth.UserPatch{Disabled: &yes}); err != nil {
		t.Fatal(err)
	}
	return w
}

type fixture struct {
	lib, title, sLib, sDL, sTitle string
}

func (w *shareWorld) post(tok string, path string, body any, want int) map[string]any {
	w.e.t.Helper()
	var m map[string]any
	w.e.mustJSON(w.e.do("POST", path, tok, body), want, &m)
	return m
}

func (w *shareWorld) share(tok tokens, kind, id string, grantee *string, action string, extra map[string]any) map[string]any {
	g := map[string]any{"kind": "everyone"}
	if grantee != nil {
		g = map[string]any{"kind": "user", "user_id": *grantee}
	}
	b := map[string]any{"resource": map[string]any{"kind": kind, "id": id}, "grantee": g, "action": action}
	for k, v := range extra {
		b[k] = v
	}
	return w.post(tok.AccessToken, "/core/v1/shares", b, 201)
}

// newFixture makes a library owned by w.owner with a library share to vlib
// (view), one to vdl (download) and a title share to vtitle (view).
func (w *shareWorld) newFixture() fixture {
	n := w.seq.Add(1)
	l := w.post(w.owner.AccessToken, "/core/v1/libraries", map[string]any{"name": fmt.Sprintf("%s Lib %d", marker, n), "kind": "movies"}, 201)
	f := fixture{lib: l["id"].(string), title: fmt.Sprintf("title-%d", n)}
	w.mu.Lock()
	w.titles[f.title] = f.lib
	w.mu.Unlock()
	id := func(t tokens) *string { s := t.User.ID; return &s }
	f.sLib = w.share(w.owner, "library", f.lib, id(w.vlib), "view", nil)["id"].(string)
	f.sDL = w.share(w.owner, "library", f.lib, id(w.vdl), "download", nil)["id"].(string)
	f.sTitle = w.share(w.owner, "title", f.title, id(w.vtitle), "view", nil)["id"].(string)
	return f
}

func (w *shareWorld) rev() int64 {
	w.e.t.Helper()
	r, err := w.e.acc.Revision(context.Background())
	if err != nil {
		w.e.t.Fatal(err)
	}
	return r
}

func (w *shareWorld) count(q string, args ...any) int {
	w.e.t.Helper()
	var n int
	if err := w.e.f.DB.QueryRowContext(context.Background(), q, args...).Scan(&n); err != nil {
		w.e.t.Fatal(err)
	}
	return n
}

func codeOf(b []byte) string {
	var p struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(b, &p)
	return p.Code
}

// TestSharingPersonaMatrix runs every route of the sharing contract as every
// kind of caller and compares the status (and the problem code of a refusal)
// with what the model says.
func TestSharingPersonaMatrix(t *testing.T) {
	w := newShareWorld(t)
	e := w.e
	type want struct {
		status int
		code   string
	}
	// Order: owner, viewer by library (view), viewer by library (download),
	// viewer by title only, stranger, admin who is not the owner, disabled,
	// anonymous.
	names := []string{"owner", "vlib", "vdl", "vtitle", "stranger", "admin", "disabled", "anon"}
	tok := func(i int, f fixture) string {
		return []string{w.owner.AccessToken, w.vlib.AccessToken, w.vdl.AccessToken, w.vtitle.AccessToken,
			w.stranger.AccessToken, w.admin.AccessToken, w.disabled.AccessToken, ""}[i]
	}
	ok := func(s int) want { return want{s, ""} }
	unauth := []want{ok(401), ok(401)}
	six := func(s int) []want { return []want{ok(s), ok(s), ok(s), ok(s), ok(s), ok(s)} }
	rows := []struct {
		name         string
		method, path func(f fixture) string
		body         func(f fixture, i int) any
		want         []want
	}{}
	_ = rows
	type row struct {
		name, method string
		path         func(f fixture) string
		body         func(f fixture, i int) any
		want         []want
	}
	cat := func(a ...[]want) []want {
		var o []want
		for _, x := range a {
			o = append(o, x...)
		}
		return o
	}
	notOwner := want{403, "not_owner"}
	nf := want{404, "not_found"}
	table := []row{
		{"listLibraries", "GET", func(fixture) string { return "/core/v1/libraries" }, nil, cat(six(200), unauth)},
		{"listLibraries all", "GET", func(fixture) string { return "/core/v1/libraries?all=true" }, nil,
			cat([]want{{403, "forbidden"}, {403, "forbidden"}, {403, "forbidden"}, {403, "forbidden"}, {403, "forbidden"}, ok(200)}, unauth)},
		{"createLibrary", "POST", func(fixture) string { return "/core/v1/libraries" },
			func(f fixture, i int) any {
				return map[string]any{"name": fmt.Sprintf("%s New %d", marker, i), "kind": "movies"}
			},
			cat([]want{ok(201), {403, "forbidden"}, {403, "forbidden"}, {403, "forbidden"}, {403, "forbidden"}, ok(201)}, unauth)},
		{"getLibrary", "GET", func(f fixture) string { return "/core/v1/libraries/" + f.lib }, nil,
			cat([]want{ok(200), ok(200), ok(200), ok(200), nf, ok(200)}, unauth)},
		{"updateLibrary", "PATCH", func(f fixture) string { return "/core/v1/libraries/" + f.lib },
			func(f fixture, i int) any { return map[string]any{"name": fmt.Sprintf("%s Renamed %d", marker, i)} },
			cat([]want{ok(200), notOwner, notOwner, notOwner, nf, ok(200)}, unauth)},
		{"deleteLibrary", "DELETE", func(f fixture) string { return "/core/v1/libraries/" + f.lib }, nil,
			cat([]want{ok(204), notOwner, notOwner, notOwner, nf, ok(204)}, unauth)},
		{"listShares", "GET", func(fixture) string { return "/core/v1/shares" }, nil, cat(six(200), unauth)},
		{"createShare", "POST", func(fixture) string { return "/core/v1/shares" },
			func(f fixture, i int) any {
				return map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib},
					"grantee": map[string]any{"kind": "user", "user_id": w.target.User.ID}, "action": "view"}
			},
			cat([]want{ok(201), {403, "reshare_not_allowed"}, {403, "reshare_not_allowed"}, nf, nf, notOwner}, unauth)},
		{"getShare", "GET", func(f fixture) string { return "/core/v1/shares/" + f.sLib }, nil,
			cat([]want{ok(200), ok(200), nf, nf, nf, ok(200)}, unauth)},
		{"updateShare", "PATCH", func(f fixture) string { return "/core/v1/shares/" + f.sLib },
			func(fixture, int) any { return map[string]any{"revision": 1, "action": "download"} },
			cat([]want{ok(200), notOwner, nf, nf, nf, notOwner}, unauth)},
		{"revokeShare", "DELETE", func(f fixture) string { return "/core/v1/shares/" + f.sLib }, nil,
			cat([]want{ok(204), notOwner, nf, nf, nf, ok(204)}, unauth)},
		{"sharedWithMe", "GET", func(fixture) string { return "/core/v1/me/shared-with-me" }, nil, cat(six(200), unauth)},
		{"myAccess", "GET", func(fixture) string { return "/core/v1/me/access" }, nil, cat(six(200), unauth)},
		{"shareRecipients", "GET", func(fixture) string { return "/core/v1/share-recipients" }, nil, cat(six(200), unauth)},
	}
	cells, differ := 0, 0
	for _, r := range table {
		for i, name := range names {
			f := w.newFixture()
			var body any
			if r.body != nil {
				body = r.body(f, i)
			}
			res := e.do(r.method, r.path(f), tok(i, f), body)
			cells++
			exp := r.want[i]
			code := codeOf(res.body)
			if res.status != exp.status || exp.code != "" && code != exp.code {
				differ++
				t.Errorf("%s as %s: %d %q, model says %d %q: %s", r.name, name, res.status, code, exp.status, exp.code, res.body)
			}
			if res.status >= 400 && res.status != 401 && strings.Contains(string(res.body), marker) {
				t.Errorf("%s as %s: refusal names something: %s", r.name, name, res.body)
			}
		}
	}
	t.Logf("%d cells, %d differ", cells, differ)
}

// stripped is a problem body without its per-request members.
func stripped(t *testing.T, b []byte) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("not json: %s", b)
	}
	delete(m, "request_id")
	delete(m, "instance")
	out, _ := json.Marshal(m)
	return string(out)
}

// TestSharingNonViewerCannotTell: for a caller who cannot see them, a library
// and a share that exist answer exactly as ones that do not.
func TestSharingNonViewerCannotTell(t *testing.T) {
	w := newShareWorld(t)
	e := w.e
	f := w.newFixture()
	ghost := "00000000-0000-4000-8000-000000000000"
	for _, who := range []tokens{w.stranger, w.vdl} { // vdl holds a share, but not S1
		for _, c := range []struct {
			m, real, fake string
			body          any
		}{
			{"GET", "/core/v1/shares/" + f.sLib, "/core/v1/shares/" + ghost, nil},
			{"PATCH", "/core/v1/shares/" + f.sLib, "/core/v1/shares/" + ghost, map[string]any{"revision": 1, "action": "view"}},
			{"DELETE", "/core/v1/shares/" + f.sLib, "/core/v1/shares/" + ghost, nil},
		} {
			a, b := e.do(c.m, c.real, who.AccessToken, c.body), e.do(c.m, c.fake, who.AccessToken, c.body)
			if a.status != b.status || stripped(t, a.body) != stripped(t, b.body) {
				t.Errorf("%s %s: exists %d %s, absent %d %s", c.m, who.User.ID, a.status, a.body, b.status, b.body)
			}
		}
	}
	for _, c := range []struct {
		m    string
		body any
	}{{"GET", nil}, {"PATCH", map[string]any{"name": "x"}}, {"DELETE", nil}} {
		a, b := e.do(c.m, "/core/v1/libraries/"+f.lib, w.stranger.AccessToken, c.body), e.do(c.m, "/core/v1/libraries/"+ghost, w.stranger.AccessToken, c.body)
		if a.status != b.status || stripped(t, a.body) != stripped(t, b.body) {
			t.Errorf("library %s: exists %d %s, absent %d %s", c.m, a.status, a.body, b.status, b.body)
		}
	}
	// Creating a share on a library or title the caller cannot see.
	mk := func(kind, id string) result {
		return e.do("POST", "/core/v1/shares", w.stranger.AccessToken, map[string]any{"resource": map[string]any{"kind": kind, "id": id},
			"grantee": map[string]any{"kind": "everyone"}, "action": "view"})
	}
	for _, c := range [][2]string{{"library", f.lib}, {"title", f.title}} {
		a, b := mk(c[0], c[1]), mk(c[0], ghost)
		if a.status != 404 || a.status != b.status || stripped(t, a.body) != stripped(t, b.body) {
			t.Errorf("create share on %s: exists %d %s, absent %d %s", c[0], a.status, a.body, b.status, b.body)
		}
	}
	// A transfer to a user: a non-admin gets 403 whether or not the library exists.
	for _, id := range []string{f.lib, ghost} {
		if r := e.do("PATCH", "/core/v1/libraries/"+id, w.stranger.AccessToken, map[string]any{"owner_id": w.stranger.User.ID}); r.status != 403 {
			t.Errorf("transfer by a non-admin of %s: %d %s", id, r.status, r.body)
		}
	}
}

// TestSharingListsShowOnlyWhatTheCallerMay checks the content of the lists.
func TestSharingListsShowOnlyWhatTheCallerMay(t *testing.T) {
	w := newShareWorld(t)
	e := w.e
	f := w.newFixture()
	// A second owner with a library and a share of their own.
	if _, err := e.f.DB.ExecContext(context.Background(), `UPDATE users SET may_create_libraries = 1 WHERE id = ?`, w.vlib.User.ID); err != nil {
		t.Fatal(err)
	}
	other := w.post(w.vlib.AccessToken, "/core/v1/libraries", map[string]any{"name": marker + " Other", "kind": "music"}, 201)["id"].(string)
	tid := w.target.User.ID
	otherShare := w.share(w.vlib, "library", other, &tid, "view", nil)["id"].(string)

	ids := func(tok, path, key string) map[string]bool {
		var page struct {
			Items []map[string]any `json:"items"`
		}
		e.mustJSON(e.do("GET", path, tok, nil), 200, &page)
		out := map[string]bool{}
		for _, it := range page.Items {
			out[it[key].(string)] = true
		}
		return out
	}
	own := ids(w.owner.AccessToken, "/core/v1/shares", "id")
	if !own[f.sLib] || !own[f.sDL] || !own[f.sTitle] || own[otherShare] || len(own) != 3 {
		t.Errorf("owner's share list: %v", own)
	}
	for _, c := range []struct {
		who  tokens
		want int
	}{{w.stranger, 0}, {w.vdl, 0}, {w.vtitle, 0}, {w.vlib, 1}} { // vlib owns "other", whose one share it may list
		if got := ids(c.who.AccessToken, "/core/v1/shares", "id"); len(got) != c.want || got[f.sLib] {
			t.Errorf("share list of %s: %v", c.who.User.ID, got)
		}
	}
	if all := ids(w.admin.AccessToken, "/core/v1/shares", "id"); !all[f.sLib] || !all[otherShare] {
		t.Errorf("admin's share list: %v", all)
	}
	// Filtering by another owner's library gives nothing, not an error that tells.
	if got := ids(w.stranger.AccessToken, "/core/v1/shares?library_id="+f.lib, "id"); len(got) != 0 {
		t.Errorf("stranger filtered: %v", got)
	}
	if got := ids(w.owner.AccessToken, "/core/v1/shares?library_id="+other, "id"); len(got) != 0 {
		t.Errorf("owner filtered by another's library: %v", got)
	}
	// Libraries.
	if got := ids(w.stranger.AccessToken, "/core/v1/libraries", "id"); len(got) != 0 {
		t.Errorf("stranger's libraries: %v", got)
	}
	if got := ids(w.vtitle.AccessToken, "/core/v1/libraries", "id"); !got[f.lib] || len(got) != 1 {
		t.Errorf("title viewer's libraries: %v", got)
	}
	if got := ids(w.admin.AccessToken, "/core/v1/libraries", "id"); len(got) != 0 {
		t.Errorf("admin's own libraries: %v", got)
	}
	if got := ids(w.admin.AccessToken, "/core/v1/libraries?all=true", "id"); !got[f.lib] || !got[other] {
		t.Errorf("admin's all: %v", got)
	}
	// Shared with me: only the caller's own, never the library's other grantees.
	if got := ids(w.vlib.AccessToken, "/core/v1/me/shared-with-me", "share_id"); !got[f.sLib] || len(got) != 1 {
		t.Errorf("vlib shared-with-me: %v", got)
	}
	if got := ids(w.target.AccessToken, "/core/v1/me/shared-with-me", "share_id"); !got[otherShare] || len(got) != 1 {
		t.Errorf("target shared-with-me: %v", got)
	}
	for _, who := range []tokens{w.stranger, w.owner, w.admin} {
		if got := ids(who.AccessToken, "/core/v1/me/shared-with-me", "share_id"); len(got) != 0 {
			t.Errorf("%s shared-with-me: %v", who.User.ID, got)
		}
	}
	// Recipients: nothing for a user who owns no library; no disabled users, no self.
	for _, who := range []tokens{w.stranger, w.vdl, w.vtitle, w.target} {
		if got := ids(who.AccessToken, "/core/v1/share-recipients", "id"); len(got) != 0 {
			t.Errorf("recipients for a non-owner %s: %v", who.User.ID, got)
		}
	}
	rec := ids(w.owner.AccessToken, "/core/v1/share-recipients", "id")
	if rec[w.owner.User.ID] || rec[w.disabled.User.ID] || !rec[w.stranger.User.ID] {
		t.Errorf("owner's recipients: %v", rec)
	}
	// /me/access.
	var acc struct {
		View, Download struct {
			LibraryIDs []string `json:"library_ids"`
			TitleIDs   []string `json:"title_ids"`
		}
	}
	e.mustJSON(e.do("GET", "/core/v1/me/access", w.vtitle.AccessToken, nil), 200, &acc)
	if len(acc.View.LibraryIDs) != 0 || len(acc.View.TitleIDs) != 1 || acc.View.TitleIDs[0] != f.title || len(acc.Download.TitleIDs) != 0 {
		t.Errorf("title viewer's access: %+v", acc)
	}
	e.mustJSON(e.do("GET", "/core/v1/me/access", w.vdl.AccessToken, nil), 200, &acc)
	if len(acc.View.LibraryIDs) != 1 || len(acc.Download.LibraryIDs) != 1 || acc.Download.LibraryIDs[0] != f.lib {
		t.Errorf("download viewer's access: %+v", acc)
	}
	e.mustJSON(e.do("GET", "/core/v1/me/access", w.vlib.AccessToken, nil), 200, &acc)
	if slices.Contains(acc.Download.LibraryIDs, f.lib) || len(acc.Download.TitleIDs) != 0 {
		t.Errorf("view-only viewer can download: %+v", acc)
	}
	e.mustJSON(e.do("GET", "/core/v1/me/access", w.admin.AccessToken, nil), 200, &acc)
	if len(acc.View.LibraryIDs) != 0 || len(acc.View.TitleIDs) != 0 {
		t.Errorf("admin's access names libraries: %+v", acc)
	}
	// The admin's view of someone else's library is metadata only.
	var lib struct {
		MyRole      string `json:"my_role"`
		CanDownload bool   `json:"can_download"`
	}
	e.mustJSON(e.do("GET", "/core/v1/libraries/"+f.lib, w.admin.AccessToken, nil), 200, &lib)
	if lib.MyRole != "admin" || lib.CanDownload {
		t.Errorf("admin's library: %+v", lib)
	}
	e.mustJSON(e.do("GET", "/core/v1/libraries/"+f.lib, w.vdl.AccessToken, nil), 200, &lib)
	if lib.MyRole != "viewer" || !lib.CanDownload {
		t.Errorf("download viewer's library: %+v", lib)
	}
	e.mustJSON(e.do("GET", "/core/v1/libraries/"+f.lib, w.vtitle.AccessToken, nil), 200, &lib)
	if lib.MyRole != "viewer" || lib.CanDownload {
		t.Errorf("title viewer's library: %+v", lib)
	}
}

// TestSharingRevisionAndConflicts: each change moves the revision exactly
// once; a refused change leaves it alone.
func TestSharingRevisionAndConflicts(t *testing.T) {
	w := newShareWorld(t)
	e := w.e
	f := w.newFixture()
	tid := w.target.User.ID
	step := func(label string, wantRev int64, fn func()) {
		t.Helper()
		before := w.rev()
		fn()
		if got := w.rev() - before; got != wantRev {
			t.Errorf("%s: revision moved by %d, want %d", label, got, wantRev)
		}
	}
	var s map[string]any
	step("create share", 1, func() { s = w.share(w.owner, "library", f.lib, &tid, "view", nil) })
	id := s["id"].(string)
	step("share_exists", 0, func() {
		e.problem(e.do("POST", "/core/v1/shares", w.owner.AccessToken, map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib},
			"grantee": map[string]any{"kind": "user", "user_id": tid}, "action": "download"}), 409, "share_exists")
	})
	step("update share", 1, func() {
		e.mustJSON(e.do("PATCH", "/core/v1/shares/"+id, w.owner.AccessToken, map[string]any{"revision": 1, "action": "download"}), 200, &s)
	})
	if s["revision"].(float64) != 2 || s["action"] != "download" {
		t.Errorf("after update: %v", s)
	}
	step("stale revision", 0, func() {
		e.problem(e.do("PATCH", "/core/v1/shares/"+id, w.owner.AccessToken, map[string]any{"revision": 1, "action": "view"}), 409, "share_conflict")
	})
	step("past expiry", 0, func() {
		r := e.do("PATCH", "/core/v1/shares/"+id, w.owner.AccessToken, map[string]any{"revision": 2, "expires_at": time.Now().Add(-time.Hour).UnixMilli()})
		if r.status != 400 {
			t.Errorf("past expiry: %d %s", r.status, r.body)
		}
	})
	step("revoke", 1, func() { e.do("DELETE", "/core/v1/shares/"+id, w.owner.AccessToken, nil) })
	step("revoke again", 0, func() {
		if r := e.do("DELETE", "/core/v1/shares/"+id, w.owner.AccessToken, nil); r.status != 404 {
			t.Errorf("revoke again: %d", r.status)
		}
	})
	step("transfer", 1, func() {
		e.mustJSON(e.do("PATCH", "/core/v1/libraries/"+f.lib, w.admin.AccessToken, map[string]any{"owner_id": tid}), 200, nil)
	})
	step("transfer to the same owner", 0, func() {
		e.mustJSON(e.do("PATCH", "/core/v1/libraries/"+f.lib, w.admin.AccessToken, map[string]any{"owner_id": tid}), 200, nil)
	})
	step("rename", 1, func() {
		e.mustJSON(e.do("PATCH", "/core/v1/libraries/"+f.lib, w.target.AccessToken, map[string]any{"name": marker + " r"}), 200, nil)
	})
	step("rename to the same name", 0, func() {
		e.mustJSON(e.do("PATCH", "/core/v1/libraries/"+f.lib, w.target.AccessToken, map[string]any{"name": marker + " r"}), 200, nil)
	})
	step("delete", 1, func() {
		if r := e.do("DELETE", "/core/v1/libraries/"+f.lib, w.target.AccessToken, nil); r.status != 204 {
			t.Errorf("delete: %d %s", r.status, r.body)
		}
	})
	// A change by an actor the server has since disabled changes nothing.
	g := w.newFixture()
	yes := true
	if _, err := e.auth.UpdateUser(context.Background(), w.owner.User.ID, auth.UserPatch{Disabled: &yes}); err != nil {
		t.Fatal(err)
	}
	step("disabled owner", 0, func() {
		if r := e.do("POST", "/core/v1/shares", w.owner.AccessToken, map[string]any{"resource": map[string]any{"kind": "library", "id": g.lib},
			"grantee": map[string]any{"kind": "everyone"}, "action": "view"}); r.status == 201 {
			t.Errorf("a disabled owner shared: %s", r.body)
		}
	})
}

// TestSharingChangesTakeEffectAtOnce: a grantee's very next request sees a
// share made, edited or revoked, whatever the set cache holds.
func TestSharingChangesTakeEffectAtOnce(t *testing.T) {
	w := newShareWorld(t)
	e := w.e
	f := w.newFixture()
	sid := w.stranger.User.ID
	get := func() int {
		return e.do("GET", "/core/v1/libraries/"+f.lib, w.stranger.AccessToken, nil).status
	}
	dl := func() bool {
		var l struct {
			CanDownload bool `json:"can_download"`
		}
		e.mustJSON(e.do("GET", "/core/v1/libraries/"+f.lib, w.stranger.AccessToken, nil), 200, &l)
		return l.CanDownload
	}
	if get() != 404 {
		t.Fatal("stranger sees it")
	}
	s := w.share(w.owner, "library", f.lib, &sid, "view", nil)["id"].(string)
	if get() != 200 || dl() {
		t.Error("after share (view)")
	}
	e.mustJSON(e.do("PATCH", "/core/v1/shares/"+s, w.owner.AccessToken, map[string]any{"revision": 1, "action": "download"}), 200, nil)
	if !dl() {
		t.Error("after upgrade to download")
	}
	e.mustJSON(e.do("DELETE", "/core/v1/shares/"+s, w.owner.AccessToken, nil), 204, nil)
	if get() != 404 {
		t.Error("after revoke")
	}
	w.share(w.owner, "library", f.lib, &sid, "view", nil)
	if get() != 200 {
		t.Fatal("after share again")
	}
	e.mustJSON(e.do("DELETE", "/core/v1/libraries/"+f.lib, w.owner.AccessToken, nil), 204, nil)
	if get() != 404 {
		t.Error("after the library's delete")
	}
}

// TestSharingExpiry: an expired share is gone for its grantee everywhere, and
// gives way to a new one.
func TestSharingExpiry(t *testing.T) {
	w := newShareWorld(t)
	e := w.e
	f := w.newFixture()
	vid := w.vlib.User.ID
	exp := time.Now().Add(time.Hour).UnixMilli()
	s := w.share(w.owner, "library", f.lib, nil, "view", map[string]any{"expires_at": exp})["id"].(string)
	if r := e.do("GET", "/core/v1/shares/"+s, w.stranger.AccessToken, nil); r.status != 200 {
		t.Fatalf("a share to everyone, live: %d", r.status)
	}
	// vlib holds the library through f.sLib too; use a user with only the
	// expiring share: stranger.
	if r := e.do("GET", "/core/v1/libraries/"+f.lib, w.stranger.AccessToken, nil); r.status != 200 {
		t.Fatalf("live: %d", r.status)
	}
	w.offset.Store(int64(2 * time.Hour / time.Millisecond))
	for _, c := range []struct{ m, p string }{
		{"GET", "/core/v1/libraries/" + f.lib}, {"GET", "/core/v1/shares/" + s},
	} {
		if r := e.do(c.m, c.p, w.stranger.AccessToken, nil); r.status != 404 {
			t.Errorf("expired %s %s: %d %s", c.m, c.p, r.status, r.body)
		}
	}
	for _, c := range []struct {
		m    string
		body any
	}{{"PATCH", map[string]any{"revision": 1, "action": "download"}}, {"DELETE", nil}} {
		if r := e.do(c.m, "/core/v1/shares/"+s, w.stranger.AccessToken, c.body); r.status != 404 {
			t.Errorf("expired share %s by its grantee: %d %s", c.m, r.status, r.body)
		}
	}
	var page struct{ Items []any }
	e.mustJSON(e.do("GET", "/core/v1/me/shared-with-me", w.stranger.AccessToken, nil), 200, &page)
	if len(page.Items) != 0 {
		t.Errorf("shared-with-me lists an expired share: %v", page.Items)
	}
	var acc struct {
		View struct {
			LibraryIDs []string `json:"library_ids"`
		}
	}
	e.mustJSON(e.do("GET", "/core/v1/me/access", w.stranger.AccessToken, nil), 200, &acc)
	if len(acc.View.LibraryIDs) != 0 {
		t.Errorf("access names an expired share's library: %v", acc)
	}
	// It gives way to a new one, to everyone, and a live one then refuses.
	w.share(w.owner, "library", f.lib, nil, "view", nil)
	e.problem(e.do("POST", "/core/v1/shares", w.owner.AccessToken, map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib},
		"grantee": map[string]any{"kind": "everyone"}, "action": "view"}), 409, "share_exists")
	_ = vid
	// A share created with an expiry in the past is refused.
	r := e.do("POST", "/core/v1/shares", w.owner.AccessToken, map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib},
		"grantee": map[string]any{"kind": "user", "user_id": w.target.User.ID}, "action": "view", "expires_at": time.Now().Add(-time.Minute).UnixMilli()})
	if r.status != 400 {
		t.Errorf("past expiry on create: %d %s", r.status, r.body)
	}
}

// TestSharingConcurrentCreate: of many identical creates exactly one wins.
func TestSharingConcurrentCreate(t *testing.T) {
	w := newShareWorld(t)
	e := w.e
	f := w.newFixture()
	body := map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib},
		"grantee": map[string]any{"kind": "user", "user_id": w.target.User.ID}, "action": "view"}
	const n = 12
	var wg sync.WaitGroup
	res := make([]result, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res[i] = e.do("POST", "/core/v1/shares", w.owner.AccessToken, body)
		}()
	}
	wg.Wait()
	won, lost := 0, 0
	for _, r := range res {
		switch {
		case r.status == 201:
			won++
		case r.status == 409 && codeOf(r.body) == "share_exists":
			lost++
		default:
			t.Errorf("unexpected: %d %s", r.status, r.body)
		}
	}
	if won != 1 || lost != n-1 {
		t.Errorf("won %d lost %d", won, lost)
	}
	if c := w.count(`SELECT COUNT(*) FROM shares WHERE library_id = ? AND grantee_id = ?`, f.lib, w.target.User.ID); c != 1 {
		t.Errorf("%d share rows", c)
	}
	// Concurrent edits on one revision: one wins.
	var s map[string]any
	e.mustJSON(e.do("GET", "/core/v1/shares?library_id="+f.lib+"&grantee_id="+w.target.User.ID, w.owner.AccessToken, nil), 200, &struct{}{})
	sid := ""
	var page struct{ Items []struct{ ID string } }
	e.mustJSON(e.do("GET", "/core/v1/shares?grantee_id="+w.target.User.ID, w.owner.AccessToken, nil), 200, &page)
	sid = page.Items[0].ID
	_ = s
	won, lost = 0, 0
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			act := []string{"view", "download"}[i%2]
			res[i] = e.do("PATCH", "/core/v1/shares/"+sid, w.owner.AccessToken, map[string]any{"revision": 1, "action": act})
		}()
	}
	wg.Wait()
	for _, r := range res {
		switch {
		case r.status == 200:
			won++
		case r.status == 409 && codeOf(r.body) == "share_conflict":
			lost++
		default:
			t.Errorf("unexpected patch: %d %s", r.status, r.body)
		}
	}
	if won != 1 {
		t.Errorf("patch won %d lost %d", won, lost)
	}
}

// TestSharingAuditAndLogs: the six operations each write one audit row with
// the actor, the operation, the target and a time; no row and no log line
// holds a library name, a display name or a path.
func TestSharingAuditAndLogs(t *testing.T) {
	w := newShareWorld(t)
	e := w.e
	ctx := context.Background()
	start := time.Now().Unix() - 1
	l := w.post(w.owner.AccessToken, "/core/v1/libraries", map[string]any{"name": marker + " Audited", "kind": "movies"}, 201)["id"].(string)
	tid := w.target.User.ID
	s := w.share(w.owner, "library", l, &tid, "view", nil)["id"].(string)
	e.mustJSON(e.do("PATCH", "/core/v1/shares/"+s, w.owner.AccessToken, map[string]any{"revision": 1, "action": "download"}), 200, nil)
	e.mustJSON(e.do("DELETE", "/core/v1/shares/"+s, w.owner.AccessToken, nil), 204, nil)
	e.mustJSON(e.do("PATCH", "/core/v1/libraries/"+l, w.admin.AccessToken, map[string]any{"owner_id": tid}), 200, nil)
	e.mustJSON(e.do("DELETE", "/core/v1/libraries/"+l, w.target.AccessToken, nil), 204, nil)
	for _, c := range []struct{ op, target, actor string }{
		{"create-library", l, w.owner.User.ID}, {"create-share", s, w.owner.User.ID}, {"update-share", s, w.owner.User.ID},
		{"revoke-share", s, w.owner.User.ID}, {"transfer-library", l, w.admin.User.ID}, {"delete-library", l, w.target.User.ID},
	} {
		var actor string
		var created int64
		rows, err := e.f.DB.QueryContext(ctx, `SELECT actor, created FROM audit WHERE operation = ? AND target = ?`, c.op, c.target)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for rows.Next() {
			n++
			if err := rows.Scan(&actor, &created); err != nil {
				t.Fatal(err)
			}
		}
		rows.Close()
		if n != 1 || actor != c.actor || created < start || created > time.Now().Unix()+1 {
			t.Errorf("%s: %d rows, actor %q (want %q), created %d", c.op, n, actor, c.actor, created)
		}
	}
	rows, err := e.f.DB.QueryContext(ctx, `SELECT id, actor, operation, target FROM audit`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var a, b, c, d string
		if err := rows.Scan(&a, &b, &c, &d); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(a+b+c+d, marker) {
			t.Errorf("audit row holds a name: %s %s %s %s", a, b, c, d)
		}
	}
	if strings.Contains(w.logs.String(), marker) {
		t.Errorf("a log line holds a name: %s", w.logs.String())
	}
	// A refused change writes no audit row.
	before := w.count(`SELECT COUNT(*) FROM audit`)
	f := w.newFixture()
	after1 := w.count(`SELECT COUNT(*) FROM audit`)
	e.do("DELETE", "/core/v1/libraries/"+f.lib, w.vlib.AccessToken, nil)
	e.do("POST", "/core/v1/shares", w.vlib.AccessToken, map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib}, "grantee": map[string]any{"kind": "everyone"}, "action": "view"})
	e.do("PATCH", "/core/v1/shares/"+f.sLib, w.admin.AccessToken, map[string]any{"revision": 1, "action": "view"})
	e.do("PATCH", "/core/v1/libraries/"+f.lib, w.owner.AccessToken, map[string]any{"owner_id": tid})
	if after2 := w.count(`SELECT COUNT(*) FROM audit`); after2 != after1 || after1 <= before {
		t.Errorf("audit rows: %d, after fixture %d, after refusals %d", before, after1, after2)
	}
}

// failingEnsure fails the in-transaction key step.
type failingEnsure struct{ testKeys }

func (failingEnsure) Ensure(context.Context, *sql.Tx, string) error {
	return errors.New("key store down")
}

// TestCreateLibraryKeyFailureLeavesNothing: a library whose key cannot be
// made is not created: no row, no audit row, no revision change.
func TestCreateLibraryKeyFailureLeavesNothing(t *testing.T) {
	e := newAdvEnv(t, advOpts{limits: noLimits(), keys: failingEnsure{}})
	_, _, admin := e.personas()
	ctx := context.Background()
	rev, _ := e.acc.Revision(ctx)
	var libs, aud int
	count := func() (int, int) {
		_ = e.f.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM libraries`).Scan(&libs)
		_ = e.f.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit`).Scan(&aud)
		return libs, aud
	}
	l0, a0 := count()
	r := e.do("POST", "/core/v1/libraries", admin.AccessToken, map[string]any{"name": marker + " NoKey", "kind": "music"})
	if r.status < 500 {
		t.Errorf("create with a failing key step: %d %s", r.status, r.body)
	}
	if strings.Contains(string(r.body), marker) || strings.Contains(string(r.body), "key store") {
		t.Errorf("body leaks: %s", r.body)
	}
	l1, a1 := count()
	if l1 != l0 || a1 != a0 {
		t.Errorf("libraries %d->%d, audit %d->%d", l0, l1, a0, a1)
	}
	if r2, _ := e.acc.Revision(ctx); r2 != rev {
		t.Errorf("revision %d -> %d", rev, r2)
	}
}

// TestSharingTransferAndDelete: ownership moves, shares follow the ruling,
// and a deleted library is in nobody's access set.
func TestSharingTransferAndDelete(t *testing.T) {
	w := newShareWorld(t)
	e := w.e
	f := w.newFixture()
	tid := w.target.User.ID
	// The new owner holds a share of their own on it, and the library has one for everyone.
	own := w.share(w.owner, "library", f.lib, &tid, "view", nil)["id"].(string)
	// transfer: unknown, disabled, non-admin
	for _, c := range []struct {
		name, owner string
		tok         string
		want        int
	}{
		{"unknown", "00000000-0000-4000-8000-000000000001", w.admin.AccessToken, 400},
		{"disabled", w.disabled.User.ID, w.admin.AccessToken, 400},
		{"non-admin", tid, w.owner.AccessToken, 403},
		{"empty", "", w.admin.AccessToken, 400},
	} {
		r := e.do("PATCH", "/core/v1/libraries/"+f.lib, c.tok, map[string]any{"owner_id": c.owner})
		if r.status != c.want {
			t.Errorf("transfer to %s: %d %s", c.name, r.status, r.body)
		}
		if strings.Contains(string(r.body), c.owner) && c.owner != "" {
			t.Errorf("transfer to %s echoes the id: %s", c.name, r.body)
		}
	}
	var l struct {
		Owner struct{ ID string }
	}
	e.mustJSON(e.do("PATCH", "/core/v1/libraries/"+f.lib, w.admin.AccessToken, map[string]any{"owner_id": tid}), 200, &l)
	if l.Owner.ID != tid {
		t.Errorf("owner %v", l)
	}
	if r := e.do("GET", "/core/v1/libraries/"+f.lib, w.owner.AccessToken, nil); r.status != 404 {
		t.Errorf("the old owner keeps the library: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/core/v1/shares/"+own, w.admin.AccessToken, nil); r.status != 404 {
		t.Errorf("the new owner's own share stays: %d", r.status)
	}
	for _, s := range []string{f.sLib, f.sDL, f.sTitle} {
		if r := e.do("GET", "/core/v1/shares/"+s, w.target.AccessToken, nil); r.status != 200 {
			t.Errorf("share %s lost in the transfer: %d", s, r.status)
		}
	}
	var role struct {
		MyRole string `json:"my_role"`
	}
	e.mustJSON(e.do("GET", "/core/v1/libraries/"+f.lib, w.target.AccessToken, nil), 200, &role)
	if role.MyRole != "owner" {
		t.Errorf("new owner's role %q", role.MyRole)
	}
	// The old owner cannot share it any more.
	if r := e.do("POST", "/core/v1/shares", w.owner.AccessToken, map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib},
		"grantee": map[string]any{"kind": "everyone"}, "action": "view"}); r.status != 404 {
		t.Errorf("old owner shares: %d %s", r.status, r.body)
	}
	// Deleting a user who owns a library is refused.
	r := e.do("DELETE", "/api/v1/admin/users/"+tid, w.admin.AccessToken, nil)
	e.problem(r, 409, "owner_has_libraries")
	// Delete: shares go, nobody's set names the library or its title.
	e.mustJSON(e.do("DELETE", "/core/v1/libraries/"+f.lib, w.target.AccessToken, nil), 204, nil)
	if n := w.count(`SELECT COUNT(*) FROM shares WHERE library_id = ?`, f.lib); n != 0 {
		t.Errorf("%d shares survive the delete", n)
	}
	for _, who := range []tokens{w.vlib, w.vdl, w.vtitle, w.target, w.admin} {
		var acc struct {
			View, Download struct {
				LibraryIDs []string `json:"library_ids"`
				TitleIDs   []string `json:"title_ids"`
			}
		}
		e.mustJSON(e.do("GET", "/core/v1/me/access", who.AccessToken, nil), 200, &acc)
		all := strings.Join(append(append(acc.View.LibraryIDs, acc.View.TitleIDs...), append(acc.Download.LibraryIDs, acc.Download.TitleIDs...)...), ",")
		if strings.Contains(all, f.lib) || strings.Contains(all, f.title) {
			t.Errorf("%s still has %s: %v", who.User.ID, all, acc)
		}
	}
	// A title that outlives its library cannot be shared.
	if r := e.do("POST", "/core/v1/shares", w.owner.AccessToken, map[string]any{"resource": map[string]any{"kind": "title", "id": f.title},
		"grantee": map[string]any{"kind": "everyone"}, "action": "view"}); r.status != 404 {
		t.Errorf("share of a title in a deleted library: %d %s", r.status, r.body)
	}
	_ = url.QueryEscape
}

// TestSharingInputs: names, ids, unknown members, expiry and paging.
func TestSharingInputs(t *testing.T) {
	w := newShareWorld(t)
	e := w.e
	post := func(body any) result { return e.do("POST", "/core/v1/libraries", w.owner.AccessToken, body) }
	for _, c := range []struct {
		name string
		body any
		want int
	}{
		{"100", map[string]any{"name": strings.Repeat("é", 100), "kind": "movies"}, 201},
		{"101", map[string]any{"name": strings.Repeat("é", 101), "kind": "movies"}, 400},
		{"empty", map[string]any{"name": "", "kind": "movies"}, 400},
		{"spaces", map[string]any{"name": "   ", "kind": "movies"}, 400},
		{"control", map[string]any{"name": "a\x07b", "kind": "movies"}, 400},
		{"newline", map[string]any{"name": "a\nb", "kind": "movies"}, 400},
		{"bidi", map[string]any{"name": "a\u202eb", "kind": "movies"}, 400},
		{"isolate", map[string]any{"name": "a\u2066b", "kind": "movies"}, 400},
		{"zero width space", map[string]any{"name": "a\u200bb", "kind": "movies"}, 400},
		{"unknown kind", map[string]any{"name": "k", "kind": "books"}, 400},
		{"unknown member", map[string]any{"name": "u", "kind": "movies", "bogus": 1}, 400},
		{"owner_id by a non-admin", map[string]any{"name": "o", "kind": "movies", "owner_id": w.target.User.ID}, 403},
		{"native without folder", map[string]any{"name": "n", "kind": "music", "source_mode": "native"}, 400},
		{"vault with folder", map[string]any{"name": "v", "kind": "music", "native_folder": map[string]any{"root": "r", "path": "p"}}, 400},
	} {
		if r := post(c.body); r.status != c.want {
			t.Errorf("create %s: %d %s", c.name, r.status, r.body)
		}
	}
	e.problem(post(map[string]any{"name": strings.Repeat("é", 100), "kind": "movies"}), 409, "conflict")
	// Names are compared as stored: whitespace trimmed, so a padded duplicate collides.
	e.problem(post(map[string]any{"name": "  " + strings.Repeat("é", 100) + " ", "kind": "movies"}), 409, "conflict")
	f := w.newFixture()
	long := strings.Repeat("a", 129)
	for _, c := range []struct {
		m, p string
		body any
	}{
		{"GET", "/core/v1/libraries/" + long, nil},
		{"PATCH", "/core/v1/libraries/" + long, map[string]any{"name": "x"}},
		{"DELETE", "/core/v1/libraries/" + long, nil},
		{"GET", "/core/v1/shares/" + long, nil},
		{"PATCH", "/core/v1/shares/" + long, map[string]any{"revision": 1}},
		{"DELETE", "/core/v1/shares/" + long, nil},
	} {
		if r := e.do(c.m, c.p, w.owner.AccessToken, c.body); r.status != 404 && r.status != 400 {
			t.Errorf("%s %s with a long id: %d", c.m, c.p[:30], r.status)
		}
	}
	for _, c := range []struct {
		name string
		body any
	}{
		{"long resource id", map[string]any{"resource": map[string]any{"kind": "title", "id": long}, "grantee": map[string]any{"kind": "everyone"}, "action": "view"}},
		{"long grantee", map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib}, "grantee": map[string]any{"kind": "user", "user_id": long}, "action": "view"}},
		{"unknown member", map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib}, "grantee": map[string]any{"kind": "everyone"}, "action": "view", "x": 1}},
		{"unknown nested", map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib, "x": 1}, "grantee": map[string]any{"kind": "everyone"}, "action": "view"}},
		{"bad action", map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib}, "grantee": map[string]any{"kind": "everyone"}, "action": "edit"}},
		{"bad kind", map[string]any{"resource": map[string]any{"kind": "episode", "id": f.lib}, "grantee": map[string]any{"kind": "everyone"}, "action": "view"}},
		{"everyone with a user", map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib}, "grantee": map[string]any{"kind": "everyone", "user_id": w.target.User.ID}, "action": "view"}},
		{"user without id", map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib}, "grantee": map[string]any{"kind": "user"}, "action": "view"}},
		{"negative expiry", map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib}, "grantee": map[string]any{"kind": "everyone"}, "action": "view", "expires_at": -5}},
		{"past expiry", map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib}, "grantee": map[string]any{"kind": "everyone"}, "action": "view", "expires_at": 1000}},
		{"self", map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib}, "grantee": map[string]any{"kind": "user", "user_id": w.owner.User.ID}, "action": "view"}},
		{"disabled grantee", map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib}, "grantee": map[string]any{"kind": "user", "user_id": w.disabled.User.ID}, "action": "view"}},
		{"unknown grantee", map[string]any{"resource": map[string]any{"kind": "library", "id": f.lib}, "grantee": map[string]any{"kind": "user", "user_id": "00000000-0000-4000-8000-000000000002"}, "action": "view"}},
	} {
		if r := e.do("POST", "/core/v1/shares", w.owner.AccessToken, c.body); r.status != 400 {
			t.Errorf("create share, %s: %d %s", c.name, r.status, r.body)
		}
	}
	if r := e.do("PATCH", "/core/v1/shares/"+f.sLib, w.owner.AccessToken, map[string]any{"revision": 1, "grantee": map[string]any{"kind": "everyone"}}); r.status != 400 {
		t.Errorf("patch with a grantee: %d %s", r.status, r.body)
	}
	if r := e.do("PATCH", "/core/v1/libraries/"+f.lib, w.owner.AccessToken, map[string]any{"source_mode": "native"}); r.status != 400 {
		t.Errorf("patch source_mode: %d %s", r.status, r.body)
	}
	if r := e.do("PATCH", "/core/v1/libraries/"+f.lib, w.owner.AccessToken, map[string]any{"name": strings.Repeat("x", 101)}); r.status != 400 {
		t.Errorf("rename too long: %d %s", r.status, r.body)
	}
	// native_admin_only / native_disabled / source_mode_not_allowed.
	nat := func(tok, kind string) result {
		return e.do("POST", "/core/v1/libraries", tok, map[string]any{"name": marker + kind + tok[:5], "kind": kind, "source_mode": "native", "native_folder": map[string]any{"root": "r", "path": "p"}})
	}
	e.problem(nat(w.owner.AccessToken, "music"), 403, "native_admin_only")
	e.problem(nat(w.admin.AccessToken, "music"), 409, "native_disabled")
	e.problem(nat(w.admin.AccessToken, "movies"), 422, "source_mode_not_allowed")
	// Paging.
	for _, p := range []string{"limit=0", "limit=-1", "limit=201", "limit=x"} {
		for _, path := range []string{"/core/v1/libraries", "/core/v1/shares", "/core/v1/me/shared-with-me", "/core/v1/share-recipients"} {
			if r := e.do("GET", path+"?"+p, w.owner.AccessToken, nil); r.status != 400 {
				t.Errorf("%s?%s: %d", path, p, r.status)
			}
		}
	}
	for i := 0; i < 4; i++ {
		w.newFixture()
	}
	var page struct {
		Items      []struct{ ID string }
		NextCursor *string `json:"next_cursor"`
	}
	e.mustJSON(e.do("GET", "/core/v1/shares?limit=2", w.owner.AccessToken, nil), 200, &page)
	if len(page.Items) != 2 || page.NextCursor == nil {
		t.Fatalf("page: %+v", page)
	}
	cur := *page.NextCursor
	for _, path := range []string{"/core/v1/libraries", "/core/v1/me/shared-with-me", "/core/v1/share-recipients", "/core/v1/share-recipients?q=a"} {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		if r := e.do("GET", path+sep+"cursor="+cur, w.owner.AccessToken, nil); r.status != 400 {
			t.Errorf("a share cursor on %s: %d %s", path, r.status, r.body)
		}
	}
	// A recipients cursor under one search prefix is refused under another.
	e.mustJSON(e.do("GET", "/core/v1/share-recipients?q=&limit=2", w.owner.AccessToken, nil), 200, &page)
	if page.NextCursor == nil {
		t.Fatal("no recipients cursor")
	}
	if r := e.do("GET", "/core/v1/share-recipients?q="+marker+"&limit=2&cursor="+*page.NextCursor, w.owner.AccessToken, nil); r.status != 400 {
		t.Errorf("a recipients cursor under another prefix: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/core/v1/shares?cursor=garbage", w.owner.AccessToken, nil); r.status != 400 {
		t.Errorf("garbage cursor: %d", r.status)
	}
	// A cursor walks the whole list once.
	seen := map[string]bool{}
	path := "/core/v1/shares?limit=3"
	for {
		e.mustJSON(e.do("GET", path, w.owner.AccessToken, nil), 200, &page)
		for _, it := range page.Items {
			if seen[it.ID] {
				t.Errorf("share %s twice", it.ID)
			}
			seen[it.ID] = true
		}
		if page.NextCursor == nil {
			break
		}
		path = "/core/v1/shares?limit=3&cursor=" + *page.NextCursor
	}
	if want := w.count(`SELECT COUNT(*) FROM shares s JOIN libraries l ON l.id = s.library_id WHERE l.owner_id = ?`, w.owner.User.ID); len(seen) != want {
		t.Errorf("walked %d shares, owner has %d", len(seen), want)
	}
}
