package core

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

// EnrollmentSchema is core migration 3. Side tables keep the positional
// INSERTs of the baseline accounts/devices tables valid.
//
//   - account_profiles: display name and disabled flag of an account. A
//     missing row means enabled with no display name.
//   - device_state: creation, last use, presented certificate expiry and the
//     pending renewal binding (next_fingerprint) of a device. The pending key
//     authenticates as the same device; on its first use it replaces
//     devices.fingerprint. The old key stops working then, or once
//     next_created is older than the renewal grace period.
//   - enrollments: one-time codes. selector is public (it identifies the
//     enrollment for failure counting); code_hash is SHA-256 over the whole
//     code. A redeemed enrollment keeps the issued chain so the same key can
//     retry until expiry and receive the same certificate.
const EnrollmentSchema = `
CREATE TABLE account_profiles(account_id TEXT PRIMARY KEY REFERENCES accounts, display_name TEXT NOT NULL DEFAULT '', disabled INTEGER NOT NULL DEFAULT 0 CHECK(disabled IN (0,1)), created INTEGER NOT NULL DEFAULT 0);
CREATE TABLE device_state(device_id TEXT PRIMARY KEY REFERENCES devices, created INTEGER NOT NULL DEFAULT 0, last_seen INTEGER, not_after INTEGER, source TEXT NOT NULL DEFAULT 'manual' CHECK(source IN ('manual','enrollment')), next_fingerprint TEXT UNIQUE, next_created INTEGER, next_not_after INTEGER);
CREATE TABLE enrollments(id TEXT PRIMARY KEY, account_id TEXT NOT NULL REFERENCES accounts, device_uri TEXT NOT NULL, selector TEXT NOT NULL UNIQUE, code_hash TEXT NOT NULL, created INTEGER NOT NULL, expires INTEGER NOT NULL, created_by TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('pending','redeemed','cancelled','locked')), failures INTEGER NOT NULL DEFAULT 0,
 device_id TEXT REFERENCES devices, fingerprint TEXT, chain_pem TEXT, not_after INTEGER, redeemed INTEGER);
CREATE INDEX enrollments_account ON enrollments(account_id);
`

// Enrollment defaults and bounds.
const (
	DefaultCodeTTLSeconds    = 600
	DefaultLeafValidityDays  = 90
	DefaultRenewalGraceHours = 24
	DefaultMaxFailures       = 5
	DefaultPerIPPerMinute    = 10
	DefaultIPFailureLimit    = 20
)

// EnrollmentConfig is the "enrollment" section of the API configuration.
type EnrollmentConfig struct {
	Listen            string `json:"listen"`              // enrollment listener bind address
	EnrollAddress     string `json:"enroll_address"`      // host:port phones dial to redeem (QR e=)
	APIAddress        string `json:"api_address"`         // host:port of the main listener (QR a=)
	CodeTTLSeconds    int    `json:"code_ttl_seconds"`    // default 600 (60–3600)
	LeafValidityDays  int    `json:"leaf_validity_days"`  // default 90 (1–397); capped by the intermediate
	RenewalGraceHours int    `json:"renewal_grace_hours"` // default 24 (1–720)
	MaxFailures       int    `json:"max_failures"`        // per enrollment before lockout, default 5 (1–20)
	PerIPPerMinute    int    `json:"per_ip_per_minute"`   // redeem requests per source IP per minute, default 10 (1–600)
	IPFailureLimit    int    `json:"ip_failure_limit"`    // failures per source IP per 15 minutes before a block, default 20 (1–1000)
}

// EnrollmentSettings returns the enrollment section with defaults applied
// (all defaults, with empty addresses, when the section is absent).
func (c Config) EnrollmentSettings() EnrollmentConfig {
	var e EnrollmentConfig
	if c.Enrollment != nil {
		e = *c.Enrollment
	}
	def := func(v *int, d int) {
		if *v == 0 {
			*v = d
		}
	}
	def(&e.CodeTTLSeconds, DefaultCodeTTLSeconds)
	def(&e.LeafValidityDays, DefaultLeafValidityDays)
	def(&e.RenewalGraceHours, DefaultRenewalGraceHours)
	def(&e.MaxFailures, DefaultMaxFailures)
	def(&e.PerIPPerMinute, DefaultPerIPPerMinute)
	def(&e.IPFailureLimit, DefaultIPFailureLimit)
	return e
}

