package console

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

type providerConfig struct {
	Issuer       string            `json:"issuer"`
	ClientID     string            `json:"client_id"`
	ClientSecret string            `json:"client_secret"`
	ACR          string            `json:"acr"`
	Operators    map[string]string `json:"operators"`
}

const flowCookie = "__Host-neptone-login"
const flowTTL = 5 * time.Minute

type loginFlow struct {
	state, verifier, nonce, source string
	started                        time.Time
}

// Named access is exclusive with bootstrap access. The operator roster maps
// immutable issuer subjects, never mutable email or display name claims.
type namedAccess struct {
	config   providerConfig
	client   *http.Client
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
	mu       sync.Mutex
	flows    map[string]loginFlow
}

func secureEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == ""
}

func loadNamed(path string, origins Origins, transport http.RoundTripper) (*namedAccess, error) {
	if len(origins.origins) != 1 {
		return nil, errors.New("OIDC requires one HTTPS console origin")
	}
	var origin string
	for o := range origins.origins {
		origin = o
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open OIDC configuration")
	}
	defer f.Close()
	var cfg providerConfig
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	invalid := errors.New("invalid OIDC configuration")
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF || !secureEndpoint(cfg.Issuer) || strings.Contains(cfg.Issuer, "?") || strings.TrimSpace(cfg.ClientID) == "" || strings.TrimSpace(cfg.ClientSecret) == "" || strings.TrimSpace(cfg.ACR) == "" || strings.ContainsAny(cfg.ACR, " \t\r\n") || len(cfg.Operators) == 0 {
		return nil, invalid
	}
	slug := regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	names := map[string]bool{}
	for sub, name := range cfg.Operators {
		if strings.TrimSpace(sub) == "" || !slug.MatchString(name) || names[name] {
			return nil, invalid
		}
		names[name] = true
	}
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	ctx := oidc.ClientContext(context.Background(), client)
	p, err := oidc.NewProvider(ctx, cfg.Issuer)
	if err != nil {
		return nil, errors.New("OIDC discovery failed")
	}
	var metadata struct {
		Keys string `json:"jwks_uri"`
	}
	ep := p.Endpoint()
	if p.Claims(&metadata) != nil || !secureEndpoint(metadata.Keys) || !secureEndpoint(ep.AuthURL) || !secureEndpoint(ep.TokenURL) {
		return nil, invalid
	}
	return &namedAccess{config: cfg, client: client, flows: make(map[string]loginFlow),
		verifier: p.VerifierContext(ctx, &oidc.Config{ClientID: cfg.ClientID, SupportedSigningAlgs: []string{oidc.RS256, oidc.ES256, oidc.PS256}}),
		oauth:    oauth2.Config{ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret, Endpoint: ep, RedirectURL: origin + "/auth/callback", Scopes: []string{oidc.ScopeOpenID}},
	}, nil
}

// Charge temporary IPv6 addresses from the same /64 to one budget.
// A callback can arrive over a different network, so the source is a
// resource accounting key only. The cookie, state, PKCE and nonce bind it.
func loginSource(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return "unknown"
	}
	a = a.Unmap()
	if a.Is6() {
		return netip.PrefixFrom(a, 64).Masked().String()
	}
	return a.String()
}

const maxPendingPerSource = 8

func (n *namedAccess) begin(now time.Time, source string) (string, string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	pending := 0
	for k, f := range n.flows {
		if now.Sub(f.started) >= flowTTL {
			delete(n.flows, k)
		} else if f.source == source {
			pending++
		}
	}
	if pending >= maxPendingPerSource || len(n.flows) >= 512 {
		return "", ""
	}
	key := random32()
	f := loginFlow{state: random32(), verifier: oauth2.GenerateVerifier(), nonce: random32(), source: source, started: now}
	n.flows[key] = f
	return key, n.oauth.AuthCodeURL(f.state, oidc.Nonce(f.nonce), oauth2.S256ChallengeOption(f.verifier),
		oauth2.SetAuthURLParam("max_age", "0"), oauth2.SetAuthURLParam("prompt", "login"), oauth2.SetAuthURLParam("acr_values", n.config.ACR))
}

// pop binds the callback to both the initiating browser and one auth request.
// Consume the flow before contacting the issuer, including on exchange failure.
func (n *namedAccess) pop(key, state string, now time.Time) (loginFlow, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	f, ok := n.flows[key]
	if !ok || !ConstantTimeEqual(state, f.state) {
		return loginFlow{}, false
	}
	delete(n.flows, key)
	return f, now.Sub(f.started) < flowTTL
}

