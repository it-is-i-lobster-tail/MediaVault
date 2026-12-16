//go:build neptone_system

package e2e

import (
	"bytes"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
	"github.com/it-is-i-lobster-tail/mediavault/audio/enroll"
)

func init() { register(12, "renewal", parallel, s12Renewal) }

func renewCSR(t testing.TB, key *mldsa.PrivateKey) map[string]any {
	der, e := enroll.BuildCSR(key, "")
	if e != nil {
		t.Fatal(e)
	}
	return map[string]any{"csr_pem": enroll.EncodeCSR(der)}
}

func parseChain(t testing.TB, chainPEM string) []*x509.Certificate {
	t.Helper()
	var out []*x509.Certificate
	rest := []byte(chainPEM)
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		c, e := x509.ParseCertificate(b.Bytes)
		if e != nil {
			t.Fatalf("chain: %v", e)
		}
		out = append(out, c)
	}
	return out
}

// mintedCert mints a client certificate with systool under the stack's
// issuing intermediate and loads it.
func mintedCert(h *harness.H, uri string, notBefore, notAfter time.Duration) (tls.Certificate, string) {
	h.T.Helper()
	return mintCert(h, "issuing", "mldsa65", uri, notBefore, notAfter)
}

// mintCert mints under root (listener, operator or issuing) with keyType
// (mldsa65, mldsa44, mldsa87, p256) and returns the credential and the hex
// SPKI fingerprint.
func mintCert(h *harness.H, root, keyType, uri string, notBefore, notAfter time.Duration) (tls.Certificate, string) {
	h.T.Helper()
	name := harness.Unique("mint")
	fp := strings.TrimSpace(h.Systool("mint", "-root", root, "-key", keyType, "-uri", uri, "-out", "/out/e2e-certs/"+name,
		"-not-before", notBefore.String(), "-not-after", notAfter.String()))
	dir := filepath.Join(h.Env.Out, "e2e-certs", name)
	c, e := tls.LoadX509KeyPair(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"))
	if e != nil {
		h.T.Fatalf("minted certificate: %v", e)
	}
	c.Leaf, _ = x509.ParseCertificate(c.Certificate[0])
	return c, fp
}

// s12Renewal: the certificate renewal lifecycle (pending key, replay,
// refusal, activation, freshness, concurrency) and expiry at the handshake.
func s12Renewal(h *harness.H) {
	t := h.T
	acct := h.CreateAccount(t, "s12", "books-main")
	dev := h.Enroll(t, acct, harness.Unique("s12-phone"))

	h.Step("/v1/me advertises renewal half-way through the certificate's life")
	me := dev.Get(t, "/v1/me").Want(200).M()
	nb := dev.Cert.Leaf.NotBefore.Unix()
	if ra := int64(me.N("certificate.renew_after")); ra < nb || ra > dev.NotAfter || abs64(ra-(nb+dev.NotAfter)/2) > 120 {
		t.Errorf("renew_after %d, want about the midpoint of [%d, %d]", ra, nb, dev.NotAfter)
	}

	h.Step("renew with a fresh key: 201, a pending key; the current key keeps working")
	k2 := mustKey(t)
	r := dev.Post(t, "/v1/me/certificate", renewCSR(t, k2)).Want(201).M()
	chain := parseChain(t, r.S("certificate_chain_pem"))
	if len(chain) != 2 || r.S("device_id") != dev.ID || r.S("device_uri") != dev.URI || r.S("audit_id") == "" {
		t.Fatalf("renewal response: %d certs, %v", len(chain), r)
	}
	want, _ := x509.MarshalPKIXPublicKey(k2.Public())
	got, _ := x509.MarshalPKIXPublicKey(chain[0].PublicKey)
	if !bytes.Equal(want, got) || len(chain[0].URIs) != 1 || chain[0].URIs[0].String() != dev.URI || chain[0].NotAfter.Unix() != int64(r.N("not_after")) {
		t.Errorf("renewed leaf: key match %v, URIs %v, notAfter %v vs %v", bytes.Equal(want, got), chain[0].URIs, chain[0].NotAfter.Unix(), r.N("not_after"))
	}
	if e := chain[0].CheckSignatureFrom(chain[1]); e != nil {
		t.Errorf("renewed leaf not signed by the issuing intermediate: %v", e)
	}
	if !strings.Contains(r.S("server_ca_pem"), "BEGIN CERTIFICATE") {
		t.Errorf("server_ca_pem missing")
	}
	dev.Get(t, "/v1/me").Want(200)
	if d := deviceRow(h, acct, dev.ID); d == nil || !d.B("renewal_pending") {
		t.Errorf("device row during pending renewal: %v", d)
	}

	h.Step("replay with the same new key: 200 and the same chain; any other key: 409 renewal_pending")
	rp := dev.Post(t, "/v1/me/certificate", renewCSR(t, k2)).Want(200).M()
	if rp.S("certificate_chain_pem") != r.S("certificate_chain_pem") {
		t.Errorf("replayed renewal returned a different chain")
	}
	dev.Post(t, "/v1/me/certificate", renewCSR(t, mustKey(t))).WantProblem(409, "renewal_pending")

	h.Step("operators cannot renew; CSRs with a challenge are invalid")
	h.Op.Post(t, "/v1/me/certificate", renewCSR(t, mustKey(t))).WantProblem(403, "listener_required")
	der, _ := enroll.BuildCSR(mustKey(t), strings.Repeat("a", 34))
	dev.Post(t, "/v1/me/certificate", map[string]any{"csr_pem": enroll.EncodeCSR(der)}).WantProblem(400, "invalid_csr")

	h.Step("first use of the new key activates it; the old key is refused from then on")
	oldCert := dev.Cert
	k1 := dev.Key
	if e := dev.ReplaceCert(k2, r.S("certificate_chain_pem")); e != nil {
		t.Fatal(e)
	}
	me2 := dev.Get(t, "/v1/me").Want(200).M()
	if int64(me2.N("certificate.not_after")) != int64(r.N("not_after")) || me2.S("device.id") != dev.ID {
		t.Errorf("/v1/me with the renewed key: %v", me2.O("certificate"))
	}
	old := h.DeviceClient("s12-old-key", oldCert)
	defer old.Close()
	old.Get(t, "/v1/me").WantProblem(403, "device_denied")
	if d := deviceRow(h, acct, dev.ID); d == nil || d.B("renewal_pending") || !d.B("active") {
		t.Errorf("device row after activation: %v", d)
	}

	h.Step("keys are never reused: the current key, a key bound to another device")
	dev.Post(t, "/v1/me/certificate", renewCSR(t, k2)).WantProblem(409, "key_not_fresh")
	other := h.Enroll(t, acct, harness.Unique("s12-other"))
	dev.Post(t, "/v1/me/certificate", renewCSR(t, other.Key)).WantProblem(409, "key_not_fresh")
	_ = k1

	h.Step("concurrent renewals: exactly one is issued")
	var mu sync.Mutex
	statuses := map[string]int{}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp := dev.Post(t, "/v1/me/certificate", renewCSR(t, mustKey(t)))
			mu.Lock()
			statuses[strings.TrimSpace(resp.Code()+" "+itoa(resp.Status))]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if statuses["201"] != 1 || statuses["renewal_pending 409"] != 3 {
		t.Errorf("concurrent renewals: %v, want one 201 and three 409 renewal_pending", statuses)
	}

	h.Step("a key the device used before can never be bound again")
	// On a separate device, so a wrongly accepted renewal cannot leave a
	// pending key that masks the checks above.
	dev3 := h.Enroll(t, acct, harness.Unique("s12-history"))
	first := dev3.Key
	k4 := mustKey(t)
	r4 := dev3.Post(t, "/v1/me/certificate", renewCSR(t, k4)).Want(201).M()
	if e := dev3.ReplaceCert(k4, r4.S("certificate_chain_pem")); e != nil {
		t.Fatal(e)
	}
	dev3.Get(t, "/v1/me").Want(200) // activates k4
	if r := dev3.Post(t, "/v1/me/certificate", renewCSR(t, first)); !r.IsProblem(409, "key_not_fresh") {
		t.Errorf("renewal with the device's previous key: %d %s, want 409 key_not_fresh", r.Status, r.Code())
	}

	h.Step("the audit trail names every outcome")
	ops := map[string]int{}
	for _, e := range auditEntries(h, t, dev.ID, 100) {
		ops[e.S("operation")]++
	}
	for op, n := range map[string]int{"certificate-renewed": 2, "certificate-renewal-replayed": 1, "renewal-activated": 1} {
		if ops[op] < n {
			t.Errorf("audit for %s: %v; want >= %d %s", dev.ID, ops, n, op)
		}
	}
	if ops["certificate-renewal-refused"] < 5 {
		t.Errorf("audit for %s: %d certificate-renewal-refused, want >= 5 (renewal_pending, invalid_csr, 2x key_not_fresh, 3x concurrent)", dev.ID, ops["certificate-renewal-refused"])
	}

	h.Step("an expired client certificate is refused during the handshake")
	expired, _ := mintedCert(h, "urn:neptone:device:"+harness.Unique("s12-expired"), -2*time.Hour, -time.Hour)
	ec := h.DeviceClient("s12-expired", expired)
	defer ec.Close()
	er := ec.Get(t, "/v1/me", harness.NoContract())
	if er.Err == nil || !strings.Contains(er.Err.Error(), "expired certificate") {
		t.Errorf("expired certificate: want a handshake failure with the certificate_expired alert, got %s", er)
	}

	h.Step("a certificate that expires on an open connection gets 403 device_expired")
	uri := "urn:neptone:device:" + harness.Unique("s12-short")
	short, fp := mintedCert(h, uri, -time.Minute, 25*time.Second)
	h.Op.Post(t, "/v1/admin/devices", map[string]any{"uri": uri, "fingerprint": fp, "account_id": acct, "role": "listener"}).Want(201)
	sc := h.DeviceClient("s12-short", short)
	defer sc.Close()
	sc.Get(t, "/v1/me").Want(200)
	for time.Now().Before(short.Leaf.NotAfter.Add(2 * time.Second)) {
		time.Sleep(3 * time.Second)
		if time.Now().Before(short.Leaf.NotAfter.Add(-time.Second)) {
			sc.Get(t, "/v1/me", harness.Quiet()).Want(200) // keeps the connection open
		}
	}
	sr := sc.Get(t, "/v1/me")
	if !sr.IsProblem(403, "device_expired") {
		t.Errorf("request on the open connection after expiry: %s, want 403 device_expired", sr)
	}
	sc.Close()
	sc2 := h.DeviceClient("s12-short-new", short)
	defer sc2.Close()
	if r := sc2.Get(t, "/v1/me", harness.NoContract()); r.Err == nil {
		t.Errorf("new connection with the expired certificate: %s", r)
	}
}

func deviceRow(h *harness.H, acct, id string) harness.M {
	for _, d := range h.Op.Get(h.T, "/v1/admin/devices?account_id="+acct).Want(200).M().Ms("devices") {
		if d.S("id") == id {
			return d
		}
	}
	return nil
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	s := ""
	for n > 0 {
		s = string(rune('0'+n%10)) + s
		n /= 10
	}
	return s
}
