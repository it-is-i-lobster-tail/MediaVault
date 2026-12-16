package enroll_test

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/enroll"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport/tlstest"
)

type sqlTx = sql.Tx

func TestEnrollHappyPath(t *testing.T) {
	x := newEnv(t, envOptions{})
	acct := x.account("Alice")
	c := x.enrollment(acct, "alice-phone")
	if len(c.Payload) > 220 || c.QR.ServerName != "localhost" || c.QR.EnrollAddress != x.enrollAddr || c.QR.APIAddress != x.mainAddr ||
		c.QR.ServerCASHA256 != sha256.Sum256(x.lab.ServerRoot.Raw) || c.QR.Code != c.Code || c.QR.ExpiresAt-time.Now().Unix() > 600 || c.QR.ExpiresAt-time.Now().Unix() < 590 {
		t.Fatalf("payload %q %+v", c.Payload, c.QR)
	}
	if qr := c.Body["qr"].(map[string]any); qr["code"] != c.Code || qr["server_ca_sha256"] == "" {
		t.Fatalf("qr fields %v", qr)
	}
	k := newKey(t)
	res, e := x.redeem(c.QR, k)
	check(t, e)
	r := res.Response
	if res.Status != 201 || r.AccountID != acct || r.DeviceURI != "urn:neptone:device:alice-phone" || r.ServerName != "localhost" || r.APIAddress != x.mainAddr || !res.Root.Equal(x.lab.ServerRoot) {
		t.Fatalf("redeem %+v", r)
	}
	leaf := res.Chain[0]
	if leaf.NotAfter.Unix() != r.NotAfter || !leaf.NotAfter.Equal(x.lab.Issuing.NotAfter) {
		t.Fatalf("leaf validity %v (intermediate %v)", leaf.NotAfter, x.lab.Issuing.NotAfter)
	}
	// The issued credential is the session on the main listener.
	st, me := x.call(&res.ClientCert, "GET", "/v1/me", nil)
	if st != 200 {
		t.Fatalf("me %d %v", st, me)
	}
	if me["role"] != "listener" || me["account"].(map[string]any)["id"] != acct || me["account"].(map[string]any)["display_name"] != "Alice" ||
		me["device"].(map[string]any)["uri"] != r.DeviceURI || me["device"].(map[string]any)["source"] != "enrollment" ||
		int64(me["certificate"].(map[string]any)["not_after"].(float64)) != r.NotAfter || me["certificate"].(map[string]any)["renewal_available"] != true ||
		me["offline_policy"] != nil {
		t.Fatalf("me %v", me)
	}
	grants := me["grants"].([]any)
	if len(grants) != 1 || grants[0].(map[string]any)["library_id"] != "demo" || fmt.Sprint(grants[0].(map[string]any)["media_kinds"]) != "[audiobook]" {
		t.Fatalf("grants %v", grants)
	}
	if fmt.Sprint(me["features"]) != "[enrollment certificate_renewal]" {
		t.Fatalf("features %v", me["features"])
	}
	// Admin views: device listed with expiry and last use; enrollment redeemed; no code.
	st, devs := x.call(x.opCert(), "GET", "/v1/admin/devices?account_id="+acct, nil)
	list := devs["devices"].([]any)
	if st != 200 || len(list) != 1 {
		t.Fatalf("devices %d %v", st, devs)
	}
	d := list[0].(map[string]any)
	if d["id"] != r.DeviceID || d["active"] != true || int64(d["not_after"].(float64)) != r.NotAfter || d["last_seen"] == nil || d["created"].(float64) == 0 || d["source"] != "enrollment" {
		t.Fatalf("device %v", d)
	}
	st, en := x.call(x.opCert(), "GET", "/v1/admin/enrollments", nil)
	raw, _ := json.Marshal(en)
	if st != 200 || strings.Contains(string(raw), c.Code) || strings.Contains(string(raw), enroll.Selector(c.Code)) || !strings.Contains(string(raw), `"state":"redeemed"`) {
		t.Fatalf("enrollments %s", raw)
	}
	for _, op := range []string{"account-created", "enrollment-created", "enrollment-redeemed", "replace-grants"} {
		if x.count("SELECT count(*) FROM audit WHERE operation=?", op) != 1 {
			t.Fatalf("audit %s missing", op)
		}
	}
	if x.count("SELECT count(*) FROM enrollments WHERE code_hash LIKE ?", "%"+c.Code+"%") != 0 {
		t.Fatal("code stored in clear")
	}
	st, acc := x.call(x.opCert(), "GET", "/v1/admin/accounts/"+acct, nil)
	if st != 200 || acc["account"].(map[string]any)["active_devices"].(float64) != 1 || len(acc["devices"].([]any)) != 1 {
		t.Fatalf("account %v", acc)
	}
	st, accs := x.call(x.opCert(), "GET", "/v1/admin/accounts", nil)
	if st != 200 || len(accs["accounts"].([]any)) != 2 {
		t.Fatalf("accounts %v", accs)
	}
}

func TestRedeemIdempotenceAndKeyBinding(t *testing.T) {
	x := newEnv(t, envOptions{})
	c := x.enrollment(x.account("Bob"), "bob-phone")
	k := newKey(t)
	first, e := x.redeem(c.QR, k)
	check(t, e)
	again, e := x.redeem(c.QR, k)
	check(t, e)
	if again.Status != 200 || again.Response != first.Response {
		t.Fatalf("retry differs: %d", again.Status)
	}
	var re *enroll.RedeemError
	if _, e = x.redeem(c.QR, newKey(t)); !errors.As(e, &re) || re.Status != 403 || re.Code != "enrollment_refused" {
		t.Fatalf("other key on consumed code: %v", e)
	}
	if again, e = x.redeem(c.QR, k); e != nil || again.Status != 200 {
		t.Fatalf("retry after refusal: %v", e)
	}
	if x.count("SELECT count(*) FROM devices WHERE uri='urn:neptone:device:bob-phone'") != 1 {
		t.Fatal("more than one device")
	}
	// After expiry the same key no longer gets a replay.
	x.offset.Store(int64(11 * time.Minute))
	if _, e = x.redeem(c.QR, k); !errors.As(e, &re) || re.Code != "enrollment_refused" {
		t.Fatalf("replay after expiry: %v", e)
	}
}

func TestConcurrentRedeem(t *testing.T) {
	x := newEnv(t, envOptions{config: func(c *coreEnrollmentConfig) { c.PerIPPerMinute = 100 }})
	c := x.enrollment(x.account("Carol"), "carol-phone")
	var wg sync.WaitGroup
	results := make([]error, 6)
	for i := range results {
		k := newKey(t)
		wg.Go(func() { _, results[i] = x.redeem(c.QR, k) })
	}
	wg.Wait()
	ok := 0
	for _, e := range results {
		if e == nil {
			ok++
		}
	}
	if ok != 1 || x.count("SELECT count(*) FROM devices WHERE uri='urn:neptone:device:carol-phone'") != 1 {
		t.Fatalf("%d concurrent redemptions with different keys succeeded", ok)
	}
}

