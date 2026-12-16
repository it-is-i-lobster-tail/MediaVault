// Package console is the admin console: a small HTTPS server that serves the
// compiled React app and relays an allow-list of admin operations to the API
// with the console's own operator-root certificate. The browser never holds
// an API credential and never talks to the API.
package console

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

// Config assembles a console server.
type Config struct {
	Listen        string
	Name          string  // TLS server name of the browser-facing certificate
	Origins       Origins // exact public origins
	WebCert       string  // ECDSA P-384 chain for browsers
	WebKey        string
	WebCA         string // optional: the private console CA that must anchor WebCert
	Secret        Secret
	OIDCConfig    string            // path to the named operator configuration
	oidcTransport http.RoundTripper // tests supply a private TLS root
	Sessions      SessionConfig
	Limiter       LimiterConfig
	// TrustedProxies are reverse proxies whose X-Forwarded-For is believed
	// for the sign-in limiter's source address. Empty: the header is ignored.
	TrustedProxies []netip.Prefix
	// MaxConns caps concurrent browser connections (default 256).
	MaxConns int
	Upstream *Upstream
	Log      *slog.Logger
	Now      func() time.Time // tests
	// Sleep waits out a sign-in delay; false if ctx ended first (tests).
	Sleep func(ctx context.Context, d time.Duration) bool
}

// Server is the console HTTP handler plus its TLS listener.
type Server struct {
	cfg      Config
	log      *slog.Logger
	now      func() time.Time
	sessions *Sessions
	limiter  *Limiter
	up       *Upstream
	assets   *Assets
	origins  Origins
	secret   Secret
	named    *namedAccess

	tlsMu      sync.Mutex
	tlsCfg     *tls.Config
	tlsAt      string
	tlsChecked time.Time
	tlsLeaf    *x509.Certificate

	sleep  func(context.Context, time.Duration) bool
	warns  *logLimiter
	self   selfIdentity
	expiry expiryState
}

// New builds a server. The upstream may be nil only in tests that do not
// reach /api.
func New(c Config) (*Server, error) {
	if c.Log == nil {
		c.Log = slog.New(slog.NewJSONHandler(os.Stdout, nil))
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if len(c.Origins.origins) == 0 {
		return nil, errors.New("at least one https origin is required")
	}
	var named *namedAccess
	if c.OIDCConfig != "" {
		if c.Secret.digest != ([32]byte{}) {
			return nil, errors.New("choose either named operators or bootstrap access")
		}
		var err error
		named, err = loadNamed(c.OIDCConfig, c.Origins, c.oidcTransport)
		if err != nil {
			return nil, err
		}
		if c.Sessions.Idle <= 0 || c.Sessions.Idle > 15*time.Minute {
			c.Sessions.Idle = 15 * time.Minute
		}
		if c.Sessions.Absolute <= 0 || c.Sessions.Absolute > time.Hour {
			c.Sessions.Absolute = time.Hour
		}
	} else if c.Secret.digest == ([32]byte{}) {
		return nil, errors.New("bootstrap secret is required")
	}
	a, e := LoadAssets()
	if e != nil {
		return nil, e
	}
	if c.Sleep == nil {
		c.Sleep = sleepCtx
	}
	if c.MaxConns <= 0 {
		c.MaxConns = 256
	}
	return &Server{cfg: c, named: named, log: c.Log, now: c.Now, sessions: NewSessions(c.Sessions), limiter: NewLimiter(c.Limiter),
		up: c.Upstream, assets: a, origins: c.Origins, secret: c.Secret, sleep: c.Sleep, warns: newLogLimiter(c.Log, c.Now)}, nil
}

// Sessions exposes the store (tests).
func (s *Server) Sessions() *Sessions { return s.sessions }

// Assets reports whether the web app was compiled in.
func (s *Server) AssetsBuilt() bool { return s.assets.Built }

// CSP is the Content-Security-Policy on every response. No inline script or
// style, no remote origin of any kind, no framing, and Trusted Types so a DOM
// XSS sink cannot take a string.
const CSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; font-src 'self'; connect-src 'self'; manifest-src 'self'; " +
	"base-uri 'none'; form-action 'self'; frame-ancestors 'none'; object-src 'none'; worker-src 'none'; " +
	"require-trusted-types-for 'script'; trusted-types 'none'"

func securityHeaders(h http.Header) {
	h.Set("Content-Security-Policy", CSP)
	h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Cross-Origin-Embedder-Policy", "require-corp")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Permissions-Policy", "accelerometer=(), camera=(), geolocation=(), gyroscope=(), magnetometer=(), microphone=(), payment=(), usb=(), interest-cohort=()")
	h.Set("Cache-Control", "no-store")
}

