package api_test

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth/oidctest"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

// TestSignInFlow drives start -> fake issuer -> callback -> exchange ->
// /me -> refresh -> sign-out through the HTTP handlers.
func TestSignInFlow(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})

	var info apigen.ServerInfo
	e.mustJSON(e.do("GET", "/api/v1/server", "", nil), 200, &info)
	if !info.SetupRequired || info.APIVersion == "" {
		t.Fatalf("server info %+v", info)
	}

	tok := e.signIn("sub-dana", "Dana", "")
	if tok.AccessToken == "" || tok.RefreshToken == "" || tok.User.DisplayName != "Dana" || tok.User.IsAdmin {
		t.Fatalf("token set %+v", tok.TokenSet)
	}
	if d := tok.ServerTime - time.Now().UnixMilli(); d > 5000 || d < -5000 {
		t.Fatalf("server_time off by %d ms", d)
	}
	if tok.AccessExpiresAt <= tok.ServerTime || tok.RefreshExpiresAt <= tok.AccessExpiresAt {
		t.Fatalf("expiries %d %d", tok.AccessExpiresAt, tok.RefreshExpiresAt)
	}

	var me coregen.User
	e.mustJSON(e.do("GET", "/core/v1/me", tok.AccessToken, nil), 200, &me)
	if me.ID != tok.User.ID {
		t.Fatalf("me %+v", me)
	}
	var devs apigen.DevicePage
	e.mustJSON(e.do("GET", "/core/v1/me/devices", tok.AccessToken, nil), 200, &devs)
	if len(devs.Items) != 1 || !devs.Items[0].Current || devs.Items[0].ID != tok.Device.ID {
		t.Fatalf("devices %+v", devs)
	}

	// Signing in again with the same device id keeps one session per device.
	again := e.signIn("sub-dana", "Dana", tok.Device.ID)
	if again.Device.ID != tok.Device.ID {
		t.Fatalf("device id changed: %s -> %s", tok.Device.ID, again.Device.ID)
	}
	e.problem(e.do("GET", "/core/v1/me", tok.AccessToken, nil), 401, "unauthenticated")
	tok = again

	var next coregen.TokenSet
	e.mustJSON(e.do("POST", "/core/v1/auth/refresh", "", map[string]string{"refresh_token": tok.RefreshToken}), 200, &next)
	if next.RefreshToken == tok.RefreshToken || next.AccessToken == tok.AccessToken {
		t.Fatal("refresh did not rotate")
	}
	e.mustJSON(e.do("GET", "/core/v1/me", next.AccessToken, nil), 200, nil)

	// Presenting the rotated refresh token again ends the session.
	e.problem(e.do("POST", "/core/v1/auth/refresh", "", map[string]string{"refresh_token": tok.RefreshToken}), 401, "session_revoked")
	e.problem(e.do("GET", "/core/v1/me", next.AccessToken, nil), 401, "unauthenticated")

	fresh := e.signIn("sub-dana", "Dana", "")
	if r := e.do("POST", "/core/v1/auth/sign-out", fresh.AccessToken, nil); r.status != 204 {
		t.Fatalf("sign-out: %d %s", r.status, r.body)
	}
	e.problem(e.do("GET", "/core/v1/me", fresh.AccessToken, nil), 401, "unauthenticated")
	e.problem(e.do("POST", "/core/v1/auth/refresh", "", map[string]string{"refresh_token": fresh.RefreshToken}), 401, "unauthenticated")
}

func TestSignInErrors(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	_, challenge := oidctest.PKCE()
	start := func(redirect string) result {
		return e.do("POST", "/core/v1/auth/oidc/start", "", map[string]any{
			"redirect_uri": redirect, "state": "s", "code_challenge": challenge,
			"device_name": "d", "device_platform": "cli",
		})
	}
	e.problem(start("https://evil.example/callback"), 400, "redirect_not_allowed")
	e.problem(start("http://127.0.0.1:1234/callback#x"), 400, "redirect_not_allowed")
	e.problem(e.do("POST", "/core/v1/auth/oidc/exchange", "", map[string]string{"code": "nope", "code_verifier": strings.Repeat("v", 43)}), 400, "invalid_login_code")

	// A callback with an unknown state is a static page, not a redirect.
	r := e.do("GET", "/core/v1/auth/oidc/callback?state=zq7Probe&code=x", "", nil)
	if r.status != 400 || !strings.HasPrefix(r.header.Get("Content-Type"), "text/html") || r.header.Get("Location") != "" {
		t.Fatalf("callback: %d %v %s", r.status, r.header, r.body)
	}
	if bytes.Contains(r.body, []byte("zq7Probe")) {
		t.Fatal("callback page echoes request input")
	}
}

