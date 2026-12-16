package core

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

// Enrollment listener connection limits (cmd/neptone-api applies them;
// GET /v1/admin/security reports them).
const (
	EnrollMaxConns             = 32
	EnrollMaxNewConnsPerSecond = 8
	EnrollPerSourceConns       = 4
	EnrollPerSourceNewPerSec   = 4
	EnrollMaxSources           = 1024
)

// CertificateInfo is the public description of one server TLS certificate.
// It never carries key material.
type CertificateInfo struct {
	Role               string   `json:"role"`
	Subject            string   `json:"subject"`
	Issuer             string   `json:"issuer"`
	Names              []string `json:"names"`
	KeyAlgorithm       string   `json:"key_algorithm"`
	SignatureAlgorithm string   `json:"signature_algorithm"`
	NotBefore          int64    `json:"not_before"`
	NotAfter           int64    `json:"not_after"`
	SHA256             string   `json:"sha256"`
}

// DescribeCertificate summarises a certificate for operators.
func DescribeCertificate(role string, c *x509.Certificate) CertificateInfo {
	sum := sha256.Sum256(c.Raw)
	names := append([]string{}, c.DNSNames...)
	for _, u := range c.URIs {
		names = append(names, u.String())
	}
	return CertificateInfo{Role: role, Subject: c.Subject.String(), Issuer: c.Issuer.String(), Names: names, KeyAlgorithm: KeyAlgorithm(c),
		SignatureAlgorithm: c.SignatureAlgorithm.String(), NotBefore: c.NotBefore.Unix(), NotAfter: c.NotAfter.Unix(), SHA256: hex.EncodeToString(sum[:])}
}

// KeyAlgorithm names a certificate's public key algorithm and size.
func KeyAlgorithm(c *x509.Certificate) string {
	switch k := c.PublicKey.(type) {
	case *ecdsa.PublicKey:
		return "ECDSA " + k.Curve.Params().Name
	case *rsa.PublicKey:
		return "RSA " + strconv.Itoa(k.N.BitLen())
	case ed25519.PublicKey:
		return "Ed25519"
	}
	if transport.IsMLDSA65(c) {
		return "ML-DSA-65"
	}
	return c.PublicKeyAlgorithm.String()
}

// SetCertificates records the loaded TLS bundle's public certificates for
// GET /v1/admin/security; call it on load and after every rotation.
func (a *App) SetCertificates(list []transport.RoleCertificate) {
	out := make([]CertificateInfo, 0, len(list))
	for _, r := range list {
		out = append(out, DescribeCertificate(r.Role, r.Cert))
	}
	a.certs.Store(&out)
}

// AuditRefusal records a refused self-lockout or last-operator change in a
// transaction of its own (the refused one is rolled back) and returns e
// unchanged. Other errors are returned without an audit entry.
func (a *App) AuditRefusal(ctx context.Context, actor, target string, e error) error {
	var p Problem
	if !errors.As(e, &p) || p.Code != "self_lockout" && p.Code != "last_operator" {
		return e
	}
	op := "refused-self-lockout"
	if p.Code == "last_operator" {
		op = "refused-last-operator"
	}
	if err := a.Write(ctx, func(tx *sql.Tx) error { return Audit(ctx, tx, NewID(), actor, op, target) }); err != nil {
		a.Log.Error("audit_refusal_failed", "operation", op, "error", err.Error())
	}
	return e
}

// securityOps selects the audit operations GET /v1/admin/security lists.
const securityOps = `(operation IN ('revoke','enroll','bootstrap','enrollment-created','enrollment-redeemed','enrollment-locked',
 'certificate-renewed','certificate-renewal-refused','certificate-renewal-replayed','renewal-activated','renewal-pending-replaced','expired-device-replaced')
 OR operation LIKE 'refused-%' OR operation LIKE 'enrollment-cancelled%' OR operation LIKE 'restore-%' OR operation LIKE 'account-%disabled%')`

// securityWindow bounds how far back recent security events are searched.
const securityWindow = 90 * 24 * time.Hour

type securityDevice struct {
	DeviceID  string `json:"device_id"`
	AccountID string `json:"account_id"`
	URI       string `json:"uri"`
	Role      string `json:"role"`
	NotAfter  int64  `json:"not_after"`
}

type pendingRenewal struct {
	DeviceID        string `json:"device_id"`
	AccountID       string `json:"account_id"`
	URI             string `json:"uri"`
	IssuedAt        int64  `json:"issued_at"`
	NotAfter        int64  `json:"not_after"`
	CurrentNotAfter *int64 `json:"current_not_after"`
}

