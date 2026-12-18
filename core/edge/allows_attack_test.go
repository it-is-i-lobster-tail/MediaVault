package edge

import (
	"net/url"
	"testing"
)

// TestAllowsSearchSpellings: the search scope decides the service only as
// the audio handler reads it (one `scope`, exactly), and no spelling of the
// path or query lets a service whose search is not at the core, or which
// is off, through.
func TestAllowsSearchSpellings(t *testing.T) {
	// Music off, audiobooks served with search on the edge, podcasts served.
	p := &Policy{Services: ServicePolicies{
		Music: sp(ModeOff), Audiobooks: &ServicePolicy{Mode: ModeServe, Search: SearchEdge},
		Podcasts: &ServicePolicy{Mode: ModeServe, Search: SearchCore},
	}}
	for _, c := range []struct {
		method, path, q string
		want            bool
	}{
		{"GET", "/v1/search", "scope=music&q=a", false},
		{"GET", "/v1/search/", "scope=music&q=a", false},
		{"GET", "//v1/search", "scope=music&q=a", false},
		{"GET", "/x/../v1/search", "scope=music&q=a", false},
		{"GET", "/v1/./search", "scope=music&q=a", false},
		{"GET", "/v1/search", "sc%6Fpe=music&q=a", false},
		{"GET", "/v1/search", "scope=%6Dusic&q=a", false},
		{"GET", "/v1/search", "scope=audiobooks&q=a", false}, // search on the edge
		{"GET", "/v1/search/", "scope=audiobooks&q=a", false},
		{"GET", "/v1/search", "scope=podcasts&q=a", true},
		{"HEAD", "/v1/search", "scope=music&q=a", false},
		// Repeated or odd scopes name no one service: the handler answers
		// 400 (one scope, exactly), and nothing is searched.
		{"GET", "/v1/search", "scope=music&scope=podcasts&q=a", true},
		{"GET", "/v1/search", "scope=podcasts&scope=music&q=a", true},
		{"GET", "/v1/search", "scope=Music&q=a", true},
		// A scope on any other route changes nothing.
		{"GET", "/v1/albums", "scope=podcasts", false},
		{"GET", "/v1/shows", "scope=music", true},
		{"GET", "/api/v1/search", "scope=podcasts", false}, // video is off
		// Methods with no route.
		{"OPTIONS", "/v1/shows", "", false},
		{"FOO", "/v1/shows", "", false},
		{"TRACE", "/v1/shows", "", false},
		{"POST", "/v1/shows", "", false},
	} {
		q, _ := url.ParseQuery(c.q)
		if got := Allows(p, c.method, c.path, q); got != c.want {
			t.Errorf("%s %s?%s: %v, want %v", c.method, c.path, c.q, got, c.want)
		}
	}
	// ServeMux-style case: the route table is case sensitive, so a
	// different-case audio path is a web path, which only the web policy
	// governs.
	if c := ServiceOf("GET", "/V1/albums", nil); c != ClassWeb {
		t.Errorf("/V1/albums: %q", c)
	}
}
