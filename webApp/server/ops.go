package console

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// ------------------------------------------------------------ log limiter --

// logLimiter bounds per-connection and per-attempt warnings (refused
// handshakes, failed sign-ins) so a scanner cannot flood the log: each event
// name logs at most logBurst lines per minute, then one log_suppressed line
// with the count when the minute is over.
type logLimiter struct {
	mu     sync.Mutex
	log    *slog.Logger
	now    func() time.Time
	events map[string]*logWindow
}

type logWindow struct {
	start      time.Time
	n, dropped int
}

const logBurst = 20

func newLogLimiter(l *slog.Logger, now func() time.Time) *logLimiter {
	return &logLimiter{log: l, now: now, events: map[string]*logWindow{}}
}

func (l *logLimiter) warn(msg string, attrs ...any) {
	now := l.now()
	l.mu.Lock()
	w := l.events[msg]
	if w == nil {
		w = &logWindow{start: now}
		l.events[msg] = w
	}
	if now.Sub(w.start) >= time.Minute {
		if w.dropped > 0 {
			l.log.Warn("log_suppressed", "event", msg, "count", w.dropped, "window_s", int(now.Sub(w.start).Seconds()))
		}
		w.start, w.n, w.dropped = now, 0, 0
	}
	w.n++
	ok := w.n <= logBurst
	if !ok {
		w.dropped++
	}
	l.mu.Unlock()
	if ok {
		l.log.Warn(msg, attrs...)
	}
}

// warn logs a rate-limited warning.
func (s *Server) warn(msg string, attrs ...any) { s.warns.warn(msg, attrs...) }

// ------------------------------------------------------- connection limit --

// limitListener caps concurrent connections. Accept blocks while the cap is
// reached, so the kernel backlog absorbs bursts; a slot frees on Close.
type limitListener struct {
	net.Listener
	sem chan struct{}
}

// LimitListener wraps ln with the configured connection cap.
func (s *Server) LimitListener(ln net.Listener) net.Listener {
	return &limitListener{Listener: ln, sem: make(chan struct{}, s.cfg.MaxConns)}
}

func (l *limitListener) Accept() (net.Conn, error) {
	l.sem <- struct{}{}
	c, e := l.Listener.Accept()
	if e != nil {
		<-l.sem
		return nil, e
	}
	return &limitConn{Conn: c, release: sync.OnceFunc(func() { <-l.sem })}, nil
}

type limitConn struct {
	net.Conn
	release func()
}

func (c *limitConn) Close() error {
	e := c.Conn.Close()
	c.release()
	return e
}

// ---------------------------------------------------------- self identity --

// selfIdentity is the console's own account and device at the API, from GET
// /v1/me. The relay refuses changes that target either (self-lockout), on top
// of the API's own guard.
type selfIdentity struct {
	mu      sync.Mutex
	account string
	device  string
	at      time.Time
}

const selfIdentityTTL = time.Minute

// identity returns the cached identity, refreshing it after selfIdentityTTL.
func (s *Server) identity(ctx context.Context) (account, device string, e error) {
	s.self.mu.Lock()
	defer s.self.mu.Unlock()
	if s.self.account != "" && time.Since(s.self.at) < selfIdentityTTL {
		return s.self.account, s.self.device, nil
	}
	a, d, e := s.up.Identity(ctx)
	if e != nil {
		return "", "", e
	}
	s.self.account, s.self.device, s.self.at = a, d, time.Now()
	return a, d, nil
}

// Identity calls GET /v1/me and returns the console's account and device id.
func (u *Upstream) Identity(ctx context.Context) (account, device string, e error) {
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, u.BaseURL()+"/v1/me", nil)
	if e != nil {
		return "", "", e
	}
	req.Header.Set("Accept", "application/json")
	resp, e := u.Client().Do(req)
	if e != nil {
		return "", "", e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", "", fmt.Errorf("API answered %d to GET /v1/me", resp.StatusCode)
	}
	var me struct {
		Account struct {
			ID string `json:"id"`
		} `json:"account"`
		Device struct {
			ID string `json:"id"`
		} `json:"device"`
	}
	if e = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&me); e != nil {
		return "", "", fmt.Errorf("GET /v1/me: %w", e)
	}
	if !reLabel.MatchString(me.Account.ID) || !reHex32.MatchString(me.Device.ID) {
		return "", "", errors.New("GET /v1/me: no account or device id")
	}
	return me.Account.ID, me.Device.ID, nil
}

