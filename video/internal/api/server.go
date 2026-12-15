// Package api serves the cuemarkd HTTP API: handlers implementing the
// generated strict server interface, the mapping between API models and
// domain types, and the middleware around them (authentication, rate
// limits, problem responses, logging).
package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	apispec "github.com/it-is-i-lobster-tail/mediavault/video/api"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/events"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Scanner starts and cancels scans (scan.Service).
type Scanner interface {
	StartWith(ctx context.Context, libraryID string, opts scan.StartOptions) (library.Scan, error)
	Cancel(ctx context.Context, scanID string) error
}

// WorkerHealth reports the media worker's health (worker.Client).
type WorkerHealth interface {
	Health(ctx context.Context) (*worker.HealthInfo, error)
}

// Limits are the rate limiters. All but the last two are keyed by client IP
// (IPv6 grouped by /64); AllCallers and AuthAll use one constant key so that
// spraying many addresses is still bounded overall. A nil limiter does not
// limit. Every setting is a field here rather than a constant so that tests
// and the server can tune them.
type Limits struct {
	Global *auth.Limiter // every request but artwork GETs, per IP
	// Artwork replaces Global for GET /artwork/{id}/{size}: an app filling
	// a poster wall fetches hundreds of images at once and must not trip
	// the general limit (nor use up the budget of its other requests).
	Artwork    *auth.Limiter
	Start      *auth.Limiter // startOidcSignIn
	Callback   *auth.Limiter // oidcCallback
	Exchange   *auth.Limiter // exchangeOidcCode
	Refresh    *auth.Limiter // refreshTokens
	SetupClaim *auth.Limiter // claimSetup
	Search     *auth.Limiter // search
	// Sign-in without OIDC, per IP. The per-address and per-user limits of
	// codes are in auth.CodeLimits.
	EmailStart    *auth.Limiter // startEmailSignIn
	EmailVerify   *auth.Limiter // verifyEmailSignIn
	PasskeyStart  *auth.Limiter // startPasskeySignIn
	PasskeyFinish *auth.Limiter // finishPasskeySignIn
	PairStart     *auth.Limiter // startPairing
	// PairPoll is per IP on top of each pairing's own poll interval: a
	// household's TVs share an address.
	PairPoll   *auth.Limiter // pollPairing
	AllCallers *auth.Limiter // every request, all callers together
	AuthAll    *auth.Limiter // sign-in, refresh and setup claim, all callers together
}

// globalKey is the one key of the all-callers limiters.
const globalKey = "all"

// DefaultLimits are generous for people and apps, tight for the setup code.
func DefaultLimits(now func() time.Time) Limits {
	return Limits{
		Global:     auth.NewLimiter(10*time.Millisecond, 600, 0, now),
		Artwork:    auth.NewLimiter(5*time.Millisecond, 2000, 0, now),
		Start:      auth.NewLimiter(6*time.Second, 20, 0, now),
		Callback:   auth.NewLimiter(6*time.Second, 20, 0, now),
		Exchange:   auth.NewLimiter(6*time.Second, 20, 0, now),
		Refresh:    auth.NewLimiter(2*time.Second, 30, 0, now),
		SetupClaim: auth.NewLimiter(time.Minute, 5, 0, now),
		Search:     auth.NewLimiter(100*time.Millisecond, 60, 0, now),
		// Email: a person asks for a code or two and types it once or
		// twice; a script spraying addresses from one IP is slowed hard.
		EmailStart:    auth.NewLimiter(30*time.Second, 10, 0, now),
		EmailVerify:   auth.NewLimiter(6*time.Second, 20, 0, now),
		PasskeyStart:  auth.NewLimiter(3*time.Second, 30, 0, now),
		PasskeyFinish: auth.NewLimiter(3*time.Second, 30, 0, now),
		PairStart:     auth.NewLimiter(30*time.Second, 10, 0, now),
		PairPoll:      auth.NewLimiter(time.Second, 30, 0, now),
		AllCallers:    auth.NewLimiter(250*time.Microsecond, 8000, 1, now),
		AuthAll:       auth.NewLimiter(20*time.Millisecond, 500, 1, now),
	}
}