func TestUniformRefusals(t *testing.T) {
	x := newEnv(t, envOptions{config: func(c *coreEnrollmentConfig) { c.PerIPPerMinute = 100; c.IPFailureLimit = 100 }})
	acct := x.account("Dan")
	wrongSecret := x.enrollment(acct, "wrong-secret")
	expired := x.enrollment(acct, "expired")
	consumed := x.enrollment(acct, "consumed")
	cancelled := x.enrollment(acct, "cancelled")
	_, e := x.redeem(consumed.QR, newKey(t))
	check(t, e)
	if st, _ := x.call(x.opCert(), "DELETE", "/v1/admin/enrollments/"+cancelled.ID, nil); st != 200 {
		t.Fatal(st)
	}
	x.exec("UPDATE enrollments SET expires=? WHERE id=?", time.Now().Unix()-1, expired.ID)
	unknown, _ := enroll.NewCode()
	mutated := wrongSecret.Code[:enroll.CodeLen-1] + string("ab"[map[bool]int{true: 1, false: 0}[wrongSecret.Code[enroll.CodeLen-1] == 'a']])
	var bodies []string
	for _, code := range []string{mutated, unknown, expired.Code, consumed.Code, cancelled.Code, "not-a-code"} {
		k := newKey(t)
		bodies = append(bodies, redeemBody(code, k, code))
	}
	var shape string
	for i, b := range bodies {
		st, out := x.rawRedeem("POST", enroll.RedeemPath, b)
		keys := fmt.Sprint(len(out), code(out))
		if st != 403 || code(out) != "enrollment_refused" || (shape != "" && keys != shape) {
			t.Fatalf("case %d: %d %v", i, st, out)
		}
		shape = keys
	}
	if x.count("SELECT failures FROM enrollments WHERE id=?", wrongSecret.ID) != 1 {
		t.Fatal("wrong secret not counted against its enrollment")
	}
	// A challenge that differs from the code is refused the same way.
	k := newKey(t)
	if st, out := x.rawRedeem("POST", enroll.RedeemPath, redeemBody(wrongSecret.Code, k, unknown)); st != 403 || code(out) != "enrollment_refused" {
		t.Fatalf("challenge mismatch %d %v", st, out)
	}
	if st, out := x.rawRedeem("POST", enroll.RedeemPath, redeemBody(wrongSecret.Code, k, "")); st != 400 || code(out) != "invalid_csr" {
		t.Fatalf("missing challenge %d %v", st, out)
	}
	st, en := x.call(x.opCert(), "GET", "/v1/admin/enrollments?account_id="+acct, nil)
	raw, _ := json.Marshal(en)
	if st != 200 || !strings.Contains(string(raw), `"state":"expired"`) || !strings.Contains(string(raw), `"state":"cancelled"`) {
		t.Fatalf("states %s", raw)
	}
}

func TestLockoutAndRateLimits(t *testing.T) {
	t.Run("per-enrollment lockout", func(t *testing.T) {
		x := newEnv(t, envOptions{config: func(c *coreEnrollmentConfig) { c.MaxFailures = 3; c.PerIPPerMinute = 100; c.IPFailureLimit = 100 }})
		c := x.enrollment(x.account("Eve"), "eve-phone")
		for i := 0; i < 3; i++ {
			wrong := c.Code[:20] + strings.Repeat("a", 14)
			if wrong == c.Code {
				wrong = c.Code[:20] + strings.Repeat("b", 14)
			}
			if st, _ := x.rawRedeem("POST", enroll.RedeemPath, redeemBody(wrong, newKey(t), wrong)); st != 403 {
				t.Fatal(st)
			}
		}
		var re *enroll.RedeemError
		if _, e := x.redeem(c.QR, newKey(t)); !errors.As(e, &re) || re.Code != "enrollment_refused" {
			t.Fatalf("locked enrollment redeemed: %v", e)
		}
		if x.count("SELECT count(*) FROM enrollments WHERE id=? AND state='locked' AND failures=3", c.ID) != 1 {
			t.Fatal("not locked")
		}
		// An operator can cancel a locked enrollment and issue a new one.
		if st, _ := x.call(x.opCert(), "DELETE", "/v1/admin/enrollments/"+c.ID, nil); st != 200 {
			t.Fatal(st)
		}
		if _, e := x.redeem(x.enrollment(c.Body["account_id"].(string), "eve-phone").QR, newKey(t)); e != nil {
			t.Fatal(e)
		}
	})
	t.Run("per-IP request rate", func(t *testing.T) {
		x := newEnv(t, envOptions{config: func(c *coreEnrollmentConfig) { c.PerIPPerMinute = 3 }})
		for i := 0; i < 3; i++ {
			if st, _ := x.rawRedeem("POST", enroll.RedeemPath, "{"); st != 400 {
				t.Fatal(st)
			}
		}
		if st, out := x.rawRedeem("POST", enroll.RedeemPath, "{"); st != 429 || code(out) != "rate_limited" {
			t.Fatalf("over rate %d %v", st, out)
		}
	})
	t.Run("per-IP failure block", func(t *testing.T) {
		x := newEnv(t, envOptions{config: func(c *coreEnrollmentConfig) { c.PerIPPerMinute = 100; c.IPFailureLimit = 4 }})
		c := x.enrollment(x.account("Fay"), "fay-phone")
		for i := 0; i < 4; i++ {
			u, _ := enroll.NewCode()
			x.rawRedeem("POST", enroll.RedeemPath, redeemBody(u, newKey(t), u))
		}
		var re *enroll.RedeemError
		if _, e := x.redeem(c.QR, newKey(t)); !errors.As(e, &re) || re.Status != 429 {
			t.Fatalf("blocked source redeemed: %v", e)
		}
		if x.count("SELECT count(*) FROM devices WHERE uri='urn:neptone:device:fay-phone'") != 0 {
			t.Fatal("device created")
		}
	})
}

func TestRedeemRejectsBadCSRs(t *testing.T) {
	x := newEnv(t, envOptions{config: func(c *coreEnrollmentConfig) { c.PerIPPerMinute = 100; c.IPFailureLimit = 100 }})
	c := x.enrollment(x.account("Gus"), "gus-phone")
	for name, body := range badCSRBodies(t, c.Code) {
		t.Run(name, func(t *testing.T) {
			if st, out := x.rawRedeem("POST", enroll.RedeemPath, body); st != 400 {
				t.Fatalf("%d %v", st, out)
			}
		})
	}
	if x.count("SELECT count(*) FROM devices WHERE uri='urn:neptone:device:gus-phone'") != 0 || x.count("SELECT failures FROM enrollments WHERE id=?", c.ID) != 0 {
		t.Fatal("bad CSR changed state")
	}
	// The enrollment is still usable by a correct client afterwards, and the
	// certificate carries none of what the bad requests asked for.
	res, e := x.redeem(c.QR, newKey(t))
	check(t, e)
	leaf := res.Chain[0]
	if leaf.IsCA || len(leaf.URIs) != 1 || leaf.URIs[0].String() != "urn:neptone:device:gus-phone" || len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth || leaf.Subject.String() != "" || len(leaf.DNSNames) != 0 {
		t.Fatalf("leaf %+v", leaf)
	}
}

