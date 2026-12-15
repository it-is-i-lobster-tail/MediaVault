package main

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

func cp(t *testing.T, from, to string) {
	t.Helper()
	b, e := os.ReadFile(from)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(to, b, 0600); e != nil {
		t.Fatal(e)
	}
}

func cert(t *testing.T, path string) *x509.Certificate {
	t.Helper()
	b, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	p, _ := pem.Decode(b)
	c, e := x509.ParseCertificate(p.Bytes)
	if e != nil {
		t.Fatal(e)
	}
	return c
}

func ok(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}

// TestThreeRootLayout mints a complete TLS directory with the commands and
// loads it as the API does.
func TestThreeRootLayout(t *testing.T) {
	d := t.TempDir()
	at := func(s ...string) string { return filepath.Join(append([]string{d}, s...)...) }
	for _, r := range []string{"server", "listener", "operator"} {
		ok(t, createCA(at(r+"-ca"), r))
	}
	if c := cert(t, at("listener-ca", "ca.pem")); c.MaxPathLen != 1 {
		t.Fatalf("listener root pathlen %d", c.MaxPathLen)
	}
	if c := cert(t, at("operator-ca", "ca.pem")); c.MaxPathLen != 0 || !c.MaxPathLenZero {
		t.Fatal("operator root must forbid intermediates")
	}
	ok(t, request(at("server"), "server", "localhost"))
	ok(t, issue(at("server-ca"), at("server", "request.pem"), at("server", "cert.pem"), "server", "localhost", 24*3600e9))
	if e := createIntermediate(at("operator-ca"), at("bad"), 30); e == nil {
		t.Fatal("intermediate under the operator root")
	}
	if e := createIntermediate(at("listener-ca"), at("long"), 201); e == nil {
		t.Fatal("201-day intermediate accepted")
	}
	ok(t, createIntermediate(at("listener-ca"), at("issuing"), 180))
	tls := at("tls")
	ok(t, os.Mkdir(tls, 0700))
	cp(t, at("server", "cert.pem"), filepath.Join(tls, transport.CertFile))
	cp(t, at("server", "key.pem"), filepath.Join(tls, transport.KeyFile))
	cp(t, at("server-ca", "ca.pem"), filepath.Join(tls, transport.ServerCAFile))
	cp(t, at("listener-ca", "ca.pem"), filepath.Join(tls, transport.ListenerCAFile))
	cp(t, at("operator-ca", "ca.pem"), filepath.Join(tls, transport.OperatorCAFile))
	cp(t, at("issuing", transport.IssuingCAFile), filepath.Join(tls, transport.IssuingCAFile))
	cp(t, at("issuing", transport.IssuingKeyFile), filepath.Join(tls, transport.IssuingKeyFile))
	b, e := transport.LoadServerBundle(tls, "localhost")
	ok(t, e)
	if b.Issuer == nil || !b.Trust.Split() || b.Trust.Legacy() {
		t.Fatal("bundle")
	}
	// Console client credential under the operator root.
	ok(t, request(at("console"), "operator", "urn:neptone:console:web"))
	ok(t, issue(at("operator-ca"), at("console", "request.pem"), at("console", "cert.pem"), "operator", "urn:neptone:console:web", 24*3600e9))
	if _, e = transport.LoadConsoleClient(at("console", "cert.pem"), at("console", "key.pem"), at("operator-ca", "ca.pem"), at("server-ca", "ca.pem"), "localhost"); e != nil {
		t.Fatal(e)
	}
	// Roles and identity forms are bound together.
	if validName("listener", "urn:neptone:operator:x") || validName("operator", "urn:neptone:device:x") || !validName("client", "urn:neptone:console:x") || validName("listener", "urn:neptone:console:x") {
		t.Fatal("validName")
	}
	if e = issue(at("listener-ca"), at("console", "request.pem"), at("x.pem"), "operator", "urn:neptone:console:web", 3600e9); e == nil {
		t.Fatal("operator leaf signed with the listener root")
	}
	// Classical console browser certificate.
	ok(t, createConsoleCA(at("console-ca"), 825))
	if e = createConsoleCert(at("console-ca"), at("console-web"), "console.localhost", 398); e == nil {
		t.Fatal("398-day browser certificate accepted")
	}
	ok(t, createConsoleCert(at("console-ca"), at("console-web"), "console.localhost", 90))
	pool := x509.NewCertPool()
	pool.AddCert(cert(t, at("console-ca", "ca.pem")))
	if _, e = transport.LoadBrowserServer(at("console-web", "cert.pem"), at("console-web", "key.pem"), "console.localhost", pool); e != nil {
		t.Fatal(e)
	}
}
