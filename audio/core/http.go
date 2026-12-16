package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

// Principal is the authenticated device: identity comes only from the
// verified mTLS leaf (device URI + SPKI fingerprint) matched to an active device.
type Principal struct {
	DeviceID  string
	AccountID string
	Role      string    // "listener" or "operator"
	Expiry    time.Time // leaf NotAfter; streams end here
	Operator  string    // validated named operator supplied by console
	Session   string    // admin console browser-session tag (console identity only), else ""
}

// Problem is an API error: an HTTP status and a stable code.
type Problem struct {
	Status int
	Code   string
}

func (p Problem) Error() string { return p.Code }

var ErrNotFound = Problem{404, "not_found"}
var ErrInvalid = Problem{400, "invalid_request"}

func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteError writes {"code","request_id"}; sql.ErrNoRows is 404, and a
// Problem is exposed only when returned as the top-level error. A Problem
// wrapped inside another error (from a library, a joined error, ...) was not
// deliberately chosen as the response, so it is 500 internal_error like any
// other error.
func WriteError(w http.ResponseWriter, e error) {
	p, ok := e.(Problem)
	if !ok && errors.Is(e, sql.ErrNoRows) {
		p = ErrNotFound
	} else if !ok {
		p = Problem{500, "internal_error"}
	}
	if p.Status == 429 {
		// The request window is a minute; stream slots free as streams end.
		retry := "5"
		if p.Code == "request_limit" {
			retry = "60"
		}
		w.Header().Set("Retry-After", retry)
	}
	JSON(w, p.Status, map[string]string{"code": p.Code, "request_id": w.Header().Get("X-Request-ID")})
}

// RowQuery is satisfied by *sql.DB and *sql.Tx.
type RowQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// DecodeBody strictly decodes a JSON request body within the route's body
// limit (16 KiB unless the route was registered with BodyLimit).
func DecodeBody(r *http.Request, v any) error {
	if e := Decode(r.Body, v, int64(BodyLimitOf(r))); e != nil {
		return ErrInvalid
	}
	return nil
}

// identity resolves an active device of an enabled account by URI and key.
// The key is either the current binding (unless a pending renewal key has
// outlived the grace period, retiring it) or the pending renewal key, which
// pending reports.
// identity resolves a binding. The current key authenticates until a
// renewed key is first used; a pending (renewed) key authenticates only
// within the grace period after its issue (next_created > pendingSince), and
// its first use activates it.
func identity(ctx context.Context, q RowQuery, uri, fp string, pendingSince int64) (p Principal, pending, disabled bool, e error) {
	e = q.QueryRowContext(ctx, `SELECT d.id,d.account_id,a.role,d.fingerprint<>?,coalesce(ap.disabled,0) FROM devices d JOIN accounts a ON a.id=d.account_id
 LEFT JOIN account_profiles ap ON ap.account_id=a.id LEFT JOIN device_state s ON s.device_id=d.id
 WHERE d.uri=? AND d.active=1
 AND (d.fingerprint=? OR (s.next_fingerprint=? AND s.next_created>?))`, fp, uri, fp, fp, pendingSince).Scan(&p.DeviceID, &p.AccountID, &p.Role, &pending, &disabled)
	return
}

// Alive rechecks, inside a write or before a stream, that the device is still
// active and its certificate unexpired.
func Alive(ctx context.Context, q RowQuery, p Principal) error {
	if !time.Now().Before(p.Expiry) {
		return Problem{403, "device_expired"}
	}
	var disabled bool
	e := q.QueryRowContext(ctx, `SELECT coalesce(ap.disabled,0) FROM devices d LEFT JOIN account_profiles ap ON ap.account_id=d.account_id
 WHERE d.active=1 AND d.id=? AND d.account_id=?`, p.DeviceID, p.AccountID).Scan(&disabled)
	if errors.Is(e, sql.ErrNoRows) {
		return Problem{403, "device_denied"}
	}
	if e == nil && disabled {
		return Problem{403, "account_disabled"}
	}
	return e
}

type rateEntry struct {
	start time.Time
	n     int
}

