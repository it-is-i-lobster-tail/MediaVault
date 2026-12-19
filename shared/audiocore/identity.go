package audiocore

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
)

// streamLife bounds one stream: the access token lives 15 minutes and is
// checked on every request, and a stream also ends when its session does.
const streamLife = 24 * time.Hour

// Principal is the signed-in caller: a user and the device their session
// belongs to, as the server's account directory (core/auth) resolved the
// request's access token.
type Principal struct {
	Scope     access.Set
	Download  bool
	DeviceID  string
	AccountID string    // the user's id
	Admin     bool      // may call admin routes
	Expiry    time.Time // streams end here
}

// TokenOwner is who an access token was issued to.
type TokenOwner struct {
	Revision         int64
	UserID, DeviceID string
	Admin            bool
}

type syncReadKey struct{}

// ReadOnlyAuth tells the account directory to omit activity writes during sync.
func ReadOnlyAuth(ctx context.Context) bool { return ctx.Value(syncReadKey{}) == true }

// TokenCheck resolves a bearer access token through the account directory,
// which runs in the same process. It returns ErrTokenExpired for a known
// token past its expiry, ErrTokenInvalid for anything else it refuses, and
// any other error when it could not answer.
type TokenCheck func(ctx context.Context, token string) (TokenOwner, error)

var (
	// ErrTokenExpired: refresh and retry.
	ErrTokenExpired = errors.New("access token expired")
	// ErrTokenInvalid: unknown, revoked, or the account disabled.
	ErrTokenInvalid = errors.New("access token invalid")
)

// authenticate resolves the principal and enforces the route's access and
// the per-device rate limit.
func (a *App) authenticate(r *http.Request, check TokenCheck, access Access, rates *rateLimiter) (Principal, error) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		a.Metrics.Denied.Add(1)
		return Principal{}, Problem{401, "unauthenticated"}
	}
	owner, e := check(r.Context(), tok)
	switch {
	case errors.Is(e, ErrTokenExpired):
		return Principal{}, Problem{401, "token_expired"}
	case errors.Is(e, ErrTokenInvalid):
		a.Metrics.Denied.Add(1)
		return Principal{}, Problem{401, "unauthenticated"}
	case e != nil:
		a.Log.Warn("token_check_unavailable")
		return Principal{}, Problem{503, "auth_unavailable"}
	}
	now := time.Now()
	p := Principal{DeviceID: owner.DeviceID, AccountID: owner.UserID, Admin: owner.Admin, Expiry: now.Add(streamLife)}
	if access == AdminOnly && !p.Admin {
		a.Metrics.Denied.Add(1)
		return Principal{}, Problem{403, "forbidden"}
	}
	if !rates.allow(p.DeviceID, now) {
		return Principal{}, Problem{429, "request_limit"}
	}
	p.Scope, e = a.Access.For(r.Context(), p.AccountID, owner.Revision)
	if e != nil {
		return Principal{}, Problem{503, "auth_unavailable"}
	}
	return p, nil
}

// Alive rechecks, inside a write or before a stream, that the device still
// has a session and its user is not disabled.
func Alive(ctx context.Context, q RowQuery, p Principal) error {
	if !time.Now().Before(p.Expiry) {
		return Problem{401, "token_expired"}
	}
	var disabled bool
	e := q.QueryRowContext(ctx, `SELECT u.disabled<>0 FROM sessions s JOIN users u ON u.id=s.user_id WHERE s.device_id=? AND s.user_id=?`, p.DeviceID, p.AccountID).Scan(&disabled)
	if errors.Is(e, sql.ErrNoRows) {
		return Problem{401, "unauthenticated"}
	}
	if e == nil && disabled {
		return Problem{401, "unauthenticated"}
	}
	return e
}

// SessionsEnding is the account directory's hook for sessions about to end
// (sign-out, revocation, a disabled or deleted user): inside its write
// transaction the modules drop what the devices hold, and the returned
// function, run after the commit, ends the devices' streams.
func (a *App) SessionsEnding(ctx context.Context, tx *sql.Tx, sessionIDs []string) (func(), error) {
	var devices []string
	for _, id := range sessionIDs {
		var device string
		switch e := tx.QueryRowContext(ctx, `SELECT device_id FROM sessions WHERE id=?`, id).Scan(&device); {
		case errors.Is(e, sql.ErrNoRows):
			continue
		case e != nil:
			return nil, e
		}
		devices = append(devices, device)
		for _, m := range a.modules {
			if o, ok := m.(DeviceObserver); ok {
				if e := o.DeviceRevoked(ctx, tx, device); e != nil {
					return nil, e
				}
			}
		}
	}
	return func() { a.EndStreams(devices...) }, nil
}

// EndStreams cancels the active streams of the devices.
func (a *App) EndStreams(devices ...string) {
	a.streams.Lock()
	defer a.streams.Unlock()
	for _, d := range devices {
		for _, cancel := range a.active[d] {
			cancel()
		}
	}
}
