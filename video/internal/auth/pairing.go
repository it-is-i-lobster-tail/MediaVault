package auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth/authdb"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/db"
)

// Device pairing (a TV signs in with a code shown on screen, approved on a
// signed-in device).
const (
	// PairTTL is how long a pairing waits for approval.
	PairTTL = 10 * time.Minute
	// PairInterval is the default (and minimum advertised) poll interval.
	PairInterval = 5 * time.Second
	// maxLivePairings bounds the table against a flood of public starts;
	// maxLivePerRequester keeps one network from taking all of it.
	maxLivePairings = 10000
	// maxLivePerRequester bounds the live rows one network (an IPv4
	// address or an IPv6 /56, see requesterOf) may hold in each public
	// table (pairings, passkey sign-in ceremonies), so that one network
	// cannot fill a table and lock everyone else out. Behind a proxy that
	// is not in CUEMARKD_TRUSTED_PROXIES every client looks like the proxy,
	// so these 20 are the whole server's.
	maxLivePerRequester = 20
	// userCodeAlphabet has no vowels (no words) and none of 0/O, 1/I/L,
	// 5/S, 2/Z, 8/B look-alikes.
	userCodeAlphabet = "CDFGHJKMNPQRTVWX"
)

// requesterOf is the network a request came from, as the live-row caps
// group requests: an IPv4 address, an IPv6 /56 (what an ISP commonly
// delegates to one customer, so one home cannot take more by using more
// of its prefix), "" when the address is unknown.
func requesterOf(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ""
	}
	a = a.Unmap().WithZone("")
	if a.Is6() {
		p, _ := a.Prefix(56)
		return p.String()
	}
	return a.String()
}

// Pairing states the TV sees.
const (
	PairPending  = "pending"
	PairApproved = "approved"
	PairDenied   = "denied"
	PairExpired  = "expired"
)

// PairStart is what the TV shows and keeps.
type PairStart struct {
	DeviceCode string // secret: kept by the TV, sent only in poll bodies
	UserCode   string // XXXX-XXXX, shown on screen
	ExpiresIn  time.Duration
	Interval   time.Duration
}

// PairPoll is a poll's answer: Status, and Tokens when approved (delivered
// once; the pairing is deleted in the same transaction).
type PairPoll struct {
	Status string
	Tokens TokenSet
}

// PairRequest is a pending pairing as an approver sees it: what the
// device says it is, and where and when the request came from, so the
// approver can tell their own TV from someone else's request.
type PairRequest struct {
	DeviceName     string
	DevicePlatform string
	AppVersion     string
	RequestedIP    string
	RequestedAt    int64
	ExpiresAt      int64
}

// newUserCode draws 8 characters uniformly (16 symbols: a byte's low
// nibble, no bias) as XXXX-XXXX.
func newUserCode() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	out := make([]byte, 0, 9)
	for i, v := range b {
		if i == 4 {
			out = append(out, '-')
		}
		out = append(out, userCodeAlphabet[v&0x0f])
	}
	return string(out)
}

// normalizeUserCode upper-cases, drops spaces and dashes, and checks the
// alphabet; it returns the canonical XXXX-XXXX form.
func normalizeUserCode(s string) (string, bool) {
	if len(s) > 32 {
		return "", false
	}
	var c []byte
	for _, r := range strings.ToUpper(s) {
		switch {
		case r == '-' || r == ' ':
		case r < 0x80 && strings.IndexByte(userCodeAlphabet, byte(r)) >= 0:
			c = append(c, byte(r))
		default:
			return "", false
		}
	}
	if len(c) != 8 {
		return "", false
	}
	return string(c[:4]) + "-" + string(c[4:]), true
}

func deviceCodeHash(code string) ([]byte, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(code)
	if err != nil || len(raw) != 32 {
		return nil, false
	}
	return hashToken(code), true
}

