//go:build neptone_system

package e2e

import (
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(14, "enrollment_abuse", parallel, s14EnrollmentAbuse) }

// s14EnrollmentAbuse: wrong, unknown, malformed, reused, cancelled, locked
// and expired codes; bad CSRs; per-source lockout, request rate and
// connection budgets; and an enrollment listener that serves nothing but
// redeem. Every abusive request comes from a fresh source address (a
// one-shot container on the stack network) so the host's budget, shared by
// the other scenarios, is never touched.
func s14EnrollmentAbuse(h *harness.H) {
	t := h.T
	acct := h.CreateAccount(t, "s14", "books-main")
	newEn := func(tag string) harness.Enrollment { return h.NewEnrollment(t, acct, harness.Unique("s14-"+tag)) }
	expiring := newEn("expiring") // checked after the code TTL (60 s in the system-test config)
	expiringAt := time.Unix(expiring.ExpiresAt, 0)

	h.Step("source 1: code and CSR abuse, then the listener's surface")
	lock, reuse, cancel, other := newEn("lock"), newEn("reuse"), newEn("cancel"), newEn("other")
	h.Op.Delete(t, "/v1/admin/enrollments/"+cancel.EnrollmentID).Want(200)
	h.Op.Delete(t, "/v1/admin/enrollments/"+cancel.EnrollmentID).WantProblem(409, "enrollment_not_pending")
	wrong := lock.Code[:8] + strings.Repeat("a", 26)
	unknown := "zzzzzzzz" + strings.Repeat("b", 26)
	big := `{"code":"` + other.Code + `","csr_pem":"` + strings.Repeat("A", 17<<10) + `"}`
	nf := []harness.Step{
		{Kind: "http", Method: "GET", Path: "/"},
		{Kind: "http", Method: "GET", Path: "/v1/me"},
		{Kind: "http", Method: "GET", Path: "/v1/enrollments/redeem"},
		{Kind: "http", Method: "POST", Path: "/v1/enrollments/redeem?x=1", Body: "{}"},
		{Kind: "http", Method: "POST", Path: "/v1/admin/accounts", Body: "{}"},
		{Kind: "http", Method: "GET", Path: "/v1/admin/metrics"},
		{Kind: "http", Method: "OPTIONS", Path: "/v1/enrollments/redeem"},
		{Kind: "http", Method: "GET", Path: "/healthz"},
	}
	steps := []harness.Step{
		{Kind: "redeem", QR: lock.QRPayload, Code: wrong, Repeat: 5},                                                 // 0-4: wrong secret, the 5th locks
		{Kind: "redeem", QR: lock.QRPayload},                                                                         // 5: the right code, now locked
		{Kind: "redeem", QR: other.QRPayload, Code: unknown},                                                         // 6: unknown selector
		{Kind: "redeem", QR: other.QRPayload, Code: "NOT-A-CODE"},                                                    // 7: malformed
		{Kind: "redeem", QR: other.QRPayload, CSR: "mismatch"},                                                       // 8: challenge differs from code
		{Kind: "redeem", QR: other.QRPayload, CSR: "ecdsa"},                                                          // 9
		{Kind: "redeem", QR: other.QRPayload, CSR: "nochallenge"},                                                    // 10
		{Kind: "redeem", QR: other.QRPayload, CSR: "garbage"},                                                        // 11
		{Kind: "redeem", QR: reuse.QRPayload, KeyID: "a"},                                                            // 12: 201
		{Kind: "redeem", QR: reuse.QRPayload, KeyID: "a"},                                                            // 13: replay 200
		{Kind: "redeem", QR: reuse.QRPayload, KeyID: "b"},                                                            // 14: another key 403
		{Kind: "redeem", QR: cancel.QRPayload},                                                                       // 15: cancelled 403
		{Kind: "http", Method: "POST", Path: "/v1/enrollments/redeem", Body: big},                                    // 16: oversized
		{Kind: "http", Method: "POST", Path: "/v1/enrollments/redeem", Body: `{"code":"x","csr_pem":"y","extra":1}`}, // 17
	}
	steps = append(steps, nf...)
	res, src1 := h.Steps(t, steps)
	if len(res) != 18+len(nf) {
		t.Fatalf("source 1: %d results for %d steps", len(res), 18+len(nf))
	}
	want := func(i, status int, code, what string) {
		if res[i].Status != status || res[i].Code != code {
			t.Errorf("%s: %d %q (%s), want %d %s", what, res[i].Status, res[i].Code, res[i].Error, status, code)
		}
	}
	for i := 0; i < 5; i++ {
		want(i, 403, "enrollment_refused", "wrong secret")
	}
	want(5, 403, "enrollment_refused", "correct code after the lock")
	want(6, 403, "enrollment_refused", "unknown selector")
	want(7, 403, "enrollment_refused", "malformed code")
	want(8, 403, "enrollment_refused", "challenge differs from the code")
	want(9, 400, "invalid_csr", "ECDSA CSR")
	want(10, 400, "invalid_csr", "CSR without challenge")
	want(11, 400, "invalid_csr", "garbage CSR")
	want(12, 201, "", "first redemption")
	want(13, 200, "", "replay with the same key")
	want(14, 403, "enrollment_refused", "consumed code, different key")
	want(15, 403, "enrollment_refused", "cancelled code")
	want(16, 400, "invalid_request", "oversized body")
	want(17, 400, "invalid_request", "unknown member")
	for i := range nf {
		r := res[18+i]
		if r.Status != 404 || r.Code != "not_found" || !strings.HasPrefix(r.CT, "application/json") {
			t.Errorf("%s %s on the enrollment listener: %d %q %q, want 404 not_found", nf[i].Method, nf[i].Path, r.Status, r.Code, r.CT)
		}
	}
	// Timing must not reveal whether a selector exists.
	h.Logf("wrong secret %d ms, unknown selector %d ms", res[1].MS, res[6].MS)

	enState := func(id string) harness.M {
		for _, e := range h.Op.Get(t, "/v1/admin/enrollments?account_id="+acct).Want(200).M().Ms("enrollments") {
			if e.S("id") == id {
				return e
			}
		}
		return nil
	}
	if e := enState(lock.EnrollmentID); e == nil || e.S("state") != "locked" || e.N("failures") != 5 {
		t.Errorf("enrollment after 5 wrong secrets: %v, want locked with 5 failures", e)
	}
	if e := enState(reuse.EnrollmentID); e == nil || e.S("state") != "redeemed" || e.S("device_id") != res[12].DeviceID {
		t.Errorf("reused enrollment: %v", e)
	}
	if e := enState(cancel.EnrollmentID); e == nil || e.S("state") != "cancelled" {
		t.Errorf("cancelled enrollment: %v", e)
	}
	if e := enState(other.EnrollmentID); e == nil || e.S("state") != "pending" || e.N("failures") != 0 {
		t.Errorf("the target of the bad-CSR attempts: %v, want pending with 0 failures (only a wrong secret for a known selector counts)", e)
	}
	locked := 0
	for _, e := range auditEntries(h, t, "enrollment-locked", 200) {
		if strings.Contains(e.S("target"), lock.EnrollmentID) || strings.Contains(e.S("target"), lock.DeviceURI) {
			locked++
		}
	}
	if locked != 1 {
		t.Errorf("%d enrollment-locked audit entries for %s, want 1", locked, lock.EnrollmentID)
	}
	h.Op.Post(t, "/v1/admin/enrollments", map[string]any{"account_id": acct, "device_label": strings.TrimPrefix(lock.DeviceURI, "urn:neptone:device:")}).
		WantProblem(409, "device_label_in_use")
	h.Op.Delete(t, "/v1/admin/enrollments/"+lock.EnrollmentID).Want(200)
	h.Logf("source 1 was %s", src1)

	h.Step("source 2: the 15-minute block after 20 refusals; other sources are unaffected")
	good := newEn("after-block")
	res2, src2 := h.Steps(t, []harness.Step{
		{Kind: "redeem", QR: good.QRPayload, Code: unknown, Repeat: 20},
		// Twice: the connection that carried the 20th refusal can be closed
		// by the server while the next request is written (broken pipe,
		// status 0); the retry from the same source must be the 429.
		{Kind: "redeem", QR: good.QRPayload, Repeat: 2},
	})
	for i := 0; i < 20; i++ {
		if res2[i].Status != 403 {
			t.Errorf("refusal %d from %s: %d %s", i+1, src2, res2[i].Status, res2[i].Code)
			break
		}
	}
	if r := res2[20]; !(r.Status == 429 && r.Code == "rate_limited") && r.Status != 0 {
		t.Errorf("a valid code from a blocked source: %d %q, want 429 rate_limited", r.Status, r.Code)
	}
	if r := res2[21]; r.Status != 429 || r.Code != "rate_limited" {
		t.Errorf("a valid code from a blocked source, again: %d %q (%s), want 429 rate_limited", r.Status, r.Code, r.Error)
	}
	h.Redeem(t, good.QRPayload, strings.TrimPrefix(good.DeviceURI, "urn:neptone:device:")).Get(t, "/v1/me").Want(200)

	h.Step("source 3: per-source request rate (60/min in this config)")
	rate := newEn("rate")
	res3, src3 := h.Steps(t, []harness.Step{
		{Kind: "redeem", QR: rate.QRPayload, KeyID: "k"},
		{Kind: "redeem", QR: rate.QRPayload, KeyID: "k", Repeat: 62},
	})
	ok, limited := 0, 0
	for _, r := range res3 {
		switch {
		case r.Status == 200 || r.Status == 201:
			ok++
		case r.Status == 429 && r.Code == "rate_limited":
			limited++
		default:
			t.Errorf("rate step from %s: %d %q %s", src3, r.Status, r.Code, r.Error)
		}
	}
	if ok > 60 || limited < 3 {
		t.Errorf("63 requests within a minute from one source: %d served, %d rate_limited; want at most 60 served", ok, limited)
	}

	h.Step("source 4: per-source concurrent connection budget (4)")
	res4, _ := h.Steps(t, []harness.Step{{Kind: "connect", Count: 10}})
	if res4[0].OK < 1 || res4[0].OK > 4 {
		t.Errorf("10 simultaneous connections from one source: %d completed handshakes, want 1..4", res4[0].OK)
	}

	h.Step("an expired code is refused")
	if d := time.Until(expiringAt.Add(2 * time.Second)); d > 0 {
		h.Logf("waiting %s for the code TTL", d.Round(time.Second))
		time.Sleep(d)
	}
	res5, _ := h.Steps(t, []harness.Step{{Kind: "redeem", QR: expiring.QRPayload}})
	if res5[0].Status != 403 || res5[0].Code != "enrollment_refused" {
		t.Errorf("expired code: %d %q", res5[0].Status, res5[0].Code)
	}
	if e := enState(expiring.EnrollmentID); e == nil || e.S("state") != "expired" {
		t.Errorf("expired enrollment state: %v", e)
	}
}
