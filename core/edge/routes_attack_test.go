package edge

import (
	"net/url"
	"strings"
	"testing"
)

// TestAdminSpellingsStayAdmin: more spellings of paths that must never
// reach a service, from the decoded path a front door sees.
func TestAdminSpellingsStayAdmin(t *testing.T) {
	for _, p := range []string{
		"/admin/%2e", "/ADMIN", "/aDmIn/x", "/admin.html", "/admin\\x", "/admin;x=1", "/admin\x00", "/admin\n",
		"/api/v1/ADMIN", "/api/v1/AdMiN/users/x", "/api/v1/admin/", "/api/v1//admin", "/api/v1/./admin/x", "/api/v1/a/b/../../admin",
		"/api/v1/play/../admin/users", "/o/v1/../../api/v1/admin/users", "/s/v1/../../../admin", "/v1/music/../admin/status",
		"/core/v1/ADMIN/edges", "/core/v1//admin/edges", "/core/v1/x/../admin/edges", "/core/v1/Setup/Claim", "/core/v1/SETUP/CLAIM/", "/core/v1/setup//claim",
		"/core/v1/./setup/claim", "/core/v1/auth/../setup/claim", "/v1/ADMIN/podcast-runs", "/v1//admin/scans",
	} {
		for _, m := range []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS", "get", ""} {
			if c := ServiceOf(m, p, nil); c != ClassAdmin {
				t.Errorf("%s %q: %q", m, p, c)
			}
		}
	}
	for _, p := range []string{"/edge/v1", "/EDGE/V1/policy", "/Edge/v1/objects/x", "//edge/v1/x", "/x/../edge/v1/enrol"} {
		if c := ServiceOf("GET", p, nil); c != ClassLink {
			t.Errorf("%q: %q", p, c)
		}
	}
	// the admin check beats the service of the query, and a query cannot
	// change the class of a path
	if c := ServiceOf("GET", "/v1/admin/scans", url.Values{"scope": {"music"}}); c != ClassAdmin {
		t.Errorf("admin with scope: %q", c)
	}
	if c := ServiceOf("GET", "/api/v1/admin/users", url.Values{"scope": {"music"}, "service": {"web"}}); c != ClassAdmin {
		t.Errorf("admin with query: %q", c)
	}
}

// TestObjectAndSearchRoutesNeverNameAnAdminOrLink: the byte and search
// routes name a service only for an exact, well-formed request.
func TestObjectAndSearchRoutesNeverNameAnAdminOrLink(t *testing.T) {
	long := strings.Repeat("A", TicketTextLen)
	for p, want := range map[string]Class{
		"/o/v1":                   ClassWeb, // no trailing slash: the server sends it to the pages
		"/o/v1/":                  ClassNone,
		"/o/v1//":                 ClassNone,
		"/o/v1/" + long:           ClassNone, // version byte 0
		"/o/v1/" + long + "A":     ClassNone,
		"/o/v1/x/y":               ClassNone,
		"/o/v1/%":                 ClassNone,
		"/O/v1/x":                 ClassWeb, // the routes are case-sensitive: not a byte route
		"/s/v1/Video/search":      ClassNone,
		"/s/v1/video/Search":      ClassNone,
		"/s/v1/video/search/":     ClassNone, // the raw path is classified, as it is dispatched
		"/s/v1//search":           ClassNone,
		"/s/v1/../v1/search":      ClassNone,
		"/s/v1/podcasts/search/x": ClassNone,
		"/s/v1/admin/search":      ClassNone,
		"/s/v1/web/search":        ClassNone,
		"/s/v1/account/search":    ClassNone,
	} {
		got := ServiceOf("POST", p, nil)
		if got != want {
			t.Errorf("%q: %q, want %q", p, got, want)
		}
	}
	for _, sc := range [][]string{nil, {""}, {"Music"}, {"music", "music"}, {"web"}, {"admin"}, {"music "}, {"all"}} {
		q := url.Values{}
		if sc != nil {
			q["scope"] = sc
		}
		want := ClassAudioShared
		if len(sc) == 1 && (sc[0] == "music") {
			want = ClassMusic
		}
		if c := ServiceOf("GET", "/v1/search", q); c != want {
			t.Errorf("scope %q: %q, want %q", sc, c, want)
		}
	}
}
