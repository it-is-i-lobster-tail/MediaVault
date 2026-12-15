package core

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

func (a *App) enroll(w http.ResponseWriter, r *http.Request, p Principal) error {
	var v Enrollment
	if e := DecodeBody(r, &v); e != nil {
		return e
	}
	// Listener devices carry device URIs; operators the operator or console
	// form (or, before root separation, the legacy device form).
	if !HashPattern.MatchString(v.Fingerprint) || !LabelPattern.MatchString(v.AccountID) ||
		!(v.Role == "listener" && transport.IsDevice(v.URI) || v.Role == "operator" && IsOperatorURI(v.URI)) {
		return ErrInvalid
	}
	ctx := r.Context()
	did, aid := NewID(), NewID()
	e := a.Write(ctx, func(tx *sql.Tx) error {
		if e := Alive(ctx, tx, p); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO accounts VALUES(?,?) ON CONFLICT(id) DO NOTHING", v.AccountID, v.Role); e != nil {
			return e
		}
		var role string
		if e := tx.QueryRowContext(ctx, "SELECT role FROM accounts WHERE id=?", v.AccountID).Scan(&role); e != nil {
			return e
		}
		if role != v.Role {
			return Problem{409, "account_role_mismatch"}
		}
		if e := insertDevice(ctx, tx, did, v.URI, v.Fingerprint, v.AccountID, "manual"); e != nil {
			return e
		}
		return Audit(ctx, tx, aid, p.AccountID, "enroll", did)
	})
	if e != nil {
		return e
	}
	JSON(w, 201, map[string]string{"device_id": did, "account_id": v.AccountID, "audit_id": aid})
	return nil
}

// OtherOperators counts the active operator devices, other than exceptDevice
// and outside exceptAccount, that a person can administer with: the device's
// account is enabled and the device is not an admin-console identity (the
// console acts for an operator but cannot recover a locked-out server).
func OtherOperators(ctx context.Context, tx *sql.Tx, exceptAccount, exceptDevice string) (int, error) {
	var n int
	e := tx.QueryRowContext(ctx, `SELECT count(*) FROM devices d JOIN accounts a ON a.id=d.account_id
 LEFT JOIN account_profiles ap ON ap.account_id=a.id
 WHERE d.active=1 AND a.role='operator' AND coalesce(ap.disabled,0)=0
   AND d.uri NOT LIKE 'urn:neptone:console:%' AND d.id<>? AND a.id<>?`, exceptDevice, exceptAccount).Scan(&n)
	return n, e
}

