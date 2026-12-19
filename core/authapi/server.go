// Package authapi serves the MediaVault core API (core/api/core.yaml):
// sign-in by every method, token refresh, the signed-in user and their
// devices, first-admin setup and the apple-app-site-association that lets
// the apps use this server's passkeys. Every product's app signs in here;
// the tokens it issues are accepted by every product's API on the host.
package authapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	coreapi "github.com/it-is-i-lobster-tail/mediavault/core/api"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// BaseURL is where the core API is mounted.
const BaseURL = "/core/v1"

// AASAPattern is the hand-registered apple-app-site-association route,
// outside BaseURL because Apple fetches it at that exact path.
const AASAPattern = "GET /.well-known/apple-app-site-association"

// Limits are the per-IP limiters of the sign-in routes (a nil limiter does
// not limit). The per-address and per-user limits of codes are in
// auth.CodeLimits.
type Limits struct {
	Start         *auth.Limiter // startOidcSignIn
	Callback      *auth.Limiter // oidcCallback
	Exchange      *auth.Limiter // exchangeOidcCode
	Refresh       *auth.Limiter // refreshTokens
	SetupClaim    *auth.Limiter // claimSetup
	EmailStart    *auth.Limiter // startEmailSignIn
	EmailVerify   *auth.Limiter // verifyEmailSignIn
	PasskeyStart  *auth.Limiter // startPasskeySignIn
	PasskeyFinish *auth.Limiter // finishPasskeySignIn
	PairStart     *auth.Limiter // startPairing
	// PairPoll is per IP on top of each pairing's own poll interval: a
	// household's TVs share an address.
	PairPoll *auth.Limiter // pollPairing
}

// DefaultLimits are generous for people and apps, tight for the setup code.
func DefaultLimits(now func() time.Time) Limits {
	return Limits{
		Start:      auth.NewLimiter(6*time.Second, 20, 0, now),
		Callback:   auth.NewLimiter(6*time.Second, 20, 0, now),
		Exchange:   auth.NewLimiter(6*time.Second, 20, 0, now),
		Refresh:    auth.NewLimiter(2*time.Second, 30, 0, now),
		SetupClaim: auth.NewLimiter(time.Minute, 5, 0, now),
		// Email: a person asks for a code or two and types it once or
		// twice; a script spraying addresses from one IP is slowed hard.
		EmailStart:    auth.NewLimiter(30*time.Second, 10, 0, now),
		EmailVerify:   auth.NewLimiter(6*time.Second, 20, 0, now),
		PasskeyStart:  auth.NewLimiter(3*time.Second, 30, 0, now),
		PasskeyFinish: auth.NewLimiter(3*time.Second, 30, 0, now),
		PairStart:     auth.NewLimiter(30*time.Second, 10, 0, now),
		PairPoll:      auth.NewLimiter(time.Second, 30, 0, now),
	}
}

// Deps is everything the core API needs.
type Deps struct {
	Auth *auth.Service
	// Access serves libraries and shares.
	Access      *access.Service
	ServerName  string
	Version     string
	OIDCEnabled bool
	// AppleAppIDs ("TEAMID.bundle.id") are listed as webcredentials apps
	// at /.well-known/apple-app-site-association; none means a 404 there.
	AppleAppIDs []string
	// Services are the services this server runs, as getServerInfo lists
	// them to a request that reached it directly ("video", "music",
	// "audiobooks", "podcasts", "web"). The composition root sets them.
	Services []coregen.ServiceName
	Limits   Limits
	Now      func() time.Time
	Logger   *slog.Logger

	// Edges serves the admin edge routes; nil answers them 501.
	Edges EdgeAdmin
}

// Server implements coregen.StrictServerInterface.
type Server struct {
	d          Deps
	now        func() time.Time
	aasa       []byte
	apiVersion string

	adminMu      sync.Mutex
	adminKnown   bool
	adminChecked time.Time
}

var _ coregen.StrictServerInterface = (*Server)(nil)

// Scope is the route class the generated wrapper marked on ctx.
func Scope(ctx context.Context) httpapi.Class {
	if ctx.Value(coregen.AdminAuthScopes) != nil {
		return httpapi.ClassAdmin
	}
	if ctx.Value(coregen.BearerAuthScopes) != nil {
		return httpapi.ClassUser
	}
	return httpapi.ClassPublic
}

