// Package api serves the MediaVault HTTP API: handlers implementing the
// generated strict server interface, the mapping between API models and
// domain types, and the middleware around them (authentication, rate
// limits, problem responses, logging).
package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"time"

	coreaccess "github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	"github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/events"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback"
)

// Scanner starts and cancels scans (scan.Service).
type Scanner interface {
	StartWith(ctx context.Context, libraryID string, opts scan.StartOptions) (scan.Scan, error)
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
	// Sign-in without OIDC, per IP (authapi.Limits). The per-address and
	// per-user limits of codes are in auth.CodeLimits.
	EmailStart    *auth.Limiter // startEmailSignIn
	EmailVerify   *auth.Limiter // verifyEmailSignIn
	PasskeyStart  *auth.Limiter // startPasskeySignIn
	PasskeyFinish *auth.Limiter // finishPasskeySignIn
	PairStart     *auth.Limiter // startPairing
	// PairPoll is per IP on top of each pairing's own poll interval: a
	// household's TVs share an address.
	PairPoll   *auth.Limiter // pollPairing
	AllCallers *auth.Limiter // every request, all callers together
	AuthAll    *auth.Limiter // sign-in and setup claim, all callers together
}

// DefaultLimits are generous for people and apps, tight for the setup code.
func DefaultLimits(now func() time.Time) Limits {
	a := authapi.DefaultLimits(now)
	return Limits{
		Global:        auth.NewLimiter(10*time.Millisecond, 600, 0, now),
		Artwork:       auth.NewLimiter(5*time.Millisecond, 2000, 0, now),
		Start:         a.Start,
		Callback:      a.Callback,
		Exchange:      a.Exchange,
		Refresh:       a.Refresh,
		SetupClaim:    a.SetupClaim,
		Search:        auth.NewLimiter(100*time.Millisecond, 60, 0, now),
		EmailStart:    a.EmailStart,
		EmailVerify:   a.EmailVerify,
		PasskeyStart:  a.PasskeyStart,
		PasskeyFinish: a.PasskeyFinish,
		PairStart:     a.PairStart,
		PairPoll:      a.PairPoll,
		AllCallers:    auth.NewLimiter(250*time.Microsecond, 8000, 1, now),
		AuthAll:       auth.NewLimiter(20*time.Millisecond, 500, 1, now),
	}
}

func (l Limits) authLimits() authapi.Limits {
	return authapi.Limits{
		Start: l.Start, Callback: l.Callback, Exchange: l.Exchange, Refresh: l.Refresh, SetupClaim: l.SetupClaim,
		EmailStart: l.EmailStart, EmailVerify: l.EmailVerify, PasskeyStart: l.PasskeyStart, PasskeyFinish: l.PasskeyFinish,
		PairStart: l.PairStart, PairPoll: l.PairPoll,
	}
}

// Deps is everything the Server needs.
type Deps struct {
	Auth *auth.Service
	// Access serves libraries and shares on the core API; New registers
	// the video kinds' library deleter with it.
	Access  *coreaccess.Service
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
	// Services are the services the server runs (authapi.Deps.Services).
	Services []string
	// SchemaVersion is the database's newest applied migration.
	SchemaVersion int
	// Edges is the core's half of the edge link (nil: no edge link).
	Edges *edgecore.Service
	// Limits nil means DefaultLimits.
	Limits *Limits
	Now    func() time.Time
	Logger *slog.Logger
}

// Server implements apigen.StrictServerInterface.
type Server struct {
	d          Deps
	log        *slog.Logger
	now        func() time.Time
	started    time.Time
	host       *httpapi.Host
	core       *authapi.Server
	streamOpts events.StreamOptions
	// bg is the context of work started by hooks; it is never cancelled,
	// each task bounds itself.
	bg context.Context
}

var _ apigen.StrictServerInterface = (*Server)(nil)

