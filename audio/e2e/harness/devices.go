//go:build neptone_system

package harness

import (
	"bytes"
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/enroll"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

// AllLibraries are the libraries of the base compose stack.
var AllLibraries = []string{"books-main", "mixed", "music-main", "podcasts"}

// Device is an enrolled (or manually bound) listener device with its own
// strict-mTLS client.
type Device struct {
	*Client
	ID        string
	URI       string
	Label     string
	AccountID string
	Key       *mldsa.PrivateKey
	Cert      tls.Certificate
	ChainPEM  string
	NotAfter  int64
	dirOnce   sync.Once
	dir       string
	h         *H
}

// Fingerprint is the hex SHA-256 of the device's SPKI.
func (d *Device) Fingerprint() string {
	s := sha256.Sum256(d.Cert.Leaf.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(s[:])
}

// Dir writes the credential in neptone-player layout (for container tools)
// and returns the directory.
func (d *Device) Dir() string {
	d.dirOnce.Do(func() {
		d.dir = filepath.Join(d.h.Env.Out, "e2e-devices", d.Label)
		_ = os.RemoveAll(d.dir)
		_ = os.MkdirAll(d.dir, 0o755)
		kb, _ := x509.MarshalPKCS8PrivateKey(d.Key)
		_ = os.WriteFile(filepath.Join(d.dir, "key.pem"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o644)
		_ = os.WriteFile(filepath.Join(d.dir, "cert.pem"), []byte(d.ChainPEM), 0o644)
		_ = os.WriteFile(filepath.Join(d.dir, "server-ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: d.h.serverRoot.Raw}), 0o644)
		lca, _ := os.ReadFile(filepath.Join(d.h.Env.Out, "listener-ca.pem"))
		_ = os.WriteFile(filepath.Join(d.dir, "client-ca.pem"), lca, 0o644)
	})
	return d.dir
}

// DeviceClient builds a strict-mTLS client for an arbitrary certificate.
func (h *H) DeviceClient(name string, cert tls.Certificate) *Client {
	cfg := transport.StrictClientConfig(&cert, h.serverPool, h.Env.ServerName)
	c := newClient(h, name, h.APIAddr(), h.APIHost(), cfg)
	return c
}

// StaticDevice loads one of the prep-issued bundles (test-a, test-b),
// bound to account "listener" with every base library.
func (h *H) StaticDevice(name string) *Device {
	h.T.Helper()
	dir := filepath.Join(h.Env.Out, "devices", name)
	cert, e := tls.LoadX509KeyPair(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"))
	if e != nil {
		h.T.Fatalf("static device %s: %v", name, e)
	}
	chain, _ := os.ReadFile(filepath.Join(dir, "cert.pem"))
	d := &Device{Client: h.DeviceClient(name, cert), URI: "urn:neptone:device:" + name, Label: name, AccountID: "listener", Cert: cert, ChainPEM: string(chain), h: h}
	d.Key, _ = cert.PrivateKey.(*mldsa.PrivateKey)
	d.dir = dir
	d.dirOnce.Do(func() {})
	h.devs = append(h.devs, d)
	return d
}

// CreateAccount creates a listener account with a unique id and grants libs.
func (h *H) CreateAccount(t testing.TB, prefix string, libs ...string) string {
	t.Helper()
	id := Unique(prefix)
	h.Op.Post(t, "/v1/admin/accounts", map[string]any{"id": id, "display_name": "System test " + id}).Want(201)
	if libs != nil {
		h.Grant(t, id, libs...)
	}
	return id
}

// Grant replaces an account's library grants.
func (h *H) Grant(t testing.TB, account string, libs ...string) {
	t.Helper()
	if libs == nil {
		libs = []string{}
	}
	h.Op.Put(t, "/v1/admin/accounts/"+account+"/grants", map[string]any{"libraries": libs}).Want(200)
}

// Enrollment is the operator's answer to POST /v1/admin/enrollments.
type Enrollment struct {
	EnrollmentID string `json:"enrollment_id"`
	AccountID    string `json:"account_id"`
	DeviceURI    string `json:"device_uri"`
	Code         string `json:"code"`
	ExpiresAt    int64  `json:"expires_at"`
	QRPayload    string `json:"qr_payload"`
	AuditID      string `json:"audit_id"`
	QR           struct {
		ServerName     string `json:"server_name"`
		EnrollAddress  string `json:"enroll_address"`
		APIAddress     string `json:"api_address"`
		ServerCASHA256 string `json:"server_ca_sha256"`
		Code           string `json:"code"`
		ExpiresAt      int64  `json:"expires_at"`
	} `json:"qr"`
}

// NewEnrollment asks the operator for an enrollment code.
func (h *H) NewEnrollment(t testing.TB, account, label string) Enrollment {
	t.Helper()
	var en Enrollment
	h.Op.Post(t, "/v1/admin/enrollments", map[string]any{"account_id": account, "device_label": label}).Want(201).Decode(&en)
	return en
}

// EnrollClient is a raw client for the enrollment listener with pinned
// trust (the QR's server root hash). pinned receives the root.
func (h *H) EnrollClient(name string, pin [32]byte, pinned func(*x509.Certificate)) *Client {
	cfg := transport.PinnedEnrollClientConfig(h.Env.ServerName, pin, pinned)
	c := newClient(h, name, h.EnrollAddr(), fmt.Sprintf("%s:%d", h.Env.ServerName, h.Env.EnrollPort), cfg)
	c.tr.DisableKeepAlives = true
	c.enroll = true
	return c
}

// paceEnrollment keeps redemptions from the host under the configured
// per-source budget (the system-test overlay sets 60/min; stay below).
func (h *H) paceEnrollment() {
	h.enrollMu.Lock()
	defer h.enrollMu.Unlock()
	const budget = 45
	for {
		now := time.Now()
		keep := h.enrollLog[:0]
		for _, x := range h.enrollLog {
			if now.Sub(x) < time.Minute {
				keep = append(keep, x)
			}
		}
		h.enrollLog = keep
		// The listener also caps new connections per source per second (4):
		// keep redemptions at least 350 ms apart.
		if n := len(h.enrollLog); n > 0 && now.Sub(h.enrollLog[n-1]) < 350*time.Millisecond {
			time.Sleep(350*time.Millisecond - now.Sub(h.enrollLog[n-1]))
			continue
		}
		if len(h.enrollLog) < budget {
			h.enrollLog = append(h.enrollLog, now)
			return
		}
		time.Sleep(h.enrollLog[0].Add(time.Minute).Sub(now) + 50*time.Millisecond)
	}
}

// RedeemRaw posts one redeem request for code with key and returns the
// response (validated against the contract). The QR fixes the pin.
func (h *H) RedeemRaw(t testing.TB, q enroll.QR, code string, key *mldsa.PrivateKey) (*Resp, *x509.Certificate) {
	t.Helper()
	der, e := enroll.BuildCSR(key, code)
	if e != nil {
		t.Fatal(e)
	}
	var mu sync.Mutex
	var root *x509.Certificate
	c := h.EnrollClient("enroll", q.ServerCASHA256, func(r *x509.Certificate) { mu.Lock(); root = r; mu.Unlock() })
	defer c.Close()
	var r *Resp
	for attempt := 0; attempt < 8; attempt++ {
		h.paceEnrollment()
		r = c.Post(t, "/v1/enrollments/redeem", map[string]any{"code": code, "csr_pem": enroll.EncodeCSR(der)})
		if r.Status == 0 { // connection refused by the per-source budget
			time.Sleep(time.Second)
			continue
		}
		if r.Status == 429 {
			wait, _ := strconv.Atoi(r.Header.Get("Retry-After"))
			if wait <= 0 || wait > 60 {
				wait = 5
			}
			time.Sleep(time.Duration(wait) * time.Second)
			continue
		}
		break
	}
	mu.Lock()
	defer mu.Unlock()
	return r, root
}

// Redeem completes an enrollment for a fresh key, verifying the response as
// the iOS client must (docs/enrollment.md steps 1-5), and returns a device.
func (h *H) Redeem(t testing.TB, payload, label string) *Device {
	t.Helper()
	q, e := enroll.ParseQR(payload)
	if e != nil {
		t.Fatalf("QR payload %q: %v", payload, e)
	}
	key, e := mldsa.GenerateKey(mldsa.MLDSA65())
	if e != nil {
		t.Fatal(e)
	}
	r, root := h.RedeemRaw(t, q, q.Code, key)
	r.Want(201)
	var out enroll.RedeemResponse
	dec := json.NewDecoder(bytes.NewReader(r.Body))
	dec.DisallowUnknownFields()
	if e := dec.Decode(&out); e != nil {
		t.Fatalf("redeem response: %v", e)
	}
	if root == nil {
		t.Fatal("redeem: no pinned root")
	}
	res, e := enroll.VerifyRedeemResponse(q, key, root, out, r.Status)
	if e != nil {
		t.Fatalf("redeem response verification: %v", e)
	}
	d := &Device{Client: h.DeviceClient(label, res.ClientCert), ID: out.DeviceID, URI: out.DeviceURI, Label: label, AccountID: out.AccountID,
		Key: key, Cert: res.ClientCert, ChainPEM: out.CertificateChainPEM, NotAfter: out.NotAfter, h: h}
	if d.Cert.Leaf == nil {
		d.Cert.Leaf = res.Chain[0]
	}
	h.devs = append(h.devs, d)
	return d
}

// Enroll creates an enrollment for account and redeems it.
func (h *H) Enroll(t testing.TB, account, label string) *Device {
	t.Helper()
	en := h.NewEnrollment(t, account, label)
	return h.Redeem(t, en.QRPayload, label)
}

// Listener creates an account with libs and enrolls one device on it.
func (h *H) Listener(t testing.TB, prefix string, libs ...string) (string, *Device) {
	t.Helper()
	acct := h.CreateAccount(t, prefix, libs...)
	return acct, h.Enroll(t, acct, Unique(prefix))
}

// Revoke revokes a device through the operator API.
func (h *H) Revoke(t testing.TB, deviceID string) {
	t.Helper()
	h.Op.Delete(t, "/v1/admin/devices/"+deviceID).Want(200)
}

// ReplaceCert swaps the device's credential (after a renewal).
func (d *Device) ReplaceCert(key *mldsa.PrivateKey, chainPEM string) error {
	kb, e := x509.MarshalPKCS8PrivateKey(key)
	if e != nil {
		return e
	}
	c, e := tls.X509KeyPair([]byte(chainPEM), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}))
	if e != nil {
		return e
	}
	old := d.Client
	d.Client = d.h.DeviceClient(d.Label, c)
	old.Close()
	d.Key, d.Cert, d.ChainPEM = key, c, chainPEM
	return nil
}

// ExclusiveEnrollmentListener runs f while no harness redemption from the
// host can start, after a pause that refills the listener's per-source
// new-connection budget (4 a second). For scenarios that open many raw
// connections to the enrollment listener from the host.
func (h *H) ExclusiveEnrollmentListener(f func()) {
	h.enrollMu.Lock()
	defer func() {
		h.enrollLog = append(h.enrollLog, time.Now())
		h.enrollMu.Unlock()
	}()
	time.Sleep(1100 * time.Millisecond)
	f()
}