// Mount builds the core API and mounts it, with its rate limits and the
// apple-app-site-association route, on h.
func Mount(h *httpapi.Host, d Deps) (*Server, error) {
	if d.Auth == nil {
		return nil, errors.New("authapi: auth is required")
	}
	if d.Access == nil {
		return nil, errors.New("authapi: access is required")
	}
	// Every server runs at least one service; an empty list would tell
	// every app this server has nothing for it.
	if len(d.Services) == 0 {
		return nil, errors.New("authapi: the services the server runs are required")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.ServerName == "" {
		d.ServerName = "mediavault"
	}
	s := &Server{d: d, now: d.Now, apiVersion: specVersion()}
	strict := coregen.NewStrictHandlerWithOptions(s, []coregen.StrictMiddlewareFunc{httpapi.StrictBody(nil)}, coregen.StrictHTTPServerOptions{
		RequestErrorHandlerFunc:  h.BodyError,
		ResponseErrorHandlerFunc: h.WriteError,
	})
	err := h.Mount(httpapi.API{
		Register: func(router httpapi.Router, mw func(http.Handler) http.Handler, onError httpapi.ErrorHandler, probing bool) {
			var si coregen.ServerInterface = strict
			if probing {
				si = nil
			}
			o := coregen.StdHTTPServerOptions{BaseURL: BaseURL, BaseRouter: router, ErrorHandlerFunc: onError}
			if mw != nil {
				o.Middlewares = []coregen.MiddlewareFunc{coregen.MiddlewareFunc(mw)}
			}
			coregen.HandlerWithOptions(si, o)
		},
		Scope: Scope,
	})
	if err != nil {
		return nil, err
	}
	l := d.Limits
	for pat, lim := range map[string]*auth.Limiter{
		"POST " + BaseURL + "/auth/oidc/start":     l.Start,
		"GET " + BaseURL + "/auth/oidc/callback":   l.Callback,
		"POST " + BaseURL + "/auth/oidc/exchange":  l.Exchange,
		"POST " + BaseURL + "/setup/claim":         l.SetupClaim,
		"POST " + BaseURL + "/auth/email/start":    l.EmailStart,
		"POST " + BaseURL + "/auth/email/verify":   l.EmailVerify,
		"POST " + BaseURL + "/auth/passkey/start":  l.PasskeyStart,
		"POST " + BaseURL + "/auth/passkey/finish": l.PasskeyFinish,
		"POST " + BaseURL + "/auth/pair/start":     l.PairStart,
		"POST " + BaseURL + "/auth/pair/poll":      l.PairPoll,
	} {
		if err := h.Limit(pat, lim, true); err != nil {
			return nil, fmt.Errorf("authapi: rate-limited route: %w", err)
		}
	}
	// Refresh is not an auth route, so a flood of anonymous sign-in starts
	// cannot stop signed-in apps from refreshing, and it keeps only its
	// per-address limit because an unknown token costs two reads and no
	// write.
	if err := h.Limit("POST "+BaseURL+"/auth/refresh", l.Refresh, false); err != nil {
		return nil, fmt.Errorf("authapi: rate-limited route: %w", err)
	}
	if len(d.AppleAppIDs) > 0 {
		apps := append([]string(nil), d.AppleAppIDs...)
		s.aasa, err = json.Marshal(aasaDoc{WebCredentials: aasaApps{Apps: apps}})
		if err != nil {
			return nil, fmt.Errorf("authapi: apple-app-site-association: %w", err)
		}
	}
	if err := h.Handle(AASAPattern, httpapi.ClassPublic, s.serveAASA); err != nil {
		return nil, err
	}
	return s, nil
}

type aasaDoc struct {
	WebCredentials aasaApps `json:"webcredentials"`
}

type aasaApps struct {
	Apps []string `json:"apps"`
}

// SetupRequired reports whether no enabled admin exists. "An admin exists"
// is cached for a while: the last enabled admin cannot be removed through
// the API, so it rarely turns false again.
func (s *Server) SetupRequired(ctx context.Context) (bool, error) {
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

// ForgetAdminCache drops the cached "an admin exists", after a change of
// admins.
func (s *Server) ForgetAdminCache() {
	s.adminMu.Lock()
	s.adminChecked = time.Time{}
	s.adminKnown = false
	s.adminMu.Unlock()
}

// specVersion reads info.version from the embedded spec: the first
// "  version:" line after "info:".
func specVersion() string {
	sc := bufio.NewScanner(bytes.NewReader(coreapi.YAML))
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

func optStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func toUser(u auth.User) coregen.User {
	return coregen.User{
		ID: u.ID, DisplayName: u.DisplayName, Email: optStr(u.Email),
		IsAdmin: u.IsAdmin, AllLibraries: u.AllLibraries, CreatedAt: u.CreatedAt, MayDownload: u.MayDownload,
	}
}

func toDevice(d auth.Device, currentDeviceID string) coregen.Device {
	out := coregen.Device{
		ID: d.ID, Name: d.Name, Platform: coregen.DevicePlatform(d.Platform), AppVersion: d.AppVersion,
		CreatedAt: d.CreatedAt, LastSeenAt: d.LastSeenAt, LastIP: optStr(d.LastIP), Current: d.ID == currentDeviceID,
		SignedIn: d.SignedIn,
	}
	if d.SignInMethod != "" {
		m := coregen.SignInMethod(d.SignInMethod)
		out.SignInMethod = &m
	}
	return out
}
