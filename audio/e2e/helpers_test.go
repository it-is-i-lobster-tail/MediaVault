//go:build neptone_system

package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"sort"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func ctxTimeout(d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	go func() { <-ctx.Done(); cancel() }()
	return ctx
}

func strs(l []any) []string {
	out := make([]string, 0, len(l))
	for _, x := range l {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func sorted(s []string) []string {
	c := append([]string(nil), s...)
	sort.Strings(c)
	return c
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// auditEntries returns up to n newest audit entries matching q.
func auditEntries(h *harness.H, t testing.TB, q string, n int) []harness.M {
	t.Helper()
	var out []harness.M
	cursor := ""
	for len(out) < n {
		p := "/v1/admin/audit?limit=100"
		if q != "" {
			p += "&q=" + url.QueryEscape(q)
		}
		if cursor != "" {
			p += "&cursor=" + cursor
		}
		m := h.Op.Get(t, p).Want(200).M()
		out = append(out, m.Ms("entries")...)
		cursor = m.S("next_cursor")
		if cursor == "" {
			break
		}
	}
	return out
}

// auditOps returns the set of operations among the newest n entries.
func auditOps(h *harness.H, t testing.TB, n int) map[string]bool {
	t.Helper()
	ops := map[string]bool{}
	for _, e := range auditEntries(h, t, "", n) {
		ops[e.S("operation")] = true
	}
	return ops
}

// pages fetches every page of a cursor-paged list.
func pages(t testing.TB, c *harness.Client, path, key string) []harness.M {
	t.Helper()
	var out []harness.M
	cursor := ""
	for i := 0; i < 100; i++ {
		sep := "?"
		if containsQuery(path) {
			sep = "&"
		}
		p := path + sep + "limit=100"
		if cursor != "" {
			p += "&cursor=" + url.QueryEscape(cursor)
		}
		m := c.Get(t, p).Want(200).M()
		out = append(out, m.Ms(key)...)
		cursor = m.S("next_cursor")
		if cursor == "" {
			return out
		}
	}
	t.Fatalf("%s: more than 100 pages", path)
	return nil
}

func containsQuery(p string) bool {
	for _, c := range p {
		if c == '?' {
			return true
		}
	}
	return false
}
