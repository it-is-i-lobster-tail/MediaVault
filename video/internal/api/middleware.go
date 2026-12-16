package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
)

const (
	// maxBody caps every request body; the API takes only small JSON.
	maxBody = 1 << 20
	// handlerTimeout bounds the work of one request; writeTimeout bounds
	// writing its response. Streaming routes (the event stream, signed
	// media) opt out and bound each write instead.
	handlerTimeout = 30 * time.Second
	writeTimeout   = 60 * time.Second
)

// reqInfo is per-request state shared by the middleware layers and the
// handlers: set early, read by the access log at the end.
type reqInfo struct {
	id       string
	pattern  string
	class    Class
	clientIP string
	ipKey    string
	userID   string
	// streaming marks responses that may run for a long time (the event
	// stream, signed media): no handler timeout, and they bound their own
	// writes instead of the whole response.
	streaming bool
	rec       *statusRecorder
	// body is the buffered request body (at most maxBody bytes).
	body []byte

	bodyTooBig atomic.Bool
}

func (ri *reqInfo) wroteHeader() bool { return ri.rec != nil && ri.rec.status != 0 }

type ctxKey int

const (
	keyInfo ctxKey = iota
	keyPrincipal
)

var noInfo = &reqInfo{}

func infoFrom(ctx context.Context) *reqInfo {
	if ri, ok := ctx.Value(keyInfo).(*reqInfo); ok {
		return ri
	}
	return noInfo
}

// PrincipalFrom returns the authenticated caller, if any.
func PrincipalFrom(ctx context.Context) (auth.Principal, bool) {
	p, ok := ctx.Value(keyPrincipal).(auth.Principal)
	return p, ok
}

// statusRecorder remembers the status for the access log and whether a
// header went out (after which no problem can be written).
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusRecorder) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusRecorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// ReadFrom forwards to the underlying writer's ReadFrom, so a file sent
// through the recorder still goes out with sendfile.
func (w *statusRecorder) ReadFrom(src io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	var n int64
	var err error
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		n, err = rf.ReadFrom(src)
	} else {
		n, err = io.Copy(writerOnly{w.ResponseWriter}, src)
	}
	w.bytes += n
	return n, err
}

// writerOnly hides every method but Write, so io.Copy does not call
// ReadFrom back on the writer it wraps.
type writerOnly struct{ io.Writer }

// Unwrap lets http.ResponseController reach the connection.
func (w *statusRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func newRequestID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// untrustedProxyWarnEvery spaces the warnings of warnUntrustedProxy.
const untrustedProxyWarnEvery = time.Hour

// warnUntrustedProxy logs, at most once an hour, that a request carried
// X-Forwarded-For from a peer that is not a trusted proxy. Nothing can be
// known at start-up (the server cannot tell whether it sits behind a
// proxy), so this is the hint. The header's value is never logged: it is
// whatever the client wrote.
func (s *Server) warnUntrustedProxy(ctx context.Context, peer string) {
	now := s.now().UnixMilli()
	last := s.proxyWarnedAt.Load()
	if last != 0 && now-last < untrustedProxyWarnEvery.Milliseconds() {
		return
	}
	if !s.proxyWarnedAt.CompareAndSwap(last, now) {
		return
	}
	s.log.WarnContext(ctx, "api: a request carried X-Forwarded-For from a peer that is not a trusted proxy, so the header was ignored and the peer taken as the client; "+
		"if cuemarkd is behind a proxy, list it in CUEMARKD_TRUSTED_PROXIES, or every client looks like the proxy (per-IP limits become server-wide)",
		"peer", peer)
}

// outer is the first layer: request id, access log, panic recovery,
// security headers. The request id is always our own; a client-sent
// X-Request-Id is ignored so log lines cannot be forged.
func (s *Server) outer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := s.now()
		rec := &statusRecorder{ResponseWriter: w}
		ri := &reqInfo{id: newRequestID(), rec: rec}
		if a := auth.ClientIP(r, s.d.TrustedProxies); a.IsValid() {
			ri.clientIP, ri.ipKey = a.String(), auth.IPKey(a)
		} else {
			ri.clientIP, ri.ipKey = "", "ip:unknown"
		}
		if auth.ForwardedByUntrusted(r, s.d.TrustedProxies) {
			s.warnUntrustedProxy(r.Context(), ri.clientIP)
		}
		r = r.WithContext(context.WithValue(r.Context(), keyInfo, ri))

		h := rec.Header()
		h.Set("X-Request-Id", ri.id)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-store") // artwork overrides
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		// Nothing the API returns needs to load anything; this also covers
		// the callback's HTML page.
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")

		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				s.log.ErrorContext(r.Context(), "api: panic", "request_id", ri.id, "route", ri.pattern, "panic", v, "stack", string(debug.Stack()))
				if !ri.wroteHeader() {
					writeProblem(rec, ri.id, &apiError{status: http.StatusInternalServerError, code: codeInternal})
				}
			}
			status := rec.status
			if status == 0 {
				status = http.StatusOK
			}
			route := ri.pattern
			if route == "" {
				route = "unmatched"
			}
			// Never the URL: query strings carry login codes on the
			// callback, and an unmatched path is attacker-chosen.
			s.log.LogAttrs(r.Context(), levelFor(status), "http request",
				slog.String("request_id", ri.id), slog.String("method", r.Method), slog.String("route", route),
				slog.Int("status", status), slog.Duration("duration", s.now().Sub(start)),
				slog.String("user_id", ri.userID), slog.String("client_ip", ri.clientIP), slog.Int64("bytes", rec.bytes))
		}()
		next.ServeHTTP(rec, r)
	})
}

