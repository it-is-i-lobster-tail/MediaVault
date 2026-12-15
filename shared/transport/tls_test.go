package transport

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestSelfTest(t *testing.T) {
	if e := SelfTest(); e != nil {
		t.Fatal(e)
	}
}
func TestTransportRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		want   bool
		mutate func(*tls.Config, *tls.Config)
	}{
		{"approved", true, func(s, c *tls.Config) {}},
		{"tls12", false, func(s, c *tls.Config) { c.MinVersion = tls.VersionTLS12; c.MaxVersion = tls.VersionTLS12 }},
		{"classical_group", false, func(s, c *tls.Config) { c.CurvePreferences = []tls.CurveID{tls.X25519}; c.VerifyConnection = nil }},
		{"no_client_certificate", false, func(s, c *tls.Config) { c.Certificates = nil }},
		{"wrong_ca", false, func(s, c *tls.Config) { c.RootCAs = x509.NewCertPool() }},
		{"wrong_hostname", false, func(s, c *tls.Config) { c.ServerName = "other" }},
		{"hybrid_classical_server", false, func(s, c *tls.Config) {
			v, root := classical(t)
			s.Certificates = []tls.Certificate{v}
			c.RootCAs.AddCert(root)
			// Retain client policy even when server's own startup validation is bypassed for this test.
		}},
		{"resumption_not_negotiated", true, func(s, c *tls.Config) { c.ClientSessionCache = tls.NewLRUClientSessionCache(2) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c, e := Disposable()
			if e != nil {
				t.Fatal(e)
			}
			tc.mutate(s, c)
			var ran atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ran.Add(1)
				if r.TLS.DidResume {
					t.Error("unexpected resumption")
				}
				w.WriteHeader(204)
			}))
			srv.TLS = s
			srv.StartTLS()
			defer srv.Close()
			tr := &http.Transport{TLSClientConfig: c, DisableKeepAlives: true}
			defer tr.CloseIdleConnections()
			cl := &http.Client{Transport: tr, Timeout: 3 * time.Second}
			attempts := 1
			if tc.name == "resumption_not_negotiated" {
				attempts = 2
			}
			for i := 0; i < attempts; i++ {
				res, e := cl.Get(srv.URL)
				if res != nil {
					_, _ = io.Copy(io.Discard, res.Body)
					res.Body.Close()
				}
				if tc.want != (e == nil) {
					t.Fatalf("handshake success=%v want %v err=%v", e == nil, tc.want, e)
				}
			}
			if (ran.Load() > 0) != tc.want {
				t.Fatalf("HTTP handler count=%d", ran.Load())
			}
		})
	}
}
func classical(t *testing.T) (tls.Certificate, *x509.Certificate) {
	t.Helper()
	k, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	now := time.Now()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "classical test root"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour)}
	der, e := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if e != nil {
		t.Fatal(e)
	}
	root, e := x509.ParseCertificate(der)
	if e != nil {
		t.Fatal(e)
	}
	tmpl = &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: []string{"localhost"}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour)}
	der, e = x509.CreateCertificate(rand.Reader, tmpl, root, &k.PublicKey, k)
	if e != nil {
		t.Fatal(e)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}, root
}
func TestPeerPolicyBoundary(t *testing.T) {
	s, _, e := Disposable()
	if e != nil {
		t.Fatal(e)
	}
	rootSrv := s.Certificates[0].Leaf
	if rootSrv == nil {
		t.Fatal(errors.New("fixture leaf missing"))
	}
	if verifyPath([]*x509.Certificate{rootSrv}, true, "localhost", time.Now()) == nil {
		t.Fatal("missing issuer accepted")
	}
}