// problem writes a JSON error and returns the status.
func problem(w http.ResponseWriter, status int, code string) int {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code})
	return status
}

func writeJSON(w http.ResponseWriter, status int, v any) int {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
	return status
}

// statusRecorder captures the status for the request log.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(c int) {
	if r.status == 0 {
		r.status = c
	}
	r.ResponseWriter.WriteHeader(c)
}
func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = 200
	}
	return r.ResponseWriter.Write(b)
}

var allowedMethodsSet = map[string]bool{"GET": true, "HEAD": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true}

// ServeHTTP is the console's single entry point. It does not use
// http.ServeMux, whose path cleaning and redirects would add a second
// interpretation of the path.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := s.now()
	securityHeaders(w.Header())
	rec := &statusRecorder{ResponseWriter: w}
	route, tag := s.route(rec, r)
	if rec.status == 0 {
		rec.status = 200
	}
	attrs := []any{"method", r.Method, "route", route, "status", rec.status, "duration_ms", float64(s.now().Sub(start).Microseconds()) / 1000}
	if tag != "" {
		attrs = append(attrs, "session", tag)
	}
	if rid := rec.Header().Get("X-Request-ID"); rid != "" {
		attrs = append(attrs, "upstream_request_id", rid)
	}
	if route == "healthz" && rec.status == http.StatusNoContent {
		// The container health probe runs every few seconds.
		s.log.Debug("request", attrs...)
		return
	}
	s.log.Info("request", attrs...)
}

func (s *Server) route(w http.ResponseWriter, r *http.Request) (route, tag string) {
	if !strings.HasPrefix(r.RequestURI, "/") || r.URL.Host != "" || r.URL.Opaque != "" {
		return "rejected", problemCode(w, 400, "invalid_request")
	}
	if !s.origins.Host(r.Host) {
		return "rejected", problemCode(w, 421, "misdirected_request")
	}
	if !allowedMethodsSet[r.Method] {
		return "rejected", problemCode(w, 405, "method_not_allowed")
	}
	p := r.URL.EscapedPath()
	if len(p) > 512 || strings.Contains(p, "%") || strings.Contains(p, "//") || strings.Contains(p, "/.") || strings.Contains(p, "\\") {
		return "rejected", problemCode(w, 404, "not_found")
	}
	switch p {
	case "/healthz":
		if r.Method != http.MethodGet {
			return "healthz", problemCode(w, 405, "method_not_allowed")
		}
		w.WriteHeader(http.StatusNoContent)
		return "healthz", ""
	case "/auth/session":
		return "auth/session", s.authSession(w, r)
	case "/auth/login", "/auth/callback", "/auth/sessions":
		if s.named == nil {
			return "auth", problemCode(w, 404, "not_found")
		}
		switch p {
		case "/auth/login":
			return "auth/login", s.startLogin(w, r)
		case "/auth/callback":
			return "auth/callback", s.callback(w, r)
		default:
			return "auth/sessions", s.manageSessions(w, r)
		}
	case "/auth/signin":
		if s.named != nil {
			return "auth/signin", problemCode(w, 404, "not_found")
		}
		return "auth/signin", s.signIn(w, r)
	case "/auth/signout":
		return "auth/signout", s.signOut(w, r)
	case "/console/qr":
		return "console/qr", s.qr(w, r)
	}
	if strings.HasPrefix(p, "/api/") {
		sess, ok := s.authorize(w, r)
		if !ok {
			return "api", ""
		}
		label, _ := s.proxy(w, r, sess)
		if label == "" {
			label = "api"
		}
		return label, sess.Tag
	}
	if !isSafeMethod(r.Method) {
		return "static", problemCode(w, 405, "method_not_allowed")
	}
	if r.URL.RawQuery != "" && !isSPARoute(p) {
		return "static", problemCode(w, 404, "not_found")
	}
	if !s.assets.serve(w, r, p) {
		return "static", problemCode(w, 404, "not_found")
	}
	return "static", ""
}