// gate resolves the route, applies rate limits and authenticates. It runs
// before the generated wrapper parses anything, so an anonymous caller
// learns nothing about parameters, methods or which paths exist.
func (s *Server) gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ri := infoFrom(r.Context())
		_, pattern := s.mux.Handler(r)
		class, known := s.routes[pattern]
		if known {
			ri.pattern, ri.class = pattern, class
			ri.streaming = class == ClassSigned || pattern == s.eventsRoute
		}
		ipKey := ri.ipKey
		if err := allow(s.limits.AllCallers, globalKey); err != nil {
			s.writeError(w, r, err)
			return
		}
		perIP := s.limits.Global
		if known && pattern == s.artRoute {
			perIP = s.limits.Artwork
		}
		if err := allow(perIP, ipKey); err != nil {
			s.writeError(w, r, err)
			return
		}
		if err := allow(s.routeLimits[pattern], ipKey); known && err != nil {
			s.writeError(w, r, err)
			return
		}
		if known && s.authRoutes[pattern] {
			if err := allow(s.limits.AuthAll, globalKey); err != nil {
				s.writeError(w, r, err)
				return
			}
		}
		if known && (class == ClassPublic || class == ClassSigned) {
			// A signed route never looks at Authorization: a token sent
			// there is neither checked nor needed.
			next.ServeHTTP(w, r)
			return
		}
		tok, err := bearerToken(r)
		if err == nil {
			var p auth.Principal
			if p, err = s.d.Auth.Authenticate(r.Context(), tok); err == nil {
				ri.userID = p.UserID
				r = r.WithContext(context.WithValue(r.Context(), keyPrincipal, p))
				switch {
				case !known:
					s.writeError(w, r, errNotFound)
				case class == ClassAdmin && !p.IsAdmin:
					s.writeError(w, r, &apiError{status: http.StatusForbidden, code: codeForbidden, detail: "this operation needs an admin"})
				default:
					next.ServeHTTP(w, r)
				}
				return
			}
		}
		if !errors.Is(err, auth.ErrUnauthenticated) {
			s.writeError(w, r, err) // the database failed: not the caller's fault
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="cuemarkd"`)
		s.writeError(w, r, err)
	})
}

func allow(l *auth.Limiter, key string) error {
	if l == nil {
		return nil
	}
	return l.Allow(key)
}

// bearerToken reads the access token from the Authorization header, the
// only place a token is accepted. The header must be exactly
// "Bearer <token>": the scheme matched case-insensitively (RFC 9110
// 11.1), one space, and a token in the alphabet and length the server
// issues. Tabs, extra or trailing white space and anything after the token
// are refused rather than trimmed, so there is one spelling of a credential.
func bearerToken(r *http.Request) (string, error) {
	vals := r.Header.Values("Authorization")
	if len(vals) != 1 {
		return "", auth.ErrUnauthenticated
	}
	const scheme = "Bearer "
	v := vals[0]
	if len(v) <= len(scheme) || !strings.EqualFold(v[:len(scheme)], scheme) {
		return "", auth.ErrUnauthenticated
	}
	tok := v[len(scheme):]
	if !auth.WellFormedToken(tok) {
		return "", auth.ErrUnauthenticated
	}
	return tok, nil
}

// inner runs right before the generated wrapper: body cap, buffering and
// deadlines. The body is read here, once, so that strictBody can decode it
// a second time with unknown members refused after the generated wrapper
// has consumed it.
func (s *Server) inner(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ri := infoFrom(r.Context())
		if !ri.streaming {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(writeTimeout))
			ctx, cancel := context.WithTimeout(r.Context(), handlerTimeout)
			defer cancel()
			r = r.WithContext(ctx)
		}
		if r.Body != nil && r.Body != http.NoBody {
			buf, err := io.ReadAll(&capReader{ReadCloser: http.MaxBytesReader(w, r.Body, maxBody), ri: ri})
			if err != nil {
				var mbe *http.MaxBytesError
				if !errors.As(err, &mbe) {
					err = badRequest("request body could not be read")
				}
				s.writeError(w, r, err)
				return
			}
			ri.body = buf
			r.Body = io.NopCloser(bytes.NewReader(buf))
		}
		next.ServeHTTP(w, r)
	})
}

// strictBody is a strict-handler middleware that refuses request bodies
// with members the operation's request schema does not define. The
// generated wrapper decodes bodies with encoding/json's defaults, which
// ignore unknown members; this re-decodes the buffered body into a fresh
// value of the operation's body type with DisallowUnknownFields before the
// handler runs. The body type is found from the request object's Body
// field, so new operations are covered without a list to keep.
func (s *Server) strictBody(f apigen.StrictHandlerFunc, operationID string) apigen.StrictHandlerFunc {
	required := requiredChecked[operationID]
	return func(ctx context.Context, w http.ResponseWriter, r *http.Request, request any) (any, error) {
		body := infoFrom(ctx).body
		if len(bytes.TrimSpace(body)) == 0 {
			return f(ctx, w, r, request)
		}
		rv := reflect.ValueOf(request)
		if rv.Kind() != reflect.Struct {
			return f(ctx, w, r, request)
		}
		bf, ok := rv.Type().FieldByName("Body")
		if !ok || bf.Type.Kind() != reflect.Pointer {
			return f(ctx, w, r, request)
		}
		dst := reflect.New(bf.Type.Elem()).Interface()
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(dst); err != nil {
			if name, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
				return nil, badRequest("unknown field " + quoteShort(strings.Trim(name, `"`)) + " in the request body")
			}
			return nil, badRequest("request body is not valid JSON for this operation")
		}
		// The generated wrapper stops after the first JSON value, so
		// `{...} junk` would otherwise be accepted.
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return nil, badRequest("request body has data after the JSON value")
		}
		if required {
			if err := checkRequired(bf.Type.Elem(), body); err != nil {
				return nil, err
			}
		}
		return f(ctx, w, r, request)
	}
}

