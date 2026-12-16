package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth/authdb"
)

// setupAlphabet is Crockford base32: no I, L, O or U, so a code read off a
// log is hard to mistype.
const setupAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// EnsureSetupCode generates a fresh first-admin setup code, valid for 30
// minutes, if no enabled admin exists, replacing any earlier code. ok is
// false (and code empty) when an admin exists. The caller logs the code;
// this package never does.
func (s *Service) EnsureSetupCode(ctx context.Context) (code string, ok bool, err error) {
	err = s.tx(ctx, func(q *authdb.Queries) error {
		n, err := q.CountActiveAdmins(ctx)
		if err != nil {
			return err
		}
		if n > 0 {
			return q.DeleteSetupCode(ctx)
		}
		code = newSetupCode()
		ok = true
		return q.UpsertSetupCode(ctx, authdb.UpsertSetupCodeParams{
			CodeHash:  hashSetupCode(code),
			ExpiresAt: s.nowMS() + SetupCodeTTL.Milliseconds(),
		})
	})
	if err != nil {
		return "", false, fmt.Errorf("auth: ensure setup code: %w", err)
	}
	return code, ok, nil
}

// OnSetupCode registers fn to be called (after commit, synchronously) with
// a replacement setup code and its expiry whenever ClaimAdmin replaces the
// current code after too many wrong attempts. The server logs it the same
// way it logs EnsureSetupCode's result. fn must not block for long.
func (s *Service) OnSetupCode(fn func(code string, expiresAt time.Time)) {
	s.hookMu.Lock()
	s.setupHooks = append(s.setupHooks, fn)
	s.hookMu.Unlock()
}

func (s *Service) fireSetupCode(code string, expiresAt time.Time) {
	s.hookMu.RLock()
	hooks := append([]func(string, time.Time){}, s.setupHooks...)
	s.hookMu.RUnlock()
	if len(hooks) == 0 {
		s.log.Warn("auth: setup code replaced but nothing is registered to report it; restart to issue a new one")
	}
	for _, h := range hooks {
		h(code, expiresAt)
	}
}

// ClaimAdmin makes the caller an admin if code matches the current setup
// code. Fails with ErrAdminExists once any enabled admin exists, and
// ErrBadSetupCode otherwise. Each user may try maxSetupTries times per
// SetupCodeTTL (then a *RateLimitedError). After maxSetupTries wrong
// attempts in total the code is replaced by a fresh one, valid for
// SetupCodeTTL, which is reported through OnSetupCode: guessing can make
// the operator read a new code but cannot lock them out.
func (s *Service) ClaimAdmin(ctx context.Context, p Principal, code string) error {
	if err := s.claimLimit.Allow("user:" + p.UserID); err != nil {
		return err
	}
	given := hashSetupCode(code)
	const (
		claimed = iota + 1
		wrong
		gone
	)
	var (
		outcome   int
		reissued  string
		reissueAt time.Time
	)
	err := s.tx(ctx, func(q *authdb.Queries) error {
		outcome, reissued = 0, ""
		n, err := q.CountActiveAdmins(ctx)
		if err != nil {
			return err
		}
		if n > 0 {
			return ErrAdminExists
		}
		row, err := q.GetSetupCode(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrBadSetupCode
		}
		if err != nil {
			return err
		}
		now := s.now()
		if row.ExpiresAt <= now.UnixMilli() || row.Attempts >= maxSetupTries {
			outcome = gone
			return q.DeleteSetupCode(ctx) // commits; caller sees ErrBadSetupCode
		}
		if subtle.ConstantTimeCompare(given, row.CodeHash) != 1 {
			outcome = wrong
			if row.Attempts+1 >= maxSetupTries {
				reissued = newSetupCode()
				reissueAt = now.Add(SetupCodeTTL)
				return q.UpsertSetupCode(ctx, authdb.UpsertSetupCodeParams{
					CodeHash:  hashSetupCode(reissued),
					ExpiresAt: reissueAt.UnixMilli(),
				})
			}
			return q.BumpSetupAttempts(ctx)
		}
		u, err := q.GetUser(ctx, p.UserID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnauthenticated
		}
		if err != nil {
			return err
		}
		if u.Disabled != 0 {
			return ErrUnauthenticated
		}
		if err := q.SetUserAdmin(ctx, authdb.SetUserAdminParams{IsAdmin: 1, UpdatedAt: now.UnixMilli(), ID: u.ID}); err != nil {
			return err
		}
		outcome = claimed
		return q.DeleteSetupCode(ctx)
	})
	switch {
	case err != nil && (errors.Is(err, ErrAdminExists) || errors.Is(err, ErrBadSetupCode) || errors.Is(err, ErrUnauthenticated)):
		return err
	case err != nil:
		return fmt.Errorf("auth: claim admin: %w", err)
	}
	if reissued != "" {
		s.log.WarnContext(ctx, "auth: setup code replaced after too many wrong attempts", "user_id", p.UserID)
		s.fireSetupCode(reissued, reissueAt)
	}
	if outcome != claimed {
		return ErrBadSetupCode
	}
	s.log.InfoContext(ctx, "auth: setup code claimed; user is now admin", "user_id", p.UserID)
	return nil
}

func newSetupCode() string {
	// 12 symbols of 5 bits: 60 bits, shown as XXXX-XXXX-XXXX.
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	var sb strings.Builder
	for i, c := range b {
		if i > 0 && i%4 == 0 {
			sb.WriteByte('-')
		}
		sb.WriteByte(setupAlphabet[c&31])
	}
	return sb.String()
}

// normalizeSetupCode accepts what a person is likely to type: any case,
// with or without dashes or spaces, and the Crockford look-alikes.
func normalizeSetupCode(c string) string {
	var sb strings.Builder
	for _, r := range strings.ToUpper(c) {
		switch r {
		case '-', ' ', '\t':
			continue
		case 'O':
			r = '0'
		case 'I', 'L':
			r = '1'
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

func hashSetupCode(c string) []byte {
	h := sha256.Sum256([]byte(normalizeSetupCode(c)))
	return h[:]
}