func TestEnrollmentNeverYieldsOperator(t *testing.T) {
	x := newEnv(t, envOptions{})
	acct := x.account("Hal")
	res, e := x.redeem(x.enrollment(acct, "hal-phone").QR, newKey(t))
	check(t, e)
	for _, path := range []string{"/v1/admin/accounts", "/v1/admin/devices", "/v1/admin/enrollments", "/v1/admin/status", "/v1/admin/metrics"} {
		if st, out := x.call(&res.ClientCert, "GET", path, nil); st != 403 || code(out) != "operator_required" {
			t.Fatalf("%s: %d %v", path, st, out)
		}
	}
	if st, out := x.call(&res.ClientCert, "POST", "/v1/admin/enrollments", map[string]string{"account_id": acct, "device_label": "x"}); st != 403 || code(out) != "operator_required" {
		t.Fatalf("enrollment by listener %d %v", st, out)
	}
	inter := x509.NewCertPool()
	inter.AddCert(res.Chain[1])
	for name, root := range map[string]*x509.Certificate{"operator": x.lab.OperatorRoot, "server": x.lab.ServerRoot} {
		p := x509.NewCertPool()
		p.AddCert(root)
		if _, e := res.Chain[0].Verify(x509.VerifyOptions{Roots: p, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); e == nil {
			t.Fatalf("issued chain verifies under the %s root", name)
		}
	}
	// Operator accounts cannot be enrolled into.
	if st, out := x.call(x.opCert(), "POST", "/v1/admin/enrollments", map[string]string{"account_id": "operator", "device_label": "x"}); st != 409 || code(out) != "account_role_mismatch" {
		t.Fatalf("operator enrollment %d %v", st, out)
	}
	// Even if the database is tampered to make the account an operator, the
	// listener root never authenticates an operator.
	x.exec("UPDATE accounts SET role='operator' WHERE id=?", acct)
	for _, path := range []string{"/v1/me", "/v1/admin/status"} {
		if st, out := x.call(&res.ClientCert, "GET", path, nil); st != 403 || code(out) != "device_denied" {
			t.Fatalf("tampered role %s: %d %v", path, st, out)
		}
	}
	// And a pending enrollment for an account that became an operator is refused.
	x.exec("UPDATE accounts SET role='listener' WHERE id=?", acct)
	c := x.enrollment(acct, "hal-tablet")
	x.exec("UPDATE accounts SET role='operator' WHERE id=?", acct)
	if _, e = x.redeem(c.QR, newKey(t)); e == nil {
		t.Fatal("redeemed into an operator account")
	}
}

func TestRootSeparationAtAuthentication(t *testing.T) {
	x := newEnv(t, envOptions{})
	acct := x.account("Ivy")
	// Operator credentials authenticate on admin routes; a console identity too.
	if st, _ := x.call(x.opCert(), "GET", "/v1/admin/status", nil); st != 200 {
		t.Fatal(st)
	}
	console := x.lab.Operator(t, "urn:neptone:console:web")
	if st, _ := x.call(x.opCert(), "POST", "/v1/admin/devices", map[string]string{"uri": console.URI, "fingerprint": console.Fingerprint, "account_id": "operator", "role": "operator"}); st != 201 {
		t.Fatal(st)
	}
	if st, _ := x.call(&console.TLS, "GET", "/v1/admin/accounts", nil); st != 200 {
		t.Fatal("console refused", st)
	}
	// URI forms are bound to roles at the API.
	other := x.lab.Operator(t, "urn:neptone:operator:other")
	for _, body := range []map[string]string{
		{"uri": other.URI, "fingerprint": other.Fingerprint, "account_id": acct, "role": "listener"},
		{"uri": "urn:neptone:console:x", "fingerprint": other.Fingerprint, "account_id": acct, "role": "listener"},
		{"uri": "urn:neptone:collector:x", "fingerprint": other.Fingerprint, "account_id": "operator", "role": "operator"},
	} {
		if st, _ := x.call(x.opCert(), "POST", "/v1/admin/devices", body); st != 400 {
			t.Fatalf("binding %v accepted: %d", body, st)
		}
	}
	// Bindings that bypass the API checks are still refused per root.
	operatorAsListener := x.lab.Operator(t, "urn:neptone:operator:sneaky")
	x.exec("INSERT INTO devices(id,uri,fingerprint,account_id,active) VALUES(?,?,?,?,1)", strings.Repeat("a", 32), operatorAsListener.URI, operatorAsListener.Fingerprint, acct)
	if st, out := x.call(&operatorAsListener.TLS, "GET", "/v1/me", nil); st != 403 || code(out) != "device_denied" {
		t.Fatalf("operator-root credential bound to a listener: %d %v", st, out)
	}
	listenerAsOperator := x.lab.Listener(t, "urn:neptone:device:sneaky")
	x.exec("INSERT INTO devices(id,uri,fingerprint,account_id,active) VALUES(?,?,?,?,1)", strings.Repeat("b", 32), listenerAsOperator.URI, listenerAsOperator.Fingerprint, "operator")
	if st, out := x.call(&listenerAsOperator.TLS, "GET", "/v1/admin/status", nil); st != 403 || code(out) != "device_denied" {
		t.Fatalf("listener-root credential bound to an operator: %d %v", st, out)
	}
	// A manually bound listener-root device is a normal listener.
	manual := x.lab.Listener(t, "urn:neptone:device:manual")
	if st, _ := x.call(x.opCert(), "POST", "/v1/admin/devices", map[string]string{"uri": manual.URI, "fingerprint": manual.Fingerprint, "account_id": acct, "role": "listener"}); st != 201 {
		t.Fatal(st)
	}
	if st, me := x.call(&manual.TLS, "GET", "/v1/me", nil); st != 200 || me["device"].(map[string]any)["source"] != "manual" {
		t.Fatalf("manual device %d %v", st, me)
	}
	// Unknown keys under the right root stay unauthenticated.
	if st, out := x.call(ptr(x.lab.Listener(t, "urn:neptone:device:manual").TLS), "GET", "/v1/me", nil); st != 403 || code(out) != "device_denied" {
		t.Fatalf("unbound key %d %v", st, out)
	}
}

func TestDisabledAccount(t *testing.T) {
	x := newEnv(t, envOptions{})
	acct := x.account("Jo")
	res, e := x.redeem(x.enrollment(acct, "jo-phone").QR, newKey(t))
	check(t, e)
	pending := x.enrollment(acct, "jo-tablet")
	if st, out := x.call(x.opCert(), "PATCH", "/v1/admin/accounts/"+acct, map[string]bool{"disabled": true}); st != 200 || out["account"].(map[string]any)["disabled"] != true {
		t.Fatalf("disable %d %v", st, out)
	}
	if st, out := x.call(&res.ClientCert, "GET", "/v1/me", nil); st != 403 || code(out) != "account_disabled" {
		t.Fatalf("disabled account served %d %v", st, out)
	}
	if x.count("SELECT count(*) FROM enrollments WHERE id=? AND state='cancelled'", pending.ID) != 1 {
		t.Fatal("pending enrollment survived disable")
	}
	if _, e = x.redeem(pending.QR, newKey(t)); e == nil {
		t.Fatal("redeemed for a disabled account")
	}
	if st, out := x.call(x.opCert(), "POST", "/v1/admin/enrollments", map[string]string{"account_id": acct, "device_label": "jo-laptop"}); st != 409 || code(out) != "account_disabled" {
		t.Fatalf("enrollment for disabled %d %v", st, out)
	}
	if st, out := x.call(x.opCert(), "PATCH", "/v1/admin/accounts/"+acct, map[string]any{"disabled": false, "display_name": "Joanna"}); st != 200 || out["account"].(map[string]any)["display_name"] != "Joanna" {
		t.Fatalf("enable %d %v", st, out)
	}
	if st, _ := x.call(&res.ClientCert, "GET", "/v1/me", nil); st != 200 {
		t.Fatal("re-enabled account refused", st)
	}
	for _, body := range []map[string]any{{}, {"display_name": ""}, {"display_name": " x"}, {"display_name": "a\u0007"}, {"disabled": "yes"}, {"other": 1}} {
		if st, _ := x.call(x.opCert(), "PATCH", "/v1/admin/accounts/"+acct, body); st != 400 {
			t.Fatalf("patch %v accepted: %d", body, st)
		}
	}
	if st, _ := x.call(x.opCert(), "PATCH", "/v1/admin/accounts/nobody", map[string]bool{"disabled": true}); st != 404 {
		t.Fatal(st)
	}
	// An operator cannot disable its own account (see TestSelfLockout).
	if st, out := x.call(x.opCert(), "PATCH", "/v1/admin/accounts/operator", map[string]bool{"disabled": true}); st != 409 || code(out) != "self_lockout" {
		t.Fatalf("self disable %d %v", st, out)
	}
	for _, op := range []string{"account-disabled", "account-renamed-enabled"} {
		if x.count("SELECT count(*) FROM audit WHERE operation=?", op) != 1 {
			t.Fatalf("audit %s", op)
		}
	}
}

func TestAdminValidation(t *testing.T) {
	x := newEnv(t, envOptions{})
	acct := x.account("Kim")
	for _, tc := range []struct {
		method, path string
		body         any
		status       int
		code         string
	}{
		{"POST", "/v1/admin/accounts", map[string]string{"display_name": ""}, 400, "invalid_request"},
		{"POST", "/v1/admin/accounts", map[string]string{"display_name": strings.Repeat("x", 101)}, 400, "invalid_request"},
		{"POST", "/v1/admin/accounts", map[string]string{"display_name": "x", "id": "Bad ID"}, 400, "invalid_request"},
		{"POST", "/v1/admin/accounts", map[string]string{"display_name": "x", "id": acct}, 409, "account_exists"},
		{"POST", "/v1/admin/accounts", map[string]string{"display_name": "x", "role": "operator"}, 400, "invalid_request"},
		{"POST", "/v1/admin/enrollments", map[string]string{"account_id": acct, "device_label": "Bad Label"}, 400, "invalid_request"},
		{"POST", "/v1/admin/enrollments", map[string]string{"account_id": acct, "device_label": "x", "uri": "urn:neptone:operator:x"}, 400, "invalid_request"},
		{"POST", "/v1/admin/enrollments", map[string]string{"account_id": "nobody", "device_label": "x"}, 404, "not_found"},
		{"DELETE", "/v1/admin/enrollments/nothing", nil, 404, "not_found"},
		{"GET", "/v1/admin/accounts/nobody", nil, 404, "not_found"},
	} {
		if st, out := x.call(x.opCert(), tc.method, tc.path, tc.body); st != tc.status || code(out) != tc.code {
			t.Fatalf("%s %s %v: %d %v", tc.method, tc.path, tc.body, st, out)
		}
	}
	// A device label in use by an active device or an open enrollment is refused.
	c := x.enrollment(acct, "kim-phone")
	if st, out := x.call(x.opCert(), "POST", "/v1/admin/enrollments", map[string]string{"account_id": acct, "device_label": "kim-phone"}); st != 409 || code(out) != "device_label_in_use" {
		t.Fatalf("duplicate label %d %v", st, out)
	}
	res, e := x.redeem(c.QR, newKey(t))
	check(t, e)
	if st, out := x.call(x.opCert(), "POST", "/v1/admin/enrollments", map[string]string{"account_id": acct, "device_label": "kim-phone"}); st != 409 || code(out) != "device_label_in_use" {
		t.Fatalf("label of active device %d %v", st, out)
	}
	if st, _ := x.call(x.opCert(), "DELETE", "/v1/admin/enrollments/"+c.ID, nil); st != 409 {
		t.Fatal("redeemed enrollment cancelled", st)
	}
	// After revocation the label is free again (re-enrolment of a lost phone).
	if st, _ := x.call(x.opCert(), "DELETE", "/v1/admin/devices/"+res.Response.DeviceID, nil); st != 200 {
		t.Fatal(st)
	}
	x.enrollment(acct, "kim-phone")
}

func TestEnrollmentNeedsConfigAndIssuer(t *testing.T) {
	x := newEnv(t, envOptions{lab: tlstest.Options{NoIssuer: true}})
	acct := x.account("Lee")
	if st, out := x.call(x.opCert(), "POST", "/v1/admin/enrollments", map[string]string{"account_id": acct, "device_label": "x"}); st != 503 || code(out) != "issuer_unavailable" {
		t.Fatalf("without issuer %d %v", st, out)
	}
	x.app.C.Enrollment = nil
	if st, out := x.call(x.opCert(), "POST", "/v1/admin/enrollments", map[string]string{"account_id": acct, "device_label": "x"}); st != 409 || code(out) != "enrollment_not_configured" {
		t.Fatalf("without config %d %v", st, out)
	}
}

func TestEnrollListenerServesNothingElse(t *testing.T) {
	x := newEnv(t, envOptions{config: func(c *coreEnrollmentConfig) { c.PerIPPerMinute = 100; c.IPFailureLimit = 100 }})
	before := x.count("SELECT count(*) FROM audit")
	for _, tc := range []struct{ method, path string }{
		{"GET", enroll.RedeemPath}, {"PUT", enroll.RedeemPath}, {"DELETE", enroll.RedeemPath}, {"HEAD", enroll.RedeemPath},
		{"POST", enroll.RedeemPath + "?x=1"}, {"POST", enroll.RedeemPath + "/"}, {"POST", "/v1/enrollments"}, {"POST", "/v1/me/certificate"},
		{"GET", "/v1/me"}, {"GET", "/v1/admin/status"}, {"GET", "/"}, {"POST", "//v1/enrollments/redeem"}, {"POST", "/v1/enrollments/../enrollments/redeem"},
	} {
		st, out := x.rawRedeem(tc.method, tc.path, "{}")
		if st != 404 || (tc.method != "HEAD" && code(out) != "not_found") {
			t.Fatalf("%s %s: %d %v", tc.method, tc.path, st, out)
		}
	}
	for name, body := range map[string]string{
		"invalid JSON": "{", "unknown member": `{"code":"x","csr_pem":"y","role":"operator"}`, "trailing data": `{"code":"x","csr_pem":"y"} {}`,
		"oversized": `{"code":"` + strings.Repeat("a", enroll.MaxRedeemBody) + `"}`, "array": "[]",
	} {
		if st, out := x.rawRedeem("POST", enroll.RedeemPath, body); st != 400 || code(out) != "invalid_request" {
			t.Fatalf("%s: %d %v", name, st, out)
		}
	}
	if x.count("SELECT count(*) FROM audit") != before {
		t.Fatal("refused requests changed state")
	}
	tlstest.RunRefusalSuite(t, tlstest.Target{Name: "enrollment_listener", Addr: x.enrollAddr, ServerName: x.lab.Name, Roots: x.lab.ServerPool()})
	// The main listener refuses an anonymous client and a listener credential
	// presented on the enrollment listener grants nothing there either.
	if _, _, e := x.try(nil, "GET", "/v1/me", nil); e == nil {
		t.Fatal("main listener accepted no client certificate")
	}
}

func TestMainListenerRefusalSuiteWithIssuedCredential(t *testing.T) {
	x := newEnv(t, envOptions{})
	res, e := x.redeem(x.enrollment(x.account("Max"), "max-phone").QR, newKey(t))
	check(t, e)
	tlstest.RunRefusalSuite(t, tlstest.Target{
		Name: "main_listener", Addr: x.mainAddr, ServerName: x.lab.Name, Roots: x.lab.ServerPool(), ClientCert: &res.ClientCert, ClientAuth: true,
		RefusedClientCerts: map[string]tls.Certificate{
			"leaf_without_intermediate":     {Certificate: res.ClientCert.Certificate[:1], PrivateKey: res.ClientCert.PrivateKey},
			"device_uri_under_operator":     x.lab.Operator(t, "urn:neptone:device:max-phone").TLS,
			"device_under_server_root":      tlstest.Client(t, x.lab.ServerRoot, x.lab.ServerRootKey, "urn:neptone:device:max-phone").TLS,
			"operator_uri_under_listener":   x.lab.Listener(t, "urn:neptone:operator:ops").TLS,
			"console_uri_under_issuing_key": tlstest.Client(t, x.lab.Issuing, x.lab.IssuingKey, "urn:neptone:console:web", x.lab.Issuing).TLS,
		},
	})
}

func TestRenewal(t *testing.T) {
	x := newEnv(t, envOptions{})
	acct := x.account("Ned")
	old, e := x.redeem(x.enrollment(acct, "ned-phone").QR, newKey(t))
	check(t, e)
	oldCert := &old.ClientCert
	renew := func(cert *tls.Certificate, csr string) (int, map[string]any) {
		return x.call(cert, "POST", "/v1/me/certificate", map[string]string{"csr_pem": csr})
	}
	csrFor := func(k any, challenge string) string {
		der, e := enroll.BuildCSR(k.(*mldsaKey), challenge)
		check(t, e)
		return enroll.EncodeCSR(der)
	}
	// Same key: refused.
	if st, out := renew(oldCert, csrFor(old.ClientCert.PrivateKey, "")); st != 409 || code(out) != "key_not_fresh" {
		t.Fatalf("same-key renewal %d %v", st, out)
	}
	// A renewal CSR must not carry a challenge or anything else.
	fresh := newKey(t)
	if st, out := renew(oldCert, csrFor(fresh, "abc")); st != 400 || code(out) != "invalid_csr" {
		t.Fatalf("challenge in renewal %d %v", st, out)
	}
	st, out := renew(oldCert, csrFor(fresh, ""))
	if st != 201 || out["device_id"] != old.Response.DeviceID || out["device_uri"] != "urn:neptone:device:ned-phone" || out["server_ca_pem"] == "" {
		t.Fatalf("renewal %d %v", st, out)
	}
	newCert := pair(t, out["certificate_chain_pem"].(string), fresh)
	if newCert.Leaf.URIs[0].String() != "urn:neptone:device:ned-phone" {
		t.Fatal("renewed identity")
	}
	// Both keys work until the new one is first used.
	if st, _ := x.call(oldCert, "GET", "/v1/me", nil); st != 200 {
		t.Fatal("old key refused before activation", st)
	}
	_, devs := x.call(x.opCert(), "GET", "/v1/admin/devices?account_id="+acct, nil)
	if devs["devices"].([]any)[0].(map[string]any)["renewal_pending"] != true {
		t.Fatal("renewal not pending")
	}
	if st, me := x.call(&newCert, "GET", "/v1/me", nil); st != 200 || me["device"].(map[string]any)["id"] != old.Response.DeviceID {
		t.Fatalf("new key %d %v", st, me)
	}
	if st, out := x.call(oldCert, "GET", "/v1/me", nil); st != 403 || code(out) != "device_denied" {
		t.Fatalf("old key after activation %d %v", st, out)
	}
	if x.count("SELECT count(*) FROM audit WHERE operation='renewal-activated'") != 1 || x.count("SELECT count(*) FROM audit WHERE operation='certificate-renewed'") != 1 {
		t.Fatal("renewal audit")
	}
	if x.count("SELECT count(*) FROM devices WHERE account_id=?", acct) != 1 {
		t.Fatal("renewal created a device")
	}
	// Grace period: an unused pending key lapses; the current key keeps
	// working and a fresh renewal is allowed again.
	third := newKey(t)
	st, out = renew(&newCert, csrFor(third, ""))
	if st != 201 {
		t.Fatal(st)
	}
	thirdCert := pair(t, out["certificate_chain_pem"].(string), third)
	x.exec("UPDATE device_state SET next_created=? WHERE device_id=?", time.Now().Add(-25*time.Hour).Unix(), old.Response.DeviceID)
	if st, out := x.call(&thirdCert, "GET", "/v1/me", nil); st != 403 || code(out) != "device_denied" {
		t.Fatalf("pending key used after the grace period: %d %v", st, out)
	}
	if st, _ := x.call(&newCert, "GET", "/v1/me", nil); st != 200 {
		t.Fatal("current key refused after its pending key lapsed", st)
	}
	// The lapsed key stays recorded until replaced, so it cannot be enrolled.
	if _, e = x.redeem(x.enrollment(acct, "ned-tablet").QR, third); e == nil {
		t.Fatal("lapsed pending key redeemed")
	}
	fourth := newKey(t)
	st, out = renew(&newCert, csrFor(fourth, ""))
	if st != 201 {
		t.Fatal("fresh renewal after the lapse", st, out)
	}
	fourthCert := pair(t, out["certificate_chain_pem"].(string), fourth)
	if x.count("SELECT count(*) FROM audit WHERE operation='renewal-pending-replaced'") != 1 {
		t.Fatal("pending replacement not audited")
	}
	if st, _ := x.call(&fourthCert, "GET", "/v1/me", nil); st != 200 {
		t.Fatal(st)
	}
	thirdCert = fourthCert
	// Revoked device cannot renew.
	if st, _ := x.call(x.opCert(), "DELETE", "/v1/admin/devices/"+old.Response.DeviceID, nil); st != 200 {
		t.Fatal(st)
	}
	if st, out := renew(&thirdCert, csrFor(newKey(t), "")); st != 403 || code(out) != "device_denied" {
		t.Fatalf("revoked renewal %d %v", st, out)
	}
	// Operators do not renew through this route.
	if st, out := renew(x.opCert(), csrFor(newKey(t), "")); st != 403 || code(out) != "listener_required" {
		t.Fatalf("operator renewal %d %v", st, out)
	}
}

func TestRevocationClearsPendingRenewal(t *testing.T) {
	x := newEnv(t, envOptions{})
	acct := x.account("Oz")
	old, e := x.redeem(x.enrollment(acct, "oz-phone").QR, newKey(t))
	check(t, e)
	fresh := newKey(t)
	der, _ := enroll.BuildCSR(fresh, "")
	st, out := x.call(&old.ClientCert, "POST", "/v1/me/certificate", map[string]string{"csr_pem": enroll.EncodeCSR(der)})
	if st != 201 {
		t.Fatal(st)
	}
	if st, _ := x.call(x.opCert(), "DELETE", "/v1/admin/devices/"+old.Response.DeviceID, nil); st != 200 {
		t.Fatal(st)
	}
	if st, _ := x.call(ptr(pair(t, out["certificate_chain_pem"].(string), fresh)), "GET", "/v1/me", nil); st != 403 {
		t.Fatal("pending key of a revoked device accepted", st)
	}
}

func ptr[T any](v T) *T { return &v }

var _ = transport.ClassListener

func TestExpiredDeviceIsReenrolledWithANewCode(t *testing.T) {
	x := newEnv(t, envOptions{})
	acct := x.account("Pat")
	old, e := x.redeem(x.enrollment(acct, "pat-phone").QR, newKey(t))
	check(t, e)
	if st, out := x.call(x.opCert(), "POST", "/v1/admin/enrollments", map[string]string{"account_id": acct, "device_label": "pat-phone"}); st != 409 || code(out) != "device_label_in_use" {
		t.Fatalf("label of a valid device %d %v", st, out)
	}
	// The certificate expired: the device is unenrolled and needs a new code.
	x.exec("UPDATE device_state SET not_after=? WHERE device_id=?", time.Now().Unix()-1, old.Response.DeviceID)
	res, e := x.redeem(x.enrollment(acct, "pat-phone").QR, newKey(t))
	check(t, e)
	if res.Response.DeviceID == old.Response.DeviceID || x.count("SELECT count(*) FROM devices WHERE uri='urn:neptone:device:pat-phone' AND active=1") != 1 ||
		x.count("SELECT active FROM devices WHERE id=?", old.Response.DeviceID) != 0 || x.count("SELECT count(*) FROM audit WHERE operation='expired-device-replaced'") != 1 {
		t.Fatal("expired device not replaced")
	}
	if st, _ := x.call(&res.ClientCert, "GET", "/v1/me", nil); st != 200 {
		t.Fatal(st)
	}
}

// TestIssuerRotationWithOverlappingIntermediates swaps the issuing files for a
// second intermediate under the same listener root, as an operator does, and
// reloads the bundle. Devices issued under the first keep working because
// they present their own intermediate; new and renewed leaves come from the
// second.
func TestIssuerRotationWithOverlappingIntermediates(t *testing.T) {
	x := newEnv(t, envOptions{})
	acct := x.account("Rae")
	first, e := x.redeem(x.enrollment(acct, "rae-phone").QR, newKey(t))
	check(t, e)
	if !first.Chain[1].Equal(x.lab.Issuing) {
		t.Fatal("first leaf not under the first intermediate")
	}
	st, status := x.call(x.opCert(), "GET", "/v1/admin/status", nil)
	if st != 200 || int64(status["issuing_ca_expiry_unix"].(float64)) != x.lab.Issuing.NotAfter.Unix() {
		t.Fatalf("status %d %v", st, status)
	}
	// The lab intermediate (47h) is shorter than leaf_validity_days (90).
	_, metrics := x.call(x.opCert(), "GET", "/v1/admin/metrics", nil)
	counters := metrics["counters"].(map[string]any)
	if counters["enrollment_issuer_short_lifetime"].(float64) != 1 || counters["enrollment_issuer_remaining_seconds"].(float64) < 46*3600 {
		t.Fatalf("issuer gauges %v", counters)
	}

	second, secondKey, e := transport.NewIssuingIntermediate(x.lab.ListenerRoot, x.lab.ListenerRootKey, 46*time.Hour)
	check(t, e)
	x.lab.Write(t, transport.IssuingCAFile, tlstest.PEM(second))
	x.lab.Write(t, transport.IssuingKeyFile, tlstest.KeyPEM(t, secondKey))
	b := x.lab.Bundle(t)
	if b.Tag == x.bundle.Tag || !b.Issuer.Certificate().Equal(second) {
		t.Fatal("rotated bundle")
	}
	x.app.SetClientTrust(b.Trust)
	x.mod.SetBundle(b)

	if st, _ := x.call(&first.ClientCert, "GET", "/v1/me", nil); st != 200 {
		t.Fatal("leaf under the previous intermediate refused after rotation", st)
	}
	if _, status = x.call(x.opCert(), "GET", "/v1/admin/status", nil); int64(status["issuing_ca_expiry_unix"].(float64)) != second.NotAfter.Unix() {
		t.Fatalf("status after rotation %v", status)
	}
	next, e := x.redeem(x.enrollment(acct, "rae-tablet").QR, newKey(t))
	check(t, e)
	if !next.Chain[1].Equal(second) || !next.Chain[0].NotAfter.Equal(second.NotAfter) {
		t.Fatal("new leaf not under the second intermediate")
	}
	fresh := newKey(t)
	der, _ := enroll.BuildCSR(fresh, "")
	st, out := x.call(&first.ClientCert, "POST", "/v1/me/certificate", map[string]string{"csr_pem": enroll.EncodeCSR(der)})
	if st != 201 {
		t.Fatal(st, out)
	}
	renewed := pair(t, out["certificate_chain_pem"].(string), fresh)
	if len(renewed.Certificate) != 2 {
		t.Fatal("renewed chain")
	}
	if c, _ := x509.ParseCertificate(renewed.Certificate[1]); !c.Equal(second) {
		t.Fatal("renewal not under the second intermediate")
	}
	if st, _ := x.call(&renewed, "GET", "/v1/me", nil); st != 200 {
		t.Fatal(st)
	}
	// Removing the intermediate stops issuing but not authentication.
	check(t, os.Remove(filepath.Join(x.lab.Dir, transport.IssuingCAFile)))
	check(t, os.Remove(filepath.Join(x.lab.Dir, transport.IssuingKeyFile)))
	x.mod.SetBundle(x.lab.Bundle(t))
	if st, _ := x.call(&next.ClientCert, "GET", "/v1/me", nil); st != 200 {
		t.Fatal(st)
	}
	if _, status = x.call(x.opCert(), "GET", "/v1/admin/status", nil); status["issuing_ca_expiry_unix"].(float64) != 0 {
		t.Fatalf("status without issuer %v", status)
	}
}

func TestRenewAfterIsHalfOfLife(t *testing.T) {
	x := newEnv(t, envOptions{})
	res, e := x.redeem(x.enrollment(x.account("Sam"), "sam-phone").QR, newKey(t))
	check(t, e)
	_, me := x.call(&res.ClientCert, "GET", "/v1/me", nil)
	leaf := res.Chain[0]
	want := leaf.NotBefore.Add(leaf.NotAfter.Sub(leaf.NotBefore) / 2).Unix()
	if got := int64(me["certificate"].(map[string]any)["renew_after"].(float64)); got != want {
		t.Fatalf("renew_after %d want %d", got, want)
	}
}

// TestRenewalCannotBeHijacked: while a renewal is pending, the current key
// may only replay that same pending key; another key is 409 renewal_pending,
// so a thief of the current key cannot replace the legitimate pending key.
func TestRenewalCannotBeHijacked(t *testing.T) {
	x := newEnv(t, envOptions{})
	acct := x.account("Uma")
	old, e := x.redeem(x.enrollment(acct, "uma-phone").QR, newKey(t))
	check(t, e)
	renew := func(cert *tls.Certificate, k *mldsaKey) (int, map[string]any) {
		der, e := enroll.BuildCSR(k, "")
		check(t, e)
		return x.call(cert, "POST", "/v1/me/certificate", map[string]string{"csr_pem": enroll.EncodeCSR(der)})
	}
	legit := newKey(t)
	st, first := renew(&old.ClientCert, legit)
	if st != 201 {
		t.Fatal(st, first)
	}
	if st, out := renew(&old.ClientCert, newKey(t)); st != 409 || code(out) != "renewal_pending" {
		t.Fatalf("thief replaced the pending key: %d %v", st, out)
	}
	st, again := renew(&old.ClientCert, legit)
	if st != 200 || again["certificate_chain_pem"] != first["certificate_chain_pem"] || again["not_after"] != first["not_after"] {
		t.Fatalf("replay %d %v", st, again)
	}
	for op, n := range map[string]int{"certificate-renewed": 1, "certificate-renewal-replayed": 1, "certificate-renewal-refused": 1, "renewal-activated": 0} {
		if got := x.count("SELECT count(*) FROM audit WHERE operation=?", op); got != n {
			t.Fatalf("audit %s: %d, want %d", op, got, n)
		}
	}
	if x.count("SELECT count(*) FROM audit WHERE operation='certificate-renewal-refused' AND target LIKE '% renewal_pending'") != 1 {
		t.Fatal("refusal reason not audited")
	}
	// The pending key's first use activates it; only then is it the current
	// key, and the old key is gone.
	next := pair(t, first["certificate_chain_pem"].(string), legit)
	if st, _ := x.call(&next, "GET", "/v1/me", nil); st != 200 {
		t.Fatal(st)
	}
	if st, _ := renew(&old.ClientCert, newKey(t)); st != 403 {
		t.Fatal("old key renewed after activation", st)
	}
	if st, _ := renew(&next, newKey(t)); st != 201 {
		t.Fatal("activated key cannot renew", st)
	}
	if x.count("SELECT count(*) FROM audit WHERE operation='renewal-activated'") != 1 {
		t.Fatal("activation not audited")
	}
}

func TestConcurrentRenewals(t *testing.T) {
	x := newEnv(t, envOptions{})
	acct := x.account("Vic")
	run := func(label string, sameKey bool) (statuses map[int]int, chains map[string]bool) {
		res, e := x.redeem(x.enrollment(acct, label).QR, newKey(t))
		check(t, e)
		shared := newKey(t)
		var mu sync.Mutex
		statuses, chains = map[int]int{}, map[string]bool{}
		var wg sync.WaitGroup
		for range 6 {
			k := shared
			if !sameKey {
				k = newKey(t)
			}
			der, e := enroll.BuildCSR(k, "")
			check(t, e)
			body := map[string]string{"csr_pem": enroll.EncodeCSR(der)}
			wg.Go(func() {
				st, out := x.call(&res.ClientCert, "POST", "/v1/me/certificate", body)
				mu.Lock()
				defer mu.Unlock()
				statuses[st]++
				if c, ok := out["certificate_chain_pem"].(string); ok {
					chains[c] = true
				}
			})
		}
		wg.Wait()
		return
	}
	if st, chains := run("vic-one", false); st[201] != 1 || st[409] != 5 || len(chains) != 1 {
		t.Fatalf("different keys: %v", st)
	}
	if st, chains := run("vic-two", true); st[201] != 1 || st[200] != 5 || len(chains) != 1 {
		t.Fatalf("same key: %v %d chains", st, len(chains))
	}
}

// TestCSRKeyMayNotBeAServerKey refuses CSRs for the server leaf, any root
// or the issuing intermediate at redeem (400, code not consumed) and renew.
func TestCSRKeyMayNotBeAServerKey(t *testing.T) {
	x := newEnv(t, envOptions{config: func(c *coreEnrollmentConfig) { c.PerIPPerMinute = 100; c.IPFailureLimit = 100 }})
	raw, e := os.ReadFile(filepath.Join(x.lab.Dir, transport.KeyFile))
	check(t, e)
	block, _ := pem.Decode(raw)
	leafKey, e := x509.ParsePKCS8PrivateKey(block.Bytes)
	check(t, e)
	keys := map[string]*mldsaKey{"server leaf": leafKey.(*mldsaKey), "server root": x.lab.ServerRootKey, "listener root": x.lab.ListenerRootKey,
		"operator root": x.lab.OperatorRootKey, "issuing intermediate": x.lab.IssuingKey}
	acct := x.account("Wes")
	c := x.enrollment(acct, "wes-phone")
	for name, k := range keys {
		if st, out := x.rawRedeem("POST", enroll.RedeemPath, redeemBody(c.Code, k, c.Code)); st != 400 || code(out) != "invalid_csr" {
			t.Fatalf("redeem with the %s key: %d %v", name, st, out)
		}
	}
	res, e := x.redeem(c.QR, newKey(t))
	check(t, e)
	for name, k := range keys {
		der, e := enroll.BuildCSR(k, "")
		check(t, e)
		if st, out := x.call(&res.ClientCert, "POST", "/v1/me/certificate", map[string]string{"csr_pem": enroll.EncodeCSR(der)}); st != 409 || code(out) != "key_not_fresh" {
			t.Fatalf("renew with the %s key: %d %v", name, st, out)
		}
	}
}

func TestReplayNeedsALiveDevice(t *testing.T) {
	x := newEnv(t, envOptions{})
	acct := x.account("Xia")
	k := newKey(t)
	c := x.enrollment(acct, "xia-phone")
	res, e := x.redeem(c.QR, k)
	check(t, e)
	refused := func(why string) {
		t.Helper()
		var re *enroll.RedeemError
		if _, e := x.redeem(c.QR, k); !errors.As(e, &re) || re.Status != 403 || re.Code != "enrollment_refused" {
			t.Fatalf("replay %s: %v", why, e)
		}
	}
	x.call(x.opCert(), "PATCH", "/v1/admin/accounts/"+acct, map[string]bool{"disabled": true})
	refused("for a disabled account")
	x.call(x.opCert(), "PATCH", "/v1/admin/accounts/"+acct, map[string]bool{"disabled": false})
	if again, e := x.redeem(c.QR, k); e != nil || again.Status != 200 {
		t.Fatal("replay after re-enable", e)
	}
	x.call(x.opCert(), "DELETE", "/v1/admin/devices/"+res.Response.DeviceID, nil)
	refused("for a revoked device")
}

// TestRevokedPendingKeyIsNeverBoundAgain: revocation keeps the device's
// never-activated pending key on record, so it cannot be enrolled.
func TestRevokedPendingKeyIsNeverBoundAgain(t *testing.T) {
	x := newEnv(t, envOptions{})
	acct := x.account("Yul")
	res, e := x.redeem(x.enrollment(acct, "yul-phone").QR, newKey(t))
	check(t, e)
	pending := newKey(t)
	der, _ := enroll.BuildCSR(pending, "")
	if st, _ := x.call(&res.ClientCert, "POST", "/v1/me/certificate", map[string]string{"csr_pem": enroll.EncodeCSR(der)}); st != 201 {
		t.Fatal(st)
	}
	x.call(x.opCert(), "DELETE", "/v1/admin/devices/"+res.Response.DeviceID, nil)
	if _, e := x.redeem(x.enrollment(acct, "yul-phone").QR, pending); e == nil {
		t.Fatal("revoked device's pending key enrolled")
	}
	if _, e := x.redeem(x.enrollment(acct, "yul-tablet").QR, newKey(t)); e != nil {
		t.Fatal(e)
	}
}

func TestEnrollmentAuditTrail(t *testing.T) {
	x := newEnv(t, envOptions{config: func(c *coreEnrollmentConfig) { c.MaxFailures = 2; c.PerIPPerMinute = 100; c.IPFailureLimit = 100 }})
	acct := x.account("Zed")
	c := x.enrollment(acct, "zed-phone")
	wrong := c.Code[:20] + strings.Repeat("a", 14)
	if wrong == c.Code {
		wrong = c.Code[:20] + strings.Repeat("b", 14)
	}
	for range 3 {
		x.rawRedeem("POST", enroll.RedeemPath, redeemBody(wrong, newKey(t), wrong))
	}
	if x.count("SELECT count(*) FROM audit WHERE operation='enrollment-locked' AND target=?", c.ID) != 1 {
		t.Fatal("lockout not audited exactly once")
	}
	open1, open2 := x.enrollment(acct, "zed-tablet"), x.enrollment(acct, "zed-laptop")
	x.call(x.opCert(), "PATCH", "/v1/admin/accounts/"+acct, map[string]bool{"disabled": true})
	for _, id := range []string{c.ID, open1.ID, open2.ID} {
		if x.count("SELECT count(*) FROM audit WHERE operation='enrollment-cancelled-account-disabled' AND target=?", id) != 1 {
			t.Fatalf("cancellation of %s not audited", id)
		}
	}
}

// TestExpiredCertificateFailsTheHandshake: an expired device leaf never
// reaches the API (no 403 device_expired); the server answers the handshake
// with the certificate_expired alert, which clients treat as "re-enroll".
func TestExpiredCertificateFailsTheHandshake(t *testing.T) {
	x := newEnv(t, envOptions{})
	acct := x.account("Abe")
	k := newKey(t)
	res, e := x.redeem(x.enrollment(acct, "abe-phone").QR, k)
	check(t, e)
	tmpl := *res.Chain[0]
	tmpl.NotBefore, tmpl.NotAfter = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Minute)
	der, e := x509.CreateCertificate(rand.Reader, &tmpl, x.lab.Issuing, k.Public(), x.lab.IssuingKey)
	check(t, e)
	expired := tls.Certificate{Certificate: [][]byte{der, x.lab.Issuing.Raw}, PrivateKey: k}
	_, _, e = x.try(&expired, "GET", "/v1/me", nil)
	if e == nil || !strings.Contains(e.Error(), "expired certificate") {
		t.Fatalf("expired leaf: %v", e)
	}
	// The same key with its valid leaf still works: expiry, not the binding,
	// refused it.
	if st, _ := x.call(&res.ClientCert, "GET", "/v1/me", nil); st != 200 {
		t.Fatal(st)
	}
}

