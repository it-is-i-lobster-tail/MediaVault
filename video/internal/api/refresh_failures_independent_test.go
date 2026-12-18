package api_test

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
)

var requestID = regexp.MustCompile(`"request_id":"[^"]*"`)

// shape is what a caller can see of an answer apart from the date and the
// request id: status, body and the headers that are not per-request.
func shape(r result) string {
	var hs []string
	for k, v := range r.header {
		switch strings.ToLower(k) {
		case "date", "x-request-id":
			continue
		}
		hs = append(hs, k+"="+strings.Join(v, ","))
	}
	sort.Strings(hs)
	return fmt.Sprintf("%d %s %v", r.status, requestID.ReplaceAllString(string(r.body), `"request_id":"-"`), hs)
}

// TestRefreshFailureAnswersAreIdentical: a malformed, an unknown and a dead
// (signed-out) refresh token get byte-identical answers; the median latency
// of each over 200 calls is logged.
func TestRefreshFailureAnswersAreIdentical(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	tok := e.signIn("sub-dead", "Dead", "")
	if r := e.do("POST", "/core/v1/auth/sign-out", tok.AccessToken, nil); r.status/100 != 2 {
		t.Fatalf("sign-out %d %s", r.status, r.body)
	}
	cases := map[string]func(i int) string{
		"malformed": func(i int) string { return fmt.Sprintf("short-%d", i) },
		"unknown":   unknownToken,
		"dead":      func(int) string { return tok.RefreshToken },
	}
	var ref string
	med := map[string]time.Duration{}
	for _, name := range []string{"malformed", "unknown", "dead"} {
		var ds []time.Duration
		for i := range 200 {
			t0 := time.Now()
			r := e.doHeaders("POST", "/core/v1/auth/refresh", "", map[string]any{"refresh_token": cases[name](i)}, nil)
			ds = append(ds, time.Since(t0))
			if r.status != 401 && !(name == "malformed" && r.status == 400) {
				t.Fatalf("%s: %d %s", name, r.status, r.body)
			}
			if i == 0 {
				if name == "malformed" {
					ref = shape(r)
				} else if shape(r) != ref {
					t.Errorf("%s answer differs from the malformed one:\n%s\n%s", name, shape(r), ref)
				}
			}
		}
		sort.Slice(ds, func(a, b int) bool { return ds[a] < ds[b] })
		med[name] = ds[len(ds)/2]
	}
	t.Logf("median latency over 200 calls: malformed %v, unknown %v, dead %v", med["malformed"], med["unknown"], med["dead"])
}

// TestRefreshDeadTokensNeverLimitedOverall: there is no budget of all
// callers. Malformed, unknown, signed-out and expired refresh tokens, sent
// from many addresses, all get the same 401, never a 429; a live token
// then refreshes from another address, and a replayed one is still
// answered as reuse and revokes.
func TestRefreshDeadTokensNeverLimitedOverall(t *testing.T) {
	clk := &fakeClock{}
	clk.ns.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	lim := api.DefaultLimits(clk.now)
	e := newAdvEnv(t, advOpts{limits: &lim, trustedProxies: []string{"127.0.0.0/8"}})
	out := e.signIn("sub-out", "Out", "")
	if r := e.do("POST", "/core/v1/auth/sign-out", out.AccessToken, nil); r.status/100 != 2 {
		t.Fatalf("sign-out %d %s", r.status, r.body)
	}
	old := e.signIn("sub-old", "Old", "")
	if _, err := e.f.DB.Exec(`UPDATE sessions SET refresh_expires_at = 1 WHERE user_id = ?`, old.User.ID); err != nil {
		t.Fatal(err)
	}
	t0 := e.signIn("sub-live", "Live", "")
	kinds := map[string]func(i int) string{
		"malformed":  func(i int) string { return fmt.Sprintf("short-%d", i) },
		"unknown":    unknownToken,
		"signed out": func(int) string { return out.RefreshToken },
		"expired":    func(int) string { return old.RefreshToken },
	}
	var ref string
	n := 0
	for _, name := range []string{"malformed", "unknown", "signed out", "expired"} {
		for i := range 750 {
			r := refreshFrom(e, network(n), kinds[name](i))
			n++
			if r.status != 401 {
				t.Fatalf("%s token %d: %d %s, want 401", name, i, r.status, r.body)
			}
			if ref == "" {
				ref = shape(r)
			} else if shape(r) != ref {
				t.Fatalf("%s answer differs:\n%s\n%s", name, shape(r), ref)
			}
		}
	}
	r := refreshFrom(e, "203.0.113.3", t0.RefreshToken)
	var t1 struct {
		RefreshToken string `json:"refresh_token"`
	}
	e.mustJSON(r, 200, &t1)
	reuse := refreshFrom(e, "203.0.113.4", t0.RefreshToken)
	var p struct{ Code string }
	_ = json.Unmarshal(reuse.body, &p)
	if reuse.status != 401 || p.Code != "session_revoked" {
		t.Fatalf("replay after %d dead tokens: %d %s, want 401 session_revoked", n, reuse.status, reuse.body)
	}
	if r := refreshFrom(e, "203.0.113.5", t1.RefreshToken); r.status == 200 {
		t.Fatal("the newest token still works after a replay: the session was not revoked")
	}
}

// TestRefreshPerAddressLimitStillHolds: one address hammering refresh with
// well-formed junk is cut off by the per-address limit (30 then 429), and
// its own 429s do not touch another address.
func TestRefreshPerAddressLimitStillHolds(t *testing.T) {
	clk := &fakeClock{}
	clk.ns.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	lim := api.DefaultLimits(clk.now)
	e := newAdvEnv(t, advOpts{limits: &lim, trustedProxies: []string{"127.0.0.0/8"}})
	tok := e.signIn("sub-addr", "Addr", "")
	n401, n429 := 0, 0
	for i := range 100 {
		switch refreshFrom(e, "192.0.2.77", unknownToken(i)).status {
		case 401:
			n401++
		case 429:
			n429++
		}
	}
	if n401 != 30 || n429 != 70 {
		t.Errorf("one address: %d answered 401 and %d 429, want 30 and 70", n401, n429)
	}
	if r := refreshFrom(e, "192.0.2.78", tok.RefreshToken); r.status != 200 {
		t.Errorf("another address: %d %s", r.status, r.body)
	}
}
