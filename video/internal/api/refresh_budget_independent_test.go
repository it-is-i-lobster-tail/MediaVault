package api_test

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
)

// unknownToken is a well-formed (43 base64url characters) refresh token no
// session holds: it passes the cheap check and reaches the database.
func unknownToken(i int) string { return fmt.Sprintf("%043d", i) }

// network is the i-th distinct IPv6 /64.
// The index sits in the third group, so networks differ even as /56s.
func network(i int) string { return fmt.Sprintf("2001:db8:%x::1", i) }

// honestIP is a different IPv4 address for every call: honest devices are
// not behind one address.
func honestIP(i int) string { return fmt.Sprintf("198.51.%d.%d", 100+i/250%100, 1+i%250) }

func refreshFrom(e *env, ip, token string) result {
	e.t.Helper()
	return e.doHeaders("POST", "/core/v1/auth/refresh", "", map[string]any{"refresh_token": token}, map[string]string{"X-Forwarded-For": ip})
}

// TestRefreshBudgetFloodCost measures what it takes to starve honest
// refreshes under the default limits: requests carrying unknown tokens spend
// refresh's all-callers budget exactly as real ones do. It asserts the
// designed shape (a bounded budget that answers 429 with Retry-After and
// recovers by itself) and logs the numbers.
func TestRefreshBudgetFloodCost(t *testing.T) {
	clk := &fakeClock{}
	clk.ns.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	lim := api.DefaultLimits(clk.now)
	e := newAdvEnv(t, advOpts{limits: &lim, trustedProxies: []string{"127.0.0.0/8"}})
	honest := e.signIn("sub-honest", "Honest", "").RefreshToken

	// Burst: networks of 30 unknown-token requests each, until an honest
	// refresh (from its own address) is refused.
	sent, nets := 0, 0
	var refused result
	for ; nets < 200; nets++ {
		for range 30 {
			refreshFrom(e, network(nets), unknownToken(sent))
			sent++
		}
		r := refreshFrom(e, honestIP(nets), honest)
		if r.status == 429 {
			refused = r
			break
		}
		if r.status != 200 {
			t.Fatalf("honest refresh: %d %s", r.status, r.body)
		}
		var ts struct {
			RefreshToken string `json:"refresh_token"`
		}
		e.mustJSON(r, 200, &ts)
		honest = ts.RefreshToken
	}
	if refused.status != 429 {
		t.Fatalf("%d unknown-token refreshes from %d networks never starved an honest one", sent, nets)
	}
	ra := refused.header.Get("Retry-After")
	if n, err := strconv.Atoi(ra); err != nil || n < 1 {
		t.Errorf("429 without a usable Retry-After: %q", ra)
	}
	t.Logf("burst: %d unknown-token requests from %d distinct /64s drained the budget; honest refresh then got 429 Retry-After %ss", sent, nets+1, ra)

	// Sustained: for each flood rate, how often an honest refresh succeeds
	// (one honest try per 100 flood requests, 10 s of flood).
	for _, rate := range []int{100, 200, 400, 1000} {
		step := time.Second / time.Duration(rate)
		ok, tries := 0, 0
		for i := range rate * 10 {
			clk.advance(step)
			refreshFrom(e, network(1000+i%4000), unknownToken(sent))
			sent++
			if i%100 == 99 {
				tries++
				r := refreshFrom(e, honestIP(1000+i), honest)
				if r.status == 200 {
					ok++
					var ts struct {
						RefreshToken string `json:"refresh_token"`
					}
					e.mustJSON(r, 200, &ts)
					honest = ts.RefreshToken
				}
			}
		}
		t.Logf("sustained %4d unknown-token req/s over 10 s: honest refresh succeeded %d of %d tries", rate, ok, tries)
	}

	// The budget is refilled by time alone: nothing sticks.
	clk.advance(30 * time.Second)
	if r := refreshFrom(e, honestIP(5), honest); r.status != 200 {
		t.Fatalf("refresh 30 s after the flood: %d %s", r.status, r.body)
	}
}