// ValidAddress reports a host:port that can ride in the QR payload unescaped.
func ValidAddress(s string) bool {
	h, p, e := net.SplitHostPort(s)
	if e != nil || h == "" || len(s) > 255 {
		return false
	}
	n, e := strconv.Atoi(p)
	if e != nil || n < 1 || n > 65535 || strconv.Itoa(n) != p {
		return false
	}
	return strings.Trim(h, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789.-:") == ""
}

func (c Config) validateEnrollment() error {
	if c.Enrollment == nil {
		return nil
	}
	e := c.EnrollmentSettings()
	in := func(v, lo, hi int) bool { return v >= lo && v <= hi }
	if _, _, err := net.SplitHostPort(e.Listen); err != nil || e.Listen == c.Listen || !ValidAddress(e.EnrollAddress) || !ValidAddress(e.APIAddress) ||
		!in(e.CodeTTLSeconds, 60, 3600) || !in(e.LeafValidityDays, 1, 397) || !in(e.RenewalGraceHours, 1, 720) || !in(e.MaxFailures, 1, 20) ||
		!in(e.PerIPPerMinute, 1, 600) || !in(e.IPFailureLimit, 1, 1000) {
		return errors.New("invalid enrollment configuration")
	}
	return nil
}

// SetClientTrust installs the main listener's client trust. With trust set,
// a listener-root chain authenticates only listener devices and an
// operator-root chain only operators; without it (tests), the database role
// alone decides, as with the legacy shared client root.
func (a *App) SetClientTrust(t *transport.ClientTrust) { a.trust.Store(t) }

// EnabledModules lists the names of modules taking part in routing.
func (a *App) EnabledModules() []string {
	var out []string
	for _, m := range a.modules {
		if enabled(m) {
			out = append(out, m.Name())
		}
	}
	return out
}

// RevokeAccess runs fn, a write that removes access, under the stream
// admission lock, then cancels the active streams of the devices fn returns.
func (a *App) RevokeAccess(ctx context.Context, fn func(tx *sql.Tx) ([]string, error)) error {
	a.streams.Lock()
	defer a.streams.Unlock()
	var devices []string
	if e := a.Write(ctx, func(tx *sql.Tx) error {
		var e error
		devices, e = fn(tx)
		return e
	}); e != nil {
		return e
	}
	for _, d := range devices {
		for _, cancel := range a.active[d] {
			cancel()
		}
	}
	return nil
}

// seenInterval throttles last_seen writes per device.
const seenInterval = 5 * time.Minute

// touch records last use and the presented certificate's expiry, at most
// once per seenInterval per device. Failures are ignored: it is bookkeeping.
func (a *App) touch(ctx context.Context, p Principal, now time.Time) {
	a.seenMu.Lock()
	last, ok := a.seen[p.DeviceID]
	if ok && now.Sub(last) < seenInterval {
		a.seenMu.Unlock()
		return
	}
	if len(a.seen) > 8192 {
		clear(a.seen)
	}
	a.seen[p.DeviceID] = now
	a.seenMu.Unlock()
	_ = a.Write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, `INSERT INTO device_state(device_id,last_seen,not_after) VALUES(?,?,?)
 ON CONFLICT(device_id) DO UPDATE SET last_seen=excluded.last_seen, not_after=excluded.not_after`, p.DeviceID, now.Unix(), p.Expiry.Unix())
		return e
	})
}

// activateRenewal makes a pending renewal key the device's binding on its
// first use; the previous key stops authenticating.
func (a *App) activateRenewal(ctx context.Context, p Principal, fp string) error {
	return a.Write(ctx, func(tx *sql.Tx) error {
		// Idempotent: when several requests race as the first use of the
		// renewed key, the first one activates it and the others find it
		// already current (the writer serializes the transactions).
		var current string
		if e := tx.QueryRowContext(ctx, "SELECT fingerprint FROM devices WHERE id=? AND active=1", p.DeviceID).Scan(&current); e != nil {
			if errors.Is(e, sql.ErrNoRows) {
				return Problem{403, "device_denied"}
			}
			return e
		}
		if current == fp {
			return nil
		}
		// The key being replaced joins the key history first; if the binding
		// below does not change, the transaction rolls this back too.
		if e := RetireKey(ctx, tx, p.DeviceID, "(SELECT fingerprint FROM devices WHERE id=? AND active=1)", p.DeviceID); e != nil {
			return e
		}
		res, e := tx.ExecContext(ctx, `UPDATE devices SET fingerprint=? WHERE id=? AND active=1 AND EXISTS(SELECT 1 FROM device_state WHERE device_id=devices.id AND next_fingerprint=?)`, fp, p.DeviceID, fp)
		if e != nil {
			return e
		}
		if n, e := res.RowsAffected(); e != nil || n != 1 {
			return orProblem(e, Problem{403, "device_denied"})
		}
		if _, e = tx.ExecContext(ctx, `UPDATE device_state SET not_after=next_not_after, next_fingerprint=NULL, next_created=NULL, next_not_after=NULL, next_chain_pem=NULL WHERE device_id=?`, p.DeviceID); e != nil {
			return e
		}
		return Audit(ctx, tx, NewID(), p.AccountID, "renewal-activated", p.DeviceID)
	})
}

