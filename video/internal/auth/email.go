package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth/authdb"
)

// Email sign-in codes.
const (
	EmailCodeTTL    = 10 * time.Minute
	EmailCodeDigits = 8
	maxEmailTries   = 5
	// emailCodeKeep is how long a row stays, dead or expired, so the
	// hourly and daily ceilings can count it.
	emailCodeKeep = 24 * time.Hour
)

// Email code ceilings. Past any of them a start is answered as usual and
// makes and sends nothing (see EmailStart). They are counted in the
// database, so a restart does not reset them. Guessing is bounded by them:
// EmailCodesPerDay codes an address, maxEmailTries tries each, is at most
// 150 guesses a day against 10^8 codes, and only by whoever holds the
// starts' request ids.
const (
	EmailCodesPerHour           = 10     // codes made per address in an hour
	EmailCodesPerDay            = 30     // codes made per address in a day
	MaxLiveEmailCodesPerAddress = 20     // live codes per address
	MaxLiveEmailCodes           = 10000  // live codes, all addresses together
	MaxEmailCodesPerDay         = 100000 // rows made in a day, all addresses together (about 20 MB at most)
)

// EmailEnabled reports whether a mail relay is configured.
func (s *Service) EmailEnabled() bool { return s.cfg.Mailer != nil }

// newDigitCode returns EmailCodeDigits decimal digits, uniform: values of
// a uint32 at or above the largest multiple of 10^8 are drawn again, so no
// code is likelier than another.
func newDigitCode() string {
	const span = 100_000_000
	const limit = (1 << 32) / span * span
	var b [4]byte
	for {
		_, _ = rand.Read(b[:])
		if v := binary.BigEndian.Uint32(b[:]); v < limit {
			return fmt.Sprintf("%08d", v%span)
		}
	}
}

// addressTag names an address in a warning log without writing it: an
// HMAC under the auth key, so the log cannot be searched for an address
// by anyone without the key, but repeated lines about one address match.
func (s *Service) addressTag(email string) string {
	return hex.EncodeToString(s.mac("log-address", email)[:8])
}

// warnOnce logs msg at most once a minute per key, so an address or a
// table held at its ceiling does not flood the log.
func (s *Service) warnOnce(ctx context.Context, key, msg string, args ...any) {
	if s.warnLimit.Allow(key) == nil {
		s.log.WarnContext(ctx, msg, args...)
	}
}

// emailSignInUser returns the account that email codes for e sign in, if
// any: an enabled user whose address an admin set and who has no OIDC
// identity. Users with an OIDC identity sign in through the issuer (and
// with passkeys or pairing); for everyone else an address behaves exactly
// like an unknown one.
func emailSignInUser(ctx context.Context, q *authdb.Queries, e sql.NullString) (authdb.User, bool, error) {
	u, err := q.GetUserByEmail(ctx, e)
	if errors.Is(err, sql.ErrNoRows) {
		return authdb.User{}, false, nil
	}
	if err != nil {
		return authdb.User{}, false, err
	}
	if u.Disabled != 0 {
		return authdb.User{}, false, nil
	}
	n, err := q.CountUserOIDCLinks(ctx, u.ID)
	if err != nil {
		return authdb.User{}, false, err
	}
	return u, n == 0, nil
}

// newRequestID returns a start's request id (32 random bytes, base64url)
// and the SHA-256 it is stored under.
func newRequestID() (string, []byte) {
	var b [32]byte
	_, _ = rand.Read(b[:])
	h := sha256.Sum256(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:]), h[:]
}

// requestHash is the stored form of a request id a client presents, false
// when it is not one this server could have issued.
func requestHash(id string) ([]byte, bool) {
	if len(id) != 43 {
		return nil, false
	}
	b, err := base64.RawURLEncoding.DecodeString(id)
	if err != nil || len(b) != 32 {
		return nil, false
	}
	h := sha256.Sum256(b)
	return h[:], true
}

// EmailStart sends a sign-in code to email if it belongs to an account
// that signs in by email (see emailSignInUser) and returns the start's
// request id, which the verify must present. It does the same work whether
// or not the address has such an account (a row, an HMAC, a message or a
// stand-in of equal cost) and answers the same, so the caller cannot tell.
//
// Every start makes its own row, keyed by the request id's hash: a start
// never reads, replaces or burns another start's code. Past an address's
// ceilings (live codes, codes per hour and per day) or the server's (live
// codes, codes per day), a start is answered as usual and makes and sends
// nothing. The ceilings are counted in the database, from the rows made in
// the last hour and day (dead and expired ones included, kept 24 h for
// this), so neither a restart nor a flood of other addresses resets them.
// Nothing here depends on the client's address. A malformed address is
// ErrInvalid.
func (s *Service) EmailStart(ctx context.Context, email string) (string, error) {
	if s.cfg.Mailer == nil {
		return "", ErrEmailDisabled
	}
	e, err := cleanEmail(email)
	if err != nil || !e.Valid {
		return "", fmt.Errorf("%w: email is not a valid address", ErrInvalid)
	}
	_, known, err := emailSignInUser(ctx, s.q, e)
	if err != nil {
		return "", fmt.Errorf("auth: email start: %w", err)
	}
	id, hash := newRequestID()
	code := newDigitCode()
	stored := s.mac("email", code)
	if !known {
		// Random bytes, not the HMAC of any code: this row can never
		// verify, whatever is guessed. The HMAC above was still computed,
		// so both paths cost the same.
		stored = make([]byte, len(stored))
		_, _ = rand.Read(stored)
	}
	now := s.nowMS()
	var (
		made   bool
		silent string // which ceiling stopped the start, for the log
	)
	if err := s.tx(ctx, func(q *authdb.Queries) error {
		made, silent = false, ""
		if err := q.PurgeOldEmailCodes(ctx, now-emailCodeKeep.Milliseconds()); err != nil {
			return err
		}
		var cerr error
		if silent, cerr = emailCeiling(ctx, q, e.String, now); cerr != nil || silent != "" {
			return cerr
		}
		if err := q.InsertEmailCode(ctx, authdb.InsertEmailCodeParams{
			RequestHash: hash, Email: e.String, CodeHmac: stored, CreatedAt: now, ExpiresAt: now + EmailCodeTTL.Milliseconds(),
		}); err != nil {
			return err
		}
		made = true
		return nil
	}); err != nil {
		return "", fmt.Errorf("auth: email start: %w", err)
	}
	switch silent {
	case "":
	case "live codes in all", "codes per day in all":
		s.warnOnce(ctx, "email-table", "auth: the server's email code ceiling is reached; starts send nothing until it frees up", "ceiling", silent)
	default:
		tag := s.addressTag(e.String)
		s.warnOnce(ctx, "email-addr:"+tag, "auth: an address reached an email code ceiling; starts for it send nothing until the window moves",
			"address_tag", tag, "ceiling", silent)
	}
	if made && known {
		s.cfg.Mailer.SendSignInCode(e.String, code, EmailCodeTTL)
	} else {
		s.cfg.Mailer.SendNothing()
	}
	return id, nil
}