// problemCode is problem for call sites that return a route log label too.
func problemCode(w http.ResponseWriter, status int, code string) string {
	problem(w, status, code)
	return ""
}

// session resolves the request's session without touching it.
func (s *Server) session(r *http.Request) (string, Session, bool) {
	id, ok := SessionCookie(r.Header)
	if !ok {
		return "", Session{}, false
	}
	v, ok := s.sessions.Lookup(id, s.now(), false)
	return id, v, ok
}

// authorize applies the session, Fetch Metadata, Origin and CSRF checks to an
// /api request and extends the idle timer on success.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) (Session, bool) {
	// The session comes first: a request without a live session is
	// 401 signed_out (the app returns to sign-in), never a CSRF refusal,
	// whose token it could not have had.
	id, sess, ok := s.session(r)
	if !ok {
		problem(w, 401, "signed_out")
		return Session{}, false
	}
	var code string
	if isSafeMethod(r.Method) {
		code = s.origins.checkSafe(r)
	} else {
		code = s.origins.checkUnsafe(r, sess.CSRF, true)
	}
	if code != "" {
		problem(w, 403, code)
		return Session{}, false
	}
	if sess, ok = s.sessions.Lookup(id, s.now(), true); !ok {
		problem(w, 401, "signed_out")
		return Session{}, false
	}
	return sess, true
}

type sessionInfo struct {
	Operator        string `json:"operator,omitempty"`
	Authenticated   bool   `json:"authenticated"`
	CSRFToken       string `json:"csrf_token"`
	SessionTag      string `json:"session_tag"`
	IdleTimeout     int64  `json:"idle_timeout_seconds"`
	AbsoluteTimeout int64  `json:"absolute_timeout_seconds"`
	IdleExpiresAt   string `json:"idle_expires_at"`
	ExpiresAt       string `json:"expires_at"`
	// Credentials: the console's own certificates' expiry, so the app can
	// warn before the console stops working.
	Credentials map[string]*CredentialStatus `json:"credentials"`
}

func (s *Server) info(v Session) sessionInfo {
	idle, abs := s.sessions.Expiry(v)
	c := s.sessions.Config()
	return sessionInfo{Operator: v.Operator, Authenticated: true, CSRFToken: v.CSRF, SessionTag: v.Tag, IdleTimeout: int64(c.Idle / time.Second), AbsoluteTimeout: int64(c.Absolute / time.Second),
		IdleExpiresAt: idle.UTC().Format(time.RFC3339), ExpiresAt: abs.UTC().Format(time.RFC3339), Credentials: s.Credentials()}
}

// authSession (GET) reports the current session and its CSRF token. It does
// not extend the idle timer.
func (s *Server) authSession(w http.ResponseWriter, r *http.Request) string {
	if r.Method != http.MethodGet {
		return problemCode(w, 405, "method_not_allowed")
	}
	if code := s.origins.checkSafe(r); code != "" {
		return problemCode(w, 403, code)
	}
	_, v, ok := s.session(r)
	if !ok {
		if s.named != nil {
			w.Header().Set("X-Console-Auth", "oidc")
		}
		return problemCode(w, 401, "signed_out")
	}
	writeJSON(w, 200, s.info(v))
	return v.Tag
}

// clientIP is the sign-in limiter's source: the peer address, or, when the
// peer is a configured trusted proxy, the right-most X-Forwarded-For entry
// that is not itself a trusted proxy. Without TrustedProxies the header is
// ignored. A malformed header falls back to the peer address.
func (s *Server) clientIP(r *http.Request) string {
	peer, e := netip.ParseAddrPort(r.RemoteAddr)
	if e != nil {
		return r.RemoteAddr
	}
	ip := peer.Addr().Unmap()
	if !s.trusted(ip) {
		return ip.String()
	}
	var hops []string
	for _, line := range r.Header.Values("X-Forwarded-For") {
		for h := range strings.SplitSeq(line, ",") {
			hops = append(hops, strings.TrimSpace(h))
		}
	}
	if len(hops) > 32 {
		return ip.String()
	}
	for i := len(hops) - 1; i >= 0; i-- {
		a, e := netip.ParseAddr(hops[i])
		if e != nil {
			return ip.String()
		}
		a = a.Unmap()
		if !s.trusted(a) {
			return a.String()
		}
		ip = a
	}
	return ip.String()
}