func TestSetupClaim(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	ctx := context.Background()
	code, ok, err := e.auth.EnsureSetupCode(ctx)
	if err != nil || !ok {
		t.Fatalf("setup code: %v %v", ok, err)
	}
	var replaced []string
	e.auth.OnSetupCode(func(c string, _ time.Time) { replaced = append(replaced, c) })
	tok := e.signIn("sub-erin", "Erin", "")
	e.problem(e.do("POST", "/core/v1/setup/claim", tok.AccessToken, map[string]string{"code": "wrong"}), 403, "invalid_setup_code")
	e.problem(e.do("POST", "/core/v1/setup/claim", tok.AccessToken, map[string]string{"code": strings.Repeat("x", 100)}), 403, "invalid_setup_code")
	var me coregen.User
	e.mustJSON(e.do("POST", "/core/v1/setup/claim", tok.AccessToken, map[string]string{"code": code}), 200, &me)
	if !me.IsAdmin {
		t.Fatal("not admin after claim")
	}
	var info apigen.ServerInfo
	e.mustJSON(e.do("GET", "/api/v1/server", "", nil), 200, &info)
	if info.SetupRequired {
		t.Fatal("setup still required after claim")
	}
	e.problem(e.do("POST", "/core/v1/setup/claim", tok.AccessToken, map[string]string{"code": code}), 409, "admin_exists")
	e.mustJSON(e.do("GET", "/api/v1/admin/status", tok.AccessToken, nil), 200, nil)
	_ = replaced
}

