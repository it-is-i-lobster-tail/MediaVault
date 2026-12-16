package enroll

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

// Module registers account, enrollment and device administration, GET /v1/me
// and POST /v1/me/certificate on the main listener, and serves redemption on
// the enrollment listener (RedeemHandler). It owns no tables: they are core
// tables because the authentication middleware reads them.
type Module struct {
	app      *core.App
	material atomic.Pointer[material]
	// Now is the clock; tests replace it.
	Now func() time.Time
}

type material struct {
	issuer    *transport.Issuer
	rootPEM   []byte
	rootSHA   [32]byte
	forbidden map[string]bool // SPKI SHA-256 of server, root and issuing keys
}

// forbiddenKey reports a CSR key equal to the server leaf or chain, a
// configured root or the issuing intermediate.
func (mt *material) forbiddenKey(fp string) bool { return mt.forbidden[fp] }

func New() *Module { return &Module{Now: time.Now} }

func (m *Module) Name() string                 { return "enrollment" }
func (m *Module) Migrations() []core.Migration { return nil }
func (m *Module) Open(a *core.App) error       { m.app = a; return nil }

// App is the core the module was opened with.
func (m *Module) App() *core.App { return m.app }

// SetBundle installs the issuing intermediate (possibly nil) and server root
// from a validated TLS bundle; call it again after every rotation.
func (m *Module) SetBundle(b *transport.ServerBundle) {
	m.material.Store(&material{issuer: b.Issuer, rootPEM: b.ServerRootPEM(), rootSHA: b.ServerRootSHA256(), forbidden: b.ForbiddenKeys})
	var exp time.Time
	if b.Issuer != nil {
		exp = b.Issuer.NotAfter()
	}
	m.app.SetIssuerExpiry(exp)
	m.CheckIssuer()
}

// CheckIssuer updates the issuer gauges and warns when the intermediate has
// less remaining life than leaf_validity_days: leaves are capped at its
// notAfter, so new and renewed certificates come out shorter than
// configured. The server calls it on load, on rotation and daily.
//
// Gauges (in GET /v1/admin/metrics counters): enrollment_issuer_remaining_seconds
// (0 without an intermediate) and enrollment_issuer_short_lifetime (1 when
// the warning applies).
func (m *Module) CheckIssuer() {
	is := m.mat().issuer
	remaining, short := int64(0), uint64(0)
	if is != nil {
		remaining = int64(time.Until(is.NotAfter()).Seconds())
		leaf := time.Duration(m.app.C.EnrollmentSettings().LeafValidityDays) * 24 * time.Hour
		if time.Until(is.NotAfter()) < leaf {
			short = 1
			m.app.Log.Warn("issuing_intermediate_short_lifetime", "not_after", is.NotAfter().Unix(),
				"remaining_days", remaining/86400, "leaf_validity_days", m.app.C.EnrollmentSettings().LeafValidityDays)
		}
	}
	m.app.Metrics.Counter("enrollment_issuer_remaining_seconds").Store(uint64(max(remaining, 0)))
	m.app.Metrics.Counter("enrollment_issuer_short_lifetime").Store(short)
}

func (m *Module) mat() *material {
	if v := m.material.Load(); v != nil {
		return v
	}
	return &material{}
}

func (m *Module) Register(r *core.Router) {
	r.Handle("GET", "/admin/accounts", core.AdminOnly, m.listAccounts)
	r.Handle("POST", "/admin/accounts", core.AdminOnly, m.createAccount)
	r.Handle("GET", "/admin/accounts/{id}", core.AdminOnly, m.getAccount)
	r.Handle("PATCH", "/admin/accounts/{id}", core.AdminOnly, m.patchAccount)
	r.Handle("GET", "/admin/enrollments", core.AdminOnly, m.listEnrollments)
	r.Handle("POST", "/admin/enrollments", core.AdminOnly, m.createEnrollment)
	r.Handle("DELETE", "/admin/enrollments/{id}", core.AdminOnly, m.cancelEnrollment)
	r.Handle("GET", "/admin/devices", core.AdminOnly, m.listDevices)
	r.Handle("GET", "/me", core.Listener, m.me)
	r.Handle("POST", "/me/certificate", core.Listener, m.renew)
}

