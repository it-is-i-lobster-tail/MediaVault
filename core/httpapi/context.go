package httpapi

import (
	"context"
	"net/http"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
)

// QuoteShort quotes a value for a problem detail: at most 40 bytes, valid
// UTF-8.
func QuoteShort(s string) string {
	if len(s) > 40 {
		s = s[:40] + "…"
	}
	return `"` + strings.ToValidUTF8(s, "?") + `"`
}

// Principal returns the caller the gate authenticated, if any.
func Principal(ctx context.Context) (auth.Principal, bool) {
	p, ok := ctx.Value(keyPrincipal).(auth.Principal)
	return p, ok
}

// RequirePrincipal returns the authenticated caller. Its absence on a
// signed-in route would be a wiring bug; answer 401 rather than serve.
func RequirePrincipal(ctx context.Context) (auth.Principal, error) {
	p, ok := Principal(ctx)
	if !ok {
		return auth.Principal{}, auth.ErrUnauthenticated
	}
	return p, nil
}

// ClientIP is the request's client address as the host resolved it
// (trusted proxies honoured), or "".
func ClientIP(ctx context.Context) string { return infoFrom(ctx).clientIP }

// IPKey is the client's rate-limit key (IPv6 grouped by /64).
func IPKey(ctx context.Context) string { return infoFrom(ctx).ipKey }

// RequestID is the request's id, also sent as X-Request-Id.
func RequestID(ctx context.Context) string { return infoFrom(ctx).id }

// Route is the matched route pattern, or "".
func Route(ctx context.Context) string { return infoFrom(ctx).pattern }

// WroteHeader reports whether the response has started, after which no
// problem can be written.
func WroteHeader(ctx context.Context) bool { return infoFrom(ctx).wroteHeader() }

// SetUserID names the caller in the access log, for routes that find their
// caller themselves (signed routes).
func SetUserID(ctx context.Context, id string) {
	if ri := infoFrom(ctx); ri != noInfo {
		ri.userID = id
	}
}

// Recorder is the access log's response writer: it keeps the status and
// byte count and still hands a file to the connection's ReadFrom.
type Recorder = statusRecorder

// NewRecorder wraps w as the access log does, for code below the host
// that must keep working through it (sendfile).
func NewRecorder(w http.ResponseWriter) *Recorder { return &statusRecorder{ResponseWriter: w} }

// Status is the status written so far (0 for none).
func (w *statusRecorder) Status() int { return w.status }

// Bytes is the count of body bytes written.
func (w *statusRecorder) Bytes() int64 { return w.bytes }
