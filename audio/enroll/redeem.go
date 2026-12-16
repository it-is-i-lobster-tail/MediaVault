package enroll

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
)

// MaxRedeemBody bounds the redeem request body.
const MaxRedeemBody = 16 << 10

// RedeemPath is the only route of the enrollment listener.
const RedeemPath = "/v1/enrollments/redeem"

// RedeemRequest is the body of POST /v1/enrollments/redeem.
type RedeemRequest struct {
	Code   string `json:"code"`
	CSRPEM string `json:"csr_pem"`
}

// RedeemResponse is returned with 201 on first redemption and 200 when the
// same key retries the same code before it expires.
type RedeemResponse struct {
	DeviceID            string `json:"device_id"`
	AccountID           string `json:"account_id"`
	DeviceURI           string `json:"device_uri"`
	CertificateChainPEM string `json:"certificate_chain_pem"` // leaf then issuing intermediate
	ServerCAPEM         string `json:"server_ca_pem"`         // server root to pin for the main listener
	APIAddress          string `json:"api_address"`
	ServerName          string `json:"server_name"`
	NotAfter            int64  `json:"not_after"` // unix seconds
}

var (
	errRefused     = core.Problem{Status: 403, Code: "enrollment_refused"}
	errRateLimited = core.Problem{Status: 429, Code: "rate_limited"}
	errBadCSR      = core.Problem{Status: 400, Code: "invalid_csr"}
	errIssuer      = core.Problem{Status: 503, Code: "issuer_unavailable"}
)

// RedeemHandler serves the enrollment listener: exactly POST RedeemPath;
// every other method or path is 404.
func (m *Module) RedeemHandler() http.Handler {
	s := m.app.C.EnrollmentSettings()
	lim := newIPLimiter(s.PerIPPerMinute, s.IPFailureLimit)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Request-ID", core.NewID())
		if r.Method != http.MethodPost || r.URL.Path != RedeemPath || r.URL.RawQuery != "" {
			core.WriteError(w, core.ErrNotFound)
			return
		}
		ip, _, e := net.SplitHostPort(r.RemoteAddr)
		if e != nil {
			ip = r.RemoteAddr
		}
		status, e := m.redeem(w, r, ip, lim)
		if e != nil {
			core.WriteError(w, e)
		}
		m.app.Log.Info("enrollment_redeem", "status", status)
	})
}

func (m *Module) redeem(w http.ResponseWriter, r *http.Request, ip string, lim *ipLimiter) (int, error) {
	now := m.Now()
	if !lim.allow(ip, now) {
		return 429, errRateLimited
	}
	refuse := func(e core.Problem) (int, error) {
		lim.fail(ip, now)
		return e.Status, e
	}
	var v RedeemRequest
	if e := core.Decode(http.MaxBytesReader(w, r.Body, MaxRedeemBody), &v, MaxRedeemBody); e != nil {
		return refuse(core.ErrInvalid)
	}
	code, ok := NormalizeCode(v.Code)
	if !ok {
		return refuse(errRefused)
	}
	req, e := ParseCSR(v.CSRPEM, true)
	if e != nil || m.mat().forbiddenKey(req.Fingerprint) {
		return refuse(errBadCSR)
	}
	// Proof of possession bound to the code: the new key signed the code.
	if !codeMatches(code, HashCode(req.Challenge)) {
		return refuse(errRefused)
	}
	out, created, e := m.consume(r.Context(), code, req, now)
	var p core.Problem
	if errors.As(e, &p) && p.Status == 403 {
		return refuse(p)
	}
	if e != nil {
		return 500, e
	}
	status := 200
	if created {
		status = 201
	}
	core.JSON(w, status, out)
	return status, nil
}