func (a *App) security(w http.ResponseWriter, r *http.Request, p Principal) error {
	if _, e := StrictQuery(r.URL.RawQuery); e != nil {
		return e
	}
	ctx, now := r.Context(), time.Now()
	certs := []CertificateInfo{}
	if c := a.certs.Load(); c != nil {
		certs = *c
	}
	type counts struct {
		Active      int `json:"active"`
		Listener    int `json:"listener"`
		Operator    int `json:"operator"`
		Console     int `json:"console"`
		Expired     int `json:"expired"`
		Expiring30d int `json:"expiring_30d"`
		NoExpiry    int `json:"unknown_expiry"`
		Revoked     int `json:"revoked"`
	}
	var c counts
	day30 := now.Add(30 * 24 * time.Hour).Unix()
	if e := a.rd.QueryRowContext(ctx, `SELECT
 coalesce(sum(d.active=1),0),
 coalesce(sum(d.active=1 AND a.role='listener'),0),
 coalesce(sum(d.active=1 AND a.role='operator' AND d.uri NOT LIKE 'urn:neptone:console:%'),0),
 coalesce(sum(d.active=1 AND d.uri LIKE 'urn:neptone:console:%'),0),
 coalesce(sum(d.active=1 AND s.not_after IS NOT NULL AND s.not_after<=?),0),
 coalesce(sum(d.active=1 AND s.not_after IS NOT NULL AND s.not_after>? AND s.not_after<=?),0),
 coalesce(sum(d.active=1 AND s.not_after IS NULL),0),
 coalesce(sum(d.active=0),0)
 FROM devices d JOIN accounts a ON a.id=d.account_id LEFT JOIN device_state s ON s.device_id=d.id`, now.Unix(), now.Unix(), day30).
		Scan(&c.Active, &c.Listener, &c.Operator, &c.Console, &c.Expired, &c.Expiring30d, &c.NoExpiry, &c.Revoked); e != nil {
		return e
	}
	soonest := []securityDevice{}
	rows, e := a.rd.QueryContext(ctx, `SELECT d.id,d.account_id,d.uri,a.role,s.not_after FROM devices d JOIN accounts a ON a.id=d.account_id JOIN device_state s ON s.device_id=d.id
 WHERE d.active=1 AND s.not_after IS NOT NULL ORDER BY s.not_after, d.id LIMIT 10`)
	if e != nil {
		return e
	}
	for rows.Next() {
		var v securityDevice
		if e = rows.Scan(&v.DeviceID, &v.AccountID, &v.URI, &v.Role, &v.NotAfter); e != nil {
			rows.Close()
			return e
		}
		soonest = append(soonest, v)
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return e
	}
	pending := []pendingRenewal{}
	rows, e = a.rd.QueryContext(ctx, `SELECT d.id,d.account_id,d.uri,coalesce(s.next_created,0),coalesce(s.next_not_after,0),s.not_after FROM devices d JOIN device_state s ON s.device_id=d.id
 WHERE d.active=1 AND s.next_fingerprint IS NOT NULL ORDER BY s.next_created DESC, d.id LIMIT 50`)
	if e != nil {
		return e
	}
	for rows.Next() {
		var v pendingRenewal
		if e = rows.Scan(&v.DeviceID, &v.AccountID, &v.URI, &v.IssuedAt, &v.NotAfter, &v.CurrentNotAfter); e != nil {
			rows.Close()
			return e
		}
		pending = append(pending, v)
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return e
	}
	es := a.C.EnrollmentSettings()
	enroll := map[string]any{
		"enabled": a.C.Enrollment != nil, "issuing_loaded": a.issuerExpiry.Load() > 0,
		"code_ttl_seconds": es.CodeTTLSeconds, "leaf_validity_days": es.LeafValidityDays, "renewal_grace_hours": es.RenewalGraceHours,
		"max_failures": es.MaxFailures, "per_ip_per_minute": es.PerIPPerMinute, "ip_failure_limit": es.IPFailureLimit,
		"max_connections": EnrollMaxConns, "max_new_connections_per_second": EnrollMaxNewConnsPerSecond,
		"per_source_connections": EnrollPerSourceConns, "per_source_new_connections_per_second": EnrollPerSourceNewPerSec,
	}
	var open, locked, misses int
	if e := a.rd.QueryRowContext(ctx, `SELECT coalesce(sum(state='pending' AND expires>?),0), coalesce(sum(state='locked'),0), (SELECT coalesce(max(n),0) FROM enrollment_misses) FROM enrollments`, now.Unix()).
		Scan(&open, &locked, &misses); e != nil {
		return e
	}
	enroll["open_enrollments"], enroll["locked_enrollments"], enroll["unknown_code_attempts"] = open, locked, misses
	type event struct {
		ID        string `json:"id"`
		Actor     string `json:"actor"`
		Operation string `json:"operation"`
		Target    string `json:"target"`
		CreatedAt string `json:"created_at"`
		Session   string `json:"console_session"`
	}
	events := []event{}
	rows, e = a.rd.QueryContext(ctx, `SELECT id,actor,operation,target,created,session FROM audit INDEXED BY audit_by_time
 WHERE created>=? AND `+securityOps+` ORDER BY created DESC, id DESC LIMIT 50`, now.Add(-securityWindow).Unix())
	if e != nil {
		return e
	}
	defer rows.Close()
	for rows.Next() {
		var v event
		var at int64
		if e = rows.Scan(&v.ID, &v.Actor, &v.Operation, &v.Target, &at, &v.Session); e != nil {
			return e
		}
		v.CreatedAt = time.Unix(at, 0).UTC().Format(time.RFC3339)
		events = append(events, v)
	}
	if e = rows.Err(); e != nil {
		return e
	}
	JSON(w, 200, map[string]any{"generated_at": now.Unix(), "certificates": certs, "devices": c, "soonest_expiries": soonest,
		"pending_renewals": pending, "enrollment": enroll, "events": events})
	return nil
}
