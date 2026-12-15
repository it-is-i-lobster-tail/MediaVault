// Package coretest builds a real initialized core with chosen modules for
// module tests: a temporary state tree, a bootstrap operator device and
// helpers that issue authenticated requests through the full handler.
package coretest

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

// Fixture is an open App with the "demo" library and an operator device.
type Fixture struct {
	App     *core.App
	Config  core.Config
	Cert    *x509.Certificate // operator leaf
	Modules func() []core.Module
}

// New initializes and opens a fresh database. mods returns new module
// instances; it is called for every Open.
func New(t testing.TB, mods func() []core.Module) *Fixture {
	t.Helper()
	d := t.TempDir()
	c := core.Config{ServerName: "localhost", StateDir: d + "/state", BackupDir: d + "/backup", ExchangeDir: d + "/exchange", TLSDir: d + "/tls", ScratchDir: d + "/scratch", Libraries: map[string]string{"demo": d + "/media"}, BootstrapFile: d + "/enroll"}
	for _, p := range []string{c.StateDir, c.BackupDir, c.ExchangeDir, c.TLSDir, c.ScratchDir, c.Libraries["demo"]} {
		if e := os.Mkdir(p, 0700); e != nil {
			t.Fatal(e)
		}
	}
	checked := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	checked(os.WriteFile(c.Libraries["demo"]+"/.neptone-library", []byte("demo"), 0600))
	cert, fp := Device(t, "operator")
	b, _ := json.Marshal(core.Enrollment{URI: cert.URIs[0].String(), AccountID: "operator", Role: "operator", Fingerprint: fp})
	checked(os.WriteFile(c.BootstrapFile, b, 0600))
	checked(core.Initialize(c, mods()...))
	if e := core.Initialize(c, mods()...); e == nil {
		t.Fatal("accepted second init")
	}
	c.BootstrapFile = ""
	f := &Fixture{Config: c, Cert: cert, Modules: mods}
	f.App = f.Open(t)
	if same, e := core.Open(c, mods()...); e == nil {
		same.Close()
		t.Fatal("accepted second writer")
	}
	return f
}

// Open opens Config with fresh modules and closes it at cleanup.
func (f *Fixture) Open(t testing.TB) *core.App {
	t.Helper()
	a, e := core.Open(f.Config, f.Modules()...)
	if e != nil {
		t.Fatal(e)
	}
	a.Log = Quiet()
	t.Cleanup(a.Close)
	return a
}

// Quiet discards logs.
func Quiet() *slog.Logger { return slog.New(slog.NewJSONHandler(io.Discard, nil)) }

// Device returns a fresh client leaf for urn:neptone:device:name and its
// SPKI SHA-256 fingerprint.
func Device(t testing.TB, name string) (*x509.Certificate, string) {
	t.Helper()
	p, e := transport.Fixture("urn:neptone:device:"+name, false)
	if e != nil {
		t.Fatal(e)
	}
	block, _ := pem.Decode(p.Cert)
	cert, e := x509.ParseCertificate(block.Bytes)
	if e != nil {
		t.Fatal(e)
	}
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return cert, hex.EncodeToString(sum[:])
}

// Request builds a request that arrives over a verified mTLS connection with leaf.
func Request(leaf *x509.Certificate, method, path, body string, headers map[string]string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if leaf != nil {
		r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	return r
}

// Req serves a request as the operator.
func (f *Fixture) Req(h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	return Serve(h, Request(f.Cert, method, path, body, headers))
}

// Serve records h's response to r.
func Serve(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// Enroll registers a listener device through the operator API.
func (f *Fixture) Enroll(t testing.TB, h http.Handler, name, account string) (*x509.Certificate, string) {
	t.Helper()
	leaf, fp := Device(t, name)
	b, _ := json.Marshal(core.Enrollment{URI: leaf.URIs[0].String(), Fingerprint: fp, AccountID: account, Role: "listener"})
	w := f.Req(h, "POST", "/v1/admin/devices", string(b), nil)
	if w.Code != 201 {
		t.Fatalf("enroll %d: %s", w.Code, w.Body)
	}
	var result map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &result)
	return leaf, result["device_id"]
}
