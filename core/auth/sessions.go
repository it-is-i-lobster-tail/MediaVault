package auth

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth/authdb"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// Device is one install of a client. Times are unix milliseconds.
type Device struct {
	ID         string
	UserID     string
	Name       string
	Platform   string
	AppVersion string
	CreatedAt  int64
	LastSeenAt int64
	LastIP     string
	// SignedIn reports whether the device has a live session.
	SignedIn bool
	// SignInMethod is how its session was signed in (SignInOIDC, ...), ""
	// without a session.
	SignInMethod string
}

// Sign-in methods, stored with every session.
const (
	SignInOIDC    = "oidc"
	SignInEmail   = "email"
	SignInPasskey = "passkey"
	SignInPairing = "pairing"
)

// Platforms accepted for a device.
var platforms = map[string]bool{"ios": true, "ipados": true, "macos": true, "tvos": true, "cli": true, "other": true}

// Authenticate resolves an access token to a Principal with one indexed
// query. Unknown or revoked tokens and disabled users are
// ErrUnauthenticated; an expired token is ErrTokenExpired (which wraps
// ErrUnauthenticated). The device's last_seen_at is written at most once a
// minute, best effort: it is skipped when the writer gate stays busy for
// touchWait, so a long write never stalls authentication.
func (s *Service) Authenticate(ctx context.Context, accessToken string) (Principal, error) {
	return s.authenticate(ctx, accessToken, true)
}

// AuthenticateReadOnly verifies the same credentials without updating device activity.
func (s *Service) AuthenticateReadOnly(ctx context.Context, accessToken string) (Principal, error) {
	return s.authenticate(ctx, accessToken, false)
}

func (s *Service) authenticate(ctx context.Context, accessToken string, touch bool) (Principal, error) {
	if !wellFormedToken(accessToken) {
		return Principal{}, ErrUnauthenticated
	}
	h := hashToken(accessToken)
	row, err := s.q.AuthenticateAccess(ctx, h)
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, ErrUnauthenticated
	}
	if err != nil {
		return Principal{}, fmt.Errorf("auth: authenticate: %w", err)
	}
	now := s.nowMS()
	if row.Disabled != 0 {
		return Principal{}, ErrUnauthenticated
	}
	expires := row.AccessExpiresAt
	if subtle.ConstantTimeCompare(row.AccessHash, h) != 1 {
		// The token a refresh replaced: it ends with its grace.
		expires = row.PrevAccessUntil.Int64
	}
	// Only the holder of a once-valid token can tell expired from unknown,
	// so saying which leaks nothing and lets the client refresh at once.
	if expires <= now {
		return Principal{}, ErrTokenExpired
	}
	if touch && now-row.LastSeenAt >= seenInterval.Milliseconds() {
		cutoff := now - seenInterval.Milliseconds() + 1
		if err := s.touch(ctx, func(q *authdb.Queries) error {
			return q.TouchDevice(ctx, authdb.TouchDeviceParams{LastSeenAt: now, ID: row.DeviceID, LastSeenAt_2: cutoff})
		}); err != nil {
			s.log.WarnContext(ctx, "auth: update device last seen", "device_id", row.DeviceID, "error", err)
		}
	}
	return Principal{
		UserID:         row.UserID,
		DeviceID:       row.DeviceID,
		SessionID:      row.ID,
		IsAdmin:        row.IsAdmin != 0,
		SignInMethod:   row.SignInMethod,
		AccessRevision: row.AccessRevision,
	}, nil
}

