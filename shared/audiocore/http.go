package audiocore

import (
	"bytes"
	"context"
	"database/sql"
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
)

// Problem is an API error: an HTTP status and a stable code.
type Problem struct {
	Status int
	Code   string
}

func (p Problem) Error() string { return p.Code }

var ErrNotFound = Problem{404, "not_found"}
var ErrInvalid = Problem{400, "invalid_request"}

// ErrNotImplemented answers an operation audio.yaml specifies ahead of its
// handler; the router has checked the caller's access before it runs.
var ErrNotImplemented = Problem{501, "not_implemented"}

// NotBuilt is the handler of every such operation.
func NotBuilt(http.ResponseWriter, *http.Request, Principal) error { return ErrNotImplemented }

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
	if p == ErrSearchPreparing {
		// A first build of a large index takes seconds.
		w.Header().Set("Retry-After", "5")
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
// Every route needs an access token that check accepts; the caller sets the
// request's RemoteAddr to the client's address.
func (a *App) Handler(check TokenCheck) http.Handler {
	m := http.NewServeMux()
	rates := newRateLimiter()
	// owner is the module whose routes are being registered, nil for the
	// core's: a module's route answers as an unregistered one (404 before
	// authentication) to a request the module does not serve.
	var owner Module
	rt := &Router{mux: m, wrap: func(method, path string, access Access, fn Handler) http.HandlerFunc {
		mod := owner
		return func(w http.ResponseWriter, r *http.Request) {
			if mod != nil && !serves(r.Context(), mod) {
				WriteError(w, ErrNotFound)
				return
			}
			if path == "/sync" {
				r = r.WithContext(context.WithValue(r.Context(), syncReadKey{}, true))
			}
			p, e := a.authenticate(r, check, access, rates)
			if e == nil {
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
			owner = mod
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
		if len(r.URL.RawQuery) > MaxQueryLimit || len(r.URL.Path) > 400 {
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
		a.Log.Info("request", "request_id", rid, "route", route, "status", sw.status, "duration_ms", d, "bytes", sw.bytes)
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

// bookmarkProviders are every module's providers (all) or those that
// serve the request of ctx.
func (a *App) bookmarkProviders(ctx context.Context, all bool) (out []BookmarkProvider) {
	for _, m := range a.modules {
		if b, ok := m.(BookmarkProvider); ok && (all || serves(ctx, m)) {
			out = append(out, b)
		}
	}
	return
}

// CountBookmarks sums every module's bookmarks for an account.
func (a *App) CountBookmarks(ctx context.Context, q RowQuery, account string) (int, error) {
	total := 0
	for _, b := range a.bookmarkProviders(ctx, true) {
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
		if c, ok := m.(ContinueProvider); ok && serves(r.Context(), m) {
			k, v, e := c.Continue(r.Context(), p)
			if e != nil {
				return e
			}
			out[k] = v
		}
	}
	a.required(r.Context(), out, "books")
	JSON(w, 200, out)
	return nil
}
func (a *App) bookmarks(w http.ResponseWriter, r *http.Request, p Principal) error {
	out := map[string]any{}
	for _, b := range a.bookmarkProviders(r.Context(), false) {
		k, v, e := b.ListBookmarks(r.Context(), p)
		if e != nil {
			return e
		}
		out[k] = v
	}
	a.required(r.Context(), out, "bookmarks")
	JSON(w, 200, out)
	return nil
}

// required gives a member the contract requires an empty list when a
// module that is left out of the request (offModules) would have filled
// it; otherwise the answer is the modules' own.
func (a *App) required(ctx context.Context, out map[string]any, member string) {
	if _, ok := out[member]; !ok && a.offModules(ctx) != nil {
		out[member] = []any{}
	}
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
	for _, bp := range a.bookmarkProviders(r.Context(), true) {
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
	if chosen == nil || !slices.Contains(a.bookmarkProviders(r.Context(), false), chosen) {
		return ErrInvalid
	}
	if m, ok := chosen.(Module); ok {
		touch(r.Context(), m)
	}
	return chosen.AddBookmark(w, r, p, b)
}
func (a *App) deleteBookmark(w http.ResponseWriter, r *http.Request, p Principal) error {
	ctx := r.Context()
	e := a.Write(ctx, func(tx *sql.Tx) error {
		if e := Alive(ctx, tx, p); e != nil {
			return e
		}
		for _, b := range a.bookmarkProviders(r.Context(), false) {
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