// rateLimiter allows limit requests per device per window, tracking at most
// max devices; a new device beyond max is refused until windows expire.
type rateLimiter struct {
	mu     sync.Mutex
	rates  map[string]rateEntry
	limit  int
	max    int
	window time.Duration
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{rates: map[string]rateEntry{}, limit: 600, max: 4096, window: time.Minute}
}
func (l *rateLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.rates) >= l.max {
		for k, v := range l.rates {
			if now.Sub(v.start) >= l.window {
				delete(l.rates, k)
			}
		}
	}
	v := l.rates[key]
	if now.Sub(v.start) >= l.window {
		v = rateEntry{start: now}
	}
	v.n++
	if len(l.rates) < l.max || l.rates[key].n != 0 {
		l.rates[key] = v
	} else {
		v.n = l.limit + 1
	}
	return v.n <= l.limit
}

// authenticate resolves the principal and enforces role and rate limit.
func (a *App) authenticate(r *http.Request, access Access, rates *rateLimiter, admin bool) (Principal, error) {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 {
		a.Metrics.Denied.Add(1)
		return Principal{}, Problem{401, "device_required"}
	}
	leaf := r.TLS.PeerCertificates[0]
	now := time.Now()
	// The anchoring root decides which identity forms and roles may
	// authenticate: listener root → listener devices, operator root →
	// operators and the console. Without configured trust (tests) or under the
	// legacy shared root the database role alone decides.
	class := transport.ClassLegacy
	if t := a.trust.Load(); t != nil {
		class = t.Classify(r.TLS.VerifiedChains)
	}
	if len(leaf.URIs) != 1 || !class.Accepts(leaf.URIs[0].String()) {
		a.Metrics.Denied.Add(1)
		return Principal{}, Problem{403, "device_denied"}
	}
	if !now.Before(leaf.NotAfter) {
		// Distinct from device_denied: clients prompt for renewal on it.
		a.Metrics.Denied.Add(1)
		return Principal{}, Problem{403, "device_expired"}
	}
	sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	fp := hex.EncodeToString(sum[:])
	grace := time.Duration(a.C.EnrollmentSettings().RenewalGraceHours) * time.Hour
	p, pending, disabled, e := identity(r.Context(), a.rd, leaf.URIs[0].String(), fp, now.Add(-grace).Unix())
	if e == nil && !class.AcceptsRole(p.Role) {
		e = sql.ErrNoRows
	}
	if e == nil && disabled {
		// Only after the binding and root checks pass, so the code reveals
		// nothing to an unbound key.
		a.Metrics.Denied.Add(1)
		return Principal{}, Problem{403, "account_disabled"}
	}
	if e != nil {
		if errors.Is(e, sql.ErrNoRows) {
			e = Problem{403, "device_denied"}
			a.Metrics.Denied.Add(1)
		}
		return Principal{}, e
	}
	// Select the plane by the bound socket, never by a forwarded address,
	// Host header, URL prefix or certificate URI. Check the bound account
	// role before activating a pending credential or updating last use.
	if a.C.AdminListen != "" && admin != (p.Role == "operator") {
		a.Metrics.Denied.Add(1)
		return Principal{}, Problem{403, "device_denied"}
	}
	p.Expiry = leaf.NotAfter
	if p.Session, e = consoleSession(r, leaf.URIs[0].String()); e != nil {
		return Principal{}, e
	}
	if p.Operator, e = consoleOperator(r, leaf.URIs[0].String(), p.Session); e != nil {
		return Principal{}, e
	}
	if pending {
		if e = a.activateRenewal(r.Context(), p, fp); e != nil {
			a.Metrics.Denied.Add(1)
			return Principal{}, e
		}
	}
	if access == AdminOnly && p.Role != "operator" {
		a.Metrics.Denied.Add(1)
		return Principal{}, Problem{403, "operator_required"}
	}
	if !rates.allow(p.DeviceID, now) {
		return Principal{}, Problem{429, "request_limit"}
	}
	a.touch(r.Context(), p, now)
	return p, nil
}

// statusWriter records the response status for logs and metrics. Unwrap keeps
// http.ResponseController (write deadlines) working through it.
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}
func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	n, e := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, e
}
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Handler builds the API: core routes, then each enabled module's routes.
func (a *App) Handler() http.Handler { return a.handler(false) }

