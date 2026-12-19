// Package httpapi is MediaVault's HTTP host: one mux on which every product's
// generated OpenAPI server is mounted, behind one set of layers (request
// ids, access log, security headers, rate limits, bearer authentication by
// route class, body caps and deadlines, problem responses). Products bring
// their generated code and an error mapper; nothing here knows a product.
package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
)

// GlobalKey is the one key of the all-callers limiters.
const GlobalKey = "all"

// Limits are the host-wide rate limiters; a nil limiter does not limit.
// Per-route limiters are added with Host.Limit.
type Limits struct {
	// Global is every request, per client IP (IPv6 grouped by /64), unless
	// its route has its own per-IP budget (Host.PerIP).
	Global *auth.Limiter
	// AllCallers is every request, all callers together.
	AllCallers *auth.Limiter
	// AuthAll is the routes marked as auth routes (sign-in and setup
	// claim), all callers together.
	AuthAll *auth.Limiter
}

// Authenticator turns a bearer token into a principal (auth.Service).
type Authenticator interface {
	Authenticate(ctx context.Context, token string) (auth.Principal, error)
}

// EdgeAuthenticator checks an edge credential (core/edgecore) and returns
// ctx carrying whatever its handlers need to know about the caller. An
// unknown credential is auth.ErrUnauthenticated.
type EdgeAuthenticator interface {
	AuthenticateEdge(ctx context.Context, credential string) (context.Context, error)
}

// Options configure a Host.
type Options struct {
	Auth Authenticator
	// EdgeAuth checks the credential of ClassEdge routes; nil refuses
	// every one.
	EdgeAuth       EdgeAuthenticator
	TrustedProxies []netip.Prefix
	Limits         Limits
	// MapError maps product errors to problems before the host's own
	// mapping (nil: none).
	MapError Mapper
	// Realm is the WWW-Authenticate realm.
	Realm string
	// ProxyVariable names the setting that lists trusted proxies, for the
	// untrusted X-Forwarded-For warning.
	ProxyVariable string
	Now           func() time.Time
	Logger        *slog.Logger
}

// Host serves every mounted API.
type Host struct {
	auth      Authenticator
	edgeAuth  EdgeAuthenticator
	proxies   []netip.Prefix
	limits    Limits
	mapErr    Mapper
	realm     string
	proxyVar  string
	now       func() time.Time
	log       *slog.Logger
	mux       *http.ServeMux
	routes    RouteTable
	perRoute  map[string]*auth.Limiter
	perIP     map[string]*auth.Limiter
	authRoute map[string]bool
	streaming map[string]bool

	// proxyWarnedAt is when warnUntrustedProxy last logged (unix ms).
	proxyWarnedAt atomic.Int64
}

// New builds an empty Host.
func New(o Options) (*Host, error) {
	if o.Auth == nil {
		return nil, errors.New("httpapi: an authenticator is required")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = logging.Discard()
	}
	if o.Realm == "" {
		o.Realm = "mediavault"
	}
	if o.ProxyVariable == "" {
		o.ProxyVariable = "the trusted proxy setting"
	}
	return &Host{
		auth: o.Auth, edgeAuth: o.EdgeAuth, proxies: o.TrustedProxies, limits: o.Limits, mapErr: o.MapError,
		realm: o.Realm, proxyVar: o.ProxyVariable, now: o.Now, log: o.Logger,
		mux: http.NewServeMux(), routes: RouteTable{},
		perRoute: map[string]*auth.Limiter{}, perIP: map[string]*auth.Limiter{},
		authRoute: map[string]bool{}, streaming: map[string]bool{},
	}, nil
}

// Mount classifies api's routes and registers them. A pattern already on
// the host is an error.
func (h *Host) Mount(api API) error {
	t, err := BuildRouteTable(api)
	if err != nil {
		return err
	}
	for p := range t {
		if _, dup := h.routes[p]; dup {
			return fmt.Errorf("httpapi: route %q is mounted twice", p)
		}
	}
	api.Register(h.mux, nil, h.ParamError, false)
	for p, c := range t {
		h.routes[p] = c
	}
	return nil
}

// Handle registers a route outside any spec.
func (h *Host) Handle(pattern string, class Class, fn http.HandlerFunc) error {
	if _, dup := h.routes[pattern]; dup {
		return fmt.Errorf("httpapi: route %q clashes with a mounted one", pattern)
	}
	if class == ClassUnknown {
		return fmt.Errorf("httpapi: route %q needs a class", pattern)
	}
	h.mux.HandleFunc(pattern, fn)
	h.routes[pattern] = class
	return nil
}

func (h *Host) known(pattern string) error {
	if _, ok := h.routes[pattern]; !ok {
		return fmt.Errorf("httpapi: route %q is not mounted", pattern)
	}
	return nil
}

// Limit adds a per-IP limiter to a mounted route. An auth route is also
// limited by Limits.AuthAll.
func (h *Host) Limit(pattern string, l *auth.Limiter, authRoute bool) error {
	if err := h.known(pattern); err != nil {
		return err
	}
	h.perRoute[pattern] = l
	if authRoute {
		h.authRoute[pattern] = true
	}
	return nil
}

// PerIP replaces Limits.Global for one route.
func (h *Host) PerIP(pattern string, l *auth.Limiter) error {
	if err := h.known(pattern); err != nil {
		return err
	}
	h.perIP[pattern] = l
	return nil
}

// Streaming marks a route whose responses may run long: no handler
// deadline, and it bounds its own writes. Signed routes always are.
func (h *Host) Streaming(pattern string) error {
	if err := h.known(pattern); err != nil {
		return err
	}
	h.streaming[pattern] = true
	return nil
}

// Routes returns the route table the gate enforces.
func (h *Host) Routes() RouteTable { return h.routes }

// Handler returns every mounted API. Mount it at the server root: anything
// unmatched is answered as an unknown route.
func (h *Host) Handler() http.Handler {
	return h.outer(h.gate(h.inner(h.mux)))
}