// Deps is everything the Server needs.
type Deps struct {
	Auth    *auth.Service
	Library *library.Store
	Scans   Scanner
	Worker  WorkerHealth
	// Playback runs play sessions and resolves signed media URLs.
	Playback *playback.Service
	// Events is the hub behind GET /events. New subscribes it to the auth,
	// playback and library hooks.
	Events *events.Hub
	// EventStream tunes the event stream (zero values: the defaults).
	EventStream events.StreamOptions
	// DirectPlay tunes direct-play responses (zero values: the defaults).
	DirectPlay DirectPlayOptions
	// DownloadHold tunes how the download route holds requests whose
	// answer is not ready (zero values: the defaults).
	DownloadHold DownloadHoldOptions
	// Roots are the configured media roots.
	Roots []config.Root
	// DataDir holds the artwork files.
	DataDir     string
	ServerName  string
	Version     string
	OIDCEnabled bool
	// AppleAppIDs ("TEAMID.bundle.id") are listed as webcredentials apps
	// at /.well-known/apple-app-site-association; none means a 404 there.
	AppleAppIDs    []string
	TrustedProxies []netip.Prefix
	// SchemaVersion is the database's newest applied migration.
	SchemaVersion int
	// Limits nil means DefaultLimits.
	Limits *Limits
	Now    func() time.Time
	Logger *slog.Logger
}

// Server implements apigen.StrictServerInterface.
type Server struct {
	d           Deps
	log         *slog.Logger
	now         func() time.Time
	started     time.Time
	routes      RouteTable
	mux         *http.ServeMux
	limits      Limits
	routeLimits map[string]*auth.Limiter
	authRoutes  map[string]bool // limited by AuthAll too
	artRoute    string          // limited by Limits.Artwork instead of Global
	eventsRoute string          // the event stream: no handler deadline
	aasa        []byte          // the apple-app-site-association body, nil for none
	apiVersion  string
	streamOpts  events.StreamOptions
	// bg is the context of work started by hooks; it is never cancelled,
	// each task bounds itself.
	bg context.Context

	adminMu      sync.Mutex
	adminKnown   bool
	adminChecked time.Time

	// proxyWarnedAt is when warnUntrustedProxy last logged (unix ms).
	proxyWarnedAt atomic.Int64
}

var _ apigen.StrictServerInterface = (*Server)(nil)

