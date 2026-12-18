package audiocore

import (
	"database/sql/driver"
	"errors"
	"net/url"
	"strings"

	"modernc.org/sqlite"
)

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
	// mediavault_fold(text) exposes Fold to SQL (SQLite's lower() is ASCII-only).
	sqlite.MustRegisterDeterministicScalarFunction("mediavault_fold", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		switch v := args[0].(type) {
		case string:
			return Fold(v), nil
		case []byte:
			return Fold(string(v)), nil
		case nil:
			return nil, nil
		}
		return nil, errors.New("mediavault_fold: text expected")
	})
}