// Refresh rotates a session's tokens. Presenting the refresh token that was
// rotated out last revokes the session and returns ErrTokenReused. Only that
// one previous hash is kept, so a refresh token two or more generations old
// is simply unknown: it returns plain ErrUnauthenticated and revokes
// nothing. ip is recorded on the device.
func (s *Service) Refresh(ctx context.Context, refreshToken, ip string) (TokenSet, error) {
	if !wellFormedToken(refreshToken) {
		return TokenSet{}, ErrUnauthenticated
	}
	h := hashToken(refreshToken)
	// A plain read first, outside the write gate: a token no live session
	// holds (a flood of guesses) is answered without queueing behind
	// writers. The transaction below reads the row again before it rotates
	// or revokes anything.
	known, err := s.refreshKnown(ctx, h)
	if err != nil {
		return TokenSet{}, fmt.Errorf("auth: refresh: %w", err)
	}
	if !known {
		return TokenSet{}, ErrUnauthenticated
	}
	var (
		ts      TokenSet
		revoked []ended
		after   []func()
	)
	err = s.txq(ctx, func(q *authdb.Queries, tx *sql.Tx) error {
		sess, err := q.GetSessionByRefresh(ctx, h)
		if errors.Is(err, sql.ErrNoRows) {
			prev, perr := q.GetSessionByPrevRefresh(ctx, h)
			if errors.Is(perr, sql.ErrNoRows) {
				return ErrUnauthenticated
			}
			if perr != nil {
				return perr
			}
			if after, err = s.ending(ctx, tx, []ended{{prev.ID, prev.DeviceID}}); err != nil {
				return err
			}
			n, err := q.DeleteSession(ctx, prev.ID)
			if err != nil {
				return err
			}
			if n == 0 {
				return ErrUnauthenticated
			}
			revoked = append(revoked, ended{prev.ID, prev.DeviceID})
			return nil
		}
		if err != nil {
			return err
		}
		now := s.nowMS()
		if sess.RefreshExpiresAt <= now || sess.Disabled != 0 {
			return ErrUnauthenticated
		}
		access, accessHash := newToken()
		refresh, refreshHash := newToken()
		ts = TokenSet{
			AccessToken: access, AccessExpiresAt: now + AccessTTL.Milliseconds(),
			RefreshToken: refresh, RefreshExpiresAt: now + RefreshTTL.Milliseconds(),
			UserID: sess.UserID, DeviceID: sess.DeviceID, SessionID: sess.ID,
		}
		until := min(sess.AccessExpiresAt, now+AccessGrace.Milliseconds())
		n, err := q.RotateSession(ctx, authdb.RotateSessionParams{
			AccessHash: accessHash, AccessExpiresAt: ts.AccessExpiresAt,
			RefreshHash: refreshHash, RefreshExpiresAt: ts.RefreshExpiresAt,
			RotatedAt: now, ID: sess.ID, OldRefreshHash: h,
			PrevAccessUntil: sql.NullInt64{Int64: until, Valid: true},
		})
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrUnauthenticated
		}
		if err := q.UpdateDeviceSeen(ctx, authdb.UpdateDeviceSeenParams{LastSeenAt: now, LastIp: ip, ID: sess.DeviceID}); err != nil {
			return err
		}
		return describeSession(ctx, q, &ts, sess.SignInMethod)
	})
	if err != nil {
		if errors.Is(err, ErrUnauthenticated) {
			return TokenSet{}, err
		}
		return TokenSet{}, fmt.Errorf("auth: refresh: %w", err)
	}
	if len(revoked) > 0 {
		s.log.WarnContext(ctx, "auth: refresh token reuse; session revoked",
			"session_id", revoked[0].sessionID, "device_id", revoked[0].deviceID, "client_ip", ip)
		s.finish(after, revoked...)
		return TokenSet{}, ErrTokenReused
	}
	return ts, nil
}

