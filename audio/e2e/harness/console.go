//go:build neptone_system

package harness

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Console is a browser-like client of the admin console: TLS 1.3 with
// X25519MLKEM768 only, trusting only the console CA, a cookie jar, the
// configured Origin and (after sign-in) the CSRF token on unsafe requests.
type Console struct {
	*Client
	Origin string
	CSRF   string
}

// ConsoleSecret is the console's bootstrap sign-in secret.
func (h *H) ConsoleSecret() string {
	b, e := os.ReadFile(filepath.Join(h.Env.Out, "console", "bootstrap-secret"))
	if e != nil {
		h.T.Fatalf("console secret: %v", e)
	}
	return strings.TrimRight(string(b), "\r\n")
}

// ConsoleCA is the pool of the console's private browser CA.
func (h *H) ConsoleCA() *x509.CertPool {
	b, e := os.ReadFile(filepath.Join(h.Env.Out, "console", "ca.pem"))
	if e != nil {
		h.T.Fatalf("console CA: %v", e)
	}
	p := x509.NewCertPool()
	if !p.AppendCertsFromPEM(b) {
		h.T.Fatal("console CA: no certificate")
	}
	return p
}

// ConsoleTLS is the browser-side TLS config used by the console client.
func (h *H) ConsoleTLS() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
		RootCAs: h.ConsoleCA(), ServerName: h.Env.ServerName, NextProtos: []string{"http/1.1"}}
}

// ConsoleHost is the Host (and origin authority) the console expects.
func (h *H) ConsoleHost() string { return fmt.Sprintf("%s:%d", h.Env.ServerName, h.Env.ConsolePort) }

// NewConsole returns a signed-out console client.
func (h *H) NewConsole(name string) *Console {
	c := newClient(h, name, h.ConsoleAddr(), h.ConsoleHost(), h.ConsoleTLS())
	c.jar, _ = cookiejar.New(nil)
	c.relayed = true
	c.header = http.Header{}
	h.devs = append(h.devs, &Device{Client: c})
	return &Console{Client: c, Origin: "https://" + h.ConsoleHost()}
}

// Raw sends a console request without contract checks (auth routes, static
// files, refusals). Origin is added unless the caller sets one.
func (c *Console) Raw(t testing.TB, method, path string, opts ...Opt) *Resp {
	t.Helper()
	base := []Opt{NoContract(), Header("Origin", c.Origin)}
	if c.CSRF != "" {
		base = append(base, Header("X-CSRF-Token", c.CSRF))
	}
	return c.Do(t, method, path, append(base, opts...)...)
}

// SignIn signs in with secret and stores the CSRF token.
func (c *Console) SignIn(t testing.TB, secret string) *Resp {
	t.Helper()
	r := c.Raw(t, "POST", "/auth/signin", JSON(map[string]string{"secret": secret}), Quiet())
	c.h.transcript(c.Name, "POST", "/auth/signin", r.Status, r.Header.Get("X-Request-ID"), r.Duration, r.Code())
	if r.Status == 200 {
		c.CSRF = r.M().S("csrf_token")
	}
	return r
}

// API sends a relayed /api/* request (validated against the contract as the
// corresponding /v1/* operation) with Origin and CSRF headers.
func (c *Console) API(t testing.TB, method, path string, opts ...Opt) *Resp {
	t.Helper()
	base := []Opt{Header("Origin", c.Origin)}
	if c.CSRF != "" && method != "GET" && method != "HEAD" {
		base = append(base, Header("X-CSRF-Token", c.CSRF))
	}
	return c.Do(t, method, "/api"+path, append(base, opts...)...)
}
