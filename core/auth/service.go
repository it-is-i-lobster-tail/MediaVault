// Package auth owns accounts and sign-in: users, the OIDC broker, devices,
// sessions and tokens, the first-admin setup code, library-access grants and
// rate limiting. It exposes Principal, the authenticated caller. It has no
// HTTP handlers; the api package calls it.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth/authdb"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/core/passkey"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// Lifetimes fixed by the design.
const (
	AccessTTL     = 15 * time.Minute
	RefreshTTL    = 30 * 24 * time.Hour
	FlowTTL       = 10 * time.Minute
	LoginCodeTTL  = 60 * time.Second
	SetupCodeTTL  = 30 * time.Minute
	seenInterval  = time.Minute
	maxSetupTries = 5
)

// AccessGrace is how long the access token a refresh replaced stays
// accepted (never past its own expiry), so requests already in flight with
// it are not refused.
const AccessGrace = 10 * time.Second

// Config configures the Service. The zero value disables OIDC (Issuer
// empty); use DefaultConfig for the documented defaults.
type Config struct {
	// Issuer is the OIDC issuer URL. Empty disables OIDC sign-in.
	Issuer       string
	ClientID     string
	ClientSecret string
	// CallbackURL is MediaVault's own absolute /auth/oidc/callback URL as
	// registered with the issuer.
	CallbackURL string
	// Scopes are requested in addition to openid, profile and email (for
	// example "groups" for issuers that need it to emit the groups claim).
	Scopes []string
	// Redirects is the exact-match allowlist of client redirect URIs. An
	// entry http://127.0.0.1/callback or http://[::1]/callback matches any
	// port on that loopback address (RFC 8252 section 7.3).
	Redirects []string
	// AdminGroup, when set, makes admin status follow membership of this
	// group in GroupsClaim on every OIDC sign-in whose ID token carries the
	// claim; "/name", Keycloak's full path, counts as "name". A token
	// without the claim changes nothing.
	AdminGroup string
	// GroupsClaim names the ID token claim holding groups; default "groups".
	GroupsClaim string
	// AutoProvision creates a user on the first sign-in of an unknown
	// subject. When false, unknown subjects are refused. DefaultConfig sets
	// it to true.
	AutoProvision bool
	// HTTPClient is used for discovery, JWKS and token requests. Nil means
	// a client with a 15 second timeout.
	HTTPClient *http.Client

	// HMACKey keys the HMACs that email sign-in codes and pairing user
	// codes are stored under: the key file's auth-code key
	// (vault.Keyring.AuthCodeKey). The zero Key means a random key for
	// this process only, as tests and admin commands that make no codes
	// use.
	HMACKey vault.Key
	// Mailer sends email sign-in codes. Nil disables email sign-in.
	Mailer Mailer
	// Passkeys is the WebAuthn relying party. Nil disables passkeys.
	Passkeys *passkey.Service
	// PairInterval is how often a pairing TV may poll; zero means 5 s.
	PairInterval time.Duration
	// CodeLimits are the rate limits keyed by address and by user for
	// sign-in by code; nil fields take the defaults.
	CodeLimits CodeLimits
}

// Mailer queues sign-in codes for delivery (mail.Sender). Both methods must
// return at once and cost the caller the same: SendNothing stands in for a
// message to an address without an account.
type Mailer interface {
	SendSignInCode(to, code string, validFor time.Duration)
	SendNothing()
}

// CodeLimits are the limiters for sign-in by code that are not per route.
// The per-IP limits live in the api package with the other per-route
// limits. Email codes have no limiter here: a per-address one would let
// anyone who knows an address show its owner 429s, and guessing is bounded
// by the codes themselves (see EmailCodesPerDay).
type CodeLimits struct {
	// PairGuessUser, PairGuessIP and PairGuessAll limit wrong pairing user
	// codes, per signed-in user, per client network and for all callers
	// together. Only wrong codes count.
	PairGuessUser *Limiter
	PairGuessIP   *Limiter
	PairGuessAll  *Limiter
}

// defaultCodeLimits: each table holds at most 100000 keys (least recently
// used forgotten).
func defaultCodeLimits(now func() time.Time) CodeLimits {
	return CodeLimits{
		PairGuessUser: NewLimiter(30*time.Second, 10, 100000, now),
		PairGuessIP:   NewLimiter(30*time.Second, 10, 100000, now),
		PairGuessAll:  NewLimiter(time.Second, 100, 1, now),
	}
}

// DefaultConfig returns a Config with the documented defaults.
func DefaultConfig() Config {
	return Config{GroupsClaim: "groups", AutoProvision: true}
}