// selfTarget classifies an allow-listed mutation that can target the
// console itself: kind is "account" (PATCH, grants) or "device" (revoke) and
// id the targeted id; kind is "" for every other operation. segs are the
// browser path's segments after /api.
func selfTarget(method string, segs []string) (kind, id string) {
	switch {
	case method == http.MethodPatch && len(segs) == 3 && segs[0] == "admin" && segs[1] == "accounts":
		return "account", segs[2]
	case method == http.MethodPut && len(segs) == 4 && segs[0] == "admin" && segs[1] == "accounts" && segs[3] == "grants":
		return "account", segs[2]
	case method == http.MethodDelete && len(segs) == 3 && segs[0] == "admin" && segs[1] == "devices":
		return "device", segs[2]
	}
	return "", ""
}

// ----------------------------------------------------- credential expiry --

// renewalFraction: a credential is "renewal due" with this share of its
// lifetime left.
const renewalFraction = 0.2

// CredentialStatus describes one of the console's certificates: public
// details only, never key material.
type CredentialStatus struct {
	NotAfter           string   `json:"not_after"`
	NotBefore          string   `json:"not_before"`
	RenewalDue         bool     `json:"renewal_due"`
	Expired            bool     `json:"expired"`
	Subject            string   `json:"subject"`
	Issuer             string   `json:"issuer"`
	Names              []string `json:"names"`
	KeyAlgorithm       string   `json:"key_algorithm"`
	SignatureAlgorithm string   `json:"signature_algorithm"`
}

func keyAlgorithm(c *x509.Certificate) string {
	if k, ok := c.PublicKey.(*ecdsa.PublicKey); ok {
		return "ECDSA " + k.Curve.Params().Name
	}
	if transport.IsMLDSA65(c) {
		return "ML-DSA-65"
	}
	return c.PublicKeyAlgorithm.String()
}

func credentialStatus(c *x509.Certificate, now time.Time) *CredentialStatus {
	if c == nil {
		return nil
	}
	life := c.NotAfter.Sub(c.NotBefore)
	left := c.NotAfter.Sub(now)
	names := append([]string{}, c.DNSNames...)
	for _, u := range c.URIs {
		names = append(names, u.String())
	}
	return &CredentialStatus{NotAfter: c.NotAfter.UTC().Format(time.RFC3339), NotBefore: c.NotBefore.UTC().Format(time.RFC3339),
		RenewalDue: left < time.Duration(float64(life)*renewalFraction), Expired: left <= 0,
		Subject: c.Subject.String(), Issuer: c.Issuer.String(), Names: names, KeyAlgorithm: keyAlgorithm(c), SignatureAlgorithm: c.SignatureAlgorithm.String()}
}

// expiryState remembers when each credential's warning was last logged.
type expiryState struct {
	mu     sync.Mutex
	warned map[string]time.Time
}

const expiryWarnEvery = 6 * time.Hour

// Credentials reports the browser and API certificates' expiry, logging a
// warning (at most every expiryWarnEvery per credential) when either is
// within renewalFraction of its lifetime or past it.
func (s *Server) Credentials() map[string]*CredentialStatus {
	now := s.now()
	out := map[string]*CredentialStatus{"browser_certificate": credentialStatus(s.browserLeaf(), now)}
	if s.up != nil {
		out["api_certificate"] = credentialStatus(s.up.Leaf(), now)
	}
	s.expiry.mu.Lock()
	defer s.expiry.mu.Unlock()
	if s.expiry.warned == nil {
		s.expiry.warned = map[string]time.Time{}
	}
	for k, v := range out {
		if v == nil || !v.RenewalDue {
			continue
		}
		if at, ok := s.expiry.warned[k]; ok && now.Sub(at) < expiryWarnEvery {
			continue
		}
		s.expiry.warned[k] = now
		hint := "run make console-renew (docs/console.md)"
		if v.Expired {
			s.log.Error("credential_expired", "credential", k, "not_after", v.NotAfter, "hint", hint)
		} else {
			s.log.Warn("credential_renewal_due", "credential", k, "not_after", v.NotAfter, "hint", hint)
		}
	}
	return out
}

func (s *Server) browserLeaf() *x509.Certificate {
	s.tlsMu.Lock()
	defer s.tlsMu.Unlock()
	return s.tlsLeaf
}

// watchCredentials checks expiry hourly until ctx ends.
func (s *Server) watchCredentials(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		s.Credentials()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
