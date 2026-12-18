package edgecore

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// linkRoutes derives the link's routes and who may call them from the
// generated code. ClassUser stands for "needs the edge credential" until
// the host has a class of its own for it.
func linkRoutes(t *testing.T) httpapi.RouteTable {
	t.Helper()
	table, err := httpapi.BuildRouteTable(httpapi.API{
		Register: func(router httpapi.Router, mw func(http.Handler) http.Handler, onError httpapi.ErrorHandler, _ bool) {
			edgegen.HandlerWithOptions(nil, edgegen.StdHTTPServerOptions{
				BaseURL: "/edge/v1", BaseRouter: router, ErrorHandlerFunc: onError,
				Middlewares: []edgegen.MiddlewareFunc{edgegen.MiddlewareFunc(mw)},
			})
		},
		Scope: func(ctx context.Context) httpapi.Class {
			if ctx.Value(edgegen.EdgeAuthScopes) != nil {
				return httpapi.ClassUser
			}
			return httpapi.ClassPublic
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(table) < 10 {
		t.Fatalf("only %d link routes: %v", len(table), table.Patterns())
	}
	return table
}

// TestLinkRoutesCannotChangeTheOrigin: removal on the edge must never reach
// the catalog or the origin store, so the link offers no method that
// changes a resource by name and no path that names one of the core's own
// stores. A new route that needs either is a design change, not an edit.
func TestLinkRoutesCannotChangeTheOrigin(t *testing.T) {
	forbidden := regexp.MustCompile(`(?i)catalog|blob|librar|admin`)
	for _, pat := range linkRoutes(t).Patterns() {
		method, path, _ := strings.Cut(pat, " ")
		switch method {
		case http.MethodGet, http.MethodHead, http.MethodPost:
		default:
			t.Errorf("%s: the link allows only GET, HEAD and POST", pat)
		}
		if forbidden.MatchString(path) {
			t.Errorf("%s: a link path names a catalog, blob, library or admin resource", pat)
		}
	}
}

// TestOnlyEnrolmentIsPublic: every link route but enrolment needs the edge
// credential.
func TestOnlyEnrolmentIsPublic(t *testing.T) {
	for pat, c := range linkRoutes(t) {
		want := httpapi.ClassUser
		if pat == "POST /edge/v1/enrol" {
			want = httpapi.ClassPublic
		}
		if c != want {
			t.Errorf("%s: class %v, want %v", pat, c, want)
		}
	}
}