func TestSelfLockoutAndLastOperator(t *testing.T) {
	x := newEnv(t, envOptions{})
	bind := func(c tlstest.Credential, account string) string {
		t.Helper()
		st, out := x.call(x.opCert(), "POST", "/v1/admin/devices", map[string]string{"uri": c.URI, "fingerprint": c.Fingerprint, "account_id": account, "role": "operator"})
		if st != 201 {
			t.Fatalf("bind %s: %d %v", c.URI, st, out)
		}
		return out["device_id"].(string)
	}
	expect := func(cert *tls.Certificate, method, path string, body any, status int, want string) {
		t.Helper()
		if st, out := x.call(cert, method, path, body); st != status || (want != "" && code(out) != want) {
			t.Fatalf("%s %s: %d %v, want %d %s", method, path, st, out, status, want)
		}
	}
	console := x.lab.Operator(t, "urn:neptone:console:web")
	consoleID := bind(console, "console")
	_, devs := x.call(x.opCert(), "GET", "/v1/admin/devices?account_id=operator", nil)
	var opID string
	for _, d := range devs["devices"].([]any) {
		m := d.(map[string]any)
		if m["active"] == true && m["uri"] == x.op.URI {
			opID = m["id"].(string)
		} else if m["active"] == true {
			// Leave the operator's credential as the only human one.
			x.exec("UPDATE devices SET active=0 WHERE id=?", m["id"])
		}
	}
	off := map[string]bool{"disabled": true}

	// Nobody revokes the credential they are using or disables their own account.
	expect(x.opCert(), "DELETE", "/v1/admin/devices/"+opID, nil, 409, "self_lockout")
	expect(x.opCert(), "PATCH", "/v1/admin/accounts/operator", off, 409, "self_lockout")
	expect(&console.TLS, "DELETE", "/v1/admin/devices/"+consoleID, nil, 409, "self_lockout")
	expect(&console.TLS, "PATCH", "/v1/admin/accounts/console", off, 409, "self_lockout")
	// The console does not count as an operator who could recover the server.
	expect(&console.TLS, "PATCH", "/v1/admin/accounts/operator", off, 409, "last_operator")
	expect(&console.TLS, "DELETE", "/v1/admin/devices/"+opID, nil, 409, "last_operator")
	if x.count("SELECT count(*) FROM devices WHERE active=1") < 2 || x.count("SELECT count(*) FROM account_profiles WHERE disabled=1") != 0 {
		t.Fatal("a refused change was applied")
	}
	// With a second person able to administer, the same changes are allowed.
	second := x.lab.Operator(t, "urn:neptone:operator:second")
	secondID := bind(second, "ops-two")
	expect(&console.TLS, "PATCH", "/v1/admin/accounts/operator", off, 200, "")
	expect(&second.TLS, "PATCH", "/v1/admin/accounts/operator", map[string]bool{"disabled": false}, 200, "")
	expect(&second.TLS, "PATCH", "/v1/admin/accounts/console", off, 200, "")
	expect(&second.TLS, "PATCH", "/v1/admin/accounts/console", map[string]bool{"disabled": false}, 200, "")
	// operator remains, so revoking ops-two's device is allowed.
	expect(x.opCert(), "DELETE", "/v1/admin/devices/"+secondID, nil, 200, "")
	// Revoking the console from a person is fine (it is not a recovery path).
	expect(x.opCert(), "DELETE", "/v1/admin/devices/"+consoleID, nil, 200, "")
}