// New builds a Server and its routes: the core API (sign-in, accounts) at
// authapi.BaseURL and the video API at BaseURL, on one httpapi host.
func New(d Deps) (*Server, error) {
	if d.Auth == nil || d.Library == nil || d.Scans == nil || d.Worker == nil || d.Playback == nil || d.Events == nil {
		return nil, errors.New("api: auth, library, scans, worker, playback and events are required")
	}
	if d.DataDir == "" {
		return nil, errors.New("api: data dir is required")
	}
	if d.Access == nil {
		return nil, errors.New("api: access is required")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logger == nil {
		d.Logger = slog.New(slog.DiscardHandler)
	}
	if d.ServerName == "" {
		d.ServerName = "MediaVault"
	}
	limits := DefaultLimits(d.Now)
	if d.Limits != nil {
		limits = *d.Limits
	}
	// Interfaces holding a nil *Service would not read as nil.
	var edgeAuth httpapi.EdgeAuthenticator
	var edgeAdmin authapi.EdgeAdmin
	if d.Edges != nil {
		edgeAuth, edgeAdmin = d.Edges, d.Edges
	}
	host, err := httpapi.New(httpapi.Options{
		Auth: d.Auth, EdgeAuth: edgeAuth, TrustedProxies: d.TrustedProxies,
		Limits:   httpapi.Limits{Global: limits.Global, AllCallers: limits.AllCallers, AuthAll: limits.AuthAll},
		MapError: mapError, Realm: "MediaVault", ProxyVariable: "MEDIAVAULT_TRUSTED_PROXIES",
		Now: d.Now, Logger: d.Logger,
	})
	if err != nil {
		return nil, err
	}
	s := &Server{d: d, log: d.Logger, now: d.Now, started: d.Now(), host: host, streamOpts: d.EventStream, bg: context.Background()}
	s.core, err = authapi.Mount(host, authapi.Deps{
		Auth: d.Auth, Access: d.Access, ServerName: d.ServerName, Version: d.Version, OIDCEnabled: d.OIDCEnabled,
		AppleAppIDs: d.AppleAppIDs, Limits: limits.authLimits(), Now: d.Now, Logger: d.Logger,
		Edges: edgeAdmin, Services: serviceNames(d.Services),
	})
	if err != nil {
		return nil, err
	}
	d.Access.OnLibraryDelete([]string{library.KindMovies, library.KindShows, library.KindYouTube}, s.deleteLibraryIn)
	if d.Edges != nil {
		if err := d.Edges.Mount(host); err != nil {
			return nil, err
		}
	}
	strict := apigen.NewStrictHandlerWithOptions(s, []apigen.StrictMiddlewareFunc{httpapi.StrictBody(requiredChecked)}, apigen.StrictHTTPServerOptions{
		RequestErrorHandlerFunc:  host.BodyError,
		ResponseErrorHandlerFunc: host.WriteError,
	})
	if err := host.Mount(videoAPI(strict)); err != nil {
		return nil, err
	}
	if err := host.Limit("GET "+BaseURL+"/search", limits.Search, false); err != nil {
		return nil, err
	}
	// An app filling a poster wall fetches hundreds of images at once and
	// must not trip the general limit (nor use up the budget of its other
	// requests).
	if err := host.PerIP("GET "+BaseURL+"/artwork/{artwork_id}/{size}", limits.Artwork); err != nil {
		return nil, err
	}
	if err := host.Streaming("GET " + BaseURL + "/events"); err != nil {
		return nil, err
	}
	if err := host.Handle(signedPattern, ClassSigned, s.serveSigned); err != nil {
		return nil, err
	}
	if err := host.Handle(downloadPattern, ClassSigned, s.serveDownload); err != nil {
		return nil, err
	}
	s.wireEvents()
	return s, nil
}

// AASAPattern is the apple-app-site-association route (served by the core
// API).
const AASAPattern = authapi.AASAPattern

// Routes returns the route table the gate enforces.
func (s *Server) Routes() RouteTable { return s.host.Routes() }

// Handler returns the core and video APIs. Mount it at the server root:
// anything outside them is answered as an unknown route.
func (s *Server) Handler() http.Handler {
	return s.host.Handler()
}

// serviceNames lists the services the server runs, video alone when none
// are given.
func serviceNames(ss []string) []coregen.ServiceName {
	if len(ss) == 0 {
		return []coregen.ServiceName{coregen.ServiceNameVideo}
	}
	out := make([]coregen.ServiceName, len(ss))
	for i, s := range ss {
		out[i] = coregen.ServiceName(s)
	}
	return out
}