func (a *App) revoke(w http.ResponseWriter, r *http.Request, p Principal) error {
	ctx := r.Context()
	target, aid := r.PathValue("id"), NewID()
	// Serializes stream admission against the revocation commit.
	a.streams.Lock()
	defer a.streams.Unlock()
	e := a.Write(ctx, func(tx *sql.Tx) error {
		if e := Alive(ctx, tx, p); e != nil {
			return e
		}
		if target == p.DeviceID {
			// An operator (or the console) must not revoke the credential it
			// is using: that is a self-lockout, not an administrative act.
			return Problem{409, "self_lockout"}
		}
		var role, uri string
		if e := tx.QueryRowContext(ctx, `SELECT a.role,d.uri FROM devices d JOIN accounts a ON a.id=d.account_id WHERE d.id=? AND d.active=1`, target).Scan(&role, &uri); e != nil {
			return e
		}
		if role == "operator" && !transport.IsConsole(uri) {
			n, e := OtherOperators(ctx, tx, "", target)
			if e != nil {
				return e
			}
			if n == 0 {
				return Problem{409, "last_operator"}
			}
		}
		if _, e := tx.ExecContext(ctx, "UPDATE devices SET active=0 WHERE id=?", target); e != nil {
			return e
		}
		// A pending renewal key stays recorded (device inactive, so it cannot
		// authenticate) and therefore can never be bound again, like the
		// revoked current key.
		for _, m := range a.modules {
			if o, ok := m.(DeviceObserver); ok {
				if e := o.DeviceRevoked(ctx, tx, target); e != nil {
					return e
				}
			}
		}
		return Audit(ctx, tx, aid, p.AccountID, "revoke", target)
	})
	if e != nil {
		return a.AuditRefusal(ctx, p.AccountID, target, e)
	}
	for _, cancel := range a.active[target] {
		cancel()
	}
	JSON(w, 200, map[string]string{"audit_id": aid})
	return nil
}
func (a *App) setGrants(w http.ResponseWriter, r *http.Request, p Principal) error {
	var v struct {
		Libraries []string `json:"libraries"`
	}
	if e := DecodeBody(r, &v); e != nil {
		return e
	}
	if v.Libraries == nil || len(v.Libraries) > 32 {
		return ErrInvalid
	}
	seen := map[string]bool{}
	for _, l := range v.Libraries {
		if _, ok := a.C.Libraries[l]; !ok || seen[l] {
			return ErrInvalid
		}
		seen[l] = true
	}
	ctx := r.Context()
	account, aid := r.PathValue("id"), NewID()
	a.streams.Lock()
	defer a.streams.Unlock()
	var devices []string
	e := a.Write(ctx, func(tx *sql.Tx) error {
		if e := Alive(ctx, tx, p); e != nil {
			return e
		}
		var one int
		if e := tx.QueryRowContext(ctx, "SELECT 1 FROM accounts WHERE id=?", account).Scan(&one); e != nil {
			return e
		}
		rows, e := tx.QueryContext(ctx, "SELECT id FROM devices WHERE account_id=? AND active=1", account)
		if e != nil {
			return e
		}
		for rows.Next() {
			var id string
			if e = rows.Scan(&id); e != nil {
				rows.Close()
				return e
			}
			devices = append(devices, id)
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, "DELETE FROM grants WHERE account_id=?", account); e != nil {
			return e
		}
		for l := range seen {
			if _, e = tx.ExecContext(ctx, "INSERT INTO grants VALUES(?,?)", account, l); e != nil {
				return e
			}
		}
		return Audit(ctx, tx, aid, p.AccountID, "replace-grants", account)
	})
	if e != nil {
		return e
	}
	for _, d := range devices {
		for _, cancel := range a.active[d] {
			cancel()
		}
	}
	JSON(w, 200, map[string]string{"audit_id": aid})
	return nil
}
func (a *App) scans(w http.ResponseWriter, r *http.Request, p Principal) error {
	a.scanMu.Lock()
	defer a.scanMu.Unlock()
	out := []map[string]any{}
	for _, lib := range slices.Sorted(maps.Keys(a.C.Libraries)) {
		var generation, at int64
		var digest string
		var files, errs int
		e := a.rd.QueryRowContext(r.Context(), "SELECT generation,digest,accepted_ns,files,errors FROM scans WHERE library_id=?", lib).Scan(&generation, &digest, &at, &files, &errs)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		report := func(kind string) (ScanStatus, error) {
			for _, m := range a.modules {
				if imp, ok := m.(ScanImporter); ok && enabled(m) && imp.MediaKind() == kind {
					if rep, ok := m.(ScanReporter); ok {
						s, _, e := rep.ScanStatus(r.Context(), lib, kind)
						return s, e
					}
				}
			}
			return ScanStatus{}, nil
		}
		row := func(kind, root string, s ScanStatus, failure string) map[string]any {
			codes := s.ErrorCodes
			if codes == nil {
				codes = map[string]int{}
			}
			return map[string]any{"library_id": lib, "media_kind": kind, "root": root, "last_generation": s.Generation, "accepted_at_ns": s.AcceptedNS,
				"files": s.Files, "file_errors": s.Errors, "file_error_codes": codes, "overflow_files": s.Overflow, "failure_code": failure}
		}
		// The primary root's counts come from the core scan record; a
		// module reporting its kind adds the details.
		primary, e := report(a.C.LibraryKind(lib))
		if e != nil {
			return e
		}
		primary.Generation, primary.AcceptedNS, primary.Files, primary.Errors = generation, at, files, errs
		out = append(out, row(a.C.LibraryKind(lib), "primary", primary, a.scanFailure[lib]))
		// Additional roots (a music root of an audiobook library) follow
		// their library, reported by the module of that kind.
		for _, kind := range a.C.RootKinds(lib)[min(1, len(a.C.RootKinds(lib))):] {
			s, e := report(kind)
			if e != nil {
				return e
			}
			out = append(out, row(kind, "additional", s, a.scanFailure[a.C.ScanKey(lib, kind)]))
		}
	}
	JSON(w, 200, map[string]any{"scans": out})
	return nil
}
func (a *App) status(w http.ResponseWriter, r *http.Request, p Principal) error {
	at := a.backupAt.Load()
	var age any
	if at > 0 {
		age = time.Now().Unix() - at
	}
	a.streams.Lock()
	n := a.streamCount
	a.streams.Unlock()
	JSON(w, 200, map[string]any{"schema": a.schema, "backup_age_seconds": age, "certificate_expiry_unix": a.certExpiry.Load(), "issuing_ca_expiry_unix": a.issuerExpiry.Load(), "state_free_bytes": FreeBytes(a.C.StateDir), "backup_free_bytes": FreeBytes(a.C.BackupDir), "denied_requests": a.Metrics.Denied.Load(), "progress_conflicts": a.Metrics.Conflicts.Load(), "stream_write_failures": a.Metrics.StreamStalls.Load(), "active_streams": n})
	return nil
}

