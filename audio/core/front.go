package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/introspect"
)

// tokenLife bounds a token-authenticated stream, as a device
// certificate's expiry bounds one on the certificate listener: the
// access token itself lives 15 minutes and is checked on every request.
const tokenLife = 24 * time.Hour

// front is the listener API behind the front door.
type front struct {
	tokens  *introspect.Client
	proxies []netip.Prefix
}

func openFront(c *FrontConfig) (*front, error) {
	if c == nil {
		return nil, nil
	}
	secret, e := os.ReadFile(c.SecretFile)
	if e != nil {
		return nil, fmt.Errorf("front.secret_file: %w", e)
	}
	tokens, e := introspect.NewClient(c.IntrospectURL, []byte(strings.TrimSpace(string(secret))), nil)
	if e != nil {
		return nil, fmt.Errorf("front: %w", e)
	}
	f := &front{tokens: tokens}
	for _, s := range c.TrustedProxies {
		p, e := parseProxy(s)
		if e != nil {
			return nil, fmt.Errorf("front.trusted_proxies: %w", e)
		}
		f.proxies = append(f.proxies, p)
	}
	return f, nil
}

// FrontHandler serves the listener API behind the front door: the same
// routes as Handler, every request authenticated by an access token from
// the account directory, never by a certificate. Nil when no front is
// configured.
func (a *App) FrontHandler() http.Handler {
	if a.front == nil {
		return nil
	}
	h := a.handlerFor(false, true)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = a.front.clientAddr(r)
		h.ServeHTTP(w, r)
	})
}

// clientAddr is the client's address: the peer's, or the last address
// the front door appended to X-Forwarded-For when the peer is the front
// door. A header from any other peer is ignored.
func (f *front) clientAddr(r *http.Request) string {
	peer, _, e := net.SplitHostPort(r.RemoteAddr)
	if e != nil {
		return r.RemoteAddr
	}
	pa, e := netip.ParseAddr(peer)
	if e != nil || !f.trusted(pa.Unmap()) {
		return r.RemoteAddr
	}
	xff := r.Header.Values("X-Forwarded-For")
	if len(xff) == 0 {
		return r.RemoteAddr
	}
	parts := strings.Split(xff[len(xff)-1], ",")
	ca, e := netip.ParseAddr(strings.TrimSpace(parts[len(parts)-1]))
	if e != nil {
		return r.RemoteAddr
	}
	return netip.AddrPortFrom(ca.Unmap(), 0).String()
}

func (f *front) trusted(a netip.Addr) bool {
	for _, p := range f.proxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// authenticateToken is authenticate for the front listener. The account
// directory owns accounts and sessions; this service keeps a listener
// account and a device row under the directory's ids, made on first use,
// so its grants, downloads, plays and revocations work as for an enrolled
// device. Operators use the console, never this listener.
func (a *App) authenticateToken(r *http.Request, access Access, rates *rateLimiter) (Principal, error) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		a.Metrics.Denied.Add(1)
		return Principal{}, Problem{401, "token_required"}
	}
	ans, e := a.front.tokens.Check(r.Context(), tok)
	switch {
	case errors.Is(e, introspect.ErrExpired):
		return Principal{}, Problem{401, "token_expired"}
	case errors.Is(e, introspect.ErrUnauthenticated):
		a.Metrics.Denied.Add(1)
		return Principal{}, Problem{401, "invalid_token"}
	case e != nil:
		a.Log.Warn("token_check_unavailable", "reason", e.Error())
		return Principal{}, Problem{503, "auth_unavailable"}
	}
	now := time.Now()
	p, e := a.tokenPrincipal(r.Context(), ans.UserID, ans.DeviceID, now)
	if e != nil {
		if _, ok := e.(Problem); ok {
			a.Metrics.Denied.Add(1)
		}
		return Principal{}, e
	}
	if access == AdminOnly {
		a.Metrics.Denied.Add(1)
		return Principal{}, Problem{403, "operator_required"}
	}
	if !rates.allow(p.DeviceID, now) {
		return Principal{}, Problem{429, "request_limit"}
	}
	a.touch(r.Context(), p, now)
	return p, nil
}

// TokenDeviceURI names a device signed in at the account directory.
func TokenDeviceURI(deviceID string) string { return "urn:mediavault:device:" + deviceID }

func (a *App) tokenPrincipal(ctx context.Context, userID, deviceID string, now time.Time) (Principal, error) {
	read := func() (Principal, bool, error) {
		var p Principal
		var active, disabled bool
		e := a.rd.QueryRowContext(ctx, `SELECT d.account_id,a.role,d.active<>0,coalesce(ap.disabled,0)<>0 FROM devices d JOIN accounts a ON a.id=d.account_id
 LEFT JOIN account_profiles ap ON ap.account_id=a.id WHERE d.id=? AND d.uri=?`, deviceID, TokenDeviceURI(deviceID)).Scan(&p.AccountID, &p.Role, &active, &disabled)
		if errors.Is(e, sql.ErrNoRows) {
			return p, false, nil
		}
		if e != nil {
			return p, false, e
		}
		switch {
		case p.AccountID != userID || p.Role != "listener" || !active:
			return p, true, Problem{403, "device_denied"}
		case disabled:
			return p, true, Problem{403, "account_disabled"}
		}
		p.DeviceID = deviceID
		p.Expiry = now.Add(tokenLife)
		return p, true, nil
	}
	p, found, e := read()
	if found || e != nil {
		return p, e
	}
	if e = a.Write(ctx, func(tx *sql.Tx) error {
		var role string
		switch e := tx.QueryRowContext(ctx, `SELECT role FROM accounts WHERE id=?`, userID).Scan(&role); {
		case errors.Is(e, sql.ErrNoRows):
		case e != nil:
			return e
		case role != "listener":
			return Problem{403, "device_denied"}
		}
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO accounts(id,role) VALUES(?,'listener') ON CONFLICT DO NOTHING`, []any{userID}},
			{`INSERT INTO account_profiles(account_id,created) VALUES(?,?) ON CONFLICT DO NOTHING`, []any{userID, now.Unix()}},
			{`INSERT INTO devices(id,uri,fingerprint,account_id) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, []any{deviceID, TokenDeviceURI(deviceID), "token:" + deviceID, userID}},
			{`INSERT INTO device_state(device_id,created) VALUES(?,?) ON CONFLICT DO NOTHING`, []any{deviceID, now.Unix()}},
		} {
			if _, e := tx.ExecContext(ctx, q.sql, q.args...); e != nil {
				return e
			}
		}
		return Audit(ctx, tx, NewID(), userID, "token-device-added", deviceID)
	}); e != nil {
		return Principal{}, e
	}
	p, found, e = read()
	if e == nil && !found {
		e = Problem{403, "device_denied"}
	}
	return p, e
}
