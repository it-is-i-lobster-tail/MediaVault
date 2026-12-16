package console

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport/tlstest"
)

// fakeAPI is a strict-profile API stand-in (ML-DSA-65 server certificate,
// client certificates required under the operator root) that records what
// the console sends.
type fakeAPI struct {
	mu      sync.Mutex
	reqs    []recorded
	respond func(w http.ResponseWriter, r *http.Request)
}

type recorded struct {
	Method, Path, Query string
	Header              http.Header
	Body                []byte
	PeerURI             string
	PeerFingerprint     string
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	rec := recorded{Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery, Header: r.Header.Clone(), Body: b}
	if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
		leaf := r.TLS.PeerCertificates[0]
		if len(leaf.URIs) == 1 {
			rec.PeerURI = leaf.URIs[0].String()
		}
		s := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
		rec.PeerFingerprint = hex.EncodeToString(s[:])
	}
	f.mu.Lock()
	f.reqs = append(f.reqs, rec)
	respond := f.respond
	f.mu.Unlock()
	w.Header().Set("X-Request-ID", strings.Repeat("ab", 16))
	if respond != nil {
		respond(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"ok":true}`)
}

func (f *fakeAPI) last(t *testing.T) recorded {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reqs) == 0 {
		t.Fatal("the API received nothing")
	}
	return f.reqs[len(f.reqs)-1]
}

func (f *fakeAPI) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func (f *fakeAPI) setRespond(fn func(w http.ResponseWriter, r *http.Request)) {
	f.mu.Lock()
	f.respond = fn
	f.mu.Unlock()
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type env struct {
	t        *testing.T
	lab      *tlstest.Lab
	dir      string
	api      *fakeAPI
	apiAddr  string
	s        *Server
	addr     string
	origin   string
	pool     *x509.CertPool
	client   *http.Client
	clock    *clock
	logs     *bytes.Buffer
	logMu    *sync.Mutex
	upstream *Upstream
}

type syncBuf struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

func (s syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }

func must(t testing.TB, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}

func writePEMs(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	for n, b := range files {
		must(t, os.WriteFile(filepath.Join(dir, n), b, 0o600))
	}
}

// serveTLS runs handler on a TLS listener and returns its address.
func serveTLS(t *testing.T, cfg *tls.Config, h http.Handler) string {
	t.Helper()
	ln, e := tls.Listen("tcp", "127.0.0.1:0", cfg)
	must(t, e)
	srv := &http.Server{Handler: h, ErrorLog: nil}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

func newEnv(t *testing.T, mod ...func(*Config)) *env {
	t.Helper()
	e := &env{t: t, lab: tlstest.NewLab(t, tlstest.Options{}), dir: t.TempDir(), api: &fakeAPI{}, clock: &clock{t: time.Now()}, logs: &bytes.Buffer{}, logMu: &sync.Mutex{}}
	// API: strict main-listener profile.
	cert, err := tls.LoadX509KeyPair(filepath.Join(e.lab.Dir, transport.CertFile), filepath.Join(e.lab.Dir, transport.KeyFile))
	must(t, err)
	trust, err := transport.NewClientTrust([]*x509.Certificate{e.lab.ListenerRoot}, []*x509.Certificate{e.lab.OperatorRoot}, nil)
	must(t, err)
	e.apiAddr = serveTLS(t, transport.MainServerConfig(cert, trust), e.api)
	// Console credential under the operator root.
	cred := e.lab.Operator(t, "urn:neptone:console:test")
	writePEMs(t, e.dir, map[string][]byte{
		"api-cert.pem": tlstest.PEM(cred.Leaf), "api-key.pem": tlstest.KeyPEM(t, cred.Key),
		"operator-ca.pem": tlstest.PEM(e.lab.OperatorRoot), "server-ca.pem": tlstest.PEM(e.lab.ServerRoot),
	})
	e.upstream, err = NewUpstream(UpstreamConfig{Address: e.apiAddr, ServerName: "localhost",
		CertFile: filepath.Join(e.dir, "api-cert.pem"), KeyFile: filepath.Join(e.dir, "api-key.pem"),
		OperatorCA: filepath.Join(e.dir, "operator-ca.pem"), ServerCA: filepath.Join(e.dir, "server-ca.pem"), ReloadEvery: 10 * time.Millisecond})
	must(t, err)
	// Browser-facing P-384 chain.
	root, rk, err := transport.NewP384Root("Neptone console test root", 24*time.Hour)
	must(t, err)
	leaf, lk, err := transport.NewP384Server(root, rk, "localhost", 12*time.Hour)
	must(t, err)
	writePEMs(t, e.dir, map[string][]byte{"web-cert.pem": tlstest.PEM(leaf), "web-key.pem": tlstest.KeyPEM(t, lk), "web-ca.pem": tlstest.PEM(root)})
	e.pool = x509.NewCertPool()
	e.pool.AddCert(root)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	e.addr = ln.Addr().String()
	_, port, _ := net.SplitHostPort(e.addr)
	e.origin = "https://localhost:" + port
	origins, _ := ParseOrigins(e.origin)
	secret, _ := NewSecret([]byte(testSecret))
	cfg := Config{Listen: e.addr, Name: "localhost", Origins: origins,
		WebCert: filepath.Join(e.dir, "web-cert.pem"), WebKey: filepath.Join(e.dir, "web-key.pem"), WebCA: filepath.Join(e.dir, "web-ca.pem"),
		Secret: secret, Sessions: SessionConfig{Idle: 15 * time.Minute, Absolute: 8 * time.Hour}, Upstream: e.upstream,
		Log: slog.New(slog.NewJSONHandler(syncBuf{e.logMu, e.logs}, nil)), Now: e.clock.Now}
	for _, m := range mod {
		m(&cfg)
	}
	e.s, err = New(cfg)
	must(t, err)
	srv, err := e.s.HTTPServer()
	must(t, err)
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	t.Cleanup(func() { _ = srv.Close() })
	e.client = &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: e.pool, ServerName: "localhost", MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", e.addr)
		},
		ForceAttemptHTTP2: true,
	}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	t.Cleanup(e.client.CloseIdleConnections)
	return e
}

func (e *env) logText() string {
	e.logMu.Lock()
	defer e.logMu.Unlock()
	return e.logs.String()
}

type auth struct {
	cookie string
	csrf   string
	tag    string
}

// req sends a browser-like request. hdr entries override defaults; a value
// of "-" deletes the default.
func (e *env) req(method, path string, body string, a *auth, hdr map[string]string) (*http.Response, []byte) {
	e.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r, err := http.NewRequest(method, e.origin+path, rd)
	must(e.t, err)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	if !isSafeMethod(method) {
		r.Header.Set("Origin", e.origin)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if a != nil {
		r.Header.Set("Cookie", CookieName+"="+a.cookie)
		if !isSafeMethod(method) {
			r.Header.Set(CSRFHeader, a.csrf)
		}
	}
	for k, v := range hdr {
		if v == "-" {
			r.Header.Del(k)
		} else {
			r.Header.Set(k, v)
		}
	}
	resp, err := e.client.Do(r)
	must(e.t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func (e *env) signIn() *auth {
	e.t.Helper()
	resp, b := e.req("POST", "/auth/signin", `{"secret":"`+testSecret+`"}`, nil, nil)
	if resp.StatusCode != 200 {
		e.t.Fatalf("sign-in: %d %s", resp.StatusCode, b)
	}
	var info sessionInfo
	must(e.t, json.Unmarshal(b, &info))
	var cookie string
	for _, c := range resp.Cookies() {
		if c.Name == CookieName {
			cookie = c.Value
		}
	}
	return &auth{cookie: cookie, csrf: info.CSRFToken, tag: info.SessionTag}
}

func code(b []byte) string {
	var p struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(b, &p)
	return p.Code
}

// ------------------------------------------------------------------ TLS --

func TestBrowserListenerRefusalSuite(t *testing.T) {
	e := newEnv(t)
	tlstest.RunRefusalSuite(t, tlstest.Target{Name: "console", Addr: e.addr, ServerName: "localhost", Roots: e.pool, Browser: true})
}

func TestBrowserListenerExplicitRefusals(t *testing.T) {
	e := newEnv(t)
	base := func() *tls.Config {
		return &tls.Config{RootCAs: e.pool, ServerName: "localhost", MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}}
	}
	if cs, err := tlstest.Attempt(e.addr, base()); err != nil || cs.CurveID != tls.X25519MLKEM768 || cs.Version != tls.VersionTLS13 || cs.DidResume {
		t.Fatalf("approved client: %v %+v", err, cs)
	}
	for name, mut := range map[string]func(*tls.Config){
		"x25519_only": func(c *tls.Config) { c.CurvePreferences = []tls.CurveID{tls.X25519} },
		"p256_only":   func(c *tls.Config) { c.CurvePreferences = []tls.CurveID{tls.CurveP256} },
		"x25519_p256": func(c *tls.Config) { c.CurvePreferences = []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384} },
		"tls12": func(c *tls.Config) {
			c.MinVersion, c.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
			c.CurvePreferences = nil
		},
		"tls12_hybrid":  func(c *tls.Config) { c.MinVersion, c.MaxVersion = tls.VersionTLS12, tls.VersionTLS12 },
		"p256mlkem":     func(c *tls.Config) { c.CurvePreferences = []tls.CurveID{tls.SecP256r1MLKEM768} },
		"wrong_name":    func(c *tls.Config) { c.ServerName = "console.example.net" },
		"untrusted_ca":  func(c *tls.Config) { c.RootCAs = x509.NewCertPool() },
		"mldsa_only_cs": func(c *tls.Config) { c.RootCAs = e.lab.ServerPool() },
	} {
		if _, err := tlstest.Attempt(e.addr, func() *tls.Config { c := base(); mut(c); return c }()); err == nil {
			t.Errorf("%s: handshake accepted", name)
		}
	}
	// The refusal and the offered groups are logged; a success logs the group.
	logs := e.logText()
	if !strings.Contains(logs, `"msg":"tls_handshake_refused"`) || !strings.Contains(logs, `"offered_groups":"X25519"`) {
		t.Errorf("refusals not logged: %s", logs)
	}
	if !strings.Contains(logs, `"msg":"tls_handshake"`) || !strings.Contains(logs, `"group":"X25519MLKEM768"`) {
		t.Errorf("negotiated group not logged")
	}
}

func TestBrowserCertificateMustBeP384UnderConsoleCA(t *testing.T) {
	e := newEnv(t)
	// A P-256 leaf is refused at startup.
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(9), Subject: pkix.Name{CommonName: "x"}, DNSNames: []string{"localhost"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, k.Public(), k)
	c, _ := x509.ParseCertificate(der)
	d := t.TempDir()
	writePEMs(t, d, map[string][]byte{"c.pem": tlstest.PEM(c), "k.pem": tlstest.KeyPEM(t, k)})
	origins, _ := ParseOrigins("https://localhost:1")
	secret, _ := NewSecret([]byte(testSecret))
	s, err := New(Config{Name: "localhost", Origins: origins, Secret: secret, WebCert: filepath.Join(d, "c.pem"), WebKey: filepath.Join(d, "k.pem"), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	must(t, err)
	if _, err := s.HTTPServer(); err == nil {
		t.Fatal("P-256 browser certificate accepted")
	}
	// A valid P-384 leaf that does not chain to the configured console CA.
	s2, err := New(Config{Name: "localhost", Origins: origins, Secret: secret, WebCert: filepath.Join(e.dir, "web-cert.pem"), WebKey: filepath.Join(e.dir, "web-key.pem"), WebCA: filepath.Join(e.dir, "operator-ca.pem"), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	must(t, err)
	if _, err := s2.HTTPServer(); err == nil {
		t.Fatal("certificate outside the console CA accepted")
	}
}

// ------------------------------------------------------------- upstream --

func TestUpstreamRefusesNonMLDSAAPI(t *testing.T) {
	e := newEnv(t)
	a := e.signIn()
	// Classical ECDSA API on the same address family; the console must not
	// complete a handshake with it.
	k, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), DNSNames: []string{"localhost"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, IsCA: true}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, k.Public(), k)
	classical := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}
	var hits int
	var mu sync.Mutex
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		_, _ = io.WriteString(w, "{}")
	})
	for name, cfg := range map[string]*tls.Config{
		"ecdsa_tls13_hybrid":   {Certificates: []tls.Certificate{classical}, MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}, ClientAuth: tls.RequestClientCert},
		"ecdsa_tls12":          {Certificates: []tls.Certificate{classical}, MaxVersion: tls.VersionTLS12},
		"ecdsa_x25519":         {Certificates: []tls.Certificate{classical}, CurvePreferences: []tls.CurveID{tls.X25519}},
		"mldsa_classical_kex":  func() *tls.Config { c := e.mldsaServer(t); c.CurvePreferences = []tls.CurveID{tls.X25519}; return c }(),
		"mldsa_other_root":     e.otherRootServer(t),
		"mldsa_wrong_dns_name": e.wrongNameServer(t),
	} {
		addr := serveTLS(t, cfg, h)
		e.upstream.cfg.Address = addr
		e.upstream.mu.Lock()
		_ = e.upstream.reload(true)
		e.upstream.mu.Unlock()
		resp, b := e.req("GET", "/api/admin/status", "", a, nil)
		if resp.StatusCode != 502 || code(b) != "upstream_unavailable" {
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	if hits != 0 {
		t.Fatalf("a non-conforming API served %d requests", hits)
	}
	// Back to the strict API: works again.
	e.upstream.cfg.Address = e.apiAddr
	e.upstream.mu.Lock()
	_ = e.upstream.reload(true)
	e.upstream.mu.Unlock()
	if resp, b := e.req("GET", "/api/admin/status", "", a, nil); resp.StatusCode != 200 {
		t.Fatalf("strict API: %d %s", resp.StatusCode, b)
	}
}

// mldsaServer is the lab's real API certificate on a plain strict server.
func (e *env) mldsaServer(t *testing.T) *tls.Config {
	cert, err := tls.LoadX509KeyPair(filepath.Join(e.lab.Dir, transport.CertFile), filepath.Join(e.lab.Dir, transport.KeyFile))
	must(t, err)
	trust, _ := transport.NewClientTrust([]*x509.Certificate{e.lab.ListenerRoot}, []*x509.Certificate{e.lab.OperatorRoot}, nil)
	return transport.MainServerConfig(cert, trust)
}

func (e *env) otherRootServer(t *testing.T) *tls.Config {
	other := tlstest.NewLab(t, tlstest.Options{})
	cert, err := tls.LoadX509KeyPair(filepath.Join(other.Dir, transport.CertFile), filepath.Join(other.Dir, transport.KeyFile))
	must(t, err)
	trust, _ := transport.NewClientTrust([]*x509.Certificate{e.lab.ListenerRoot}, []*x509.Certificate{e.lab.OperatorRoot}, nil)
	return transport.MainServerConfig(cert, trust)
}

func (e *env) wrongNameServer(t *testing.T) *tls.Config {
	k, cert := mldsaLeaf(t, e.lab, "api.example.net")
	trust, _ := transport.NewClientTrust([]*x509.Certificate{e.lab.ListenerRoot}, []*x509.Certificate{e.lab.OperatorRoot}, nil)
	return transport.MainServerConfig(tls.Certificate{Certificate: [][]byte{cert.Raw}, PrivateKey: k, Leaf: cert}, trust)
}

func TestUpstreamCredentialRules(t *testing.T) {
	e := newEnv(t)
	try := func(cred tlstest.Credential, operatorCA []byte) error {
		d := t.TempDir()
		writePEMs(t, d, map[string][]byte{"c": tlstest.PEM(cred.Leaf), "k": tlstest.KeyPEM(t, cred.Key), "o": operatorCA, "s": tlstest.PEM(e.lab.ServerRoot)})
		_, err := NewUpstream(UpstreamConfig{Address: "127.0.0.1:1", ServerName: "localhost", CertFile: filepath.Join(d, "c"), KeyFile: filepath.Join(d, "k"), OperatorCA: filepath.Join(d, "o"), ServerCA: filepath.Join(d, "s")})
		return err
	}
	opCA := tlstest.PEM(e.lab.OperatorRoot)
	if err := try(e.lab.Operator(t, "urn:neptone:console:ok"), opCA); err != nil {
		t.Fatalf("console identity refused: %v", err)
	}
	for name, cred := range map[string]tlstest.Credential{
		"operator_uri":  e.lab.Operator(t, "urn:neptone:operator:alice"),
		"device_uri":    e.lab.Operator(t, "urn:neptone:device:phone"),
		"listener_root": e.lab.Listener(t, "urn:neptone:console:x"),
	} {
		if err := try(cred, opCA); err == nil {
			t.Errorf("%s: accepted as the console credential", name)
		}
	}
	// The operator root must differ from the server root.
	if err := try(e.lab.Operator(t, "urn:neptone:console:x"), tlstest.PEM(e.lab.ServerRoot)); err == nil {
		t.Error("server root accepted as operator root")
	}
}

func TestUpstreamPresentsConsoleIdentityAndReloads(t *testing.T) {
	e := newEnv(t)
	a := e.signIn()
	e.req("GET", "/api/admin/status", "", a, nil)
	first := e.api.last(t)
	if first.PeerURI != "urn:neptone:console:test" {
		t.Fatalf("peer %q", first.PeerURI)
	}
	cred := e.lab.Operator(t, "urn:neptone:console:test")
	time.Sleep(20 * time.Millisecond) // distinct mtimes
	writePEMs(t, e.dir, map[string][]byte{"api-key.pem": tlstest.KeyPEM(t, cred.Key), "api-cert.pem": tlstest.PEM(cred.Leaf)})
	time.Sleep(20 * time.Millisecond)
	e.req("GET", "/api/admin/status", "", a, nil)
	if got := e.api.last(t).PeerFingerprint; got != cred.Fingerprint {
		t.Fatalf("credential not reloaded: %s want %s", got, cred.Fingerprint)
	}
	// A broken replacement keeps the working credential.
	time.Sleep(20 * time.Millisecond)
	writePEMs(t, e.dir, map[string][]byte{"api-cert.pem": []byte("garbage")})
	time.Sleep(20 * time.Millisecond)
	if resp, _ := e.req("GET", "/api/admin/status", "", a, nil); resp.StatusCode != 200 || e.api.last(t).PeerFingerprint != cred.Fingerprint {
		t.Fatalf("broken credential replaced the working one: %d", resp.StatusCode)
	}
}

// --------------------------------------------------------------- sign-in --

func TestSignInAndSessionLifecycle(t *testing.T) {
	e := newEnv(t)
	resp, b := e.req("GET", "/auth/session", "", nil, nil)
	if resp.StatusCode != 401 || code(b) != "signed_out" {
		t.Fatalf("anonymous session: %d %s", resp.StatusCode, b)
	}
	resp, b = e.req("POST", "/auth/signin", `{"secret":"wrong secret that is long enough to look real"}`, nil, nil)
	if resp.StatusCode != 401 || code(b) != "signin_failed" || len(resp.Cookies()) != 0 {
		t.Fatalf("wrong secret: %d %s", resp.StatusCode, b)
	}
	resp, b = e.req("POST", "/auth/signin", `{"secret":"`+testSecret+`"}`, nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("sign-in: %d %s", resp.StatusCode, b)
	}
	sc := resp.Header.Get("Set-Cookie")
	for _, attr := range []string{CookieName + "=", "Path=/", "Secure", "HttpOnly", "SameSite=Strict", "Max-Age=28800"} {
		if !strings.Contains(sc, attr) {
			t.Errorf("Set-Cookie %q lacks %s", sc, attr)
		}
	}
	if strings.Contains(strings.ToLower(sc), "domain=") {
		t.Errorf("Set-Cookie has a Domain: %q", sc)
	}
	var info sessionInfo
	must(t, json.Unmarshal(b, &info))
	if !info.Authenticated || len(info.CSRFToken) != 43 || info.IdleTimeout != 900 || info.AbsoluteTimeout != 28800 {
		t.Fatalf("info %+v", info)
	}
	if strings.Contains(e.logText(), testSecret) {
		t.Fatal("the secret appears in the log")
	}
	a := &auth{cookie: resp.Cookies()[0].Value, csrf: info.CSRFToken}
	if resp, b := e.req("GET", "/auth/session", "", a, nil); resp.StatusCode != 200 || !strings.Contains(string(b), info.CSRFToken) {
		t.Fatalf("session: %d %s", resp.StatusCode, b)
	}
	if resp, _ := e.req("GET", "/api/admin/status", "", a, nil); resp.StatusCode != 200 {
		t.Fatalf("proxied read: %d", resp.StatusCode)
	}
	// Sign-out ends every session.
	b2 := e.signIn()
	if resp, _ := e.req("POST", "/auth/signout", "", a, map[string]string{CSRFHeader: "-"}); resp.StatusCode != 403 {
		t.Fatal("sign-out without CSRF token accepted")
	}
	resp, _ = e.req("POST", "/auth/signout", "", a, nil)
	if resp.StatusCode != 204 || !strings.Contains(resp.Header.Get("Set-Cookie"), "Max-Age=0") {
		t.Fatalf("sign-out: %d %q", resp.StatusCode, resp.Header.Get("Set-Cookie"))
	}
	for _, x := range []*auth{a, b2} {
		if resp, _ := e.req("GET", "/api/admin/status", "", x, nil); resp.StatusCode != 401 {
			t.Fatalf("session survived sign-out: %d", resp.StatusCode)
		}
	}
}

func TestSignInReplacesExistingSession(t *testing.T) {
	e := newEnv(t)
	a := e.signIn()
	resp, _ := e.req("POST", "/auth/signin", `{"secret":"`+testSecret+`"}`, a, map[string]string{CSRFHeader: "-"})
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	if r, _ := e.req("GET", "/auth/session", "", a, nil); r.StatusCode != 401 {
		t.Fatal("old session id still valid after a new sign-in in the same browser")
	}
}

func TestSignInRateLimitAndLockout(t *testing.T) {
	e := newEnv(t)
	wrong := `{"secret":"definitely not the secret, but long enough"}`
	for i := 0; i < 4; i++ {
		if resp, _ := e.req("POST", "/auth/signin", wrong, nil, nil); resp.StatusCode != 401 || resp.Header.Get("Retry-After") != "" {
			t.Fatalf("failure %d: %d", i, resp.StatusCode)
		}
	}
	resp, _ := e.req("POST", "/auth/signin", wrong, nil, nil)
	if resp.StatusCode != 401 || resp.Header.Get("Retry-After") != "30" {
		t.Fatalf("fifth failure: %d retry %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	// Locked out: even the right secret is not evaluated.
	resp, b := e.req("POST", "/auth/signin", `{"secret":"`+testSecret+`"}`, nil, nil)
	if resp.StatusCode != 429 || code(b) != "signin_locked" || resp.Header.Get("Retry-After") == "" || len(resp.Cookies()) != 0 {
		t.Fatalf("locked: %d %s", resp.StatusCode, b)
	}
	e.clock.Add(31 * time.Second)
	if resp, _ := e.req("POST", "/auth/signin", wrong, nil, nil); resp.Header.Get("Retry-After") != "60" {
		t.Fatalf("backoff did not double: %q", resp.Header.Get("Retry-After"))
	}
	e.clock.Add(61 * time.Second)
	if resp, _ := e.req("POST", "/auth/signin", `{"secret":"`+testSecret+`"}`, nil, nil); resp.StatusCode != 200 {
		t.Fatalf("after lockout: %d", resp.StatusCode)
	}
	if !strings.Contains(e.logText(), `"msg":"signin_failed"`) || strings.Contains(e.logText(), "definitely not the secret") {
		t.Fatal("failure logging")
	}
}

func TestSignInRequestShape(t *testing.T) {
	e := newEnv(t)
	good := `{"secret":"` + testSecret + `"}`
	for name, tc := range map[string]struct {
		body string
		hdr  map[string]string
		want int
	}{
		"no origin":         {good, map[string]string{"Origin": "-"}, 403},
		"foreign origin":    {good, map[string]string{"Origin": "https://evil.example"}, 403},
		"cross-site":        {good, map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
		"navigation":        {good, map[string]string{"Sec-Fetch-Site": "none"}, 403},
		"form post":         {"secret=x", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, 415},
		"text/plain":        {good, map[string]string{"Content-Type": "text/plain"}, 415},
		"unknown field":     {`{"secret":"x","admin":true}`, nil, 400},
		"trailing data":     {good + `{}`, nil, 400},
		"oversized":         {`{"secret":"` + strings.Repeat("a", signInBodyLimit) + `"}`, nil, 413},
		"secret over max":   {`{"secret":"` + strings.Repeat("a", MaxSecretBytes+1) + `"}`, nil, 401},
		"not json":          {`secret`, nil, 400},
		"secret is number":  {`{"secret":1}`, nil, 400},
		"secret with space": {`{"secret":"` + testSecret + ` "}`, nil, 401},
	} {
		resp, b := e.req("POST", "/auth/signin", tc.body, nil, tc.hdr)
		if resp.StatusCode != tc.want || len(resp.Cookies()) != 0 {
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	if resp, _ := e.req("GET", "/auth/signin", "", nil, nil); resp.StatusCode != 405 {
		t.Error("GET sign-in")
	}
}

func TestSessionExpiryOverHTTP(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.Sessions = SessionConfig{Idle: time.Minute, Absolute: 5 * time.Minute} })
	a := e.signIn()
	// GET /auth/session does not keep a session alive.
	e.clock.Add(50 * time.Second)
	e.req("GET", "/auth/session", "", a, nil)
	e.clock.Add(11 * time.Second)
	if resp, b := e.req("GET", "/api/admin/status", "", a, nil); resp.StatusCode != 401 || code(b) != "signed_out" {
		t.Fatalf("idle expiry: %d %s", resp.StatusCode, b)
	}
	// API activity does, up to the absolute lifetime.
	a = e.signIn()
	for i := 0; i < 5; i++ {
		e.clock.Add(50 * time.Second)
		if resp, _ := e.req("GET", "/api/admin/status", "", a, nil); resp.StatusCode != 200 {
			t.Fatalf("active session expired at %d", i)
		}
	}
	e.clock.Add(50 * time.Second) // 300 s: the absolute lifetime
	if resp, _ := e.req("GET", "/api/admin/status", "", a, nil); resp.StatusCode != 401 {
		t.Fatal("absolute lifetime not enforced")
	}
}

func TestRestartInvalidatesSessions(t *testing.T) {
	e := newEnv(t)
	a := e.signIn()
	e2 := newEnv(t) // a fresh process with the same secret
	if resp, _ := e2.req("GET", "/api/admin/status", "", a, nil); resp.StatusCode != 401 {
		t.Fatal("session accepted by a restarted console")
	}
}

// ------------------------------------------------------------------ CSRF --

func TestCSRFAndOriginMatrixOverHTTP(t *testing.T) {
	e := newEnv(t)
	a := e.signIn()
	body := `{"display_name":"Alice"}`
	before := e.api.count()
	for name, hdr := range map[string]map[string]string{
		"no token":         {CSRFHeader: "-"},
		"wrong token":      {CSRFHeader: strings.Repeat("x", 43)},
		"token of another": {CSRFHeader: e.signIn().csrf},
		"no origin":        {"Origin": "-"},
		"foreign origin":   {"Origin": "https://evil.example"},
		"other port":       {"Origin": "https://localhost:1"},
		"null origin":      {"Origin": "null"},
		"cross-site":       {"Sec-Fetch-Site": "cross-site"},
		"same-site":        {"Sec-Fetch-Site": "same-site"},
	} {
		resp, b := e.req("POST", "/api/admin/accounts", body, a, hdr)
		if resp.StatusCode != 403 {
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	if e.api.count() != before {
		t.Fatal("a refused request reached the API")
	}
	if resp, _ := e.req("POST", "/api/admin/accounts", body, a, nil); resp.StatusCode != 200 {
		t.Fatalf("valid write: %d", resp.StatusCode)
	}
	// Reads: cross-site refused, same-origin fine without a token.
	if resp, _ := e.req("GET", "/api/admin/accounts", "", a, map[string]string{"Sec-Fetch-Site": "cross-site"}); resp.StatusCode != 403 {
		t.Error("cross-site read accepted")
	}
	if resp, _ := e.req("GET", "/api/admin/accounts", "", a, nil); resp.StatusCode != 200 {
		t.Error("same-origin read refused")
	}
	// Without a live session a write is 401 signed_out (the app returns to
	// sign-in), not a CSRF refusal, and nothing reaches the API.
	before = e.api.count()
	for name, a2 := range map[string]*auth{"no cookie": nil, "dead session": {cookie: strings.Repeat("A", 43), csrf: a.csrf}} {
		resp, b := e.req("DELETE", "/api/admin/devices/"+hexA, "", a2, nil)
		if resp.StatusCode != 401 || !strings.Contains(string(b), "signed_out") {
			t.Errorf("%s write: %d %s", name, resp.StatusCode, b)
		}
	}
	e.s.Sessions().EndAll()
	if resp, b := e.req("PATCH", "/api/admin/accounts/kim", `{"disabled":true}`, a, nil); resp.StatusCode != 401 || !strings.Contains(string(b), "signed_out") {
		t.Errorf("ended session write: %d %s", resp.StatusCode, b)
	}
	if e.api.count() != before {
		t.Error("a signed-out write reached the API")
	}
}

// ----------------------------------------------------------------- proxy --

func TestProxyForwardsOnlyAllowedHeaders(t *testing.T) {
	e := newEnv(t)
	a := e.signIn()
	e.api.setRespond(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Type", "application/json; charset=utf-8")
		h.Set("Set-Cookie", "api=1")
		h.Set("Location", "https://evil.example/")
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("X-Powered-By", "neptone")
		h.Set("Retry-After", "5")
		h.Set("Cache-Control", "public, max-age=99")
		w.WriteHeader(201)
		_, _ = io.WriteString(w, `{"account":{}}`)
	})
	resp, b := e.req("POST", "/api/admin/accounts", `{"display_name":"Alice"}`, a, map[string]string{
		"Cookie":                    CookieName + "=" + a.cookie + "; other=1",
		"Authorization":             "Bearer x",
		"X-Forwarded-For":           "10.0.0.1",
		"X-Forwarded-Host":          "evil.example",
		"Forwarded":                 "for=10.0.0.1",
		"X-HTTP-Method-Override":    "DELETE",
		"X-Request-ID":              "browser-chosen",
		"X-Neptone-Console-Session": "forged",
		"Idempotency-Key":           "0193a5b2-7c41-7d2e-9f10-3a4b5c6d7e8f",
		"Accept-Encoding":           "gzip",
		"Proxy-Authorization":       "Basic x",
	})
	if resp.StatusCode != 201 || string(b) != `{"account":{}}` {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	got := e.api.last(t)
	if got.Method != "POST" || got.Path != "/v1/admin/accounts" || string(got.Body) != `{"display_name":"Alice"}` {
		t.Fatalf("forwarded %+v", got)
	}
	allowed := map[string]bool{"Accept": true, "Content-Type": true, "Content-Length": true, SessionHeader: true, "User-Agent": true}
	for k := range got.Header {
		if !allowed[k] {
			t.Errorf("header %s forwarded: %v", k, got.Header[k])
		}
	}
	if got.Header.Get(SessionHeader) != a.tag || got.Header.Get("Content-Type") != "application/json" {
		t.Errorf("session tag %q", got.Header.Get(SessionHeader))
	}
	sum := sha256.Sum256([]byte(a.cookie))
	if a.tag != hex.EncodeToString(sum[:8]) {
		t.Errorf("tag is not the session hash prefix")
	}
	if got.PeerURI != "urn:neptone:console:test" {
		t.Errorf("upstream identity %q", got.PeerURI)
	}
	for _, h := range []string{"Set-Cookie", "Location", "Access-Control-Allow-Origin", "X-Powered-By"} {
		if resp.Header.Get(h) != "" {
			t.Errorf("relayed upstream header %s", h)
		}
	}
	if resp.Header.Get("X-Request-ID") != strings.Repeat("ab", 16) || resp.Header.Get("Retry-After") != "5" || resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Content-Type") != "application/json" {
		t.Errorf("relayed headers: %v", resp.Header)
	}
	// Idempotency-Key is forwarded only where the contract takes it.
	e.api.setRespond(nil)
	e.req("POST", "/api/admin/podcasts/sources", `{}`, a, map[string]string{"Idempotency-Key": "0193a5b2-7c41-7d2e-9f10-3a4b5c6d7e8f"})
	if e.api.last(t).Header.Get("Idempotency-Key") != "0193a5b2-7c41-7d2e-9f10-3a4b5c6d7e8f" {
		t.Error("Idempotency-Key not forwarded on podcast source creation")
	}
	if resp, _ := e.req("POST", "/api/admin/podcasts/sources", `{}`, a, map[string]string{"Idempotency-Key": "not-a-uuid"}); resp.StatusCode != 400 {
		t.Error("malformed Idempotency-Key forwarded")
	}
}

func TestProxyRefusesWhatIsNotAllowListed(t *testing.T) {
	e := newEnv(t)
	a := e.signIn()
	before := e.api.count()
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/api/books", 404},
		{"GET", "/api/admin/nothing", 404},
		{"POST", "/api/admin/devices", 405},
		{"GET", "/api/admin/accounts/alice/grants", 405},
		{"PUT", "/api/admin/status", 405},
		{"GET", "/api/admin/accounts/ALICE", 404},
		{"GET", "/api/admin/status/", 404},
		{"GET", "/api/v1/admin/status", 404},
		{"GET", "/api/admin/status?x=1", 400},
		{"GET", "/api/admin/audit?q=a&q=b", 400},
		{"GET", "/api/admin/audit?q=%0d%0aX-Injected:%201", 400},
		{"GET", "/api/admin/devices?account_id=a%2f..", 400},
	} {
		resp, b := e.req(tc.method, tc.path, "", a, nil)
		if resp.StatusCode != tc.want {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, resp.StatusCode, b)
		}
	}
	if e.api.count() != before {
		t.Fatalf("refused requests reached the API (%d)", e.api.count()-before)
	}
	if resp, _ := e.req("PUT", "/api/admin/status", "", a, nil); resp.Header.Get("Allow") != "GET" {
		t.Errorf("Allow %q", resp.Header.Get("Allow"))
	}
}

// rawExchange writes raw bytes on a TLS connection to the console and returns
// the status line.
func (e *env) rawExchange(t *testing.T, raw string) string {
	t.Helper()
	c, err := tls.Dial("tcp", e.addr, &tls.Config{RootCAs: e.pool, ServerName: "localhost", MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}, NextProtos: []string{"http/1.1"}})
	must(t, err)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(c, raw)
	line, _ := bufio.NewReader(c).ReadString('\n')
	return strings.TrimSpace(line)
}

func TestProxyRawRequestTricks(t *testing.T) {
	e := newEnv(t)
	a := e.signIn()
	host := strings.TrimPrefix(e.origin, "https://")
	ck := "Cookie: " + CookieName + "=" + a.cookie + "\r\n"
	unsafe := ck + "Origin: " + e.origin + "\r\n" + CSRFHeader + ": " + a.csrf + "\r\n"
	before := e.api.count()
	for name, tc := range map[string]struct {
		raw  string
		want string
	}{
		"dot segments":      {"GET /api/admin/../me HTTP/1.1\r\nHost: " + host + "\r\n" + ck + "\r\n", "404"},
		"encoded dots":      {"GET /api/admin/%2e%2e/me HTTP/1.1\r\nHost: " + host + "\r\n" + ck + "\r\n", "404"},
		"encoded slash":     {"GET /api/admin%2fstatus HTTP/1.1\r\nHost: " + host + "\r\n" + ck + "\r\n", "404"},
		"double slash":      {"GET /api//admin/status HTTP/1.1\r\nHost: " + host + "\r\n" + ck + "\r\n", "404"},
		"backslash":         {"GET /api/admin\\status HTTP/1.1\r\nHost: " + host + "\r\n" + ck + "\r\n", "404"},
		"absolute form":     {"GET https://evil.example/api/admin/status HTTP/1.1\r\nHost: " + host + "\r\n" + ck + "\r\n", "400"},
		"foreign host":      {"GET /api/admin/status HTTP/1.1\r\nHost: evil.example\r\n" + ck + "\r\n", "421"},
		"no host":           {"GET /api/admin/status HTTP/1.0\r\n" + ck + "\r\n", "421"},
		"trace":             {"TRACE /api/admin/status HTTP/1.1\r\nHost: " + host + "\r\n" + ck + "\r\n", "405"},
		"connect":           {"CONNECT api:8443 HTTP/1.1\r\nHost: api:8443\r\n\r\n", "400"},
		"get with body":     {"GET /api/admin/status HTTP/1.1\r\nHost: " + host + "\r\n" + ck + "Content-Length: 2\r\n\r\n{}", "400"},
		"chunked on get":    {"GET /api/admin/status HTTP/1.1\r\nHost: " + host + "\r\n" + ck + "Transfer-Encoding: chunked\r\n\r\n0\r\n\r\n", "400"},
		"cl and te":         {"POST /api/admin/accounts HTTP/1.1\r\nHost: " + host + "\r\n" + unsafe + "Content-Type: application/json\r\nContent-Length: 4\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\nGET /api/admin/status HTTP/1.1\r\nHost: " + host + "\r\n\r\n", "400"},
		"duplicate cl":      {"POST /api/admin/accounts HTTP/1.1\r\nHost: " + host + "\r\n" + unsafe + "Content-Type: application/json\r\nContent-Length: 2\r\nContent-Length: 30\r\n\r\n{}", "400"},
		"space in header":   {"GET /api/admin/status HTTP/1.1\r\nHost: " + host + "\r\n" + ck + "Bad Header: x\r\n\r\n", "400"},
		"oversized body":    {"POST /api/admin/accounts HTTP/1.1\r\nHost: " + host + "\r\n" + unsafe + "Content-Type: application/json\r\nContent-Length: 20000\r\n\r\n{}", "413"},
		"method lowercase":  {"get /api/admin/status HTTP/1.1\r\nHost: " + host + "\r\n" + ck + "\r\n", "405"},
		"oversized headers": {"GET /api/admin/status HTTP/1.1\r\nHost: " + host + "\r\n" + ck + "X-Big: " + strings.Repeat("a", 40000) + "\r\n\r\n", "431"},
	} {
		got := e.rawExchange(t, tc.raw)
		if !strings.Contains(got, " "+tc.want+" ") {
			t.Errorf("%s: %q, want %s", name, got, tc.want)
		}
	}
	if n := e.api.count() - before; n != 0 {
		t.Fatalf("%d raw tricks reached the API", n)
	}
	// net/http unfolds obs-fold headers; whatever it makes of them, the
	// console forwards none of the browser's headers.
	if got := e.rawExchange(t, "GET /api/admin/status HTTP/1.1\r\nHost: "+host+"\r\n"+ck+"X-A: b\r\n Authorization: x\r\n\r\n"); !strings.Contains(got, " 200 ") {
		t.Fatalf("obs-fold: %q", got)
	}
	if h := e.api.last(t).Header; h.Get("X-A") != "" || h.Get("Authorization") != "" {
		t.Fatalf("folded header forwarded: %v", h)
	}
}

func TestProxyBodyAndResponseLimits(t *testing.T) {
	e := newEnv(t)
	a := e.signIn()
	big := `{"display_name":"` + strings.Repeat("a", MaxRequestBody) + `"}`
	if resp, b := e.req("POST", "/api/admin/accounts", big, a, nil); resp.StatusCode != 413 {
		t.Errorf("oversized body: %d %s", resp.StatusCode, b)
	}
	if resp, _ := e.req("POST", "/api/admin/accounts", `{"a":1}`, a, map[string]string{"Content-Type": "text/plain"}); resp.StatusCode != 415 {
		t.Error("non-JSON body forwarded")
	}
	if resp, _ := e.req("POST", "/api/admin/accounts", "", a, nil); resp.StatusCode != 415 && resp.StatusCode != 400 {
		t.Error("empty body forwarded")
	}
	edge := `{"display_name":"` + strings.Repeat("a", MaxRequestBody-20) + `"}`
	if resp, _ := e.req("POST", "/api/admin/accounts", edge, a, nil); resp.StatusCode != 200 || len(e.api.last(t).Body) != len(edge) {
		t.Errorf("body at the limit: %d", resp.StatusCode)
	}
	for name, fn := range map[string]func(http.ResponseWriter, *http.Request){
		"too large": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(bytes.Repeat([]byte(" "), MaxResponseBody+10))
		},
		"html": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<script>alert(1)</script>")
		},
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://evil.example/", http.StatusFound)
		},
	} {
		e.api.setRespond(fn)
		resp, b := e.req("GET", "/api/admin/status", "", a, nil)
		if resp.StatusCode != 502 || strings.Contains(string(b), "script") {
			t.Errorf("%s: %d %.80s", name, resp.StatusCode, b)
		}
	}
	e.api.setRespond(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	if resp, b := e.req("DELETE", "/api/admin/enrollments/"+hexA, "", a, nil); resp.StatusCode != 204 || len(b) != 0 {
		t.Errorf("204 relay: %d %q", resp.StatusCode, b)
	}
	e.api.setRespond(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(404)
		_, _ = io.WriteString(w, `{"code":"not_found","request_id":"x"}`)
	})
	if resp, b := e.req("GET", "/api/admin/transcodes", "", a, nil); resp.StatusCode != 404 || code(b) != "not_found" {
		t.Errorf("planned route 404 relay: %d %s", resp.StatusCode, b)
	}
}

func TestProxyQueryIsCanonicalized(t *testing.T) {
	e := newEnv(t)
	a := e.signIn()
	e.req("GET", "/api/admin/audit?limit=5&q=Revoke%20device&cursor=AbC_-", "", a, nil)
	got := e.api.last(t)
	if got.Path != "/v1/admin/audit" || got.Query != "cursor=AbC_-&limit=5&q=Revoke+device" {
		t.Fatalf("forwarded %s?%s", got.Path, got.Query)
	}
}

// --------------------------------------------------------------- headers --

func TestSecurityHeadersOnEveryResponse(t *testing.T) {
	e := newEnv(t)
	a := e.signIn()
	for _, tc := range []struct{ method, path string }{
		{"GET", "/"}, {"GET", "/devices"}, {"GET", "/accounts/alice"}, {"GET", "/nope"}, {"GET", "/assets/missing.js"},
		{"GET", "/healthz"}, {"GET", "/auth/session"}, {"GET", "/api/admin/status"}, {"GET", "/api/books"}, {"POST", "/"},
	} {
		for _, au := range []*auth{nil, a} {
			resp, _ := e.req(tc.method, tc.path, "", au, nil)
			h := resp.Header
			if h.Get("Content-Security-Policy") != CSP || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" ||
				h.Get("Cross-Origin-Opener-Policy") != "same-origin" || h.Get("X-Frame-Options") != "DENY" || !strings.HasPrefix(h.Get("Strict-Transport-Security"), "max-age=") {
				t.Errorf("%s %s (auth %v): headers %v", tc.method, tc.path, au != nil, h)
			}
			if !strings.HasPrefix(tc.path, "/assets/") && h.Get("Cache-Control") != "no-store" {
				t.Errorf("%s %s: Cache-Control %q", tc.method, tc.path, h.Get("Cache-Control"))
			}
		}
	}
	for _, d := range []string{"default-src 'none'", "script-src 'self'", "style-src 'self'", "frame-ancestors 'none'", "object-src 'none'", "base-uri 'none'"} {
		if !strings.Contains(CSP, d) {
			t.Errorf("CSP lacks %s", d)
		}
	}
	if strings.Contains(CSP, "unsafe") || strings.Contains(CSP, "http:") || strings.Contains(CSP, "https:") || strings.Contains(CSP, "data:") || strings.Contains(CSP, "*") {
		t.Error("CSP allows inline code or remote/data origins")
	}
}

func TestStaticRouting(t *testing.T) {
	e := newEnv(t)
	for _, p := range []string{"/", "/signin", "/libraries", "/accounts", "/accounts/alice", "/devices", "/permissions", "/podcasts", "/downloads", "/audit"} {
		resp, b := e.req("GET", p, "", nil, nil)
		if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") || !bytes.Contains(b, []byte("<html")) {
			t.Errorf("%s: %d %s", p, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
	}
	for _, p := range []string{"/accounts/ALICE", "/accounts/a/b", "/index.html", "/.env", "/assets/", "/assets/../go.mod", "/api", "/favicon.ico?x=1"} {
		if resp, _ := e.req("GET", p, "", nil, nil); resp.StatusCode != 404 {
			t.Errorf("%s: %d", p, resp.StatusCode)
		}
	}
	if resp, _ := e.req("GET", "/healthz", "", nil, nil); resp.StatusCode != 204 {
		t.Error("healthz")
	}
	if resp, _ := e.req("DELETE", "/devices", "", nil, nil); resp.StatusCode != 405 {
		t.Error("DELETE on a screen")
	}
}

func TestStaticAssetsFromBuild(t *testing.T) {
	fs := mapFS{
		"assets/placeholder.html":      "placeholder",
		"assets/dist/index.html":       "<html>built</html>",
		"assets/dist/assets/app-1.js":  "console.log(1)",
		"assets/dist/assets/app-1.css": "body{}",
		"assets/dist/assets/_chunk.js": "x",
		"assets/dist/favicon.svg":      "<svg/>",
		"assets/dist/assets/notes.exe": "MZ",
	}
	a, err := loadAssets(fs)
	must(t, err)
	if !a.Built || string(a.index) != "<html>built</html>" {
		t.Fatal("build not used")
	}
	for p, ct := range map[string]string{"/assets/app-1.js": "text/javascript; charset=utf-8", "/assets/app-1.css": "text/css; charset=utf-8", "/assets/_chunk.js": "text/javascript; charset=utf-8", "/favicon.svg": "image/svg+xml"} {
		w := newRecorder()
		if !a.serve(w, newGet(p), p) || w.Header().Get("Content-Type") != ct {
			t.Errorf("%s: %q", p, w.Header().Get("Content-Type"))
		}
	}
	if a.serve(newRecorder(), newGet("/assets/notes.exe"), "/assets/notes.exe") {
		t.Error("unknown file type served")
	}
	pa, _ := loadAssets(mapFS{"assets/placeholder.html": "placeholder"})
	if pa.Built || string(pa.index) != "placeholder" {
		t.Error("placeholder")
	}
}

func TestQREndpoint(t *testing.T) {
	e := newEnv(t)
	a := e.signIn()
	body := `{"text":"` + samplePayload + `"}`
	if resp, _ := e.req("POST", "/console/qr", body, nil, nil); resp.StatusCode != 403 && resp.StatusCode != 401 {
		t.Fatalf("anonymous QR: %d", resp.StatusCode)
	}
	if resp, _ := e.req("POST", "/console/qr", body, a, map[string]string{CSRFHeader: "-"}); resp.StatusCode != 403 {
		t.Fatal("QR without CSRF token")
	}
	resp, b := e.req("POST", "/console/qr", body, a, nil)
	var out struct {
		Version, Size int
		Path          string
	}
	must(t, json.Unmarshal(b, &out))
	if resp.StatusCode != 200 || out.Version < 9 || out.Size != 17+4*out.Version+8 || !strings.HasPrefix(out.Path, "M4 4h7") {
		t.Fatalf("%d %+v", resp.StatusCode, out)
	}
	for _, bad := range []string{`{"text":"https://evil.example"}`, `{"text":"neptone://enroll?a b"}`, `{"text":"neptone://enroll?` + strings.Repeat("a", 1100) + `"}`, `{"text":1}`} {
		if resp, _ := e.req("POST", "/console/qr", bad, a, nil); resp.StatusCode != 400 && resp.StatusCode != 413 {
			t.Errorf("%.40s: %d", bad, resp.StatusCode)
		}
	}
}

func TestHTTP2Works(t *testing.T) {
	e := newEnv(t)
	resp, _ := e.req("GET", "/healthz", "", nil, nil)
	if resp.ProtoMajor != 2 {
		t.Fatalf("proto %s", resp.Proto)
	}
	_ = strconv.Itoa
}
