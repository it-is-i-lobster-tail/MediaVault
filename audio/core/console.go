package core

import (
	"context"
	"database/sql/driver"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"modernc.org/sqlite"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

// ConsoleSessionHeader carries the admin console's browser-session tag (the
// first 16 hex characters of SHA-256 of the console's session id). It is
// honoured only from a urn:neptone:console: identity and recorded with every
// audit row that request writes, so an action traces to a browser session.
const ConsoleSessionHeader = "X-Neptone-Console-Session"

var consoleSessionTag = regexp.MustCompile(`^[0-9a-f]{16}$`)

type consoleSessionKey struct{}

// ConsoleSession returns the console browser-session tag in ctx, or "".
func ConsoleSession(ctx context.Context) string {
	s, _ := ctx.Value(consoleSessionKey{}).(string)
	return s
}

// WithConsoleSession returns ctx carrying a console browser-session tag.
func WithConsoleSession(ctx context.Context, tag string) context.Context {
	return context.WithValue(ctx, consoleSessionKey{}, tag)
}

// consoleSession reads the session header for a console identity: absent is
// "", malformed or repeated is invalid. Other identities' headers are ignored.
func consoleSession(r *http.Request, uri string) (string, error) {
	if !transport.IsConsole(uri) {
		return "", nil
	}
	v := r.Header.Values(ConsoleSessionHeader)
	switch {
	case len(v) == 0:
		return "", nil
	case len(v) == 1 && consoleSessionTag.MatchString(v[0]):
		return v[0], nil
	}
	return "", ErrInvalid
}

// StrictQuery parses a raw query string, refusing what url.ParseQuery would
// silently drop or reinterpret: malformed percent-escapes, ';' separators,
// empty keys and repeated keys. Keys outside allowed are refused too.
func StrictQuery(raw string, allowed ...string) (url.Values, error) {
	out := url.Values{}
	if raw == "" {
		return out, nil
	}
	for part := range strings.SplitSeq(raw, "&") {
		if strings.Contains(part, ";") {
			return nil, ErrInvalid
		}
		k, v, _ := strings.Cut(part, "=")
		key, e1 := url.QueryUnescape(k)
		val, e2 := url.QueryUnescape(v)
		if e1 != nil || e2 != nil || key == "" || out.Has(key) {
			return nil, ErrInvalid
		}
		ok := false
		for _, a := range allowed {
			ok = ok || a == key
		}
		if !ok {
			return nil, ErrInvalid
		}
		out.Set(key, val)
	}
	return out, nil
}

// Fold is the case folding used by admin text search: Unicode simple
// lower-casing (strings.ToLower). It is not full case folding (ß ≠ ss) and
// does no normalisation (é as one code point ≠ e + combining accent).
func Fold(s string) string { return strings.ToLower(s) }

func init() {
	// neptone_fold(text) exposes Fold to SQL (SQLite's lower() is ASCII-only).
	sqlite.MustRegisterDeterministicScalarFunction("neptone_fold", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		switch v := args[0].(type) {
		case string:
			return Fold(v), nil
		case []byte:
			return Fold(string(v)), nil
		case nil:
			return nil, nil
		}
		return nil, errors.New("neptone_fold: text expected")
	})
}

// ConsoleOperatorHeader is supplied by the trusted mTLS console relay.
// Only accept it alongside a validated session tag from a console identity.
const ConsoleOperatorHeader = "X-Neptone-Console-Operator"

var operatorSlug = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)

type consoleOperatorKey struct{}

func consoleOperator(r *http.Request, uri, tag string) (string, error) {
	v := r.Header.Values(ConsoleOperatorHeader)
	if !transport.IsConsole(uri) || len(v) == 0 {
		return "", nil
	}
	if tag == "" || len(v) != 1 || !operatorSlug.MatchString(v[0]) {
		return "", ErrInvalid
	}
	return v[0], nil
}

// ConsoleActor qualifies the account in audit rows without changing the
// account used for permissions, self-lockout checks or rate limiting.
func ConsoleActor(ctx context.Context, account string) string {
	if name, _ := ctx.Value(consoleOperatorKey{}).(string); name != "" {
		return account + ":" + name
	}
	return account
}