// refreshKnown reports whether h is the refresh hash of a live session, or
// the previous one of any session (a replay the transaction must revoke).
func (s *Service) refreshKnown(ctx context.Context, h []byte) (bool, error) {
	sess, err := s.q.GetSessionByRefresh(ctx, h)
	if err == nil {
		return sess.RefreshExpiresAt > s.nowMS() && sess.Disabled == 0, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	_, err = s.q.GetSessionByPrevRefresh(ctx, h)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// SignOut ends the caller's session. The device stays listed. It is
// idempotent: if the session is already gone (a retried request, a stale
// Principal) it returns nil and fires no OnSessionRevoked hook.
func (s *Service) SignOut(ctx context.Context, p Principal) error {
	var (
		n     int64
		after []func()
	)
	e := ended{p.SessionID, p.DeviceID}
	err := s.txq(ctx, func(q *authdb.Queries, tx *sql.Tx) error {
		var err error
		if after, err = s.ending(ctx, tx, []ended{e}); err != nil {
			return err
		}
		n, err = q.DeleteSession(ctx, p.SessionID)
		return err
	})
	if err != nil {
		return fmt.Errorf("auth: sign out: %w", err)
	}
	if n > 0 {
		s.finish(after, e)
	}
	return nil
}

// ListDevices returns a user's devices, most recently seen first.
func (s *Service) ListDevices(ctx context.Context, userID string) ([]Device, error) {
	rows, err := s.q.ListDevices(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("auth: list devices: %w", err)
	}
	out := make([]Device, 0, len(rows))
	for _, r := range rows {
		out = append(out, Device{
			ID: r.ID, UserID: r.UserID, Name: r.Name, Platform: r.Platform, AppVersion: r.AppVersion,
			CreatedAt: r.CreatedAt, LastSeenAt: r.LastSeenAt, LastIP: r.LastIp, SignedIn: r.HasSession != 0,
			SignInMethod: r.SignInMethod,
		})
	}
	return out, nil
}

// RevokeDevice deletes a device and its session. A non-admin actor may only
// revoke their own devices; anyone else's is ErrNotFound.
func (s *Service) RevokeDevice(ctx context.Context, actor Principal, deviceID string) error {
	var (
		revoked []ended
		after   []func()
	)
	err := s.txq(ctx, func(q *authdb.Queries, tx *sql.Tx) error {
		d, err := q.GetDevice(ctx, deviceID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if d.UserID != actor.UserID && !actor.IsAdmin {
			return ErrNotFound
		}
		sid, err := q.GetSessionByDevice(ctx, deviceID)
		switch {
		case err == nil:
			revoked = append(revoked, ended{sid, deviceID})
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if after, err = s.ending(ctx, tx, revoked); err != nil {
			return err
		}
		return q.DeleteDevice(ctx, deviceID)
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return err
		}
		return fmt.Errorf("auth: revoke device: %w", err)
	}
	s.finish(after, revoked...)
	return nil
}

// endUserSessions deletes every session of a user inside a transaction,
// telling the end hooks first, and returns them with what to run after the
// commit.
func (s *Service) endUserSessions(ctx context.Context, q *authdb.Queries, tx *sql.Tx, userID string) ([]ended, []func(), error) {
	rows, err := q.ListUserSessions(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	out := make([]ended, 0, len(rows))
	for _, r := range rows {
		out = append(out, ended{r.ID, r.DeviceID})
	}
	after, err := s.ending(ctx, tx, out)
	if err != nil {
		return nil, nil, err
	}
	if err := q.DeleteUserSessions(ctx, userID); err != nil {
		return nil, nil, err
	}
	return out, after, nil
}

// startSession creates or reuses the device and gives it a fresh session,
// replacing any existing one. Runs inside a transaction. Every sign-in
// method (OIDC exchange, email code, passkey, pairing) ends here, so they
// all get the same tokens, device handling, hooks and events. method is
// the sign-in method stored with the session (one of the SignIn constants).
func (s *Service) startSession(ctx context.Context, q *authdb.Queries, tx *sql.Tx, userID string, f DeviceParams, ip, method string) (TokenSet, []ended, []func(), error) {
	now := s.nowMS()
	var (
		replaced []ended
		after    []func()
	)
	deviceID := ""
	if f.DeviceID != "" {
		d, err := q.GetDevice(ctx, f.DeviceID)
		switch {
		case err == nil && d.UserID == userID:
			deviceID = d.ID
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			return TokenSet{}, nil, nil, err
		}
	}
	if deviceID != "" {
		sid, err := q.GetSessionByDevice(ctx, deviceID)
		switch {
		case err == nil:
			if after, err = s.ending(ctx, tx, []ended{{sid, deviceID}}); err != nil {
				return TokenSet{}, nil, nil, err
			}
			n, err := q.DeleteSession(ctx, sid)
			if err != nil {
				return TokenSet{}, nil, nil, err
			}
			if n > 0 {
				replaced = append(replaced, ended{sid, deviceID})
			}
		case !errors.Is(err, sql.ErrNoRows):
			return TokenSet{}, nil, nil, err
		}
		if err := q.UpdateDeviceSignIn(ctx, authdb.UpdateDeviceSignInParams{
			Name: f.Name, Platform: f.Platform, AppVersion: f.AppVersion,
			LastSeenAt: now, LastIp: ip, ID: deviceID,
		}); err != nil {
			return TokenSet{}, nil, nil, err
		}
	} else {
		deviceID = db.NewID()
		if err := q.InsertDevice(ctx, authdb.InsertDeviceParams{
			ID: deviceID, UserID: userID, Name: f.Name, Platform: f.Platform,
			AppVersion: f.AppVersion, CreatedAt: now, LastSeenAt: now, LastIp: ip,
		}); err != nil {
			return TokenSet{}, nil, nil, err
		}
	}
	access, accessHash := newToken()
	refresh, refreshHash := newToken()
	ts := TokenSet{
		AccessToken: access, AccessExpiresAt: now + AccessTTL.Milliseconds(),
		RefreshToken: refresh, RefreshExpiresAt: now + RefreshTTL.Milliseconds(),
		UserID: userID, DeviceID: deviceID, SessionID: db.NewID(),
	}
	if err := q.InsertSession(ctx, authdb.InsertSessionParams{
		ID: ts.SessionID, DeviceID: deviceID, UserID: userID,
		AccessHash: accessHash, AccessExpiresAt: ts.AccessExpiresAt,
		RefreshHash: refreshHash, RefreshExpiresAt: ts.RefreshExpiresAt,
		CreatedAt: now, RotatedAt: now, SignInMethod: method,
	}); err != nil {
		return TokenSet{}, nil, nil, err
	}
	if err := describeSession(ctx, q, &ts, method); err != nil {
		return TokenSet{}, nil, nil, err
	}
	return ts, replaced, after, nil
}

// describeSession fills in ts's user and device inside the transaction
// that issued its tokens. Once that commits, the device's previous session
// (and its refresh token) is gone, so nothing may fail between the commit
// and the client holding the new tokens.
func describeSession(ctx context.Context, q *authdb.Queries, ts *TokenSet, method string) error {
	u, err := q.GetUser(ctx, ts.UserID)
	if err != nil {
		return err
	}
	d, err := q.GetDevice(ctx, ts.DeviceID)
	if err != nil {
		return err
	}
	ts.User = toUser(u)
	ts.Device = Device{
		ID: d.ID, UserID: d.UserID, Name: d.Name, Platform: d.Platform, AppVersion: d.AppVersion,
		CreatedAt: d.CreatedAt, LastSeenAt: d.LastSeenAt, LastIP: d.LastIp, SignedIn: true, SignInMethod: method,
	}
	return nil
}

// Purge deletes expired sign-in flows, sessions, passkey ceremonies and
// pairings, and email code rows older than a day (expired codes stay that
// long as tombstones for the ceilings' counts). The server calls it
// periodically; OIDCStart also purges opportunistically.
func (s *Service) Purge(ctx context.Context) error {
	now := s.nowMS()
	if err := s.tx(ctx, func(q *authdb.Queries) error { return q.PurgeExpiredFlows(ctx, now) }); err != nil {
		return fmt.Errorf("auth: purge expired oidc flows: %w", err)
	}
	if err := s.purgeExpiredSessions(ctx, now); err != nil {
		return fmt.Errorf("auth: purge expired sessions: %w", err)
	}
	if err := s.tx(ctx, func(q *authdb.Queries) error {
		if err := q.PurgeOldEmailCodes(ctx, now-emailCodeKeep.Milliseconds()); err != nil {
			return err
		}
		if err := q.PurgeExpiredCeremonies(ctx, now); err != nil {
			return err
		}
		return q.PurgeExpiredPairings(ctx, now)
	}); err != nil {
		return fmt.Errorf("auth: purge expired sign-in codes: %w", err)
	}
	return nil
}

// SessionActive reports whether an auth session still exists, has not
// passed its refresh expiry and belongs to an enabled user. Long-lived
// streams use it: they outlive the access token they were opened with, so
// they ask about the session rather than the token.
func (s *Service) SessionActive(ctx context.Context, sessionID string) (bool, error) {
	n, err := s.q.SessionActive(ctx, authdb.SessionActiveParams{ID: sessionID, Now: s.nowMS()})
	if err != nil {
		return false, fmt.Errorf("auth: session active: %w", err)
	}
	return n > 0, nil
}
