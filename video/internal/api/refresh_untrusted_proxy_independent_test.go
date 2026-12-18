package api_test

import (
	"context"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
)

// TestRefreshBehindUntrustedProxy records what an honest client sees when
// the proxy in front is not in the trusted list: every client is one
// address, so junk from anyone spends the one per-address refresh limit and
// an honest refresh is answered 429 with Retry-After until it refills.
func TestRefreshBehindUntrustedProxy(t *testing.T) {
	clk := &fakeClock{}
	clk.ns.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	lim := api.DefaultLimits(clk.now)
	e := newAdvEnv(t, advOpts{limits: &lim}) // no trusted proxies
	tok := e.signIn("sub-shared", "Shared", "")
	for i := range 100 {
		refreshFrom(e, network(i), unknownToken(i)) // forwarded address ignored
	}
	r := refreshFrom(e, "198.51.100.1", tok.RefreshToken)
	if r.status != 429 || r.header.Get("Retry-After") == "" {
		t.Fatalf("honest refresh behind an untrusted proxy during a junk flood: %d %s", r.status, r.body)
	}
	clk.advance(10 * time.Second)
	if r := refreshFrom(e, "198.51.100.1", tok.RefreshToken); r.status != 200 {
		t.Fatalf("after the flood stopped: %d %s", r.status, r.body)
	}
}

// TestRefreshDisabledUserSameAnswer: a disabled user's live token gets the
// same 401 as junk.
func TestRefreshDisabledUserSameAnswer(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	e.emailUser("boss@example.com")
	if _, err := e.auth.CreateUser(context.Background(), auth.CreateUserParams{DisplayName: "root", IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	tok := e.signIn("sub-dis", "Dis", "")
	junk := refreshFrom(e, "203.0.113.1", unknownToken(1))
	dis := true
	if _, err := e.auth.UpdateUser(context.Background(), tok.User.ID, auth.UserPatch{Disabled: &dis}); err != nil {
		t.Fatal(err)
	}
	r := refreshFrom(e, "203.0.113.2", tok.RefreshToken)
	if shape(r) != shape(junk) {
		t.Errorf("disabled user's token:\n%s\njunk:\n%s", shape(r), shape(junk))
	}
}