// consume redeems code for req in one transaction: it consumes the code,
// creates the device, binds the key to the account and stores the issued
// chain. A failed secret, a different key on a redeemed code and attempts on
// locked, cancelled or expired codes are all errRefused.
func (m *Module) consume(ctx context.Context, code string, req *Request, now time.Time) (RedeemResponse, bool, error) {
	var out RedeemResponse
	var created bool
	var refused bool
	settings := m.app.C.EnrollmentSettings()
	mat := m.mat()
	e := m.app.Write(ctx, func(tx *sql.Tx) error {
		var id, account, uri, hash, state, fp, chain, did string
		var expires, notAfter int64
		var failures int
		e := tx.QueryRowContext(ctx, `SELECT id,account_id,device_uri,code_hash,expires,state,failures,coalesce(fingerprint,''),coalesce(chain_pem,''),coalesce(device_id,''),coalesce(not_after,0)
 FROM enrollments WHERE selector=?`, Selector(code)).Scan(&id, &account, &uri, &hash, &expires, &state, &failures, &fp, &chain, &did, &notAfter)
		// Every refusal costs one single-row UPDATE, so an unknown selector
		// is not distinguishable by timing from a known one with a wrong
		// secret.
		miss := func() error {
			refused = true
			_, e := tx.ExecContext(ctx, "UPDATE enrollment_misses SET n=n+1 WHERE id=1")
			return e
		}
		if errors.Is(e, sql.ErrNoRows) {
			return miss()
		}
		if e != nil {
			return e
		}
		fail := func() error {
			refused = true
			failures++
			next := state
			if state == "pending" && failures >= settings.MaxFailures {
				next = "locked"
			}
			if _, e := tx.ExecContext(ctx, "UPDATE enrollments SET failures=?, state=? WHERE id=?", failures, next, id); e != nil {
				return e
			}
			if next == "locked" && state != "locked" {
				return core.Audit(ctx, tx, core.NewID(), "enrollment:"+id, "enrollment-locked", id)
			}
			return nil
		}
		if !codeMatches(code, hash) {
			return fail()
		}
		if state == "redeemed" {
			if now.Unix() < expires && fp == req.Fingerprint && chain != "" {
				// A replay returns the stored chain only while the device it
				// created is still active and its account enabled.
				var live int
				if e := tx.QueryRowContext(ctx, `SELECT count(*) FROM devices d LEFT JOIN account_profiles p ON p.account_id=d.account_id
 WHERE d.id=? AND d.active=1 AND coalesce(p.disabled,0)=0`, did).Scan(&live); e != nil {
					return e
				}
				if live != 1 {
					return miss()
				}
				out = RedeemResponse{DeviceID: did, AccountID: account, DeviceURI: uri, CertificateChainPEM: chain, NotAfter: notAfter}
				return nil
			}
			return fail()
		}
		if state != "pending" || now.Unix() >= expires {
			return miss()
		}
		var role string
		var disabled bool
		if e := tx.QueryRowContext(ctx, "SELECT a.role,coalesce(p.disabled,0) FROM accounts a LEFT JOIN account_profiles p ON p.account_id=a.id WHERE a.id=?", account).Scan(&role, &disabled); e != nil {
			return e
		}
		// A device whose certificate expired is unenrolled: a new code for its
		// label replaces it. A device that may still authenticate blocks it.
		var busy int
		if e := tx.QueryRowContext(ctx, "SELECT count(*) FROM devices d LEFT JOIN device_state s ON s.device_id=d.id WHERE d.uri=? AND d.active=1 AND "+unexpired, uri, now.Unix()).Scan(&busy); e != nil {
			return e
		}
		if busy == 0 && role == "listener" && !disabled {
			res, e := tx.ExecContext(ctx, "UPDATE devices SET active=0 WHERE uri=? AND active=1 AND account_id=?", uri, account)
			if e != nil {
				return e
			}
			if n, _ := res.RowsAffected(); n > 0 {
				if e = core.Audit(ctx, tx, core.NewID(), "enrollment:"+id, "expired-device-replaced", uri); e != nil {
					return e
				}
			}
		}
		used, e := core.KeyInUse(ctx, tx, req.Fingerprint)
		if e != nil {
			return e
		}
		if role != "listener" || disabled || busy != 0 || used {
			return fail()
		}
		if mat.issuer == nil {
			return errIssuer
		}
		pem, leaf, e := mat.issuer.IssueDevice(req.PublicKey, uri, time.Duration(settings.LeafValidityDays)*24*time.Hour, now)
		if e != nil {
			return errIssuer
		}
		did = core.NewID()
		if e = core.InsertDevice(ctx, tx, did, uri, req.Fingerprint, account, "enrollment"); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, "UPDATE device_state SET not_after=? WHERE device_id=?", leaf.NotAfter.Unix(), did); e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, "UPDATE enrollments SET state='redeemed', device_id=?, fingerprint=?, chain_pem=?, not_after=?, redeemed=? WHERE id=? AND state='pending'",
			did, req.Fingerprint, string(pem), leaf.NotAfter.Unix(), now.Unix(), id); e != nil {
			return e
		}
		if e = core.Audit(ctx, tx, core.NewID(), "enrollment:"+id, "enrollment-redeemed", did); e != nil {
			return e
		}
		out = RedeemResponse{DeviceID: did, AccountID: account, DeviceURI: uri, CertificateChainPEM: string(pem), NotAfter: leaf.NotAfter.Unix()}
		created = true
		return nil
	})
	if e != nil {
		return out, false, e
	}
	if refused {
		return out, false, errRefused
	}
	out.ServerCAPEM, out.APIAddress, out.ServerName = string(mat.rootPEM), settings.APIAddress, m.app.C.ServerName
	return out, created, nil
}