// AdminHandler serves operators on a separately bound socket. Keep shared
// routes such as GET /v1/me for the console's identity check.
func (a *App) AdminHandler() http.Handler {
	if a.C.AdminListen == "" {
		return http.NotFoundHandler()
	}
	return a.handler(true)
}

func (a *App) handler(admin bool) http.Handler { return a.handlerFor(admin, nil) }

func (a *App) handlerFor(admin bool, tokens TokenCheck) http.Handler {
	m := http.NewServeMux()
	rates := newRateLimiter()
	rt := &Router{mux: m, wrap: func(method, path string, access Access, fn Handler) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var p Principal
			var e error
			if tokens != nil {
				p, e = a.authenticateToken(r, tokens, access, rates)
			} else {
				p, e = a.authenticate(r, access, rates, admin)
			}
			if e == nil {
				if a.C.Storage.ActiveActive && p.Role == "listener" {
					r = r.WithContext(context.WithValue(r.Context(), listenerWriteKey{}, p.AccountID))
				}
				if p.Session != "" {
					ctx := WithConsoleSession(r.Context(), p.Session)
					r = r.WithContext(context.WithValue(ctx, consoleOperatorKey{}, p.Operator))
				}
				e = fn(w, r, p)
			}
			if e != nil {
				WriteError(w, e)
			}
		}
	}}
	a.registerCore(rt)
	for _, mod := range a.modules {
		if enabled(mod) {
			mod.Register(rt)
		}
	}
	a.routes.Store(&rt.routes)
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { WriteError(w, ErrNotFound) })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rid := NewID()
		w.Header().Set("X-Request-ID", rid)
		w.Header().Set("Cache-Control", "private, no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		sw := &statusWriter{ResponseWriter: w}
		route := "rejected"
		// Routes enforce their own query limit (2048 bytes by default).
		if a.IsFenced() {
			WriteError(sw, Problem{http.StatusServiceUnavailable, "service_unavailable"})
		} else if len(r.URL.RawQuery) > MaxQueryLimit || len(r.URL.Path) > 400 {
			WriteError(sw, ErrInvalid)
		} else {
			a.serveRecovered(sw, r, m, rid)
			route = r.Pattern
		}
		if sw.status == 0 {
			sw.status = 200
		}
		d := time.Since(start)
		a.Metrics.observe(route, sw.status, d)
		// Route patterns only: raw paths carry identifiers and are never logged.
		a.Log.Info("request", "request_id", rid, "route", route, "status", sw.status, "duration_ms", float64(d.Microseconds())/1000, "bytes", sw.bytes)
	})
}

// serveRecovered runs the mux and turns a handler panic into a logged,
// counted 500 Problem. http.ErrAbortHandler is re-raised: it is the
// standard way to abort a response and is not a fault.
func (a *App) serveRecovered(w *statusWriter, r *http.Request, h http.Handler, rid string) {
	defer func() {
		v := recover()
		if v == nil {
			return
		}
		if v == http.ErrAbortHandler {
			panic(v)
		}
		a.Metrics.Panics.Add(1)
		// The route pattern and request id identify the request; the raw
		// path is never logged. The stack stays server-side.
		a.Log.Error("handler panic", "request_id", rid, "route", r.Pattern, "panic", fmt.Sprint(v), "stack", string(debug.Stack()))
		if w.status == 0 {
			WriteError(w, Problem{500, "internal_error"})
		} else {
			// Headers are gone; abort so the client sees a broken response
			// rather than a truncated success.
			panic(http.ErrAbortHandler)
		}
	}()
	h.ServeHTTP(w, r)
}

func (a *App) bookmarkProviders(all bool) (out []BookmarkProvider) {
	for _, m := range a.modules {
		if b, ok := m.(BookmarkProvider); ok && (all || enabled(m)) {
			out = append(out, b)
		}
	}
	return
}

// CountBookmarks sums every module's bookmarks for an account.
func (a *App) CountBookmarks(ctx context.Context, q RowQuery, account string) (int, error) {
	total := 0
	for _, b := range a.bookmarkProviders(true) {
		n, e := b.CountBookmarks(ctx, q, account)
		if e != nil {
			return 0, e
		}
		total += n
	}
	return total, nil
}