func (s *Server) trusted(a netip.Addr) bool {
	for _, p := range s.cfg.TrustedProxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// ParseTrustedProxies reads a comma-separated list of CIDRs (or bare
// addresses). Empty means none.
func ParseTrustedProxies(list string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for item := range strings.SplitSeq(list, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if p, e := netip.ParsePrefix(item); e == nil {
			out = append(out, p.Masked())
			continue
		}
		a, e := netip.ParseAddr(item)
		if e != nil {
			return nil, fmt.Errorf("trusted proxy %q: not a CIDR or address", item)
		}
		out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
	}
	return out, nil
}

func decodeJSON(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	mt, _, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if e != nil || mt != "application/json" {
		problem(w, 415, "unsupported_media_type")
		return false
	}
	b, e := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if e != nil {
		problem(w, 413, "request_too_large")
		return false
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if e = d.Decode(v); e != nil || d.More() {
		problem(w, 400, "invalid_request")
		return false
	}
	return true
}

// signIn (POST {"secret"}) checks the bootstrap secret and starts a session.
func (s *Server) signIn(w http.ResponseWriter, r *http.Request) string {
	if r.Method != http.MethodPost {
		return problemCode(w, 405, "method_not_allowed")
	}
	if code := s.origins.checkUnsafe(r, "", false); code != "" {
		return problemCode(w, 403, code)
	}
	src := s.clientIP(r)
	now := s.now()
	d := s.limiter.Admit(src, now)
	if !d.OK {
		w.Header().Set("Retry-After", strconv.Itoa(int(d.Wait.Seconds())+1))
		s.warn("signin_refused", "source", src, "reason", "rate_limited", "retry_after_s", int(d.Wait.Seconds())+1)
		return problemCode(w, 429, "signin_locked")
	}
	var body struct {
		Secret string `json:"secret"`
	}
	if !decodeJSON(w, r, signInBodyLimit, &body) {
		return ""
	}
	if d.Delay > 0 {
		// The global failure budget is spent: slow every attempt down
		// instead of locking everyone out, with a bound on how many wait.
		release, ok := s.limiter.Slot()
		if !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(d.Delay.Seconds())+1))
			s.warn("signin_refused", "source", src, "reason", "busy")
			return problemCode(w, 429, "signin_busy")
		}
		defer release()
		if !s.sleep(r.Context(), d.Delay) {
			return ""
		}
		now = s.now()
	}
	if len(body.Secret) > MaxSecretBytes || !s.secret.Matches([]byte(body.Secret)) {
		lock := s.limiter.Fail(src, now)
		if lock > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(lock.Seconds())))
		}
		s.warn("signin_failed", "source", src, "lockout_s", int(lock.Seconds()))
		return problemCode(w, 401, "signin_failed")
	}
	s.limiter.Succeed(src)
	if old, ok := SessionCookie(r.Header); ok {
		s.sessions.End(old) // a previous session in this browser is replaced, never reused
	}
	id, v := s.sessions.Create(now)
	setSessionCookie(w, id, int(s.sessions.Config().Absolute/time.Second))
	s.log.Info("signin", "source", src, "session", v.Tag)
	writeJSON(w, 200, s.info(v))
	return v.Tag
}

// Named sign-out ends one session. Bootstrap sign-out ends all sessions.
func (s *Server) signOut(w http.ResponseWriter, r *http.Request) string {
	if r.Method != http.MethodPost {
		return problemCode(w, 405, "method_not_allowed")
	}
	_, v, ok := s.session(r)
	if !ok {
		clearSessionCookie(w)
		return problemCode(w, 401, "signed_out")
	}
	if code := s.origins.checkUnsafe(r, v.CSRF, true); code != "" {
		return problemCode(w, 403, code)
	}
	if s.named != nil {
		s.sessions.revoke(v.Operator, v.Tag, s.now())
	} else {
		s.sessions.EndAll()
	}
	clearSessionCookie(w)
	s.log.Info("signout", "operator", v.Operator, "session", v.Tag)
	w.WriteHeader(http.StatusNoContent)
	return v.Tag
}

