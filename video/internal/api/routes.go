package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// BaseURL is where the API is mounted.
const BaseURL = "/api/v1"

// Class is who may call a route.
type Class int

// Route classes. ClassUnknown is never in the table: an unmatched request is
// treated as needing a signed-in caller.
const (
	ClassUnknown Class = iota
	ClassPublic        // security: []
	ClassUser          // bearerAuth
	ClassAdmin         // adminAuth
	// ClassSigned is a hand-registered signed media route (not in the
	// spec): no bearer token is read or needed; the signature in the path
	// authorises the request.
	ClassSigned
)

func (c Class) String() string {
	switch c {
	case ClassPublic:
		return "public"
	case ClassUser:
		return "user"
	case ClassAdmin:
		return "admin"
	case ClassSigned:
		return "signed"
	}
	return "unknown"
}

// RouteTable maps each ServeMux pattern ("GET /api/v1/items/{item_id}") to
// its class: every pattern the generated code registers, plus the signed
// media routes the server registers by hand.
type RouteTable map[string]Class

// Patterns returns the table's patterns, sorted.
func (t RouteTable) Patterns() []string {
	out := make([]string, 0, len(t))
	for p := range t {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// recordingMux captures what the generated HandlerWithOptions registers.
type recordingMux struct {
	patterns []string
	handlers map[string]http.HandlerFunc
}

func (m *recordingMux) HandleFunc(pattern string, h func(http.ResponseWriter, *http.Request)) {
	m.patterns = append(m.patterns, pattern)
	m.handlers[pattern] = h
}

func (m *recordingMux) ServeHTTP(http.ResponseWriter, *http.Request) {}

var wildcard = regexp.MustCompile(`\{[^}]+\}`)

// probeID fills every path wildcard of a probe request. Path parameters are
// bound (and can fail) before the wrapper records the operation's security,
// so the value must bind as any type the spec uses for a path parameter
// today (strings, UUIDs, enums held as strings).
const probeID = "00000000-0000-4000-8000-000000000000"

// BuildRouteTable derives every route's class from the generated code, not
// from handler code or a hand-kept list. With enable-auth-scopes-on-context,
// the generated wrapper puts BearerAuthScopes or AdminAuthScopes on the
// request context of each operation the spec secures, before it binds query
// parameters and before it runs StdHTTPServerOptions.Middlewares. A probe
// request per registered pattern therefore reaches either the probe
// middleware or the parameter error handler with the scopes in place; an
// operation reached with no scopes is public. A probe that fails before the
// scopes could be set is an error, so a change in the generator fails
// start-up instead of opening a route.
func BuildRouteTable() (RouteTable, error) {
	rec := &recordingMux{handlers: map[string]http.HandlerFunc{}}
	var (
		got       Class
		reached   bool
		errorPath bool
	)
	probe := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			reached, got = true, scopeClass(r.Context())
		})
	}
	apigen.HandlerWithOptions(nil, apigen.StdHTTPServerOptions{
		BaseURL:     BaseURL,
		BaseRouter:  rec,
		Middlewares: []apigen.MiddlewareFunc{probe},
		ErrorHandlerFunc: func(_ http.ResponseWriter, r *http.Request, _ error) {
			reached, errorPath, got = true, true, scopeClass(r.Context())
		},
	})
	if len(rec.patterns) == 0 {
		return nil, fmt.Errorf("api: generated code registered no routes")
	}
	t := RouteTable{}
	for _, pat := range rec.patterns {
		method, path, ok := cutPattern(pat)
		if !ok {
			return nil, fmt.Errorf("api: unexpected route pattern %q", pat)
		}
		if _, dup := t[pat]; dup {
			return nil, fmt.Errorf("api: route %q registered twice", pat)
		}
		// A real mux sets the path values the wrapper reads.
		mux := http.NewServeMux()
		mux.HandleFunc(pat, rec.handlers[pat])
		reached, errorPath, got = false, false, ClassUnknown
		req := httptest.NewRequest(method, wildcard.ReplaceAllString(path, probeID), nil)
		mux.ServeHTTP(httptest.NewRecorder(), req)
		switch {
		case !reached:
			return nil, fmt.Errorf("api: probe of %q reached neither middleware nor error handler", pat)
		case errorPath && got == ClassPublic:
			// Failed parameter binding before any scope was visible:
			// cannot tell public from "failed before the scopes were set".
			return nil, fmt.Errorf("api: cannot classify %q: its probe failed parameter binding with no scope set", pat)
		}
		t[pat] = got
	}
	return t, nil
}

func scopeClass(ctx context.Context) Class {
	if ctx.Value(apigen.AdminAuthScopes) != nil {
		return ClassAdmin
	}
	if ctx.Value(apigen.BearerAuthScopes) != nil {
		return ClassUser
	}
	return ClassPublic
}

func cutPattern(p string) (method, path string, ok bool) {
	for i := 0; i < len(p); i++ {
		if p[i] == ' ' {
			return p[:i], p[i+1:], i > 0 && i+1 < len(p) && p[i+1] == '/'
		}
	}
	return "", "", false
}
