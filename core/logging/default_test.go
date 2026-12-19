package logging

import "testing"

// TestNoDefaultLoggerFallback: a package that is given no logger must not
// borrow slog.Default() (before a main sets it, a plain-text stderr
// logger without service or version).
func TestNoDefaultLoggerFallback(t *testing.T) {
	for _, h := range slogUses(t, map[string]bool{"Default": true}, true) {
		t.Errorf("%s: use logging.Discard() or require a logger", h)
	}
}
