package api_test

import (
	"net/http"
	"strings"
	"testing"
)

// TestObjectRoutesAccessAndCoreStream: the operations specified ahead of
// their handlers (object references, publications) refuse an anonymous
// caller with 401 before they say 501, and the core stream, the one public
// route among them, gives every ticket the same empty 404 whether or not
// the caller sends credentials.
func TestObjectRoutesAccessAndCoreStream(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	bob, _, admin := e.personas()

	kept := `{"blob_ids":["` + missingID + `"]}`
	art := `{"images":[{"id":"` + missingID + `","size":"small"}]}`
	routes := []struct {
		method, path string
		body         any
	}{
		{"POST", "/core/v1/objects/kept", kept},
		{"GET", "/core/v1/publications/" + missingID, nil},
		{"POST", "/api/v1/artwork/objects", art},
	}
	for _, rt := range routes {
		label := rt.method + " " + rt.path
		if got := e.do(rt.method, rt.path, "", rt.body); got.status != http.StatusUnauthorized {
			t.Errorf("%s anonymous: %d %s", label, got.status, got.body)
		}
		if got := e.do(rt.method, rt.path, strings.Repeat("A", 43), rt.body); got.status != http.StatusUnauthorized {
			t.Errorf("%s unknown token: %d %s", label, got.status, got.body)
		}
		for name, tok := range map[string]string{"bob": bob.AccessToken, "admin": admin.AccessToken} {
			if got := e.do(rt.method, rt.path, tok, rt.body); got.status != http.StatusNotImplemented {
				t.Errorf("%s as %s: %d %s", label, name, got.status, got.body)
			}
		}
	}

	tickets := map[string]string{
		"short":           "a",
		"long":            strings.Repeat("A", 10*1024),
		"percent-encoded": "%2e%2e%2f%41%00%25zz",
		"uuid-like":       missingID,
	}
	for name, tk := range tickets {
		for _, tok := range []string{"", bob.AccessToken, "not-a-token"} {
			got := e.do("GET", "/core/v1/streams/"+tk, tok, nil)
			if got.status != http.StatusNotFound {
				t.Errorf("%s ticket (token set %t): %d, want 404", name, tok != "", got.status)
			}
			if len(got.body) != 0 {
				t.Errorf("%s ticket: body %q, want none", name, got.body)
			}
			if cc := got.header.Get("Cache-Control"); cc != "" && !strings.Contains(cc, "no-store") {
				t.Errorf("%s ticket: Cache-Control %q", name, cc)
			}
		}
	}

	// "/streams/" names no ticket, so no route matches: it is any other
	// unknown path (401 anonymous, the mux's 404 signed in), never a stream.
	for _, tok := range []string{"", bob.AccessToken} {
		got := e.do("GET", "/core/v1/streams/", tok, nil)
		if got.status != http.StatusUnauthorized && got.status != http.StatusNotFound {
			t.Errorf("empty ticket (token set %t): %d", tok != "", got.status)
		}
	}
}
