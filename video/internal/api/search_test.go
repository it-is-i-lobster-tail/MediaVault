package api_test

import (
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

// TestSearchPreparing: until the search index's first build is done the
// route answers 503 preparing with Retry-After, and searches once it is.
func TestSearchPreparing(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	tok := e.signIn("sub-sam", "Sam", "").AccessToken
	if err := e.f.Store.SearchIndex().Close(); err != nil {
		t.Fatal(err)
	}
	r := e.do("GET", "/api/v1/search?q=matrix", tok, nil)
	e.problem(r, 503, "preparing")
	if ra := r.header.Get("Retry-After"); ra != "2" {
		t.Errorf("Retry-After = %q, want 2", ra)
	}
	librarytest.StartSearch(t, e.f.Store)
	librarytest.CatchUpSearch(t, e.f.Store)
	if r := e.do("GET", "/api/v1/search?q=matrix", tok, nil); r.status != 200 {
		t.Errorf("after the build: %d %s", r.status, r.body)
	}
}
