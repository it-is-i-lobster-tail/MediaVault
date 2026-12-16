//go:build neptone_e2e

// Package e2e runs the transport refusal suite (internal/transport/tlstest)
// against the two listeners of the running dev stack. It is built only with
// -tags neptone_e2e (scripts/dev-stack.sh compiles it into a static test
// binary and runs it in the smoke container on the compose network), so
// `go test ./...` never sees it.
//
//	NEPTONE_E2E_MAIN     host:port of the main listener (strict mTLS)
//	NEPTONE_E2E_ENROLL   host:port of the enrollment listener
//	NEPTONE_E2E_NAME     TLS server name
//	NEPTONE_E2E_DEVICE   player bundle dir of a listener device (cert.pem, key.pem, server-ca.pem)
//	NEPTONE_E2E_REDEEMED optional redeemed credential dir (leaf + issuing intermediate)
package e2e

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport/tlstest"
)

func env(t *testing.T, k string) string {
	v := os.Getenv(k)
	if v == "" {
		t.Skipf("%s not set; run through scripts/dev-stack.sh", k)
	}
	return v
}

func pair(t *testing.T, dir string) tls.Certificate {
	c, e := tls.LoadX509KeyPair(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"))
	if e != nil {
		t.Fatal(e)
	}
	return c
}

func TestDevStackRefusals(t *testing.T) {
	main, enroll, name, device := env(t, "NEPTONE_E2E_MAIN"), env(t, "NEPTONE_E2E_ENROLL"), env(t, "NEPTONE_E2E_NAME"), env(t, "NEPTONE_E2E_DEVICE")
	pem, e := os.ReadFile(filepath.Join(device, "server-ca.pem"))
	if e != nil {
		t.Fatal(e)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		t.Fatal("invalid server-ca.pem")
	}
	cert := pair(t, device)
	// A complete foreign PKI: right identity forms, wrong roots.
	rogue := tlstest.NewLab(t, tlstest.Options{})
	refused := map[string]tls.Certificate{
		"device_under_foreign_listener_root":   rogue.Listener(t, "urn:neptone:device:test-a").TLS,
		"operator_under_foreign_operator_root": rogue.Operator(t, "urn:neptone:operator:operator").TLS,
		"device_under_foreign_issuing":         tlstest.Client(t, rogue.Issuing, rogue.IssuingKey, "urn:neptone:device:test-a", rogue.Issuing).TLS,
	}
	if dir := os.Getenv("NEPTONE_E2E_REDEEMED"); dir != "" {
		r := pair(t, dir)
		if len(r.Certificate) != 2 {
			t.Fatalf("redeemed chain has %d certificates, want leaf + intermediate", len(r.Certificate))
		}
		refused["redeemed_leaf_without_intermediate"] = tls.Certificate{Certificate: r.Certificate[:1], PrivateKey: r.PrivateKey}
	}
	// The main listener limits new connections per second; pace the suite.
	pace := 60 * time.Millisecond
	tlstest.RunRefusalSuite(t, tlstest.Target{Name: "main_listener", Addr: main, ServerName: name, Roots: roots, ClientCert: &cert, ClientAuth: true, RefusedClientCerts: refused, Pace: pace})
	tlstest.RunRefusalSuite(t, tlstest.Target{Name: "enrollment_listener", Addr: enroll, ServerName: name, Roots: roots, Pace: 250 * time.Millisecond})
}