// requiredChecked lists the operations whose required body members are
// enforced by checkRequired: those where a missing member, decoded as zero,
// would be taken as a real value and change stored state (a position of 0).
// Elsewhere a missing member is caught by the handler's own checks or is
// harmless as its zero value (an empty refresh token is an unknown one,
// 401), and the access matrix relies on that ordering.
var requiredChecked = map[string]bool{
	"ReportProgress":  true,
	"SetItemProgress": true,
}

// checkRequired refuses a body that leaves out, or sets to null, a member
// the schema requires. The generated models give required members value
// types and json tags without omitempty (optional ones are pointers with
// omitempty), and encoding/json leaves a missing or null member at its zero
// value, which a handler cannot tell from a real zero. Only the top level
// is checked; nested objects are validated by their handlers.
func checkRequired(t reflect.Type, body []byte) error {
	if t.Kind() != reflect.Struct {
		return nil
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(body, &members); err != nil || members == nil {
		return badRequest("request body must be a JSON object")
	}
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		if !sf.IsExported() || sf.Type.Kind() == reflect.Pointer {
			continue
		}
		name, opts, _ := strings.Cut(sf.Tag.Get("json"), ",")
		if name == "" || name == "-" || strings.Contains(opts, "omitempty") {
			continue
		}
		raw, ok := members[name]
		if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return badRequest(quoteShort(name) + " is required")
		}
	}
	return nil
}

// capReader notes that the body cap was hit even if a decoder above it
// swallows the *http.MaxBytesError.
type capReader struct {
	io.ReadCloser
	ri *reqInfo
}

func (c *capReader) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		c.ri.bodyTooBig.Store(true)
	}
	return n, err
}

func levelFor(status int) slog.Level {
	if status >= 500 {
		return slog.LevelError
	}
	return slog.LevelInfo
}