func validDisplayName(s string) bool {
	if s == "" || len(s) > 100 || strings.TrimSpace(s) != s {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return false
		}
	}
	return true
}

type account struct {
	ID            string   `json:"id"`
	DisplayName   string   `json:"display_name"`
	Role          string   `json:"role"`
	Disabled      bool     `json:"disabled"`
	Created       int64    `json:"created"`
	ActiveDevices int      `json:"active_devices"`
	Libraries     []string `json:"libraries"`
}

func (m *Module) accounts(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, where string, args ...any) ([]account, error) {
	rows, e := q.QueryContext(ctx, `SELECT a.id,coalesce(p.display_name,''),a.role,coalesce(p.disabled,0),coalesce(p.created,0),
 (SELECT count(*) FROM devices d WHERE d.account_id=a.id AND d.active=1),
 coalesce((SELECT group_concat(library_id,char(31)) FROM (SELECT library_id FROM grants g WHERE g.account_id=a.id ORDER BY library_id)),'')
 FROM accounts a LEFT JOIN account_profiles p ON p.account_id=a.id `+where+` ORDER BY coalesce(p.created,0),a.id LIMIT 1000`, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []account{}
	for rows.Next() {
		var a account
		var libs string
		if e = rows.Scan(&a.ID, &a.DisplayName, &a.Role, &a.Disabled, &a.Created, &a.ActiveDevices, &libs); e != nil {
			return nil, e
		}
		a.Libraries = []string{}
		if libs != "" {
			a.Libraries = strings.Split(libs, "\x1f")
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (m *Module) listAccounts(w http.ResponseWriter, r *http.Request, p core.Principal) error {
	out, e := m.accounts(r.Context(), m.app.Read(), "")
	if e != nil {
		return e
	}
	core.JSON(w, 200, map[string]any{"accounts": out})
	return nil
}

func (m *Module) createAccount(w http.ResponseWriter, r *http.Request, p core.Principal) error {
	var v struct {
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
	}
	if e := core.DecodeBody(r, &v); e != nil {
		return e
	}
	if v.ID == "" {
		v.ID = core.NewID()
	}
	if !core.LabelPattern.MatchString(v.ID) || !validDisplayName(v.DisplayName) {
		return core.ErrInvalid
	}
	ctx, now, aid := r.Context(), m.Now().Unix(), core.NewID()
	e := m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := core.Alive(ctx, tx, p); e != nil {
			return e
		}
		res, e := tx.ExecContext(ctx, "INSERT INTO accounts(id,role) VALUES(?,'listener') ON CONFLICT DO NOTHING", v.ID)
		if e != nil {
			return e
		}
		if n, e := res.RowsAffected(); e != nil || n != 1 {
			return core.OrProblem(e, core.Problem{Status: 409, Code: "account_exists"})
		}
		if _, e = tx.ExecContext(ctx, "INSERT INTO account_profiles(account_id,display_name,disabled,created) VALUES(?,?,0,?)", v.ID, v.DisplayName, now); e != nil {
			return e
		}
		return core.Audit(ctx, tx, aid, p.AccountID, "account-created", v.ID)
	})
	if e != nil {
		return e
	}
	core.JSON(w, 201, map[string]any{"account": account{ID: v.ID, DisplayName: v.DisplayName, Role: "listener", Created: now, Libraries: []string{}}, "audit_id": aid})
	return nil
}

func (m *Module) getAccount(w http.ResponseWriter, r *http.Request, p core.Principal) error {
	out, e := m.accounts(r.Context(), m.app.Read(), "WHERE a.id=?", r.PathValue("id"))
	if e != nil {
		return e
	}
	if len(out) != 1 {
		return core.ErrNotFound
	}
	devices, e := m.devices(r.Context(), "WHERE d.account_id=?", r.PathValue("id"))
	if e != nil {
		return e
	}
	core.JSON(w, 200, map[string]any{"account": out[0], "devices": devices})
	return nil
}

func (m *Module) patchAccount(w http.ResponseWriter, r *http.Request, p core.Principal) error {
	var v struct {
		Disabled    *bool   `json:"disabled"`
		DisplayName *string `json:"display_name"`
	}
	if e := core.DecodeBody(r, &v); e != nil {
		return e
	}
	if v.Disabled == nil && v.DisplayName == nil || v.DisplayName != nil && !validDisplayName(*v.DisplayName) {
		return core.ErrInvalid
	}
	ctx, id, aid := r.Context(), r.PathValue("id"), core.NewID()
	e := m.app.RevokeAccess(ctx, func(tx *sql.Tx) ([]string, error) {
		if e := core.Alive(ctx, tx, p); e != nil {
			return nil, e
		}
		var role string
		if e := tx.QueryRowContext(ctx, "SELECT role FROM accounts WHERE id=?", id).Scan(&role); e != nil {
			return nil, e
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO account_profiles(account_id) VALUES(?) ON CONFLICT DO NOTHING", id); e != nil {
			return nil, e
		}
		var op []string
		if v.DisplayName != nil {
			if _, e := tx.ExecContext(ctx, "UPDATE account_profiles SET display_name=? WHERE account_id=?", *v.DisplayName, id); e != nil {
				return nil, e
			}
			op = append(op, "renamed")
		}
		var devices []string
		if v.Disabled != nil {
			if _, e := tx.ExecContext(ctx, "UPDATE account_profiles SET disabled=? WHERE account_id=?", *v.Disabled, id); e != nil {
				return nil, e
			}
			if *v.Disabled {
				op = append(op, "disabled")
				if id == p.AccountID {
					return nil, core.Problem{Status: 409, Code: "self_lockout"}
				}
				if role == "operator" {
					left, e := core.OtherOperators(ctx, tx, id, "")
					if e != nil {
						return nil, e
					}
					if left == 0 {
						return nil, core.Problem{Status: 409, Code: "last_operator"}
					}
				}
				if e := cancelOpenEnrollments(ctx, tx, id, p.AccountID); e != nil {
					return nil, e
				}
				rows, e := tx.QueryContext(ctx, "SELECT id FROM devices WHERE account_id=? AND active=1", id)
				if e != nil {
					return nil, e
				}
				for rows.Next() {
					var d string
					if e = rows.Scan(&d); e != nil {
						rows.Close()
						return nil, e
					}
					devices = append(devices, d)
				}
				rows.Close()
			} else {
				op = append(op, "enabled")
			}
		}
		return devices, core.Audit(ctx, tx, aid, p.AccountID, "account-"+strings.Join(op, "-"), id)
	})
	if e != nil {
		return m.app.AuditRefusal(ctx, p.AccountID, id, e)
	}
	out, e := m.accounts(ctx, m.app.Read(), "WHERE a.id=?", id)
	if e != nil || len(out) != 1 {
		return core.OrProblem(e, core.ErrNotFound)
	}
	core.JSON(w, 200, map[string]any{"account": out[0], "audit_id": aid})
	return nil
}

type device struct {
	ID             string `json:"id"`
	URI            string `json:"uri"`
	AccountID      string `json:"account_id"`
	Role           string `json:"role"`
	Active         bool   `json:"active"`
	Source         string `json:"source"`
	NotAfter       *int64 `json:"not_after"`
	LastSeen       *int64 `json:"last_seen"`
	Created        int64  `json:"created"`
	RenewalPending bool   `json:"renewal_pending"`
	// Holdings is the device's offline downloads (null without downloads).
	Holdings *core.DeviceHoldings `json:"holdings"`
}

func (m *Module) devices(ctx context.Context, where string, args ...any) ([]device, error) {
	rows, e := m.app.Read().QueryContext(ctx, `SELECT d.id,d.uri,d.account_id,a.role,d.active,coalesce(s.source,'manual'),s.not_after,s.last_seen,coalesce(s.created,0),s.next_fingerprint IS NOT NULL
 FROM devices d JOIN accounts a ON a.id=d.account_id LEFT JOIN device_state s ON s.device_id=d.id `+where+` ORDER BY coalesce(s.created,0),d.id LIMIT 2000`, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []device{}
	for rows.Next() {
		var d device
		if e = rows.Scan(&d.ID, &d.URI, &d.AccountID, &d.Role, &d.Active, &d.Source, &d.NotAfter, &d.LastSeen, &d.Created, &d.RenewalPending); e != nil {
			return nil, e
		}
		out = append(out, d)
	}
	if e = rows.Err(); e != nil {
		return nil, e
	}
	ids := make([]string, len(out))
	for i, d := range out {
		ids[i] = d.ID
	}
	held, ok, e := m.app.DeviceHoldings(ctx, ids)
	if e != nil || !ok {
		return out, e
	}
	for i := range out {
		h := held[out[i].ID]
		out[i].Holdings = &h
	}
	return out, nil
}

func (m *Module) listDevices(w http.ResponseWriter, r *http.Request, p core.Principal) error {
	where, args := "", []any{}
	qv, e := core.StrictQuery(r.URL.RawQuery, "account_id")
	if e != nil {
		return e
	}
	if acct := qv.Get("account_id"); acct != "" {
		where, args = "WHERE d.account_id=?", []any{acct}
	}
	out, e := m.devices(r.Context(), where, args...)
	if e != nil {
		return e
	}
	core.JSON(w, 200, map[string]any{"devices": out})
	return nil
}

// qr builds the payload for a code; ok is false without enrollment config.
func (m *Module) qr(code string, expires int64) (QR, bool) {
	c := m.app.C
	if c.Enrollment == nil {
		return QR{}, false
	}
	s := c.EnrollmentSettings()
	return QR{ServerName: c.ServerName, EnrollAddress: s.EnrollAddress, APIAddress: s.APIAddress, ServerCASHA256: m.mat().rootSHA, Code: code, ExpiresAt: expires}, true
}

func (m *Module) createEnrollment(w http.ResponseWriter, r *http.Request, p core.Principal) error {
	var v struct {
		AccountID   string `json:"account_id"`
		DeviceLabel string `json:"device_label"`
	}
	if e := core.DecodeBody(r, &v); e != nil {
		return e
	}
	uri := "urn:neptone:device:" + v.DeviceLabel
	if !core.LabelPattern.MatchString(v.AccountID) || !transport.IsDevice(uri) {
		return core.ErrInvalid
	}
	if m.app.C.Enrollment == nil {
		return core.Problem{Status: 409, Code: "enrollment_not_configured"}
	}
	if m.mat().issuer == nil {
		return core.Problem{Status: 503, Code: "issuer_unavailable"}
	}
	code, e := NewCode()
	if e != nil {
		return e
	}
	ctx, now := r.Context(), m.Now()
	id, aid := core.NewID(), core.NewID()
	expires := now.Add(time.Duration(m.app.C.EnrollmentSettings().CodeTTLSeconds) * time.Second).Unix()
	e = m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := core.Alive(ctx, tx, p); e != nil {
			return e
		}
		var role string
		var disabled bool
		if e := tx.QueryRowContext(ctx, "SELECT a.role,coalesce(p.disabled,0) FROM accounts a LEFT JOIN account_profiles p ON p.account_id=a.id WHERE a.id=?", v.AccountID).Scan(&role, &disabled); e != nil {
			return e
		}
		if role != "listener" {
			return core.Problem{Status: 409, Code: "account_role_mismatch"}
		}
		if disabled {
			return core.Problem{Status: 409, Code: "account_disabled"}
		}
		var used int
		if e := tx.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM devices d LEFT JOIN device_state s ON s.device_id=d.id WHERE d.uri=? AND d.active=1 AND "+unexpired+")+(SELECT count(*) FROM enrollments WHERE device_uri=? AND state IN ('pending','locked') AND expires>?)", uri, now.Unix(), uri, now.Unix()).Scan(&used); e != nil {
			return e
		}
		if used != 0 {
			return core.Problem{Status: 409, Code: "device_label_in_use"}
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO enrollments(id,account_id,device_uri,selector,code_hash,created,expires,created_by,state) VALUES(?,?,?,?,?,?,?,?,'pending')`,
			id, v.AccountID, uri, Selector(code), HashCode(code), now.Unix(), expires, p.AccountID); e != nil {
			return e
		}
		return core.Audit(ctx, tx, aid, p.AccountID, "enrollment-created", id)
	})
	if e != nil {
		return e
	}
	q, _ := m.qr(code, expires)
	core.JSON(w, 201, map[string]any{"enrollment_id": id, "account_id": v.AccountID, "device_uri": uri, "code": code, "expires_at": expires, "qr_payload": q.String(), "qr": q.Fields(), "audit_id": aid})
	return nil
}

func (m *Module) listEnrollments(w http.ResponseWriter, r *http.Request, p core.Principal) error {
	where, args := "", []any{}
	qv, e := core.StrictQuery(r.URL.RawQuery, "account_id")
	if e != nil {
		return e
	}
	if acct := qv.Get("account_id"); acct != "" {
		where, args = "WHERE account_id=?", []any{acct}
	}
	rows, e := m.app.Read().QueryContext(r.Context(), `SELECT id,account_id,device_uri,state,created,expires,failures,device_id,redeemed,not_after,created_by FROM enrollments `+where+` ORDER BY created DESC,id LIMIT 500`, args...)
	if e != nil {
		return e
	}
	defer rows.Close()
	type row struct {
		ID        string  `json:"id"`
		AccountID string  `json:"account_id"`
		DeviceURI string  `json:"device_uri"`
		State     string  `json:"state"`
		Created   int64   `json:"created"`
		ExpiresAt int64   `json:"expires_at"`
		Failures  int     `json:"failures"`
		DeviceID  *string `json:"device_id"`
		Redeemed  *int64  `json:"redeemed_at"`
		NotAfter  *int64  `json:"certificate_not_after"`
		CreatedBy string  `json:"created_by"`
	}
	out := []row{}
	now := m.Now().Unix()
	for rows.Next() {
		var v row
		if e = rows.Scan(&v.ID, &v.AccountID, &v.DeviceURI, &v.State, &v.Created, &v.ExpiresAt, &v.Failures, &v.DeviceID, &v.Redeemed, &v.NotAfter, &v.CreatedBy); e != nil {
			return e
		}
		if v.State == "pending" && now >= v.ExpiresAt {
			v.State = "expired"
		}
		out = append(out, v)
	}
	if e = rows.Err(); e != nil {
		return e
	}
	core.JSON(w, 200, map[string]any{"enrollments": out})
	return nil
}

// cancelOpenEnrollments cancels an account's pending and locked enrollments,
// auditing each one.
func cancelOpenEnrollments(ctx context.Context, tx *sql.Tx, account, actor string) error {
	rows, e := tx.QueryContext(ctx, "SELECT id FROM enrollments WHERE account_id=? AND state IN ('pending','locked')", account)
	if e != nil {
		return e
	}
	var ids []string
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			rows.Close()
			return e
		}
		ids = append(ids, id)
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return e
	}
	for _, id := range ids {
		if _, e = tx.ExecContext(ctx, "UPDATE enrollments SET state='cancelled' WHERE id=?", id); e != nil {
			return e
		}
		if e = core.Audit(ctx, tx, core.NewID(), actor, "enrollment-cancelled-account-disabled", id); e != nil {
			return e
		}
	}
	return nil
}

func (m *Module) cancelEnrollment(w http.ResponseWriter, r *http.Request, p core.Principal) error {
	ctx, id, aid := r.Context(), r.PathValue("id"), core.NewID()
	e := m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := core.Alive(ctx, tx, p); e != nil {
			return e
		}
		var state string
		if e := tx.QueryRowContext(ctx, "SELECT state FROM enrollments WHERE id=?", id).Scan(&state); e != nil {
			return e
		}
		if state != "pending" && state != "locked" {
			return core.Problem{Status: 409, Code: "enrollment_not_pending"}
		}
		if _, e := tx.ExecContext(ctx, "UPDATE enrollments SET state='cancelled' WHERE id=?", id); e != nil {
			return e
		}
		return core.Audit(ctx, tx, aid, p.AccountID, "enrollment-cancelled", id)
	})
	if e != nil {
		return e
	}
	core.JSON(w, 200, map[string]string{"audit_id": aid})
	return nil
}

// unexpired is true for a device row (d, joined with device_state s) whose
// certificate may still be valid at the bound time: an unknown expiry
// (manual binding never seen) counts as valid, and a pending renewal extends it.
const unexpired = "max(coalesce(s.not_after,9223372036854775807),coalesce(s.next_not_after,0))>?"

func (m *Module) me(w http.ResponseWriter, r *http.Request, p core.Principal) error {
	w.Header().Set("Neptone-Durable-Creates", "1")
	ctx, rd := r.Context(), m.app.Read()
	var displayName, uri, source string
	var created int64
	var lastSeen *int64
	if e := rd.QueryRowContext(ctx, `SELECT coalesce(ap.display_name,''),d.uri,coalesce(s.source,'manual'),coalesce(s.created,0),s.last_seen
 FROM devices d LEFT JOIN account_profiles ap ON ap.account_id=d.account_id LEFT JOIN device_state s ON s.device_id=d.id WHERE d.id=?`, p.DeviceID).Scan(&displayName, &uri, &source, &created, &lastSeen); e != nil {
		return e
	}
	rows, e := rd.QueryContext(ctx, "SELECT library_id FROM grants WHERE account_id=? ORDER BY library_id", p.AccountID)
	if e != nil {
		return e
	}
	type grant struct {
		LibraryID  string   `json:"library_id"`
		MediaKinds []string `json:"media_kinds"`
	}
	grants := []grant{}
	for rows.Next() {
		var lib string
		if e = rows.Scan(&lib); e != nil {
			rows.Close()
			return e
		}
		grants = append(grants, grant{lib, m.kinds(lib)})
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return e
	}
	// A device signed in with an access token (behind the front door)
	// has no certificate to describe or renew.
	var certificate map[string]any
	renewable := false
	if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
		leaf := r.TLS.PeerCertificates[0]
		life := leaf.NotAfter.Sub(leaf.NotBefore)
		renewable = p.Role == "listener" && m.mat().issuer != nil
		certificate = map[string]any{
			"not_after": leaf.NotAfter.Unix(), "renew_after": leaf.NotBefore.Add(life / 2).Unix(), "renewal_available": renewable,
		}
	}
	features := append([]string{}, m.app.EnabledModules()...)
	if renewable {
		features = append(features, "certificate_renewal")
	}
	var transcoding *core.Transcoding
	if t, ok := m.app.Transcoding(); ok {
		features = append(features, "transcoding")
		if t.LiveStreaming {
			features = append(features, "live_transcoding")
		}
		transcoding = &t
	}
	body := map[string]any{
		"account": map[string]string{"id": p.AccountID, "display_name": displayName, "role": p.Role},
		"device":  map[string]any{"id": p.DeviceID, "uri": uri, "source": source, "created": created, "last_seen": lastSeen},
		"role":    p.Role,
		"grants":  grants,
		// The core limits each device's request rate and concurrent streams and
		// every JSON request body.
		"limits":      map[string]int{"requests_per_minute": 600, "streams_per_device": 4, "max_request_body_bytes": 16 << 10},
		"features":    features,
		"transcoding": transcoding,
	}
	if certificate != nil {
		body["certificate"] = certificate
	}
	core.JSON(w, 200, body)
	return nil
}

// kinds lists the media kinds a library serves, the same list the catalog
// endpoints report (every root's kind, so extra roots count, plus podcasts).
func (m *Module) kinds(lib string) []string {
	return m.app.LibraryMedia(lib)
}

// renew issues a new leaf for the same device identity for a fresh key. The
// new key becomes the pending binding; the current key keeps working until
// the pending key is first used (which activates it), and the pending key
// lapses after the grace period. While a pending key is live, a renewal by
// the current key is accepted only as a replay of that same key (200, same
// chain); any other key is 409 renewal_pending, so a thief holding only the
// current key cannot replace the legitimate pending key. The pending key
// itself cannot reach this handler before activation: its first
// authenticated request activates it. Every outcome is audited.
func (m *Module) renew(w http.ResponseWriter, r *http.Request, p core.Principal) error {
	ctx, now := r.Context(), m.Now()
	refuse := func(prob core.Problem) error {
		_ = m.app.Write(ctx, func(tx *sql.Tx) error {
			return core.Audit(ctx, tx, core.NewID(), p.AccountID, "certificate-renewal-refused", p.DeviceID+" "+prob.Code)
		})
		return prob
	}
	if p.Role != "listener" {
		return refuse(core.Problem{Status: 403, Code: "listener_required"})
	}
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return refuse(core.Problem{Status: 403, Code: "certificate_required"})
	}
	var v struct {
		CSR string `json:"csr_pem"`
	}
	if e := core.DecodeBody(r, &v); e != nil {
		return refuse(core.ErrInvalid)
	}
	req, e := ParseCSR(v.CSR, false)
	if e != nil {
		return refuse(core.Problem{Status: 400, Code: "invalid_csr"})
	}
	mat := m.mat()
	if mat.issuer == nil {
		return refuse(core.Problem{Status: 503, Code: "issuer_unavailable"})
	}
	current := sha256.Sum256(r.TLS.PeerCertificates[0].RawSubjectPublicKeyInfo)
	if req.Fingerprint == hex.EncodeToString(current[:]) || mat.forbiddenKey(req.Fingerprint) {
		return refuse(core.Problem{Status: 409, Code: "key_not_fresh"})
	}
	settings := m.app.C.EnrollmentSettings()
	pendingSince := now.Add(-time.Duration(settings.RenewalGraceHours) * time.Hour).Unix()
	aid := core.NewID()
	var chain string
	var notAfter int64
	var uri string
	var outcome core.Problem // a refusal decided (and audited) inside the transaction
	replay := false
	e = m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := core.Alive(ctx, tx, p); e != nil {
			return e
		}
		if e := tx.QueryRowContext(ctx, "SELECT uri FROM devices WHERE id=? AND active=1", p.DeviceID).Scan(&uri); e != nil {
			return e
		}
		var nextFP, nextChain sql.NullString
		var nextCreated, nextNotAfter sql.NullInt64
		e := tx.QueryRowContext(ctx, "SELECT next_fingerprint,next_created,next_not_after,next_chain_pem FROM device_state WHERE device_id=?", p.DeviceID).Scan(&nextFP, &nextCreated, &nextNotAfter, &nextChain)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		refused := func(code string) error {
			outcome = core.Problem{Status: 409, Code: code}
			if code == "issuer_unavailable" {
				outcome.Status = 503
			}
			return core.Audit(ctx, tx, aid, p.AccountID, "certificate-renewal-refused", p.DeviceID+" "+code)
		}
		if nextFP.Valid && nextCreated.Int64 > pendingSince {
			if req.Fingerprint == nextFP.String && nextChain.Valid {
				chain, notAfter, replay = nextChain.String, nextNotAfter.Int64, true
				return core.Audit(ctx, tx, aid, p.AccountID, "certificate-renewal-replayed", p.DeviceID)
			}
			return refused("renewal_pending")
		}
		used, e := core.KeyInUse(ctx, tx, req.Fingerprint)
		if e != nil {
			return e
		}
		if used {
			return refused("key_not_fresh")
		}
		validity := time.Duration(settings.LeafValidityDays) * 24 * time.Hour
		pem, leaf, e := mat.issuer.IssueDevice(req.PublicKey, uri, validity, now)
		if e != nil {
			return refused("issuer_unavailable")
		}
		chain, notAfter = string(pem), leaf.NotAfter.Unix()
		if nextFP.Valid {
			// The previous pending key lapsed unused (past the grace period, so
			// it no longer authenticates) and is replaced here.
			if e = core.RetireKey(ctx, tx, p.DeviceID, "?", nextFP.String); e != nil {
				return e
			}
			if e = core.Audit(ctx, tx, core.NewID(), p.AccountID, "renewal-pending-replaced", p.DeviceID); e != nil {
				return e
			}
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO device_state(device_id,next_fingerprint,next_created,next_not_after,next_chain_pem) VALUES(?,?,?,?,?)
 ON CONFLICT(device_id) DO UPDATE SET next_fingerprint=excluded.next_fingerprint,next_created=excluded.next_created,next_not_after=excluded.next_not_after,next_chain_pem=excluded.next_chain_pem`,
			p.DeviceID, req.Fingerprint, now.Unix(), notAfter, chain); e != nil {
			return e
		}
		return core.Audit(ctx, tx, aid, p.AccountID, "certificate-renewed", p.DeviceID)
	})
	if e != nil {
		return e
	}
	if outcome.Status != 0 {
		return outcome
	}
	status := 201
	if replay {
		status = 200
	}
	core.JSON(w, status, map[string]any{"device_id": p.DeviceID, "device_uri": uri, "certificate_chain_pem": chain, "server_ca_pem": string(mat.rootPEM), "not_after": notAfter, "audit_id": aid})
	return nil
}