func (a *App) continueList(w http.ResponseWriter, r *http.Request, p Principal) error {
	out := map[string]any{}
	for _, m := range a.modules {
		if c, ok := m.(ContinueProvider); ok && enabled(m) {
			k, v, e := c.Continue(r.Context(), p)
			if e != nil {
				return e
			}
			out[k] = v
		}
	}
	JSON(w, 200, out)
	return nil
}
func (a *App) bookmarks(w http.ResponseWriter, r *http.Request, p Principal) error {
	out := map[string]any{}
	for _, b := range a.bookmarkProviders(false) {
		k, v, e := b.ListBookmarks(r.Context(), p)
		if e != nil {
			return e
		}
		out[k] = v
	}
	JSON(w, 200, out)
	return nil
}

// bookmarkMembers reads a JSON object's top-level members. Duplicate names,
// including names equal under the case folding encoding/json applies when
// matching struct fields, are refused so a provider's strict decode cannot
// resolve them differently from dispatch.
func bookmarkMembers(b []byte) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	if t, e := d.Token(); e != nil || t != json.Delim('{') {
		return nil, ErrInvalid
	}
	out := map[string]json.RawMessage{}
	folded := map[string]bool{}
	for d.More() {
		t, e := d.Token()
		k, ok := t.(string)
		if e != nil || !ok || folded[strings.ToLower(k)] {
			return nil, ErrInvalid
		}
		folded[strings.ToLower(k)] = true
		var raw json.RawMessage
		if e = d.Decode(&raw); e != nil {
			return nil, ErrInvalid
		}
		out[k] = raw
	}
	if t, e := d.Token(); e != nil || t != json.Delim('}') {
		return nil, ErrInvalid
	}
	if _, e := d.Token(); e != io.EOF {
		return nil, ErrInvalid
	}
	return out, nil
}

// absentJSON is how a strict decode into a string field treats a member: null
// and "" leave it empty. Any other value selects (and may fail the decode).
func absentJSON(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s == "null" || s == `""`
}
func (a *App) addBookmark(w http.ResponseWriter, r *http.Request, p Principal) error {
	b, e := io.ReadAll(io.LimitReader(r.Body, 16<<10+1))
	if e != nil || len(b) > 16<<10 {
		return ErrInvalid
	}
	body, e := bookmarkMembers(b)
	if e != nil {
		return e
	}
	var chosen, fallback BookmarkProvider
	for _, bp := range a.bookmarkProviders(true) {
		sel := bp.BookmarkSelectors()
		if len(sel) == 0 {
			fallback = bp
		}
		// encoding/json matches member names case-insensitively; so does dispatch.
		for k, raw := range body {
			if slices.ContainsFunc(sel, func(s string) bool { return strings.EqualFold(s, k) }) && !absentJSON(raw) {
				if chosen != nil && chosen != bp {
					return ErrInvalid
				}
				chosen = bp
			}
		}
	}
	if chosen == nil {
		chosen = fallback
	}
	if chosen == nil || !slices.Contains(a.bookmarkProviders(false), chosen) {
		return ErrInvalid
	}
	return chosen.AddBookmark(w, r, p, b)
}
func (a *App) deleteBookmark(w http.ResponseWriter, r *http.Request, p Principal) error {
	ctx := r.Context()
	e := a.Write(ctx, func(tx *sql.Tx) error {
		if e := Alive(ctx, tx, p); e != nil {
			return e
		}
		for _, b := range a.bookmarkProviders(false) {
			ok, e := b.DeleteBookmark(ctx, tx, p, r.PathValue("id"))
			if e != nil || ok {
				return e
			}
		}
		return ErrNotFound
	})
	if e != nil {
		return e
	}
	w.WriteHeader(204)
	return nil
}

// Routes returns the "METHOD /v1/path" patterns registered by the most recent
// Handler call (GET patterns also serve HEAD), for contract tests.
func (a *App) Routes() []string {
	if p := a.routes.Load(); p != nil {
		return slices.Clone(*p)
	}
	return nil
}
