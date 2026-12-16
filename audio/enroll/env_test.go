package enroll_test

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/core/coretest"
	"github.com/it-is-i-lobster-tail/mediavault/audio/enroll"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport/tlstest"
)

// env is a real core with the enrollment module behind both listeners on
// loopback, with the three-root PKI of a tlstest.Lab.
type env struct {
	t          *testing.T
	lab        *tlstest.Lab
	bundle     *transport.ServerBundle
	f          *coretest.Fixture
	app        *core.App
	mod        *enroll.Module
	mainAddr   string
	enrollAddr string
	op         tlstest.Credential // operator under the operator root
	offset     atomic.Int64       // clock offset for the module, nanoseconds
	redeemRuns atomic.Int32
	header     http.Header // extra request headers for try/call
}

type envOptions struct {
	lab    tlstest.Options
	config func(*core.EnrollmentConfig)
}

func newEnv(t *testing.T, o envOptions) *env {
	t.Helper()
	x := &env{t: t, lab: tlstest.NewLab(t, o.lab)}
	var mods []*enroll.Module
	x.f = coretest.New(t, func() []core.Module { m := enroll.New(); mods = append(mods, m); return []core.Module{m} })
	x.app = x.f.App
	for _, m := range mods {
		if m.App() == x.app {
			x.mod = m
		}
	}
	x.mod.Now = func() time.Time { return time.Now().Add(time.Duration(x.offset.Load())) }
	mainLn, e := net.Listen("tcp", "127.0.0.1:0")
	check(t, e)
	enrollLn, e := net.Listen("tcp", "127.0.0.1:0")
	check(t, e)
	x.mainAddr, x.enrollAddr = mainLn.Addr().String(), enrollLn.Addr().String()
	cfg := &core.EnrollmentConfig{Listen: x.enrollAddr, EnrollAddress: x.enrollAddr, APIAddress: x.mainAddr}
	if o.config != nil {
		o.config(cfg)
	}
	x.app.C.Enrollment = cfg
	// Bind a real operator credential while the fixture's fake-TLS operator
	// still authenticates (before client trust is installed).
	x.op = x.lab.Operator(t, "urn:neptone:operator:ops")
	x.bind(x.op, "operator", "operator", 201)
	x.bundle = x.lab.Bundle(t)
	x.app.SetClientTrust(x.bundle.Trust)
	x.mod.SetBundle(x.bundle)
	quiet := log.New(io.Discard, "", 0)
	mainSrv := &http.Server{Handler: x.app.Handler(), ReadHeaderTimeout: 5 * time.Second, ErrorLog: quiet}
	go mainSrv.Serve(tls.NewListener(transport.LingerListener(mainLn), x.bundle.Main))
	rh := x.mod.RedeemHandler()
	enrollSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		x.redeemRuns.Add(1)
		rh.ServeHTTP(w, r)
	}), ReadHeaderTimeout: 5 * time.Second, ErrorLog: quiet}
	go enrollSrv.Serve(tls.NewListener(transport.LingerListener(enrollLn), x.bundle.Enroll))
	t.Cleanup(func() { mainSrv.Close(); enrollSrv.Close() })
	return x
}

func check(t testing.TB, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}

// bind registers a credential through the fake-TLS bootstrap operator.
func (x *env) bind(c tlstest.Credential, account, role string, want int) string {
	x.t.Helper()
	b, _ := json.Marshal(core.Enrollment{URI: c.URI, Fingerprint: c.Fingerprint, AccountID: account, Role: role})
	w := x.f.Req(x.app.Handler(), "POST", "/v1/admin/devices", string(b), nil)
	if w.Code != want {
		x.t.Fatalf("bind %s: %d %s", c.URI, w.Code, w.Body)
	}
	var out map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out["device_id"]
}

