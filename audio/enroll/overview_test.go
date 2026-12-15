package enroll_test

import (
	"encoding/json"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
)

// rawCall returns the decoded body and the raw bytes of a GET.
func (x *env) rawGet(path string) (int, map[string]any, string) {
	x.t.Helper()
	st, b, e := x.try(x.opCert(), "GET", path, nil)
	check(x.t, e)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return st, out, string(b)
}

func TestAdminSecurityOverview(t *testing.T) {
	x := newEnv(t, envOptions{})
	x.app.SetCertificates(x.bundle.Certificates())
	acct := x.account("Alice")
	c := x.enrollment(acct, "alice-phone")
	res, e := x.redeem(c.QR, newKey(t))
	check(t, e)
	open := x.enrollment(acct, "alice-tablet")
	var devID, opID string
	check(t, x.app.Read().QueryRow("SELECT id FROM devices WHERE uri=?", res.Response.DeviceURI).Scan(&devID))
	check(t, x.app.Read().QueryRow("SELECT id FROM devices WHERE uri=?", x.op.URI).Scan(&opID))
	// A pending renewal (normally written by POST /me/certificate/renew).
	nextNotAfter := time.Now().Add(80 * 24 * time.Hour).Unix()
	x.exec("UPDATE device_state SET next_fingerprint='secret-next-fingerprint', next_created=?, next_not_after=?, next_chain_pem='-----BEGIN CERTIFICATE-----' WHERE device_id=?",
		time.Now().Unix(), nextNotAfter, devID)
	// Refused self-lockout and last-operator changes are audited although
	// the change itself is rolled back.
	if st, out := x.call(x.opCert(), "DELETE", "/v1/admin/devices/"+opID, nil); st != 409 || code(out) != "self_lockout" {
		t.Fatalf("self revoke %d %v", st, out)
	}
	if st, out := x.call(x.opCert(), "PATCH", "/v1/admin/accounts/operator", map[string]bool{"disabled": true}); st != 409 || code(out) != "self_lockout" {
		t.Fatalf("self disable %d %v", st, out)
	}
	if st, _ := x.call(x.opCert(), "DELETE", "/v1/admin/devices/"+devID, nil); st != 200 {
		t.Fatalf("revoke %d", st)
	}

	st, out, raw := x.rawGet("/v1/admin/security")
	if st != 200 {
		t.Fatalf("security %d %s", st, raw)
	}
	for _, secret := range []string{c.Code, open.Code, "secret-next-fingerprint", "BEGIN", "PRIVATE", "code_hash", "selector"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("security overview leaks %q: %s", secret, raw)
		}
	}
	var roles []string
	for _, v := range out["certificates"].([]any) {
		m := v.(map[string]any)
		roles = append(roles, m["role"].(string))
		if m["subject"] == "" && len(m["names"].([]any)) == 0 || m["key_algorithm"] == "" || m["not_after"].(float64) <= m["not_before"].(float64) || len(m["sha256"].(string)) != 64 {
			t.Fatalf("certificate %v", m)
		}
	}
	for _, want := range []string{"server", "server_root", "listener_root", "operator_root", "issuing"} {
		if !slices.Contains(roles, want) {
			t.Fatalf("certificate roles %v lack %s", roles, want)
		}
	}
	d := out["devices"].(map[string]any)
	if d["revoked"].(float64) < 1 || d["operator"].(float64) < 1 || d["active"].(float64) < 1 {
		t.Fatalf("device counts %v", d)
	}
	// The revoked device's pending renewal is no longer listed.
	if p := out["pending_renewals"].([]any); len(p) != 0 {
		t.Fatalf("pending renewals of revoked device listed: %v", p)
	}
	en := out["enrollment"].(map[string]any)
	if en["enabled"] != true || en["issuing_loaded"] != true || en["max_connections"].(float64) != core.EnrollMaxConns || en["open_enrollments"].(float64) != 1 || en["max_failures"].(float64) != core.DefaultMaxFailures {
		t.Fatalf("enrollment limits %v", en)
	}
	var ops []string
	for _, v := range out["events"].([]any) {
		ops = append(ops, v.(map[string]any)["operation"].(string))
	}
	for _, want := range []string{"refused-self-lockout", "revoke", "enrollment-redeemed", "enrollment-created"} {
		if !slices.Contains(ops, want) {
			t.Fatalf("security events %v lack %s", ops, want)
		}
	}
	if slices.Contains(ops, "account-renamed") {
		t.Fatalf("non-security event listed: %v", ops)
	}
	if st, _ := x.call(x.opCert(), "GET", "/v1/admin/security?limit=5", nil); st != 400 {
		t.Fatalf("unknown query parameter: %d", st)
	}
}

func TestAdminSecurityPendingRenewal(t *testing.T) {
	x := newEnv(t, envOptions{})
	acct := x.account("Bob")
	res, e := x.redeem(x.enrollment(acct, "bob-phone").QR, newKey(t))
	check(t, e)
	var devID string
	check(t, x.app.Read().QueryRow("SELECT id FROM devices WHERE uri=?", res.Response.DeviceURI).Scan(&devID))
	next := time.Now().Add(80 * 24 * time.Hour).Unix()
	x.exec("UPDATE device_state SET next_fingerprint='fp', next_created=?, next_not_after=? WHERE device_id=?", time.Now().Unix(), next, devID)
	_, out, _ := x.rawGet("/v1/admin/security")
	p := out["pending_renewals"].([]any)
	if len(p) != 1 || p[0].(map[string]any)["device_id"] != devID || int64(p[0].(map[string]any)["not_after"].(float64)) != next ||
		int64(p[0].(map[string]any)["current_not_after"].(float64)) != res.Response.NotAfter {
		t.Fatalf("pending renewals %v", p)
	}
	s := out["soonest_expiries"].([]any)
	found := false
	for i, v := range s {
		m := v.(map[string]any)
		found = found || m["device_id"] == devID
		if i > 0 && m["not_after"].(float64) < s[i-1].(map[string]any)["not_after"].(float64) {
			t.Fatalf("soonest expiries out of order %v", s)
		}
	}
	if !found {
		t.Fatalf("soonest expiries %v lack %s", s, devID)
	}
}

func TestAdminSystemOverview(t *testing.T) {
	x := newEnv(t, envOptions{})
	st, out, raw := x.rawGet("/v1/admin/system")
	if st != 200 {
		t.Fatalf("system %d %s", st, raw)
	}
	for _, secret := range []string{"BEGIN", "PRIVATE", "bootstrap", "sync_cursor", "server_keys"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("system overview leaks %q: %s", secret, raw)
		}
	}
	srv := out["server"].(map[string]any)
	if srv["version"] != core.Version || srv["go_version"] != runtime.Version() || srv["revision"] == "" || srv["uptime_seconds"].(float64) < 0 {
		t.Fatalf("server %v", srv)
	}
	db := out["database"].(map[string]any)
	if db["size_bytes"].(float64) <= 0 || int(db["schema"].(float64)) != x.app.Schema() || len(db["migrations"].([]any)) != x.app.Schema() {
		t.Fatalf("database %v", db)
	}
	cfg := out["config"].(map[string]any)
	if en := cfg["enrollment"].(map[string]any); en["enroll_address"] != x.enrollAddr {
		t.Fatalf("config %v", cfg)
	}
	if len(out["libraries"].([]any)) == 0 {
		t.Fatalf("libraries %v", out["libraries"])
	}
	if st, _ := x.call(x.opCert(), "GET", "/v1/admin/system?x", nil); st != 400 {
		t.Fatalf("unknown query parameter: %d", st)
	}
}