func TestSetupClaimUserRateLimit(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	if _, _, err := e.auth.EnsureSetupCode(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.auth.OnSetupCode(func(string, time.Time) {})
	tok := e.signIn("sub-fay", "Fay", "")
	var last result
	for range 10 {
		last = e.do("POST", "/core/v1/setup/claim", tok.AccessToken, map[string]string{"code": "wrong"})
		if last.status == http.StatusTooManyRequests {
			break
		}
	}
	e.problem(last, 429, "rate_limited")
	if last.header.Get("Retry-After") == "" {
		t.Fatal("429 without Retry-After")
	}
}

func TestRateLimitPerIP(t *testing.T) {
	lim := api.Limits{Start: auth.NewLimiter(time.Hour, 2, 0, nil)}
	e := newEnv(t, envOpts{limits: &lim})
	_, challenge := oidctest.PKCE()
	var last result
	for range 3 {
		last = e.do("POST", "/core/v1/auth/oidc/start", "", map[string]any{
			"redirect_uri": clientRedirect, "state": "s", "code_challenge": challenge,
			"device_name": "d", "device_platform": "cli",
		})
	}
	e.problem(last, 429, "rate_limited")
	if last.header.Get("Retry-After") == "" {
		t.Fatal("429 without Retry-After")
	}
	// Other routes are unaffected.
	e.mustJSON(e.do("GET", "/api/v1/healthz", "", nil), 200, nil)
}

func TestProblemShapesAndHeaders(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	_, alice, _ := e.personas()

	r := e.do("GET", "/api/v1/items/"+missingID, alice.AccessToken, nil)
	p := e.problem(r, 404, "not_found")
	if p.Type != "about:blank" {
		t.Fatalf("type %q", p.Type)
	}
	for k, want := range map[string]string{
		"X-Content-Type-Options": "nosniff", "Cache-Control": "no-store",
		"Referrer-Policy": "no-referrer", "X-Frame-Options": "DENY",
	} {
		if got := r.header.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if !strings.Contains(r.header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Errorf("CSP %q", r.header.Get("Content-Security-Policy"))
	}

	// A client's request id is not trusted.
	r = e.doHeaders("GET", "/api/v1/healthz", "", nil, map[string]string{"X-Request-Id": "evil"})
	if id := r.header.Get("X-Request-Id"); id == "" || id == "evil" {
		t.Fatalf("request id %q", id)
	}

	e.problem(e.do("GET", "/api/v1/items?limit=0", alice.AccessToken, nil), 400, "invalid_request")
	e.problem(e.do("GET", "/api/v1/items?limit=abc", alice.AccessToken, nil), 400, "invalid_request")
	e.problem(e.do("GET", "/api/v1/items?sort=bogus", alice.AccessToken, nil), 400, "invalid_request")
	e.problem(e.do("GET", "/api/v1/items?cursor=garbage", alice.AccessToken, nil), 400, "invalid_cursor")
	e.problem(e.do("GET", "/api/v1/search?q=", alice.AccessToken, nil), 400, "invalid_request")
	e.problem(e.do("POST", "/core/v1/auth/refresh", "", "{not json"), 400, "invalid_request")

	big := `{"refresh_token":"` + strings.Repeat("a", 2<<20) + `"}`
	e.problem(e.do("POST", "/core/v1/auth/refresh", "", big), 413, "body_too_large")
}

func TestBrowse(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	_, alice, _ := e.personas()
	tk := alice.AccessToken

	var libs apigen.LibraryPage
	e.mustJSON(e.do("GET", "/api/v1/libraries", tk, nil), 200, &libs)
	if len(libs.Items) != 2 {
		t.Fatalf("libraries %+v", libs)
	}
	var page apigen.ItemPage
	e.mustJSON(e.do("GET", "/api/v1/items?library_id="+e.f.Films.ID+"&limit=2&sort=title", tk, nil), 200, &page)
	if len(page.Items) != 2 || page.NextCursor == nil {
		t.Fatalf("page 1 %+v", page)
	}
	var page2 apigen.ItemPage
	e.mustJSON(e.do("GET", "/api/v1/items?library_id="+e.f.Films.ID+"&limit=2&sort=title&cursor="+*page.NextCursor, tk, nil), 200, &page2)
	if len(page2.Items) != 1 || page2.NextCursor != nil || page2.Items[0].ID == page.Items[0].ID {
		t.Fatalf("page 2 %+v", page2)
	}
	// Alice cannot see the Tube library.
	e.problem(e.do("GET", "/api/v1/items/"+e.f.ChannelID, tk, nil), 404, "not_found")
	e.problem(e.do("GET", "/api/v1/libraries/"+e.f.Tube.ID, tk, nil), 404, "not_found")

	var d apigen.ItemDetail
	e.mustJSON(e.do("GET", "/api/v1/items/"+e.f.MatrixID, tk, nil), 200, &d)
	if d.ID != e.f.MatrixID || d.Artwork.Poster == nil || d.Artwork.Poster.ID != e.f.MatrixPosterID {
		t.Fatalf("detail %+v", d)
	}

	var ud apigen.UserData
	e.mustJSON(e.do("PUT", "/api/v1/items/"+e.f.MatrixID+"/played", tk, nil), 200, &ud)
	if !ud.Played {
		t.Fatal("not played")
	}
	e.mustJSON(e.do("PUT", "/api/v1/items/"+e.f.MatrixID+"/favourite", tk, nil), 200, &ud)
	if !ud.Favourite || !ud.Played {
		t.Fatalf("user data %+v", ud)
	}
	e.mustJSON(e.do("GET", "/api/v1/items?favourite=true", tk, nil), 200, &page)
	if len(page.Items) != 1 || page.Items[0].ID != e.f.MatrixID {
		t.Fatalf("favourites %+v", page)
	}
	e.mustJSON(e.do("DELETE", "/api/v1/items/"+e.f.MatrixID+"/played", tk, nil), 200, &ud)
	if ud.Played {
		t.Fatal("still played")
	}
	var home apigen.Home
	e.mustJSON(e.do("GET", "/api/v1/home", tk, nil), 200, &home)
	if len(home.Favourites) != 1 || len(home.Latest) == 0 {
		t.Fatalf("home %+v", home)
	}
	for _, row := range home.Latest {
		if row.Library.ID == e.f.Tube.ID {
			t.Fatal("home shows an invisible library")
		}
	}
	e.mustJSON(e.do("DELETE", "/api/v1/items/"+e.f.MatrixID+"/favourite", tk, nil), 200, &ud)

	var sr apigen.SearchResults
	e.mustJSON(e.do("GET", "/api/v1/search?q=matrix", tk, nil), 200, &sr)
	if len(sr.Items) == 0 || sr.Items[0].ID != e.f.MatrixID {
		t.Fatalf("search %+v", sr)
	}
	e.mustJSON(e.do("GET", "/api/v1/items/"+e.f.SeriesID+"/children", tk, nil), 200, &page)
	if len(page.Items) != 2 {
		t.Fatalf("seasons %+v", page)
	}
	e.mustJSON(e.do("GET", "/api/v1/items/"+e.f.SeriesID+"/episodes", tk, nil), 200, &page)
	if len(page.Items) != 5 {
		t.Fatalf("episodes %d", len(page.Items))
	}
	e.mustJSON(e.do("GET", "/api/v1/people/"+e.f.KeanuID, tk, nil), 200, nil)
	e.mustJSON(e.do("GET", "/api/v1/genres", tk, nil), 200, nil)
}

func TestArtwork(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	bob, alice, _ := e.personas()
	id := e.f.MatrixPosterID
	path := "/api/v1/artwork/" + id + "/small"

	e.problem(e.do("GET", path, alice.AccessToken, nil), 404, "not_found") // no file yet
	dir := filepath.Join(e.dataDir, "artwork", id[:2])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	jpeg := []byte("\xff\xd8\xff fake jpeg")
	if err := os.WriteFile(filepath.Join(dir, id+"-s.jpg"), jpeg, 0o644); err != nil {
		t.Fatal(err)
	}
	r := e.do("GET", path, alice.AccessToken, nil)
	if r.status != 200 || !bytes.Equal(r.body, jpeg) || r.header.Get("Content-Type") != "image/jpeg" {
		t.Fatalf("artwork: %d %v", r.status, r.header)
	}
	etag := r.header.Get("ETag")
	if etag != `"abc-s"` || !strings.Contains(r.header.Get("Cache-Control"), "immutable") {
		t.Fatalf("etag %q cache %q", etag, r.header.Get("Cache-Control"))
	}
	r = e.doHeaders("GET", path, alice.AccessToken, nil, map[string]string{"If-None-Match": `W/"other", ` + etag})
	if r.status != 304 || len(r.body) != 0 || r.header.Get("ETag") != etag {
		t.Fatalf("conditional: %d %q", r.status, r.body)
	}
	e.problem(e.do("GET", "/api/v1/artwork/"+id+"/huge", alice.AccessToken, nil), 404, "not_found")
	e.problem(e.do("GET", path, bob.AccessToken, nil), 404, "not_found")
	e.problem(e.do("GET", "/api/v1/artwork/..%2F..%2Fetc/small", alice.AccessToken, nil), 404, "not_found")
}

func TestAdminFlows(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	bob, _, admin := e.personas()
	tk := admin.AccessToken

	var st apigen.ServerStatus
	e.mustJSON(e.do("GET", "/api/v1/admin/status", tk, nil), 200, &st)

	var lib apigen.AdminLibrary
	e.mustJSON(e.do("POST", "/api/v1/admin/libraries", tk, map[string]any{
		"name": "More films", "kind": "movies", "folders": []map[string]string{{"root": "more", "path": "Movies"}},
	}), 201, &lib)
	e.problem(e.do("POST", "/api/v1/admin/libraries", tk, map[string]any{
		"name": "Bad", "kind": "movies", "folders": []map[string]string{{"root": "nope", "path": "."}},
	}), 400, "invalid_request")
	e.problem(e.do("POST", "/api/v1/admin/libraries", tk, map[string]any{
		"name": "Escape", "kind": "movies", "folders": []map[string]string{{"root": "more", "path": "../etc"}},
	}), 400, "invalid_request")

	var dirs apigen.DirectoryPage
	e.mustJSON(e.do("GET", "/api/v1/admin/media-roots/more/directories?path=Movies", tk, nil), 200, &dirs)
	if len(dirs.Items) != 1 || dirs.Items[0].Name != "Alien (1979)" {
		t.Fatalf("dirs %+v", dirs)
	}
	e.problem(e.do("GET", "/api/v1/admin/media-roots/more/directories?path=..", tk, nil), 400, "invalid_request")
	e.problem(e.do("GET", "/api/v1/admin/media-roots/nope/directories", tk, nil), 404, "not_found")

	var sc apigen.Scan
	e.mustJSON(e.do("POST", "/api/v1/admin/libraries/"+lib.ID+"/scans", tk, nil), 202, &sc)
	e.mustJSON(e.do("GET", "/api/v1/admin/scans/"+sc.ID, tk, nil), 200, &sc)
	if sc.EntryCounts == nil {
		t.Fatal("single scan without entry_counts")
	}

	// Grant bob the new library; he then sees it.
	if r := e.do("POST", "/core/v1/shares", tk, map[string]any{"resource": map[string]any{"kind": "library", "id": lib.ID}, "grantee": map[string]any{"kind": "user", "user_id": bob.User.ID}, "action": "view"}); r.status != 201 {
		t.Fatalf("grant: %d %s", r.status, r.body)
	}
	var libs apigen.LibraryPage
	e.mustJSON(e.do("GET", "/api/v1/libraries", bob.AccessToken, nil), 200, &libs)
	if len(libs.Items) != 1 || libs.Items[0].ID != lib.ID {
		t.Fatalf("bob sees %+v", libs)
	}
	// The last admin cannot demote themselves.
	e.problem(e.do("PATCH", "/api/v1/admin/users/"+admin.User.ID, tk, map[string]any{"is_admin": false}), 409, "last_admin")
	if r := e.do("DELETE", "/api/v1/admin/libraries/"+lib.ID, tk, nil); r.status != 204 {
		t.Fatalf("delete library: %d %s", r.status, r.body)
	}
}

// TestAdminStartScanForce: the optional body's force flag reaches the
// scanner; no body or an empty object is not forced; unknown members are
// refused; only admins may start a scan.
func TestAdminStartScanForce(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	bob, _, admin := e.personas()
	path := "/api/v1/admin/libraries/" + e.f.Films.ID + "/scans"

	e.problem(e.do("POST", path, bob.AccessToken, map[string]any{"force": true}), 403, "forbidden")
	e.problem(e.do("POST", path, bob.AccessToken, nil), 403, "forbidden")
	if n := len(e.scans.started()); n != 0 {
		t.Fatalf("a non-admin request started %d scans", n)
	}
	e.problem(e.do("POST", path, admin.AccessToken, map[string]any{"force": true, "deep": true}), 400, "invalid_request")

	for i, body := range []any{nil, map[string]any{}, map[string]any{"force": false}, map[string]any{"force": true}} {
		var sc apigen.Scan
		e.mustJSON(e.do("POST", path, admin.AccessToken, body), 202, &sc)
		got := e.scans.started()
		if len(got) != i+1 {
			t.Fatalf("body %v: %d starts recorded, want %d", body, len(got), i+1)
		}
		if want := i == 3; got[i].Force != want {
			t.Errorf("body %v: force = %t, want %t", body, got[i].Force, want)
		}
		if r := e.do("POST", "/api/v1/admin/scans/"+sc.ID+"/cancel", admin.AccessToken, nil); r.status >= 300 {
			t.Fatalf("cancel: %d %s", r.status, r.body)
		}
	}
}

// TestSignInAnswerSurvivesFailureAfterCommit: once a sign-in's transaction
// has replaced the device's previous session, nothing may fail before the
// client has the new tokens. The database is closed right after that
// commit (in the replaced session's hook, which runs then); the answer
// still carries the tokens, the user and the device.
func TestSignInAnswerSurvivesFailureAfterCommit(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	first := e.signIn("sub-commit", "Commit", "")
	e.auth.OnSessionRevoked(func(string, string) { _ = e.f.DB.Close() })
	again := e.signIn("sub-commit", "Commit", first.Device.ID)
	if again.AccessToken == "" || again.RefreshToken == "" || again.AccessToken == first.AccessToken {
		t.Fatalf("no new tokens: %+v", again)
	}
	if again.User.ID != first.User.ID || again.User.DisplayName != "Commit" {
		t.Errorf("user %+v, want %+v", again.User, first.User)
	}
	if d := again.Device; d.ID != first.Device.ID || !d.Current || !d.SignedIn || d.SignInMethod == nil || *d.SignInMethod != coregen.SignInMethodOIDC {
		t.Errorf("device %+v", d)
	}
}

func TestSharedSeriesBrowse(t *testing.T) {
	w := newShareWorld(t)
	e := w.e
	ctx := context.Background()
	id := w.post(w.owner.AccessToken, "/core/v1/libraries", map[string]any{"name": "Shows", "kind": "shows"}, 201)["id"].(string)
	var series, season, episode, other, art string
	if err := e.f.Store.Write(ctx, func(wr *library.Writer) error {
		var err error
		add := func(kind, key, parent, sr string) string {
			if err != nil {
				return ""
			}
			var item string
			item, _, err = wr.UpsertItem(ctx, library.ItemInput{LibraryID: id, Kind: kind, ScanKey: key, Title: key, ParentID: parent, SeriesID: sr})
			return item
		}
		series = add("series", "Kestrel", "", "")
		season = add("season", "First", series, series)
		episode = add("episode", "Pilot", season, series)
		other = add("movie", "Hidden", "", "")
		if err != nil {
			return err
		}
		art, err = wr.UpsertItemArtwork(ctx, series, "poster", library.ArtworkInput{Source: "local:poster.jpg", ETag: "abc", Width: 10, Height: 10})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(e.dataDir, "artwork", art[:2])
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, art+"-s.jpg"), []byte("jpeg"), 0600); err != nil {
		t.Fatal(err)
	}
	librarytest.CatchUpSearch(t, e.f.Store)
	w.share(w.owner, "title", series, &w.vtitle.User.ID, "view", nil)
	w.share(w.owner, "library", id, &w.vdl.User.ID, "download", nil)
	t.Run("library.changed audience", func(t *testing.T) {
		grantee := e.hub.Subscribe(w.vtitle.User.ID, "grantee", "")
		defer grantee.Close()
		stranger := e.hub.Subscribe(w.stranger.User.ID, "stranger", "")
		defer stranger.Close()
		<-grantee.Events() // hello
		<-stranger.Events()
		sc, err := e.f.Store.CreateScan(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.f.Store.MarkScanFinished(ctx, sc.ID, "done", libraryCounters(), ""); err != nil {
			t.Fatal(err)
		}
		// Scan hooks publish synchronously, so both queues are ready to inspect.
		select {
		case ev := <-grantee.Events():
			if ev.Type != "library.changed" || !strings.Contains(string(ev.Data), id) {
				t.Fatalf("unexpected event: %+v", ev)
			}
		default:
			t.Fatal("title grantee missed library.changed")
		}
		select {
		case ev := <-stranger.Events():
			t.Fatalf("stranger received %s", ev.Type)
		default:
		}
	})
	for _, c := range []struct {
		u     tokens
		whole bool
	}{{w.vtitle, false}, {w.vdl, true}} {
		get := func(path string) result { return e.do("GET", "/api/v1/"+path, c.u.AccessToken, nil) }
		var pg apigen.ItemPage
		e.mustJSON(get("items?kind=movie&kind=series&kind=season&kind=episode&library_id="+id), 200, &pg)
		seen := map[string]bool{}
		for _, it := range pg.Items {
			seen[it.ID] = true
			if it.CanDownload != c.whole {
				t.Error("summary permission")
			}
		}
		for _, item := range []string{series, season, episode, other} {
			want := item != other || c.whole
			r := get("items/" + item)
			if seen[item] != want {
				t.Errorf("list visibility %v, want %v", seen[item], want)
			}
			if !want {
				e.problem(r, 404, "not_found")
				continue
			}
			var d apigen.ItemDetail
			e.mustJSON(r, 200, &d)
			if d.CanDownload == nil || *d.CanDownload != c.whole {
				t.Error("detail permission")
			}
		}
		if r := get("artwork/" + art + "/small"); r.status != 200 {
			t.Errorf("artwork %d", r.status)
		}
		var libs apigen.LibraryPage
		e.mustJSON(get("libraries"), 200, &libs)
		if c.whole {
			if len(libs.Items) != 1 || libs.Items[0].CanDownload == nil || !*libs.Items[0].CanDownload {
				t.Error("library permission")
			}
		} else {
			if len(libs.Items) != 0 {
				t.Error("library exposed")
			}
			e.problem(get("libraries/"+id), 404, "not_found")
			var hits apigen.SearchResults
			e.mustJSON(get("search?q=Kestrel"), 200, &hits)
			if len(hits.Items) != 0 {
				t.Error("title share searchable")
			}
		}
	}
}