func (a *App) libraries(w http.ResponseWriter, r *http.Request, p Principal) error {
	rows, e := a.rd.QueryContext(r.Context(), "SELECT library_id FROM grants WHERE account_id=? ORDER BY library_id", p.AccountID)
	if e != nil {
		return e
	}
	defer rows.Close()
	out := []map[string]string{}
	for rows.Next() {
		var k string
		if e = rows.Scan(&k); e != nil {
			return e
		}
		out = append(out, map[string]string{"id": k})
	}
	if e = rows.Err(); e != nil {
		return e
	}
	JSON(w, 200, map[string]any{"libraries": out})
	return nil
}
func (a *App) metrics(w http.ResponseWriter, r *http.Request, p Principal) error {
	JSON(w, 200, a.Metrics.Snapshot())
	return nil
}
func (a *App) registerCore(rt *Router) {
	rt.Handle("GET", "/libraries", Listener, a.libraries)
	rt.Handle("GET", "/me/continue", Listener, a.continueList)
	rt.Handle("GET", "/me/bookmarks", Listener, a.bookmarks)
	rt.Handle("POST", "/me/bookmarks", Listener, a.Idempotent(a.addBookmark))
	rt.Handle("POST", "/me/durable/bookmarks", Listener, a.DurableCreate(a.addBookmark))
	rt.Handle("DELETE", "/me/bookmarks/{id}", Listener, a.Idempotent(a.deleteBookmark))
	rt.Handle("GET", "/search", Listener, a.search)
	rt.Handle("GET", "/sync", Listener, a.sync)
	rt.Handle("GET", "/me/home", Listener, a.home)
	rt.Handle("GET", "/artwork/{hash}", Listener, a.artwork)
	rt.Handle("GET", "/admin/scans", AdminOnly, a.scans)
	rt.Handle("GET", "/admin/status", AdminOnly, a.status)
	rt.Handle("GET", "/admin/metrics", AdminOnly, a.metrics)
	rt.Handle("GET", "/admin/security", AdminOnly, a.security)
	rt.Handle("GET", "/admin/system", AdminOnly, a.system)
	rt.Handle("POST", "/admin/devices", AdminOnly, a.enroll)
	rt.Handle("DELETE", "/admin/devices/{id}", AdminOnly, a.revoke)
	rt.Handle("PUT", "/admin/accounts/{id}/grants", AdminOnly, a.setGrants)
	rt.Handle("GET", "/admin/audit", AdminOnly, a.audit)
}

var auditCursor = regexp.MustCompile(`^[A-Za-z0-9_-]{1,512}$`)

// audit lists audit entries newest first (created DESC, id DESC). q is a
// case-insensitive substring of actor, operation or target. The opaque cursor
// is base64url("<created>.<id>") of the last entry of the previous page.
func (a *App) audit(w http.ResponseWriter, r *http.Request, p Principal) error {
	// Strict: a malformed escape is a 400, never a silently dropped filter.
	qv, e := StrictQuery(r.URL.RawQuery, "q", "cursor", "limit")
	if e != nil {
		return e
	}
	q := qv.Get("q")
	if !utf8.ValidString(q) || utf8.RuneCountInString(q) > 200 || strings.ContainsFunc(q, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
		return ErrInvalid
	}
	q = Fold(q)
	limit := 50
	if s, ok := qv["limit"]; ok {
		n, e := strconv.Atoi(s[0])
		if e != nil || n < 1 || n > 100 || s[0] != strconv.Itoa(n) {
			return ErrInvalid
		}
		limit = n
	}
	afterAt, afterID := int64(1<<62), ""
	if c, ok := qv["cursor"]; ok {
		raw, e := base64.RawURLEncoding.DecodeString(c[0])
		at, id, found := strings.Cut(string(raw), ".")
		n, e2 := strconv.ParseInt(at, 10, 64)
		if !auditCursor.MatchString(c[0]) || e != nil || !found || e2 != nil || n < 0 || !ValidID(id) {
			return ErrInvalid
		}
		afterAt, afterID = n, id
	}
	// audit_by_time serves the ordering and the cursor; q is matched with
	// Unicode simple lower-casing on both sides (Fold / neptone_fold).
	rows, e := a.rd.QueryContext(r.Context(), `SELECT id,actor,operation,target,created,session FROM audit INDEXED BY audit_by_time
 WHERE (created<? OR (created=? AND id<?))
   AND (?='' OR instr(neptone_fold(actor),?)>0 OR instr(neptone_fold(operation),?)>0 OR instr(neptone_fold(target),?)>0 OR session=?)
 ORDER BY created DESC, id DESC LIMIT ?`, afterAt, afterAt, afterID, q, q, q, q, q, limit+1)
	if e != nil {
		return e
	}
	defer rows.Close()
	type entry struct {
		ID        string `json:"id"`
		Actor     string `json:"actor"`
		Operation string `json:"operation"`
		Target    string `json:"target"`
		CreatedAt string `json:"created_at"`
		Session   string `json:"console_session"`
		created   int64
	}
	out := []entry{}
	for rows.Next() {
		var v entry
		if e = rows.Scan(&v.ID, &v.Actor, &v.Operation, &v.Target, &v.created, &v.Session); e != nil {
			return e
		}
		v.CreatedAt = time.Unix(v.created, 0).UTC().Format(time.RFC3339)
		out = append(out, v)
	}
	if e = rows.Err(); e != nil {
		return e
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[limit-1]
		next = base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(last.created, 10) + "." + last.ID))
	}
	JSON(w, 200, map[string]any{"entries": out, "next_cursor": next})
	return nil
}