// qr (POST {"text"}) renders an enrollment payload as a QR code path. Only
// neptone://enroll payloads are accepted, so this is not a general encoder.
func (s *Server) qr(w http.ResponseWriter, r *http.Request) string {
	if r.Method != http.MethodPost {
		return problemCode(w, 405, "method_not_allowed")
	}
	sess, ok := s.authorize(w, r)
	if !ok {
		return ""
	}
	var body struct {
		Text string `json:"text"`
	}
	if !decodeJSON(w, r, 2048, &body) {
		return sess.Tag
	}
	t := body.Text
	if !strings.HasPrefix(t, "neptone://enroll?") || len(t) > 1024 {
		return problemCode(w, 400, "invalid_request")
	}
	for i := 0; i < len(t); i++ {
		if t[i] < 0x21 || t[i] > 0x7e {
			return problemCode(w, 400, "invalid_request")
		}
	}
	q, e := EncodeQR([]byte(t))
	if e != nil {
		return problemCode(w, 400, "invalid_request")
	}
	path, size := q.SVGPath()
	writeJSON(w, 200, map[string]any{"version": q.Version, "size": size, "path": path})
	return sess.Tag
}

// ---------------------------------------------------------------- serving --

func (s *Server) loadTLS() (*tls.Config, error) {
	var roots *x509.CertPool
	if s.cfg.WebCA != "" {
		b, e := os.ReadFile(s.cfg.WebCA)
		if e != nil {
			return nil, e
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(b) {
			return nil, errors.New("console CA: no certificates")
		}
	}
	return transport.LoadBrowserServer(s.cfg.WebCert, s.cfg.WebKey, s.cfg.Name, roots)
}

func stamp(paths ...string) string {
	out := ""
	for _, p := range paths {
		if p == "" {
			continue
		}
		if fi, e := os.Stat(p); e == nil {
			out += fmt.Sprintf("%d.%d;", fi.ModTime().UnixNano(), fi.Size())
		}
	}
	return out
}

// tlsCheckEvery bounds how often currentTLS looks at the certificate files.
const tlsCheckEvery = 10 * time.Second

// currentTLS returns the browser-facing config, reloading the certificate
// when its files change (the files are looked at most every tlsCheckEvery).
// An invalid replacement keeps the previous one. An expired certificate is
// never served: currentTLS returns nil and handshakes fail, with an error in
// the log, until a valid one is installed.
func (s *Server) currentTLS() *tls.Config {
	s.tlsMu.Lock()
	defer s.tlsMu.Unlock()
	now := s.now()
	if s.tlsCfg == nil || time.Since(s.tlsChecked) >= tlsCheckEvery {
		s.tlsChecked = time.Now()
		if st := stamp(s.cfg.WebCert, s.cfg.WebKey, s.cfg.WebCA); st != s.tlsAt {
			s.tlsAt = st
			c, e := s.loadTLS()
			switch {
			case e != nil:
				s.log.Warn("browser_certificate_reload_failed", "error", e.Error())
			case !now.Before(c.Certificates[0].Leaf.NotAfter) && s.tlsCfg != nil && now.Before(s.tlsLeaf.NotAfter):
				s.log.Error("browser_certificate_reload_failed", "error", "the new certificate has expired", "not_after", c.Certificates[0].Leaf.NotAfter.UTC().Format(time.RFC3339))
			default:
				s.tlsCfg, s.tlsLeaf = c, c.Certificates[0].Leaf
				s.log.Info("browser_certificate_loaded", "not_after", s.tlsLeaf.NotAfter.UTC().Format(time.RFC3339))
			}
		}
	}
	if s.tlsLeaf != nil && !now.Before(s.tlsLeaf.NotAfter) {
		s.warn("browser_certificate_expired", "not_after", s.tlsLeaf.NotAfter.UTC().Format(time.RFC3339), "hint", "renew it (make console-renew); handshakes are refused until then")
		return nil
	}
	return s.tlsCfg
}

var groupNames = map[tls.CurveID]string{tls.X25519MLKEM768: "X25519MLKEM768", tls.X25519: "X25519", tls.CurveP256: "P-256", tls.CurveP384: "P-384", tls.CurveP521: "P-521", tls.SecP256r1MLKEM768: "SecP256r1MLKEM768", tls.SecP384r1MLKEM1024: "SecP384r1MLKEM1024"}

func groupName(g tls.CurveID) string {
	if n, ok := groupNames[g]; ok {
		return n
	}
	return fmt.Sprintf("0x%04x", uint16(g))
}

// TLSConfig is the listener configuration: BrowserServerConfig per
// connection (TLS 1.3, X25519MLKEM768 only, P-384 certificate, no tickets),
// logging the offered and negotiated groups so operators can verify what
// browsers negotiate.
func (s *Server) TLSConfig() (*tls.Config, error) {
	base := s.currentTLS()
	if base == nil {
		return nil, errors.New("browser certificate did not load or has expired")
	}
	outer := base.Clone()
	outer.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		remote := ""
		if hello.Conn != nil {
			remote = hello.Conn.RemoteAddr().String()
		}
		offered := make([]string, 0, len(hello.SupportedCurves))
		hybrid := false
		for _, g := range hello.SupportedCurves {
			offered = append(offered, groupName(g))
			hybrid = hybrid || g == tls.X25519MLKEM768
		}
		if !hybrid {
			s.warn("tls_handshake_refused", "remote", remote, "reason", "X25519MLKEM768 not offered", "offered_groups", strings.Join(offered, ","))
		}
		cur := s.currentTLS()
		if cur == nil {
			return nil, errors.New("browser certificate expired")
		}
		c := cur.Clone()
		inner := c.VerifyConnection
		c.VerifyConnection = func(cs tls.ConnectionState) error {
			if e := inner(cs); e != nil {
				s.warn("tls_handshake_refused", "remote", remote, "reason", e.Error())
				return e
			}
			s.log.Info("tls_handshake", "remote", remote, "version", "TLS1.3", "group", groupName(cs.CurveID), "cipher", tls.CipherSuiteName(cs.CipherSuite), "alpn", cs.NegotiatedProtocol, "offered_groups", strings.Join(offered, ","))
			return nil
		}
		return c, nil
	}
	return outer, nil
}

