package console

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

// UpstreamConfig locates the API and the console's operator-root credential.
type UpstreamConfig struct {
	Address     string // host:port the console dials (never taken from a request)
	ServerName  string // the API's TLS server name
	CertFile    string // console client chain, URI SAN urn:neptone:console:<label>
	KeyFile     string // its ML-DSA-65 key
	OperatorCA  string // operator root (validates the console's own chain)
	ServerCA    string // the API's server root
	ReloadEvery time.Duration
}

// Upstream is the console→API client. It uses the strict profile only
// (transport.LoadConsoleClient: TLS 1.3, X25519MLKEM768, ML-DSA-65 both ways)
// and reloads the credential when its files change.
type Upstream struct {
	cfg     UpstreamConfig
	mu      sync.Mutex
	client  *http.Client
	tr      *http.Transport
	stamp   string
	checked time.Time
	leaf    *x509.Certificate
}

// NewUpstream loads the credential once; a credential that fails the strict
// checks is a startup error.
func NewUpstream(c UpstreamConfig) (*Upstream, error) {
	if c.Address == "" || c.ServerName == "" {
		return nil, errors.New("upstream address and server name are required")
	}
	if _, _, e := net.SplitHostPort(c.Address); e != nil {
		return nil, fmt.Errorf("upstream address: %w", e)
	}
	if c.ReloadEvery <= 0 {
		c.ReloadEvery = 30 * time.Second
	}
	u := &Upstream{cfg: c}
	if e := u.reload(true); e != nil {
		return nil, e
	}
	return u, nil
}

func (u *Upstream) fileStamp() string {
	s := ""
	for _, p := range []string{u.cfg.CertFile, u.cfg.KeyFile, u.cfg.OperatorCA, u.cfg.ServerCA} {
		if fi, e := os.Stat(p); e == nil {
			s += fmt.Sprintf("%d.%d;", fi.ModTime().UnixNano(), fi.Size())
		} else {
			s += "missing;"
		}
	}
	return s
}

// reload rebuilds the transport if the files changed (or force). A changed
// but invalid credential keeps the previous one in force.
func (u *Upstream) reload(force bool) error {
	stamp := u.fileStamp()
	if !force && stamp == u.stamp {
		return nil
	}
	cfg, e := transport.LoadConsoleClient(u.cfg.CertFile, u.cfg.KeyFile, u.cfg.OperatorCA, u.cfg.ServerCA, u.cfg.ServerName)
	if e != nil {
		return fmt.Errorf("console API credential: %w", e)
	}
	addr := u.cfg.Address
	d := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		// The dial target is fixed: whatever URL a request names, the
		// connection goes to the configured API address.
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", addr)
		},
		TLSClientConfig:        cfg,
		ForceAttemptHTTP2:      false,
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  30 * time.Second,
		MaxIdleConns:           8,
		MaxIdleConnsPerHost:    8,
		IdleConnTimeout:        60 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		DisableCompression:     true,
		Proxy:                  nil, // never an HTTP(S)_PROXY from the environment
	}
	old := u.tr
	u.tr, u.stamp = tr, stamp
	if len(cfg.Certificates) > 0 {
		u.leaf = cfg.Certificates[0].Leaf
	}
	u.client = &http.Client{Transport: tr, Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if old != nil {
		old.CloseIdleConnections()
	}
	return nil
}

// Client returns the current client, reloading the credential at most every
// ReloadEvery.
func (u *Upstream) Client() *http.Client {
	u.mu.Lock()
	defer u.mu.Unlock()
	if time.Since(u.checked) >= u.cfg.ReloadEvery {
		u.checked = time.Now()
		_ = u.reload(false)
	}
	return u.client
}

// Leaf is the console's current API client certificate.
func (u *Upstream) Leaf() *x509.Certificate {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.leaf
}

// BaseURL is the fixed upstream origin.
func (u *Upstream) BaseURL() string { return "https://" + u.cfg.ServerName }

// Check performs one authenticated request (GET /v1/me) so the probe and
// startup can tell whether the API accepts the console's identity.
func (u *Upstream) Check(ctx context.Context) error {
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, u.BaseURL()+"/v1/me", nil)
	if e != nil {
		return e
	}
	resp, e := u.Client().Do(req)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("API answered %d to GET /v1/me", resp.StatusCode)
	}
	if resp.TLS == nil || resp.TLS.CurveID != tls.X25519MLKEM768 || resp.TLS.Version != tls.VersionTLS13 {
		return errors.New("upstream TLS policy mismatch")
	}
	return nil
}