// PairStart opens a pairing for a TV with the device details it will sign
// in as.
func (s *Service) PairStart(ctx context.Context, d DeviceParams, ip string) (PairStart, error) {
	if err := d.clean(); err != nil {
		return PairStart{}, err
	}
	dc, dh := newToken()
	now := s.nowMS()
	req := requesterOf(ip)
	var uc string
	err := db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		q := s.q.WithTx(tx)
		if err := q.PurgeExpiredPairings(ctx, now); err != nil {
			return err
		}
		n, err := q.CountLivePairingsFrom(ctx, authdb.CountLivePairingsFromParams{Requester: req, ExpiresAt: now})
		if err != nil {
			return err
		}
		if n >= maxLivePerRequester {
			return &RateLimitedError{RetryAfter: time.Minute}
		}
		if n, err = q.CountLivePairings(ctx, now); err != nil {
			return err
		}
		if n >= maxLivePairings {
			return &RateLimitedError{RetryAfter: time.Minute}
		}
		// A user code collision (1 in 2^32 per live pairing) is retried,
		// each try under a savepoint: on Postgres a failed statement ends
		// the transaction unless rolled back to one.
		for range 5 {
			uc = newUserCode()
			if _, err := tx.ExecContext(ctx, `SAVEPOINT pair_insert`); err != nil {
				return err
			}
			err = q.InsertPairing(ctx, authdb.InsertPairingParams{
				ID: db.NewID(), DeviceCodeHash: dh, UserCodeHmac: s.mac("pair", uc),
				DeviceName: d.Name, DevicePlatform: d.Platform, AppVersion: d.AppVersion, RequestedIp: ip, Requester: req,
				CreatedAt: now, ExpiresAt: now + PairTTL.Milliseconds(),
			})
			if !db.IsUniqueViolation(err) {
				return err
			}
			if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT pair_insert`); err != nil {
				return err
			}
		}
		return err
	})
	if err != nil {
		var rl *RateLimitedError
		if errors.As(err, &rl) {
			return PairStart{}, err
		}
		return PairStart{}, fmt.Errorf("auth: pair start: %w", err)
	}
	return PairStart{DeviceCode: dc, UserCode: uc, ExpiresIn: PairTTL, Interval: s.cfg.PairInterval}, nil
}

// PairPoll answers a TV's poll. A malformed device code is
// ErrBadDeviceCode; an unknown one (never issued, expired and swept, or
// already delivered) is "expired". Polling sooner than the interval after
// the previous poll is a *RateLimitedError. Approved delivers the tokens
// and deletes the pairing, so they are delivered once.
func (s *Service) PairPoll(ctx context.Context, deviceCode, ip string) (PairPoll, error) {
	h, ok := deviceCodeHash(deviceCode)
	if !ok {
		return PairPoll{}, ErrBadDeviceCode
	}
	var (
		res      PairPoll
		rl       *RateLimitedError
		replaced []ended
		after    []func()
	)
	err := s.txq(ctx, func(q *authdb.Queries, tx *sql.Tx) error {
		res, rl = PairPoll{}, nil
		now := s.nowMS()
		p, err := q.GetPairingByDeviceCode(ctx, h)
		if errors.Is(err, sql.ErrNoRows) {
			res.Status = PairExpired
			return nil
		}
		if err != nil {
			return err
		}
		if p.ExpiresAt <= now {
			res.Status = PairExpired
			_, err := q.DeletePairing(ctx, p.ID)
			return err
		}
		if wait := p.LastPollAt + s.cfg.PairInterval.Milliseconds() - now; p.LastPollAt != 0 && wait > 0 {
			rl = &RateLimitedError{RetryAfter: max(time.Second, (time.Duration(wait) * time.Millisecond).Round(time.Second))}
			return nil
		}
		switch p.State {
		case PairDenied:
			res.Status = PairDenied
			_, err := q.DeletePairing(ctx, p.ID)
			return err
		case PairApproved:
			if _, err := q.DeletePairing(ctx, p.ID); err != nil {
				return err
			}
			u, err := q.GetUser(ctx, p.UserID.String)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && u.Disabled != 0) {
				res.Status = PairDenied
				return nil
			}
			if err != nil {
				return err
			}
			d := DeviceParams{Name: p.DeviceName, Platform: p.DevicePlatform, AppVersion: p.AppVersion}
			if res.Tokens, replaced, after, err = s.startSession(ctx, q, tx, u.ID, d, ip, SignInPairing); err != nil {
				return err
			}
			res.Status = PairApproved
			return nil
		default:
			res.Status = PairPending
			return q.TouchPairingPoll(ctx, authdb.TouchPairingPollParams{LastPollAt: now, ID: p.ID})
		}
	})
	if err != nil {
		return PairPoll{}, fmt.Errorf("auth: pair poll: %w", err)
	}
	if rl != nil {
		return PairPoll{}, rl
	}
	s.finish(after, replaced...)
	return res, nil
}

// ipKeyString is IPKey for an address in text form (as the session code
// stores it); an unparsable one shares a single key.
func ipKeyString(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return "ip:?"
	}
	return IPKey(a)
}

// pairGuessAllKey is the one key of the all-callers wrong-code limiter.
const pairGuessAllKey = "all"

// guessAllowed checks the wrong-code limits for the caller, before a lookup.
func (s *Service) guessAllowed(userID, ip string) error {
	if err := s.cfg.CodeLimits.PairGuessUser.Check("user:" + userID); err != nil {
		return err
	}
	if err := s.cfg.CodeLimits.PairGuessIP.Check(ipKeyString(ip)); err != nil {
		return err
	}
	return s.cfg.CodeLimits.PairGuessAll.Check(pairGuessAllKey)
}

// wrongGuess spends a token of the caller's wrong-code budgets and of the
// all-callers one, which bounds guessing by many accounts on many
// networks together. Only callers are limited; the pairing itself is never
// killed by guesses.
func (s *Service) wrongGuess(userID, ip string) {
	_ = s.cfg.CodeLimits.PairGuessUser.Allow("user:" + userID)
	_ = s.cfg.CodeLimits.PairGuessIP.Allow(ipKeyString(ip))
	_ = s.cfg.CodeLimits.PairGuessAll.Allow(pairGuessAllKey)
}

// pendingPairing finds the live pending pairing for a user code, counting a
// miss against the caller.
func (s *Service) pendingPairing(ctx context.Context, p Principal, code, ip string) (authdb.Pairing, error) {
	if err := s.guessAllowed(p.UserID, ip); err != nil {
		return authdb.Pairing{}, err
	}
	uc, ok := normalizeUserCode(code)
	if !ok {
		s.wrongGuess(p.UserID, ip)
		return authdb.Pairing{}, ErrBadPairingCode
	}
	row, err := s.q.GetPairingByUserCode(ctx, s.mac("pair", uc))
	if err == nil && (row.State != PairPending || row.ExpiresAt <= s.nowMS()) {
		err = sql.ErrNoRows
	}
	if errors.Is(err, sql.ErrNoRows) {
		s.wrongGuess(p.UserID, ip)
		return authdb.Pairing{}, ErrBadPairingCode
	}
	if err != nil {
		return authdb.Pairing{}, fmt.Errorf("auth: pairing lookup: %w", err)
	}
	return row, nil
}

// PairLookup shows the signed-in caller what a user code would approve.
func (s *Service) PairLookup(ctx context.Context, p Principal, code, ip string) (PairRequest, error) {
	row, err := s.pendingPairing(ctx, p, code, ip)
	if err != nil {
		return PairRequest{}, err
	}
	return PairRequest{DeviceName: row.DeviceName, DevicePlatform: row.DevicePlatform, AppVersion: row.AppVersion,
		RequestedIP: row.RequestedIp, RequestedAt: row.CreatedAt, ExpiresAt: row.ExpiresAt}, nil
}

// PairDecide approves or denies a pending pairing. On approval the TV's
// next poll signs it in as a new device of the caller. A session that was
// itself signed in by pairing may deny but not approve
// (ErrPairedApprover): a paired TV must not mint further devices. Any
// signed-in user who knows a code may deny it; wrong codes count against
// the caller either way.
func (s *Service) PairDecide(ctx context.Context, p Principal, code string, approve bool, ip string) error {
	if approve && p.SignInMethod == SignInPairing {
		return ErrPairedApprover
	}
	row, err := s.pendingPairing(ctx, p, code, ip)
	if err != nil {
		return err
	}
	state := PairDenied
	if approve {
		state = PairApproved
	}
	var n int64
	if err := s.tx(ctx, func(q *authdb.Queries) (err error) {
		n, err = q.DecidePairing(ctx, authdb.DecidePairingParams{
			State: state, UserID: sql.NullString{String: p.UserID, Valid: true}, ID: row.ID, Now: s.nowMS(),
		})
		return err
	}); err != nil {
		return fmt.Errorf("auth: pairing decision: %w", err)
	}
	if n == 0 {
		return ErrBadPairingCode // decided or expired meanwhile
	}
	s.log.InfoContext(ctx, "auth: pairing "+state, "user_id", p.UserID, "device_platform", row.DevicePlatform)
	return nil
}