// Principal is an authenticated caller.
type Principal struct {
	UserID       string
	DeviceID     string
	SessionID    string
	IsAdmin      bool
	AllLibraries bool
	// AccessRevision is the access revision as of the token check, so the
	// request gets its access set from the cache (access.Service.For)
	// without another query while nothing has changed.
	AccessRevision int64
	// SignInMethod is how the caller's session was signed in (SignInOIDC,
	// ...). A session started by pairing may not approve a pairing.
	SignInMethod string
}

// TokenSet is what a client receives on sign-in and refresh. Times are unix
// milliseconds.
type TokenSet struct {
	AccessToken      string
	AccessExpiresAt  int64
	RefreshToken     string
	RefreshExpiresAt int64
	UserID           string
	DeviceID         string
	SessionID        string
	// User and Device are read in the transaction that issued the tokens,
	// so answering needs no read after the commit.
	User   User
	Device Device
}

// Service implements accounts and sign-in.
type Service struct {
	db   *sql.DB
	q    *authdb.Queries
	cfg  Config
	now  func() time.Time
	log  *slog.Logger
	http *http.Client

	hookMu     sync.RWMutex
	hooks      []func(sessionID, deviceID string)
	endHooks   []SessionEndHook
	setupHooks []func(code string, expiresAt time.Time)

	// claimLimit bounds setup-code attempts per user.
	claimLimit *Limiter
	// warnLimit throttles warnings about ceilings (warnOnce).
	warnLimit *Limiter
	// groupsWarn throttles the missing groups claim warning.
	groupsWarn *Limiter

	oidcMu       sync.Mutex
	provider     *oidc.Provider
	lastAttempt  time.Time
	lastAttemptE error
}