func TestConsoleSessionAudited(t *testing.T) {
	x := newEnv(t, envOptions{})
	console := x.lab.Operator(t, "urn:neptone:console:web")
	if st, _ := x.call(x.opCert(), "POST", "/v1/admin/devices", map[string]string{"uri": console.URI, "fingerprint": console.Fingerprint, "account_id": "console", "role": "operator"}); st != 201 {
		t.Fatal(st)
	}
	x.header = http.Header{core.ConsoleSessionHeader: {"0123456789abcdef"}}
	if st, out := x.call(&console.TLS, "POST", "/v1/admin/accounts", map[string]string{"id": "via-console", "display_name": "Via console"}); st != 201 {
		t.Fatal(st, out)
	}
	// Another identity's header is ignored, not recorded.
	if st, _ := x.call(x.opCert(), "POST", "/v1/admin/accounts", map[string]string{"id": "via-operator", "display_name": "Via operator"}); st != 201 {
		t.Fatal(st)
	}
	if x.count("SELECT count(*) FROM audit WHERE target='via-console' AND session='0123456789abcdef' AND actor='console'") != 1 ||
		x.count("SELECT count(*) FROM audit WHERE target='via-operator' AND session=''") != 1 {
		t.Fatal("console session not recorded as expected")
	}
	// The tag is searchable and returned.
	st, page := x.call(x.opCert(), "GET", "/v1/admin/audit?q=0123456789abcdef", nil)
	if st != 200 || len(page["entries"].([]any)) != 1 || page["entries"].([]any)[0].(map[string]any)["console_session"] != "0123456789abcdef" {
		t.Fatal(st, page)
	}
	// q folds non-ASCII case on both sides; a malformed escape is a 400.
	x.exec("INSERT INTO audit(id,actor,operation,target,created) VALUES('a1','offline','note','Élodie-Ünïcode',1)")
	if st, page := x.call(x.opCert(), "GET", "/v1/admin/audit?q=%C3%A9LODIE-%C3%BCN", nil); st != 200 || len(page["entries"].([]any)) != 1 {
		t.Fatal("unicode search", st, page)
	}
	if st, _ := x.call(x.opCert(), "GET", "/v1/admin/audit?q=%zz", nil); st != 400 {
		t.Fatal("malformed escape", st)
	}
	// From the console a malformed or repeated tag is refused.
	for _, bad := range [][]string{{"0123456789ABCDEF"}, {"0123"}, {"0123456789abcdef", "0123456789abcdef"}, {"0123456789abcdeg"}} {
		x.header = http.Header{core.ConsoleSessionHeader: bad}
		if st, _ := x.call(&console.TLS, "GET", "/v1/admin/status", nil); st != 400 {
			t.Fatalf("tag %q: %d", bad, st)
		}
	}
	x.header = nil
	if st, _ := x.call(&console.TLS, "GET", "/v1/admin/status", nil); st != 200 {
		t.Fatal("console without a tag refused", st)
	}
}
