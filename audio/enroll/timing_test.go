package enroll_test

import (
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/enroll"
)

// TestRefusalTimingDoesNotRevealSelectors compares handler latency of a
// known selector with a wrong secret against an unknown selector. Both must
// cost the same database write; before equalisation the known case was
// 50-200 µs slower depending on the machine (about 230 µs on Linux).
//
// To stay stable on a loaded host without hiding a real gap:
//   - Requests run in adjacent pairs, alternating which goes first, and the
//     statistic is the median of the per-pair differences, so contention
//     that drifts slowly hits both sides of a pair alike.
//   - Five blocks are measured and the test uses the median of the block
//     estimates. A burst of contention spoils one block; a real gap shifts
//     every block, so it still fails.
//   - Failing needs both an absolute gap (30 µs) and a relative one (15% of
//     the unknown-selector median), so neither a slow nor a fast machine
//     decides the outcome.
//
// It is skipped under -race and -short.
func TestRefusalTimingDoesNotRevealSelectors(t *testing.T) {
	if raceEnabled || testing.Short() {
		t.Skip("timing comparison needs an uninstrumented, full run")
	}
	x := newEnv(t, envOptions{config: func(c *coreEnrollmentConfig) { c.PerIPPerMinute = 600; c.IPFailureLimit = 1000; c.MaxFailures = 20 }})
	c := x.enrollment(x.account("Tim"), "tim-phone")
	h := x.mod.RedeemHandler()
	const blocks, pairs = 5, 200
	body := func(code string) string { return redeemBody(code, newKey(t), code) }
	addr := 0
	run := func(b string) time.Duration {
		addr++
		r := httptest.NewRequest("POST", enroll.RedeemPath, strings.NewReader(b))
		r.RemoteAddr = fmt.Sprintf("10.%d.%d.%d:1", addr>>16&255, addr>>8&255, addr&255)
		w := httptest.NewRecorder()
		start := time.Now()
		h.ServeHTTP(w, r)
		d := time.Since(start)
		if w.Code != 403 {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
		return d
	}
	median := func(ds []time.Duration) time.Duration {
		ds = slices.Clone(ds)
		slices.Sort(ds)
		return ds[len(ds)/2]
	}
	gaps, bases := make([]time.Duration, blocks), make([]time.Duration, blocks)
	for b := range blocks {
		known, unknown := make([]string, pairs), make([]string, pairs)
		for i := range pairs {
			wrong := c.Code[:8] + strings.Repeat(string("abcdefghijklmnopqrstuvwxyz234567"[i%32]), 26)
			if wrong == c.Code {
				wrong = c.Code[:8] + strings.Repeat("7", 26)
			}
			known[i] = body(wrong)
			other, _ := enroll.NewCode()
			unknown[i] = body(other)
		}
		diffs, du := make([]time.Duration, pairs), make([]time.Duration, pairs)
		for i := range pairs {
			if i%10 == 0 {
				x.exec("UPDATE enrollments SET failures=0, state='pending' WHERE id=?", c.ID)
			}
			var k, u time.Duration
			if i%2 == 0 {
				k = run(known[i])
				u = run(unknown[i])
			} else {
				u = run(unknown[i])
				k = run(known[i])
			}
			diffs[i], du[i] = k-u, u
		}
		gaps[b], bases[b] = median(diffs), median(du)
		t.Logf("block %d: median paired gap %v, unknown selector median %v", b, gaps[b], bases[b])
	}
	gap, base := median(gaps), median(bases)
	t.Logf("median of blocks: known selector slower by %v (unknown selector %v)", gap, base)
	if gap > 30*time.Microsecond && float64(gap) > 0.15*float64(base) {
		t.Fatalf("known selector is %v slower than unknown (median of %d blocks, unknown median %v)", gap, blocks, base)
	}
}