// New returns a Service. now is the clock (time.Now in production); log may
// be nil. OIDC discovery is not attempted here: the issuer may be down at
// boot and the server must still start.
func New(d *sql.DB, cfg Config, now func() time.Time, log *slog.Logger) (*Service, error) {
	if d == nil {
		return nil, errors.New("auth: nil database")
	}
	if now == nil {
		now = time.Now
	}
	if log == nil {
		log = logging.Discard()
	}
	if cfg.GroupsClaim == "" {
		cfg.GroupsClaim = "groups"
	}
	if cfg.Issuer != "" {
		if cfg.ClientID == "" || cfg.CallbackURL == "" {
			return nil, errors.New("auth: OIDC issuer set but client id or callback url missing")
		}
		for _, r := range cfg.Redirects {
			if !validRedirectEntry(r) {
				return nil, fmt.Errorf("auth: redirect allowlist entry %q is not an absolute URI without fragment, empty query or userinfo", r)
			}
		}
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	if cfg.HMACKey == (vault.Key{}) {
		cfg.HMACKey = vault.NewKey()
	} else if k, err := cfg.HMACKey.Clone(); err != nil {
		return nil, fmt.Errorf("auth: hmac key: %w", err)
	} else {
		cfg.HMACKey = k
	}
	if cfg.PairInterval <= 0 {
		cfg.PairInterval = PairInterval
	}
	def, cl := defaultCodeLimits(now), &cfg.CodeLimits
	for _, f := range []struct{ dst, def **Limiter }{
		{&cl.PairGuessUser, &def.PairGuessUser}, {&cl.PairGuessIP, &def.PairGuessIP}, {&cl.PairGuessAll, &def.PairGuessAll},
	} {
		if *f.dst == nil {
			*f.dst = *f.def
		}
	}
	return &Service{
		db: d, q: authdb.New(d), cfg: cfg, now: now, log: log, http: hc,
		claimLimit: NewLimiter(SetupCodeTTL/maxSetupTries, maxSetupTries, 0, now),
		warnLimit:  NewLimiter(time.Minute, 1, 1000, now),
		groupsWarn: NewLimiter(groupsClaimWarnInterval, 1, 1, now),
	}, nil
}

// OnSessionRevoked registers fn to be called (after commit, synchronously)
// whenever a session ends other than by expiry: sign-out, device revoke,
// refresh-token reuse, replacement by a new sign-in on the same device, and
// a user being disabled or deleted. fn must not block for long.
func (s *Service) OnSessionRevoked(fn func(sessionID, deviceID string)) {
	s.hookMu.Lock()
	s.hooks = append(s.hooks, fn)
	s.hookMu.Unlock()
}

// SessionEndHook is told, inside the write transaction that is about to
// delete auth sessions, which sessions are ending, before their rows go
// (and with them, by cascade, every row that references them). It may
// write through tx; it must not block on anything but the database. The
// returned after, if not nil, runs once the transaction has committed and
// never if it rolls back. An error rolls the transaction back.
type SessionEndHook func(ctx context.Context, tx *sql.Tx, sessionIDs []string) (after func(), err error)

// BeforeSessionsEnd registers fn for every session that ends: sign-out,
// device revoke, refresh-token reuse, replacement by a new sign-in on the
// same device, a user being disabled or deleted, and expiry when expired
// sessions are purged.
func (s *Service) BeforeSessionsEnd(fn SessionEndHook) {
	s.hookMu.Lock()
	s.endHooks = append(s.endHooks, fn)
	s.hookMu.Unlock()
}

type ended struct{ sessionID, deviceID string }

// ending runs the BeforeSessionsEnd hooks inside tx for sessions about to
// be deleted and returns what to run after the commit (see finish).
func (s *Service) ending(ctx context.Context, tx *sql.Tx, es []ended) ([]func(), error) {
	if len(es) == 0 {
		return nil, nil
	}
	s.hookMu.RLock()
	hooks := append([]SessionEndHook{}, s.endHooks...)
	s.hookMu.RUnlock()
	ids := make([]string, len(es))
	for i, e := range es {
		ids[i] = e.sessionID
	}
	var after []func()
	for _, h := range hooks {
		a, err := h(ctx, tx, ids)
		if err != nil {
			return nil, err
		}
		if a != nil {
			after = append(after, a)
		}
	}
	return after, nil
}

// finish runs, after a commit that ended sessions, what the end hooks
// asked for, then the revocation hooks for es.
func (s *Service) finish(after []func(), es ...ended) {
	for _, a := range after {
		a()
	}
	s.fire(es...)
}

func (s *Service) fire(es ...ended) {
	if len(es) == 0 {
		return
	}
	s.hookMu.RLock()
	hooks := append([]func(string, string){}, s.hooks...)
	s.hookMu.RUnlock()
	for _, e := range es {
		for _, h := range hooks {
			h(e.sessionID, e.deviceID)
		}
	}
}

func (s *Service) nowMS() int64 { return s.now().UnixMilli() }

func (s *Service) tx(ctx context.Context, fn func(q *authdb.Queries) error) error {
	return db.Tx(ctx, s.db, func(tx *sql.Tx) error { return fn(s.q.WithTx(tx)) })
}

// touchWait bounds how long a best-effort "last seen" write waits for the
// writer gate. It runs on the hot path of every authenticated request, so
// a long write elsewhere must not stall it: the touch is skipped and the
// next request (still past the throttle) makes it.
const touchWait = 250 * time.Millisecond

// touch runs a best-effort write: at most touchWait at the gate, and a
// busy gate is not an error (the write is skipped).
func (s *Service) touch(ctx context.Context, fn func(q *authdb.Queries) error) error {
	err := db.TryTx(ctx, s.db, touchWait, func(tx *sql.Tx) error { return fn(s.q.WithTx(tx)) })
	if errors.Is(err, db.ErrGateBusy) {
		return nil
	}
	return err
}

// txq is tx that also hands fn the transaction, for the session end hooks.
func (s *Service) txq(ctx context.Context, fn func(q *authdb.Queries, tx *sql.Tx) error) error {
	return db.Tx(ctx, s.db, func(tx *sql.Tx) error { return fn(s.q.WithTx(tx), tx) })
}

// purgeExpiredSessions deletes sessions past their refresh expiry, telling
// the end hooks first. Expiry is not a revocation: no OnSessionRevoked.
func (s *Service) purgeExpiredSessions(ctx context.Context, now int64) error {
	var after []func()
	err := s.txq(ctx, func(q *authdb.Queries, tx *sql.Tx) error {
		ids, err := q.ListExpiredSessions(ctx, now)
		if err != nil || len(ids) == 0 {
			return err
		}
		es := make([]ended, len(ids))
		for i, id := range ids {
			es[i] = ended{sessionID: id}
		}
		if after, err = s.ending(ctx, tx, es); err != nil {
			return err
		}
		return q.PurgeExpiredSessions(ctx, now)
	})
	if err != nil {
		return err
	}
	s.finish(after)
	return nil
}

// newToken returns a fresh token and its stored hash.
func newToken() (string, []byte) {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand.Read never fails (Go 1.24+)
	t := base64.RawURLEncoding.EncodeToString(b)
	return t, hashToken(t)
}

func hashToken(t string) []byte {
	h := sha256.Sum256([]byte(t))
	return h[:]
}

// WellFormedToken reports whether t has the shape of a token this service
// issues (43 base64url characters, no padding), so callers can refuse
// anything else before it reaches a lookup.
func WellFormedToken(t string) bool { return wellFormedToken(t) }

// wellFormedToken rejects anything that cannot be one of our tokens before
// it reaches the database.
func wellFormedToken(t string) bool {
	if len(t) != 43 {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(t)
	return err == nil
}

func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
