package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
)

// TestEdgeClassMatchesRouting: the edge gate classifies a request by its
// cleaned path; the server routes by the raw one. Where the two disagree a
// request is judged as one service and answered by another's handler, so a
// service that is off at the edge could be served (or admin reached).
func TestEdgeClassMatchesRouting(t *testing.T) {
	var got string
	mk := func(name string) http.Handler {
		return http.HandlerFunc(func(http.ResponseWriter, *http.Request) { got = name })
	}
	h := routes(mk("video"), mk("audio"), mk("web"), nil)
	paths := []string{
		"/v1/albums", "//v1/albums", "/x/../v1/albums", "/./v1/albums", "/v1/./albums", "/v1//albums",
		"/api/v1/items", "//api/v1/items", "/x/../api/v1/items", "/./api/v1/items",
		"/core/v1/me", "//core/v1/me", "/x/../core/v1/me", "/v1/x/../albums", "/api/v1/./items",
		"/", "/music", "/x/../", "/v1", "/v1/", "/api/v1", "/api/v1/", "/.well-known/x", "/./.well-known/x",
		"/x/../v1/admin/status", "//v1/admin/status", "/x/../api/v1/admin/users", "//core/v1/admin/edges",
		"/x/../edge/v1/policy", "//edge/v1/policy",
	}
	for _, p := range paths {
		u := &url.URL{Path: p}
		r := httptest.NewRequest("GET", "/", nil)
		r.URL = u
		got = ""
		h.ServeHTTP(httptest.NewRecorder(), r)
		c := edge.ServiceOf("GET", p, nil)
		var want string
		switch c {
		case edge.ClassWeb:
			want = "web"
		case edge.ClassMusic, edge.ClassAudiobooks, edge.ClassPodcasts, edge.ClassAudioShared:
			want = "audio"
		case edge.ClassNone, edge.ClassAdmin, edge.ClassLink:
			continue // always refused through the edge
		default:
			want = "video"
		}
		if got != want {
			t.Errorf("%q: classified %q, routed to %s handler (want %s)", p, c, got, want)
		}
	}
}
