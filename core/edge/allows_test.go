package edge

import (
	"context"
	"net/url"
	"testing"
)

func sp(mode string) *ServicePolicy { return &ServicePolicy{Mode: mode} }

// everything is the most open policy there is.
func everything() *Policy {
	return &Policy{Services: ServicePolicies{
		Video: sp(ModeServe), Music: sp(ModeServe), Audiobooks: sp(ModeServe), Podcasts: sp(ModeServe), Web: sp(ModePass),
	}}
}

type req struct {
	method, path, q string
}

func get(p string) req { return req{"GET", p, ""} }

func checkAllows(t *testing.T, name string, p *Policy, want map[req]bool) {
	t.Helper()
	for r, w := range want {
		q, _ := url.ParseQuery(r.q)
		if got := Allows(p, r.method, r.path, q); got != w {
			t.Errorf("%s: %s %s %v: %v, want %v", name, r.method, r.path, r.q, got, w)
		}
	}
}

// TestAllowsNothingWithoutAnEdge: no active edge (nil) and a new edge's
// policy (every service off) let nothing through, not even sign-in or the
// web pages.
func TestAllowsNothingWithoutAnEdge(t *testing.T) {
	def := Default()
	for name, p := range map[string]*Policy{"no edge": nil, "new edge": &def} {
		for _, path := range []string{"/", "/core/v1/server", "/core/v1/me", "/api/v1/items", "/v1/books", "/v1/libraries",
			"/o/v1/x", "/.well-known/apple-app-site-association"} {
			if Allows(p, "GET", path, nil) {
				t.Errorf("%s: %s allowed", name, path)
			}
		}
	}
}

// TestAllowsNeverAdminOrLink: with every service on, admin routes in every
// spelling, the link and paths naming no service are still refused.
func TestAllowsNeverAdminOrLink(t *testing.T) {
	for _, path := range []string{
		"/admin", "/admin/edge", "/Admin", "/api/v1/admin/users", "/api/v1/Admin/users", "//api/v1/admin/users",
		"/api/v1/x/../admin/users", "/v1/admin/status", "/v1/./admin/status", "/core/v1/admin/edges",
		"/core/v1/setup/claim", "/music/../admin", "/edge/v1/policy", "/edge/v1/enrol", "/EDGE/v1/policy",
		"/v1/unknown", "/o/v1/short",
		// Other spellings: never cleaned into a service, never passed.
		"//api/v1/items", "/x/../api/v1/items", "/./api/v1/items", "/api/v1/./items", "//core/v1/me",
		"//v1/albums", "/v1//albums", "/./.well-known/x", "/v1/albums/", "/api/v1/items/", "api/v1/items", "", "/s/v1/web/search",
	} {
		for _, m := range []string{"GET", "HEAD", "POST", "PUT", "DELETE"} {
			if Allows(everything(), m, path, nil) {
				t.Errorf("%s %s allowed", m, path)
			}
		}
	}
}

func TestAllowsByServiceMode(t *testing.T) {
	video := &Policy{Services: ServicePolicies{Video: sp(ModePass)}}
	checkAllows(t, "video pass", video, map[req]bool{
		get("/api/v1/items"): true, get("/api/v1/play/a/b/file"): true, get("/core/v1/me"): true,
		get("/core/v1/server"): true, get("/api/v1/search"): true,
		get("/v1/libraries"): false, get("/v1/albums"): false, get("/v1/books"): false, get("/"): false,
		get("/api/v1"): false, get("/core/v1"): false, // pages, and the pages are off
	})
	mixed := &Policy{Services: ServicePolicies{Music: sp(ModeOff), Audiobooks: sp(ModeServe), Web: sp(ModePass)}}
	checkAllows(t, "music off, audiobooks serve", mixed, map[req]bool{
		get("/v1/albums"): false, get("/v1/artists"): false, get("/v1/books"): true, {"HEAD", "/v1/books", ""}: true,
		get("/v1/libraries"): true, get("/v1/search"): true,
		{"GET", "/v1/search", "scope=music"}:      false,
		{"GET", "/v1/search", "scope=audiobooks"}: true,
		get("/api/v1/items"):                      false, get("/"): true, get("/music"): true, get("/admin"): false,
		get("/core/v1/me"): true,
	})
}

// TestAllowsSearchWhereItLives: a service's search route on the core
// passes the edge only while the policy keeps its search at the core.
func TestAllowsSearchWhereItLives(t *testing.T) {
	for at, want := range map[string]bool{"": true, SearchCore: true, SearchEdge: false, SearchOff: false} {
		p := &Policy{Services: ServicePolicies{
			Video: &ServicePolicy{Mode: ModeServe, Search: at}, Music: &ServicePolicy{Mode: ModePass, Search: at},
		}}
		checkAllows(t, "search "+at, p, map[req]bool{
			get("/api/v1/search"): want, get("/api/v1/./search"): false,
			{"GET", "/v1/search", "scope=music"}: want,
			get("/api/v1/items"):                 true, get("/v1/albums"): true,
		})
	}
}

func TestEntryOnContext(t *testing.T) {
	ctx := context.Background()
	if !ServiceAvailable(ctx, Music) || !MayCoreStream(ctx) {
		t.Fatal("a direct request is limited")
	}
	if _, ok := EntryOf(WithEntry(ctx, Entry{})); ok {
		t.Fatal("an entry without the via mark")
	}
	via := WithVia(ctx)
	if ServiceAvailable(via, Video) || MayCoreStream(via) {
		t.Fatal("through the edge without an entry, something is available")
	}
	e := WithEntry(via, Entry{Policy: Policy{Services: ServicePolicies{Video: sp(ModePass)}}, ObjectURL: "https://o.example"})
	if !ServiceAvailable(e, Video) || ServiceAvailable(e, Music) || MayCoreStream(e) {
		t.Fatal("entry policy not applied")
	}
	if got, ok := EntryOf(e); !ok || got.ObjectURL != "https://o.example" {
		t.Fatalf("EntryOf: %+v %v", got, ok)
	}
}