// New builds a Server and its routes.
func New(d Deps) (*Server, error) {
	if d.Auth == nil || d.Library == nil || d.Scans == nil || d.Worker == nil || d.Playback == nil || d.Events == nil {
		return nil, errors.New("api: auth, library, scans, worker, playback and events are required")
	}
	if d.DataDir == "" {
		return nil, errors.New("api: data dir is required")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	if d.ServerName == "" {
		d.ServerName = "cuemarkd"
	}
	routes, err := BuildRouteTable()
	if err != nil {
		return nil, err
	}
	s := &Server{
		d: d, log: d.Logger, now: d.Now, started: d.Now(), routes: routes, apiVersion: specVersion(),
		streamOpts: d.EventStream, bg: context.Background(),
	}
	if d.Limits != nil {
		s.limits = *d.Limits
	} else {
		s.limits = DefaultLimits(d.Now)
	}
	s.routeLimits = map[string]*auth.Limiter{}
	s.authRoutes = map[string]bool{}
	for pat, l := range map[string]*auth.Limiter{
		"POST " + BaseURL + "/auth/oidc/start":     s.limits.Start,
		"GET " + BaseURL + "/auth/oidc/callback":   s.limits.Callback,
		"POST " + BaseURL + "/auth/oidc/exchange":  s.limits.Exchange,
		"POST " + BaseURL + "/auth/refresh":        s.limits.Refresh,
		"POST " + BaseURL + "/setup/claim":         s.limits.SetupClaim,
		"GET " + BaseURL + "/search":               s.limits.Search,
		"POST " + BaseURL + "/auth/email/start":    s.limits.EmailStart,
		"POST " + BaseURL + "/auth/email/verify":   s.limits.EmailVerify,
		"POST " + BaseURL + "/auth/passkey/start":  s.limits.PasskeyStart,
		"POST " + BaseURL + "/auth/passkey/finish": s.limits.PasskeyFinish,
		"POST " + BaseURL + "/auth/pair/start":     s.limits.PairStart,
		"POST " + BaseURL + "/auth/pair/poll":      s.limits.PairPoll,
	} {
		if _, ok := routes[pat]; !ok {
			return nil, fmt.Errorf("api: rate-limited route %q is not in the spec", pat)
		}
		s.routeLimits[pat] = l
		if !strings.HasSuffix(pat, "/search") {
			s.authRoutes[pat] = true
		}
	}

	s.artRoute = "GET " + BaseURL + "/artwork/{artwork_id}/{size}"
	if _, ok := routes[s.artRoute]; !ok {
		return nil, fmt.Errorf("api: artwork route %q is not in the spec", s.artRoute)
	}

	strict := apigen.NewStrictHandlerWithOptions(s, []apigen.StrictMiddlewareFunc{s.strictBody}, apigen.StrictHTTPServerOptions{
		RequestErrorHandlerFunc:  s.bodyError,
		ResponseErrorHandlerFunc: s.writeError,
	})
	s.eventsRoute = "GET " + BaseURL + "/events"
	if _, ok := routes[s.eventsRoute]; !ok {
		return nil, fmt.Errorf("api: event stream route %q is not in the spec", s.eventsRoute)
	}

	s.mux = http.NewServeMux()
	apigen.HandlerWithOptions(strict, apigen.StdHTTPServerOptions{
		BaseURL:          BaseURL,
		BaseRouter:       s.mux,
		ErrorHandlerFunc: s.paramError,
	})
	if _, dup := routes[signedPattern]; dup {
		return nil, fmt.Errorf("api: signed route %q clashes with the spec", signedPattern)
	}
	s.mux.HandleFunc(signedPattern, s.serveSigned)
	s.routes[signedPattern] = ClassSigned
	if _, dup := routes[downloadPattern]; dup {
		return nil, fmt.Errorf("api: signed route %q clashes with the spec", downloadPattern)
	}
	s.mux.HandleFunc(downloadPattern, s.serveDownload)
	s.routes[downloadPattern] = ClassSigned
	if len(d.AppleAppIDs) > 0 {
		apps := append([]string(nil), d.AppleAppIDs...)
		s.aasa, err = json.Marshal(aasaDoc{WebCredentials: aasaApps{Apps: apps}})
		if err != nil {
			return nil, fmt.Errorf("api: apple-app-site-association: %w", err)
		}
	}
	if _, dup := routes[AASAPattern]; dup {
		return nil, fmt.Errorf("api: route %q clashes with the spec", AASAPattern)
	}
	s.mux.HandleFunc(AASAPattern, s.serveAASA)
	s.routes[AASAPattern] = ClassPublic
	s.wireEvents()
	return s, nil
}

// AASAPattern is the hand-registered apple-app-site-association route,
// outside BaseURL because Apple fetches it at that exact path.
const AASAPattern = "GET /.well-known/apple-app-site-association"

type aasaDoc struct {
	WebCredentials aasaApps `json:"webcredentials"`
}

type aasaApps struct {
	Apps []string `json:"apps"`
}

// Routes returns the route table the gate enforces.
func (s *Server) Routes() RouteTable { return s.routes }

// Handler returns the API. Mount it at the server root: every route is
// below /api/v1, and anything else is answered as an unknown route.
func (s *Server) Handler() http.Handler {
	return s.outer(s.gate(s.inner(s.mux)))
}

// setupRequired reports whether no enabled admin exists. "An admin exists"
// is cached for a while: the last enabled admin cannot be removed through
// the API, so it rarely turns false again.
func (s *Server) setupRequired(ctx context.Context) (bool, error) {
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	now := s.now()
	if s.adminKnown && now.Sub(s.adminChecked) < time.Minute {
		return false, nil
	}
	if !s.adminKnown && !s.adminChecked.IsZero() && now.Sub(s.adminChecked) < 2*time.Second {
		return true, nil
	}
	ok, err := s.d.Auth.AdminExists(ctx)
	if err != nil {
		return false, err
	}
	s.adminKnown, s.adminChecked = ok, now
	return !ok, nil
}

func (s *Server) forgetAdminCache() {
	s.adminMu.Lock()
	s.adminChecked = time.Time{}
	s.adminKnown = false
	s.adminMu.Unlock()
}

// specVersion reads info.version from the embedded spec: the first
// "  version:" line after "info:".
func specVersion() string {
	sc := bufio.NewScanner(bytes.NewReader(apispec.YAML))
	inInfo := false
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "info:":
			inInfo = true
		case inInfo && !strings.HasPrefix(line, " ") && line != "":
			return "unknown"
		case inInfo && strings.HasPrefix(line, "  version:"):
			return strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "  version:")), `'"`)
		}
	}
	return "unknown"
}
