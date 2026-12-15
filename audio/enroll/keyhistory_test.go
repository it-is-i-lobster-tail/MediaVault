package enroll_test

import (
	"crypto/tls"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/enroll"
)

// A key a device used before never comes back: after renewal activation the
// previous key, and a pending key that lapsed and was replaced, are refused
// as renewal keys (409 key_not_fresh) and as enrollment keys.
func TestRenewalRefusesPreviouslyUsedKeys(t *testing.T) {
	x := newEnv(t, envOptions{})
	acct := x.account("Kim")
	firstKey := newKey(t)
	first, e := x.redeem(x.enrollment(acct, "kim-phone").QR, firstKey)
	check(t, e)
	renew := func(cert *tls.Certificate, k *mldsaKey) (int, map[string]any) {
		der, e := enroll.BuildCSR(k, "")
		check(t, e)
		return x.call(cert, "POST", "/v1/me/certificate", map[string]string{"csr_pem": enroll.EncodeCSR(der)})
	}
	activate := func(cert *tls.Certificate, k *mldsaKey) tls.Certificate {
		t.Helper()
		st, out := renew(cert, k)
		if st != 201 {
			t.Fatalf("renewal %d %v", st, out)
		}
		c := pair(t, out["certificate_chain_pem"].(string), k)
		if st, _ := x.call(&c, "GET", "/v1/me", nil); st != 200 {
			t.Fatal("activation", st)
		}
		return c
	}
	secondKey := newKey(t)
	second := activate(&first.ClientCert, secondKey)
	if x.count("SELECT count(*) FROM retired_keys WHERE device_id=?", first.Response.DeviceID) != 1 {
		t.Fatal("activation did not record the replaced key")
	}
	// The first key is no device's binding any more, but it was used.
	if st, out := renew(&second, firstKey); st != 409 || code(out) != "key_not_fresh" {
		t.Fatalf("previous key as renewal key: %d %v", st, out)
	}
	if x.count("SELECT count(*) FROM audit WHERE operation='certificate-renewal-refused' AND target LIKE '% key_not_fresh'") != 1 {
		t.Fatal("refusal not audited")
	}
	if _, e := x.redeem(x.enrollment(acct, "kim-tablet").QR, firstKey); e == nil {
		t.Fatal("previous key enrolled as a new device")
	}
	// A pending key that lapses and is replaced joins the history too.
	lapsedKey := newKey(t)
	if st, out := renew(&second, lapsedKey); st != 201 {
		t.Fatalf("renewal %d %v", st, out)
	}
	x.exec("UPDATE device_state SET next_created=? WHERE device_id=?", time.Now().Add(-25*time.Hour).Unix(), first.Response.DeviceID)
	third := activate(&second, newKey(t))
	if st, out := renew(&third, lapsedKey); st != 409 || code(out) != "key_not_fresh" {
		t.Fatalf("lapsed pending key as renewal key: %d %v", st, out)
	}
	if st, out := renew(&third, secondKey); st != 409 || code(out) != "key_not_fresh" {
		t.Fatalf("second key as renewal key: %d %v", st, out)
	}
	if n := x.count("SELECT count(*) FROM retired_keys WHERE device_id=?", first.Response.DeviceID); n != 3 {
		t.Fatalf("key history holds %d keys, want 3", n)
	}
	// A fresh key is still accepted.
	activate(&third, newKey(t))
}