// emailCeiling names the silent ceiling a new code for email would pass,
// "" when there is none. All counts come from the email_codes rows.
func emailCeiling(ctx context.Context, q *authdb.Queries, email string, now int64) (string, error) {
	checks := []struct {
		name  string
		limit int64
		count func() (int64, error)
	}{
		{"live codes in all", MaxLiveEmailCodes, func() (int64, error) { return q.CountLiveEmailCodes(ctx, now) }},
		{"codes per day in all", MaxEmailCodesPerDay, func() (int64, error) {
			return q.CountAllEmailCodesSince(ctx, now-(24*time.Hour).Milliseconds())
		}},
		{"live codes", MaxLiveEmailCodesPerAddress, func() (int64, error) {
			return q.CountLiveEmailCodesFor(ctx, authdb.CountLiveEmailCodesForParams{Email: email, ExpiresAt: now})
		}},
		{"codes per hour", EmailCodesPerHour, func() (int64, error) {
			return q.CountEmailCodesSince(ctx, authdb.CountEmailCodesSinceParams{Email: email, CreatedAt: now - time.Hour.Milliseconds()})
		}},
		{"codes per day", EmailCodesPerDay, func() (int64, error) {
			return q.CountEmailCodesSince(ctx, authdb.CountEmailCodesSinceParams{Email: email, CreatedAt: now - (24 * time.Hour).Milliseconds()})
		}},
	}
	for _, c := range checks {
		n, err := c.count()
		if err != nil {
			return "", err
		}
		if n >= c.limit {
			return c.name, nil
		}
	}
	return "", nil
}

// EmailVerify signs in with an email code and starts a session on the
// device. requestID names the start (see EmailStart); only that start's
// row is read or changed, so nobody without the id can use, burn or block
// a code. Every failure is ErrBadEmailCode: an unknown or malformed request
// id, an address other than the start's, a wrong, expired, used or dead
// code, an account that does not sign in by email. A wrong code or address
// counts against the row; the fifth kills it. The code is consumed in the
// transaction that creates the session.
func (s *Service) EmailVerify(ctx context.Context, requestID, email, code string, d DeviceParams, ip string) (TokenSet, error) {
	if s.cfg.Mailer == nil {
		return TokenSet{}, ErrEmailDisabled
	}
	if err := d.clean(); err != nil {
		return TokenSet{}, err
	}
	hash, okID := requestHash(requestID)
	e, err := cleanEmail(email)
	if !okID || err != nil || !e.Valid {
		return TokenSet{}, ErrBadEmailCode
	}
	if len(code) > 64 {
		code = code[:64]
	}
	given := s.mac("email", code)
	givenAddr := sha256.Sum256([]byte(e.String))
	var (
		ok       bool
		ts       TokenSet
		replaced []ended
		after    []func()
	)
	err = s.txq(ctx, func(q *authdb.Queries, tx *sql.Tx) error {
		ok = false
		row, err := q.GetEmailCode(ctx, hash)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.Dead != 0 {
			return nil
		}
		if row.ExpiresAt <= s.nowMS() || row.Attempts >= maxEmailTries {
			return q.KillEmailCode(ctx, hash)
		}
		rowAddr := sha256.Sum256([]byte(row.Email))
		addrOK := subtle.ConstantTimeCompare(givenAddr[:], rowAddr[:])
		codeOK := subtle.ConstantTimeCompare(given, row.CodeHmac)
		if addrOK&codeOK != 1 {
			if row.Attempts+1 >= maxEmailTries {
				return q.KillEmailCode(ctx, hash)
			}
			return q.BumpEmailCodeAttempts(ctx, hash)
		}
		if err := q.KillEmailCode(ctx, hash); err != nil {
			return err
		}
		u, signsIn, err := emailSignInUser(ctx, q, e)
		if err != nil || !signsIn {
			return err // no such account, disabled, or OIDC: consumed
		}
		if ts, replaced, after, err = s.startSession(ctx, q, tx, u.ID, d, ip, SignInEmail); err != nil {
			return err
		}
		ok = true
		return nil
	})
	if err != nil {
		return TokenSet{}, fmt.Errorf("auth: email verify: %w", err)
	}
	if !ok {
		return TokenSet{}, ErrBadEmailCode
	}
	s.finish(after, replaced...)
	return ts, nil
}