func (n *namedAccess) operator(ctx context.Context, f loginFlow, code string) string {
	ctx = oidc.ClientContext(ctx, n.client)
	token, err := n.oauth.Exchange(ctx, code, oauth2.VerifierOption(f.verifier))
	if err != nil {
		return ""
	}
	raw, _ := token.Extra("id_token").(string)
	id, err := n.verifier.Verify(ctx, raw)
	if err != nil || id.Issuer != n.config.Issuer || len(id.Audience) != 1 || !ConstantTimeEqual(id.Nonce, f.nonce) {
		return ""
	}
	var claims struct {
		ACR      string `json:"acr"`
		AZP      string `json:"azp"`
		AuthTime int64  `json:"auth_time"`
	}
	// Only provision an ACR reserved by this issuer for phishing-resistant
	// MFA. acr_values is a request, so independently enforce the signed result.
	if id.Claims(&claims) != nil || claims.ACR != n.config.ACR || (claims.AZP != "" && claims.AZP != n.config.ClientID) || claims.AuthTime < f.started.Add(-30*time.Second).Unix() || claims.AuthTime > time.Now().Add(30*time.Second).Unix() {
		return ""
	}
	return n.config.Operators[id.Subject]
}

func (s *Server) startLogin(w http.ResponseWriter, r *http.Request) string {
	if r.Method != http.MethodPost {
		return problemCode(w, 405, "method_not_allowed")
	}
	if code := s.origins.checkUnsafe(r, "", false); code != "" {
		return problemCode(w, 403, code)
	}
	if _, _, ok := s.session(r); ok {
		return problemCode(w, 409, "already_signed_in")
	}
	source := loginSource(s.clientIP(r))
	now := s.now()
	if d := s.limiter.Admit(source, now); !d.OK {
		w.Header().Set("Retry-After", strconv.Itoa(int(d.Wait.Seconds())+1))
		return problemCode(w, 429, "signin_locked")
	}
	key, redirect := s.named.begin(now, source)
	if key == "" {
		w.Header().Set("Retry-After", "30")
		return problemCode(w, 429, "signin_busy")
	}
	http.SetCookie(w, &http.Cookie{Name: flowCookie, Value: key, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, Path: "/", MaxAge: int(flowTTL.Seconds())})
	writeJSON(w, 200, map[string]string{"redirect": redirect})
	return ""
}

func (s *Server) callback(w http.ResponseWriter, r *http.Request) string {
	if r.Method != http.MethodGet {
		return problemCode(w, 405, "method_not_allowed")
	}
	cookies := r.CookiesNamed(flowCookie)
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(cookies) != 1 || len(q["state"]) != 1 || len(q["code"]) != 1 || q.Get("code") == "" || q.Has("error") || (q.Has("iss") && (len(q["iss"]) != 1 || q.Get("iss") != s.named.config.Issuer)) {
		return problemCode(w, 400, "invalid_callback")
	}
	f, ok := s.named.pop(cookies[0].Value, q.Get("state"), s.now())
	if !ok {
		return problemCode(w, 403, "invalid_callback")
	}
	http.SetCookie(w, &http.Cookie{Name: flowCookie, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, Path: "/", MaxAge: -1})
	// Consume the flow before admission, even when the issuer is busy.
	// Bound both stalled token exchanges and any global backoff.
	decision := s.limiter.Admit(f.source, s.now())
	if !decision.OK {
		w.Header().Set("Retry-After", strconv.Itoa(int(decision.Wait.Seconds())+1))
		return problemCode(w, 429, "signin_locked")
	}
	release, admitted := s.limiter.Slot()
	if !admitted {
		w.Header().Set("Retry-After", "1")
		return problemCode(w, 429, "signin_busy")
	}
	defer release()
	if decision.Delay > 0 && !s.sleep(r.Context(), decision.Delay) {
		return ""
	}
	name := s.named.operator(r.Context(), f, q.Get("code"))
	if name == "" {
		s.limiter.Fail(f.source, s.now())
		s.warn("signin_failed", "source", s.clientIP(r))
		return problemCode(w, 401, "signin_failed")
	}
	s.limiter.Succeed(f.source)
	if old, ok := SessionCookie(r.Header); ok {
		s.sessions.End(old)
	}
	id, v := s.sessions.create(s.now(), name)
	setSessionCookie(w, id, int(s.sessions.Config().Absolute/time.Second))
	s.log.Info("signin", "operator", name, "source", s.clientIP(r), "session", v.Tag)
	http.Redirect(w, r, "/", http.StatusSeeOther)
	return v.Tag
}

type sessionView struct {
	Tag      string    `json:"tag"`
	Created  time.Time `json:"created"`
	LastUsed time.Time `json:"last_used"`
}

// All named operators have the same admin permissions. Session management
// is scoped to one's own identity to prevent logging out other operators.
func (s *Server) manageSessions(w http.ResponseWriter, r *http.Request) string {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		return problemCode(w, 405, "method_not_allowed")
	}
	current, ok := s.authorize(w, r)
	if !ok {
		return ""
	}
	if r.Method == http.MethodGet {
		writeJSON(w, 200, s.sessions.list(current.Operator, s.now()))
		return current.Tag
	}
	var body struct {
		Tag string `json:"tag"`
	}
	if !decodeJSON(w, r, 128, &body) {
		return current.Tag
	}
	if !s.sessions.revoke(current.Operator, body.Tag, s.now()) {
		problem(w, 404, "session_not_found")
		return current.Tag
	}
	s.log.Info("session_revoked", "operator", current.Operator, "session", current.Tag, "target_session", body.Tag)
	if body.Tag == current.Tag {
		clearSessionCookie(w)
	}
	w.WriteHeader(http.StatusNoContent)
	return current.Tag
}