// TestRefreshFloodLeavesSignInAlone: refresh traffic, even a drained refresh
// budget, does not spend the sign-in budget (AuthAll) or its per-address
// limits.
func TestRefreshFloodLeavesSignInAlone(t *testing.T) {
	clk := &fakeClock{}
	clk.ns.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	lim := api.DefaultLimits(clk.now)
	e := newAdvEnv(t, advOpts{limits: &lim, trustedProxies: []string{"127.0.0.0/8"}})
	limited := 0
	for i := range 3000 {
		if refreshFrom(e, network(i%700), unknownToken(i)).status == 429 {
			limited++
		}
	}
	if limited == 0 {
		t.Fatal("3000 refreshes never hit a limit: the flood proves nothing")
	}
	for i := range 40 {
		r := e.doHeaders("POST", "/core/v1/auth/passkey/start", "", map[string]any{}, map[string]string{"X-Forwarded-For": network(5000 + i)})
		if r.status == 429 {
			t.Fatalf("passkey start %d from a fresh network answered 429 after a refresh flood: %s", i, r.body)
		}
	}
	tok := e.signIn("sub-after-flood", "After", "")
	if tok.AccessToken == "" {
		t.Fatal("no sign-in after a refresh flood")
	}
}

// TestRefreshIPNotDodgedByForgedForwardedFor: from a peer that is not a
// trusted proxy, X-Forwarded-For does not pick the per-address bucket, so
// forging it does not escape the per-address refresh limit.
func TestRefreshIPNotDodgedByForgedForwardedFor(t *testing.T) {
	clk := &fakeClock{}
	clk.ns.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	lim := api.DefaultLimits(clk.now)
	e := newAdvEnv(t, advOpts{limits: &lim}) // no trusted proxies
	limited := 0
	for i := range 100 {
		if refreshFrom(e, network(i), unknownToken(i)).status == 429 {
			limited++
		}
	}
	if limited < 60 {
		t.Fatalf("only %d of 100 refreshes with forged forwarding headers were limited (per-address burst is 30)", limited)
	}
}

// TestRefusedRefreshKeepsToken: a refresh answered 429, by the all-callers
// budget or by the per-address one, neither rotates nor revokes the token:
// the same token works once the limit lets it through.
func TestRefusedRefreshKeepsToken(t *testing.T) {
	for _, mode := range []string{"all", "ip"} {
		t.Run(mode, func(t *testing.T) {
			clk := &fakeClock{}
			clk.ns.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
			l := &api.Limits{}
			if mode == "all" {
				l.RefreshAll = auth.NewLimiter(time.Hour, 1, 1, clk.now)
			} else {
				l.Refresh = auth.NewLimiter(time.Hour, 1, 0, clk.now)
			}
			e := newAdvEnv(t, advOpts{limits: l, trustedProxies: []string{"127.0.0.0/8"}})
			tok := e.signIn("sub-keep", "Keep", "").RefreshToken
			refreshFrom(e, "203.0.113.1", unknownToken(1)) // spends the one token
			for range 3 {
				if r := refreshFrom(e, "203.0.113.1", tok); r.status != 429 {
					t.Fatalf("refresh over the budget: %d %s", r.status, r.body)
				}
			}
			clk.advance(2 * time.Hour)
			if r := refreshFrom(e, "203.0.113.1", tok); r.status != 200 {
				t.Fatalf("the token did not survive refused refreshes: %d %s", r.status, r.body)
			}
		})
	}
}

// TestRefreshReuseStillDetectedUnderLimiter: with the new budget in place a
// replayed (rotated-out) refresh token still revokes the session, and the
// newest token then stops working.
func TestRefreshReuseStillDetectedUnderLimiter(t *testing.T) {
	clk := &fakeClock{}
	clk.ns.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	lim := api.DefaultLimits(clk.now)
	e := newAdvEnv(t, advOpts{limits: &lim, trustedProxies: []string{"127.0.0.0/8"}})
	first := e.signIn("sub-reuse", "Reuse", "")
	r := refreshFrom(e, "203.0.113.5", first.RefreshToken)
	var second struct {
		RefreshToken string `json:"refresh_token"`
	}
	e.mustJSON(r, 200, &second)
	if second.RefreshToken == first.RefreshToken {
		t.Fatal("refresh token not rotated")
	}
	if r := refreshFrom(e, "203.0.113.5", first.RefreshToken); r.status != 401 {
		t.Fatalf("replayed token: %d %s, want 401", r.status, r.body)
	}
	clk.advance(10 * time.Second)
	if r := refreshFrom(e, "203.0.113.5", second.RefreshToken); r.status != 401 {
		t.Fatalf("the newest token after a replay: %d %s, want 401 (session revoked)", r.status, r.body)
	}
}
