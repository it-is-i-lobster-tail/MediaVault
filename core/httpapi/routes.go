package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
)

// Class is who may call a route.
type Class int

// Route classes. ClassUnknown is never in the table: an unmatched request is
// treated as needing a signed-in caller.
const (
	ClassUnknown Class = iota
	ClassPublic        // security: []
	ClassUser          // bearerAuth
	ClassAdmin         // adminAuth
	// ClassSigned is a hand-registered route outside the spec that
	// authorises itself (a signature in the path): no bearer token is read
	// or needed.
	ClassSigned
	// ClassEdge needs the edge node's credential (edgeAuth in
	// core/api/edge.yaml): a sign-in token is never accepted there, and
	// the edge credential is accepted nowhere else.
	ClassEdge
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
	case ClassEdge:
		return "edge"
	}
	return "unknown"
}

// RouteTable maps each ServeMux pattern ("GET /api/v1/items/{item_id}") to
// its class.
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

// Router is what oapi-codegen's HandlerWithOptions registers on (its
// generated ServeMux interface).
type Router interface {
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
	http.Handler
}

// ErrorHandler answers a request the generated wrapper could not bind.
type ErrorHandler func(w http.ResponseWriter, r *http.Request, err error)

// API is one generated OpenAPI server to mount on a Host.
type API struct {
	// Register calls the generated HandlerWithOptions with router as the
	// BaseRouter, mw (when not nil) as its only middleware and onError as
	// its error handler. probing is true while the host derives the route
	// table: the generated server interface may then be nil, since no
	// operation runs.
	Register func(router Router, mw func(http.Handler) http.Handler, onError ErrorHandler, probing bool)
	// Scope reports the class the generated wrapper put on the request
	// context (its BearerAuthScopes and AdminAuthScopes keys).
	Scope func(ctx context.Context) Class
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
// so the value must bind as any type the specs use for a path parameter
// today (strings, UUIDs, enums held as strings).
const probeID = "00000000-0000-4000-8000-000000000000"

// BuildRouteTable derives every route's class from the generated code, not
// from handler code or a hand-kept list. With enable-auth-scopes-on-context,
// the generated wrapper puts BearerAuthScopes or AdminAuthScopes on the
// request context of each operation the spec secures, before it binds query
// parameters and before it runs its middlewares. A probe request per
// registered pattern therefore reaches either the probe middleware or the
// parameter error handler with the scopes in place; an operation reached
// with no scopes is public. A probe that fails before the scopes could be
// set is an error, so a change in the generator fails start-up instead of
// opening a route.
func BuildRouteTable(api API) (RouteTable, error) {
	rec := &recordingMux{handlers: map[string]http.HandlerFunc{}}
	var (
		got       Class
		reached   bool
		errorPath bool
	)
	probe := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			reached, got = true, api.Scope(r.Context())
		})
	}
	api.Register(rec, probe, func(_ http.ResponseWriter, r *http.Request, _ error) {
		reached, errorPath, got = true, true, api.Scope(r.Context())
	}, true)
	if len(rec.patterns) == 0 {
		return nil, fmt.Errorf("httpapi: generated code registered no routes")
	}
	t := RouteTable{}
	for _, pat := range rec.patterns {
		method, path, ok := cutPattern(pat)
		if !ok {
			return nil, fmt.Errorf("httpapi: unexpected route pattern %q", pat)
		}
		if _, dup := t[pat]; dup {
			return nil, fmt.Errorf("httpapi: route %q registered twice", pat)
		}
		// A real mux sets the path values the wrapper reads.
		mux := http.NewServeMux()
		mux.HandleFunc(pat, rec.handlers[pat])
		reached, errorPath, got = false, false, ClassUnknown
		req := httptest.NewRequest(method, wildcard.ReplaceAllString(path, probeID), nil)
		mux.ServeHTTP(httptest.NewRecorder(), req)
		switch {
		case !reached:
			return nil, fmt.Errorf("httpapi: probe of %q reached neither middleware nor error handler", pat)
		case errorPath && got == ClassPublic:
			// Failed parameter binding before any scope was visible:
			// cannot tell public from "failed before the scopes were set".
			return nil, fmt.Errorf("httpapi: cannot classify %q: its probe failed parameter binding with no scope set", pat)
		}
		t[pat] = got
	}
	return t, nil
}

func cutPattern(p string) (method, path string, ok bool) {
	for i := 0; i < len(p); i++ {
		if p[i] == ' ' {
			return p[:i], p[i+1:], i > 0 && i+1 < len(p) && p[i+1] == '/'
		}
	}
	return "", "", false
}