// call makes one request on the main listener over real mTLS.
func (x *env) call(cert *tls.Certificate, method, path string, body any) (int, map[string]any) {
	x.t.Helper()
	st, raw, e := x.try(cert, method, path, body)
	if e != nil {
		x.t.Fatalf("%s %s: %v", method, path, e)
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return st, out
}

func (x *env) try(cert *tls.Certificate, method, path string, body any) (int, []byte, error) {
	var cfg *tls.Config
	if cert == nil {
		cfg = transport.StrictClientConfig(nil, x.lab.ServerPool(), x.lab.Name)
	} else {
		cfg = transport.StrictClientConfig(cert, x.lab.ServerPool(), x.lab.Name)
	}
	tr := &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, "https://"+x.mainAddr+path, rd)
	for k, v := range x.header {
		req.Header[k] = v
	}
	res, e := (&http.Client{Transport: tr, Timeout: 10 * time.Second}).Do(req)
	if e != nil {
		return 0, nil, e
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, raw, nil
}

func (x *env) opCert() *tls.Certificate { return &x.op.TLS }

// account creates a listener account granted the demo library.
func (x *env) account(name string) string {
	x.t.Helper()
	st, out := x.call(x.opCert(), "POST", "/v1/admin/accounts", map[string]string{"display_name": name})
	if st != 201 {
		x.t.Fatalf("create account %d %v", st, out)
	}
	id := out["account"].(map[string]any)["id"].(string)
	if st, out = x.call(x.opCert(), "PUT", "/v1/admin/accounts/"+id+"/grants", map[string]any{"libraries": []string{"demo"}}); st != 200 {
		x.t.Fatalf("grant %d %v", st, out)
	}
	return id
}

type created struct {
	ID      string
	Code    string
	Payload string
	QR      enroll.QR
	Body    map[string]any
}

// enrollment creates an enrollment and parses its QR payload.
func (x *env) enrollment(account, label string) created {
	x.t.Helper()
	st, out := x.call(x.opCert(), "POST", "/v1/admin/enrollments", map[string]string{"account_id": account, "device_label": label})
	if st != 201 {
		x.t.Fatalf("create enrollment %d %v", st, out)
	}
	q, e := enroll.ParseQR(out["qr_payload"].(string))
	check(x.t, e)
	return created{ID: out["enrollment_id"].(string), Code: out["code"].(string), Payload: out["qr_payload"].(string), QR: q, Body: out}
}

func newKey(t testing.TB) *mldsa.PrivateKey {
	t.Helper()
	k, e := mldsa.GenerateKey(mldsa.MLDSA65())
	check(t, e)
	return k
}

func (x *env) redeem(q enroll.QR, k *mldsa.PrivateKey) (*enroll.RedeemResult, error) {
	return enroll.Redeem(context.Background(), q, k, enroll.ClientOptions{Timeout: 10 * time.Second})
}

// rawRedeem posts an arbitrary body to the enrollment listener with pinned trust.
func (x *env) rawRedeem(method, path, body string) (int, map[string]any) {
	x.t.Helper()
	cfg := transport.PinnedEnrollClientConfig(x.lab.Name, x.lab.ServerRootSHA256(), nil)
	tr := &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	req, _ := http.NewRequest(method, "https://"+x.enrollAddr+path, strings.NewReader(body))
	res, e := (&http.Client{Transport: tr, Timeout: 10 * time.Second}).Do(req)
	check(x.t, e)
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return res.StatusCode, out
}

func redeemBody(code string, k *mldsa.PrivateKey, challenge string) string {
	der, _ := enroll.BuildCSR(k, challenge)
	b, _ := json.Marshal(enroll.RedeemRequest{Code: code, CSRPEM: enroll.EncodeCSR(der)})
	return string(b)
}

func (x *env) count(query string, args ...any) int {
	x.t.Helper()
	var n int
	check(x.t, x.app.Read().QueryRow(query, args...).Scan(&n))
	return n
}

func (x *env) exec(query string, args ...any) {
	x.t.Helper()
	check(x.t, x.app.Write(context.Background(), func(tx *sqlTx) error { _, e := tx.Exec(query, args...); return e }))
}

func code(out map[string]any) string {
	s, _ := out["code"].(string)
	return s
}

type coreEnrollmentConfig = core.EnrollmentConfig
type mldsaKey = mldsa.PrivateKey

func badCSRBodies(t testing.TB, code string) map[string]string { return enroll.BadCSRBodies(t, code) }

// pair joins a PEM chain and key into a client credential.
func pair(t testing.TB, chain string, k *mldsa.PrivateKey) tls.Certificate {
	t.Helper()
	c, e := tls.X509KeyPair([]byte(chain), tlstest.KeyPEM(t, k))
	check(t, e)
	return c
}