// IsOperatorURI reports a URI an operator binding may use: the operator or
// console form, or the legacy device form of deployments that predate root
// separation.
func IsOperatorURI(uri string) bool {
	return transport.IsOperatorIdentity(uri) || transport.IsDevice(uri)
}

// insertDevice binds a key to an account as a new active device. The
// fingerprint must not be any device's current or pending key.
func insertDevice(ctx context.Context, tx *sql.Tx, id, uri, fp, account, source string) error {
	if used, e := KeyInUse(ctx, tx, fp); e != nil || used {
		return orProblem(e, Problem{409, "device_already_registered"})
	}
	if _, e := tx.ExecContext(ctx, "INSERT INTO devices(id,uri,fingerprint,account_id,active) VALUES(?,?,?,?,1)", id, uri, fp, account); e != nil {
		return e
	}
	_, e := tx.ExecContext(ctx, "INSERT INTO device_state(device_id,created,source) VALUES(?,?,?)", id, time.Now().Unix(), source)
	return e
}

// InsertDevice is insertDevice for packages that create devices in their own
// write transaction (enrollment redemption).
func InsertDevice(ctx context.Context, tx *sql.Tx, id, uri, fp, account, source string) error {
	return insertDevice(ctx, tx, id, uri, fp, account, source)
}

// KeyInUse reports whether fp is any device's current or pending key, or a
// key some device used before (retired_keys): a key is never bound twice.
func KeyInUse(ctx context.Context, q RowQuery, fp string) (bool, error) {
	var n int
	e := q.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM devices WHERE fingerprint=?)+(SELECT count(*) FROM device_state WHERE next_fingerprint=?)+(SELECT count(*) FROM retired_keys WHERE fingerprint=?)", fp, fp, fp).Scan(&n)
	return n != 0, e
}

// RetiredKeysSchema is the key history: every key that stopped being a
// device's binding (replaced by an activated renewal) or a pending renewal
// key that lapsed unused and was replaced. KeyInUse consults it, so a renewal
// or enrollment can never bring a previously issued key back (409
// key_not_fresh on renewal).
const RetiredKeysSchema = `
CREATE TABLE retired_keys(fingerprint TEXT PRIMARY KEY, device_id TEXT NOT NULL, retired INTEGER NOT NULL);
`

// RetireKey records the fingerprint selected by fpExpr (a SQL expression,
// with its arguments) as retired for device. A NULL fingerprint (nothing
// selected) records nothing; a key already in the history keeps its row.
func RetireKey(ctx context.Context, tx *sql.Tx, device, fpExpr string, args ...any) error {
	_, e := tx.ExecContext(ctx, "INSERT OR IGNORE INTO retired_keys(fingerprint,device_id,retired) SELECT fp,?,? FROM (SELECT "+fpExpr+" AS fp) WHERE fp IS NOT NULL",
		append([]any{device, time.Now().Unix()}, args...)...)
	return e
}

// EnrollmentSchemaV4 stores the pending renewal's chain (for idempotent
// replay) and a single counter row that refused redemptions with an unknown
// selector update, so they cost the same write as a wrong secret.
const EnrollmentSchemaV4 = `
ALTER TABLE device_state ADD COLUMN next_chain_pem TEXT;
CREATE TABLE enrollment_misses(id INTEGER PRIMARY KEY CHECK(id=1), n INTEGER NOT NULL DEFAULT 0);
INSERT INTO enrollment_misses VALUES(1,0);
`

// orProblem returns e if set, else p. WriteError recognises only a bare
// Problem, so a Problem must never be wrapped.
func orProblem(e error, p Problem) error {
	if e != nil {
		return e
	}
	return p
}

// OrProblem is orProblem for modules.
func OrProblem(e error, p Problem) error { return orProblem(e, p) }