// slogWriter turns net/http's error log (TLS handshake errors and the like)
// into structured warnings.
type slogWriter struct{ s *Server }

func (w slogWriter) Write(p []byte) (int, error) {
	msg := strings.TrimSpace(string(p))
	if strings.Contains(msg, "TLS handshake error") {
		w.s.warn("tls_handshake_error", "detail", msg)
	} else {
		w.s.warn("http_server", "detail", msg)
	}
	return len(p), nil
}

// HTTPServer builds the net/http server for ln.
func (s *Server) HTTPServer() (*http.Server, error) {
	tc, e := s.TLSConfig()
	if e != nil {
		return nil, e
	}
	return &http.Server{
		Handler:           s,
		TLSConfig:         tc,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       20 * time.Second,
		WriteTimeout:      90 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          log.New(slogWriter{s}, "", 0),
	}, nil
}

// Run serves HTTPS on cfg.Listen until ctx ends. There is no plain HTTP
// listener.
func (s *Server) Run(ctx context.Context) error {
	srv, e := s.HTTPServer()
	if e != nil {
		return e
	}
	ln, e := net.Listen("tcp", s.cfg.Listen)
	if e != nil {
		return e
	}
	ln = s.LimitListener(ln)
	go s.watchCredentials(ctx)
	s.log.Info("console_listening", "addr", ln.Addr().String(), "origins", s.originList(), "assets_built", s.assets.Built,
		"idle_timeout_s", int(s.sessions.Config().Idle.Seconds()), "absolute_timeout_s", int(s.sessions.Config().Absolute.Seconds()),
		"max_conns", s.cfg.MaxConns, "trusted_proxies", len(s.cfg.TrustedProxies))
	errc := make(chan error, 1)
	go func() { errc <- srv.ServeTLS(ln, "", "") }()
	select {
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(sctx)
	case e := <-errc:
		return e
	}
}

func (s *Server) originList() string {
	var out []string
	for o := range s.origins.origins {
		out = append(out, o)
	}
	return strings.Join(out, ",")
}
