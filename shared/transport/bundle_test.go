package transport_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport/tlstest"
)

func must(t testing.TB, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}

// serve runs an HTTPS server with cfg on loopback; the handler echoes the
// client URI and counts calls.
func serve(t *testing.T, cfg *tls.Config) (string, *atomic.Int32) {
	t.Helper()
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	must(t, e)
	var n atomic.Int32
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(204)
	}), ReadHeaderTimeout: 3 * time.Second, ErrorLog: quietLog()}
	go srv.Serve(tls.NewListener(ln, cfg))
	t.Cleanup(func() { srv.Close() })
	return ln.Addr().String(), &n
}

func TestServerBundleThreeRoots(t *testing.T) {
	lab := tlstest.NewLab(t, tlstest.Options{})
	b := lab.Bundle(t)
	if !b.Trust.Split() || b.Trust.Legacy() || b.Issuer == nil || len(b.Warnings) != 0 {
		t.Fatalf("split=%v legacy=%v issuer=%v warnings=%v", b.Trust.Split(), b.Trust.Legacy(), b.Issuer != nil, b.Warnings)
	}
	if b.ServerRootSHA256() != lab.ServerRootSHA256() || !strings.Contains(string(b.ServerRootPEM()), "BEGIN CERTIFICATE") {
		t.Fatal("server root mismatch")
	}
	if got := len(b.Enroll.Certificates[0].Certificate); got != 2 {
		t.Fatalf("enrollment chain length %d, want leaf+root", got)
	}
	if b.Enroll.ClientAuth != tls.NoClientCert || b.Main.ClientAuth != tls.RequireAndVerifyClientCert {
		t.Fatal("client auth modes")
	}
	// The digest changes when any file changes.
	lab.Write(t, transport.IssuingCAFile, tlstest.PEM(lab.Issuing))
	if lab.Bundle(t).Tag != b.Tag {
		t.Fatal("tag changed for identical content")
	}
	c, k, e := transport.NewIssuingIntermediate(lab.ListenerRoot, lab.ListenerRootKey, time.Hour*20)
	must(t, e)
	lab.Write(t, transport.IssuingCAFile, tlstest.PEM(c))
	lab.Write(t, transport.IssuingKeyFile, tlstest.KeyPEM(t, k))
	if lab.Bundle(t).Tag == b.Tag {
		t.Fatal("tag unchanged after intermediate rotation")
	}
}

func TestServerBundleLegacyAndMigration(t *testing.T) {
	legacy := tlstest.NewLab(t, tlstest.Options{Legacy: true})
	b := legacy.Bundle(t)
	if b.Trust.Split() || !b.Trust.Legacy() || b.Issuer != nil || len(b.Warnings) != 1 || !strings.Contains(b.Warnings[0], "online enrollment is disabled") {
		t.Fatalf("legacy bundle split=%v legacy=%v issuer=%v %v", b.Trust.Split(), b.Trust.Legacy(), b.Issuer != nil, b.Warnings)
	}
	// Legacy plus an issuer is refused: an intermediate under the shared root
	// would mint credentials the operator pool trusts.
	legacy.Write(t, transport.IssuingCAFile, tlstest.PEM(legacy.Issuing))
	legacy.Write(t, transport.IssuingKeyFile, tlstest.KeyPEM(t, legacy.IssuingKey))
	if _, e := transport.LoadServerBundle(legacy.Dir, legacy.Name); e == nil {
		t.Fatal("issuer accepted under a legacy shared root")
	}
	// Transitional: split roots plus the old root.
	lab := tlstest.NewLab(t, tlstest.Options{})
	old, _, e := transport.NewRoot(transport.RootCN("client"), 0, time.Hour)
	must(t, e)
	lab.Write(t, transport.LegacyCAFile, tlstest.PEM(old))
	b = lab.Bundle(t)
	if !b.Trust.Split() || !b.Trust.Legacy() || b.Issuer == nil || len(b.Warnings) != 1 {
		t.Fatalf("transitional bundle %v", b.Warnings)
	}
}

func TestServerBundleRejections(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*tlstest.Lab)
	}{
		{"listener equals operator root", func(l *tlstest.Lab) { l.Write(t, transport.OperatorCAFile, tlstest.PEM(l.ListenerRoot)) }},
		{"server equals listener root", func(l *tlstest.Lab) {
			l.Write(t, transport.ListenerCAFile, tlstest.PEM(l.ServerRoot))
		}},
		{"server equals operator root", func(l *tlstest.Lab) { l.Write(t, transport.OperatorCAFile, tlstest.PEM(l.ServerRoot)) }},
		{"legacy equals listener root", func(l *tlstest.Lab) { l.Write(t, transport.LegacyCAFile, tlstest.PEM(l.ListenerRoot)) }},
		{"operator root without listener root", func(l *tlstest.Lab) { must(t, os.Remove(filepath.Join(l.Dir, transport.ListenerCAFile))) }},
		{"no client roots", func(l *tlstest.Lab) {
			must(t, os.Remove(filepath.Join(l.Dir, transport.ListenerCAFile)))
			must(t, os.Remove(filepath.Join(l.Dir, transport.OperatorCAFile)))
		}},
		{"issuing key without cert", func(l *tlstest.Lab) { must(t, os.Remove(filepath.Join(l.Dir, transport.IssuingCAFile))) }},
		{"issuing key mismatched", func(l *tlstest.Lab) {
			k, _ := mldsa.GenerateKey(mldsa.MLDSA65())
			l.Write(t, transport.IssuingKeyFile, tlstest.KeyPEM(t, k))
		}},
		{"issuer under operator root", func(l *tlstest.Lab) {
			op, opk, e := transport.NewRoot(transport.RootCN("operator"), 1, 48*time.Hour)
			must(t, e)
			l.Write(t, transport.OperatorCAFile, tlstest.PEM(op))
			c, k, e := transport.NewIssuingIntermediate(op, opk, time.Hour*20)
			must(t, e)
			l.Write(t, transport.IssuingCAFile, tlstest.PEM(c))
			l.Write(t, transport.IssuingKeyFile, tlstest.KeyPEM(t, k))
		}},
		{"issuer is a root", func(l *tlstest.Lab) {
			l.Write(t, transport.IssuingCAFile, tlstest.PEM(l.ListenerRoot))
			l.Write(t, transport.IssuingKeyFile, tlstest.KeyPEM(t, l.ListenerRootKey))
		}},
		{"issuer without clientAuth EKU", func(l *tlstest.Lab) {
			c, k := intermediate(t, l, func(x *x509.Certificate) { x.ExtKeyUsage = nil })
			l.Write(t, transport.IssuingCAFile, tlstest.PEM(c))
			l.Write(t, transport.IssuingKeyFile, tlstest.KeyPEM(t, k))
		}},
		{"issuer with serverAuth EKU", func(l *tlstest.Lab) {
			c, k := intermediate(t, l, func(x *x509.Certificate) {
				x.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}
			})
			l.Write(t, transport.IssuingCAFile, tlstest.PEM(c))
			l.Write(t, transport.IssuingKeyFile, tlstest.KeyPEM(t, k))
		}},
		{"issuer with path length 1", func(l *tlstest.Lab) {
			c, k := intermediate(t, l, func(x *x509.Certificate) { x.MaxPathLen, x.MaxPathLenZero = 1, false })
			l.Write(t, transport.IssuingCAFile, tlstest.PEM(c))
			l.Write(t, transport.IssuingKeyFile, tlstest.KeyPEM(t, k))
		}},
		{"issuer expiring within the hour", func(l *tlstest.Lab) {
			c, k := intermediate(t, l, func(x *x509.Certificate) { x.NotAfter = time.Now().Add(30 * time.Minute) })
			l.Write(t, transport.IssuingCAFile, tlstest.PEM(c))
			l.Write(t, transport.IssuingKeyFile, tlstest.KeyPEM(t, k))
		}},
		{"server leaf from listener root", func(l *tlstest.Lab) {
			k, _ := mldsa.GenerateKey(mldsa.MLDSA65())
			leaf, e := transport.SignLeaf(l.ListenerRoot, l.ListenerRootKey, k.Public(), true, "localhost", time.Hour)
			must(t, e)
			l.Write(t, transport.CertFile, tlstest.PEM(leaf))
			l.Write(t, transport.KeyFile, tlstest.KeyPEM(t, k))
		}},
		{"garbage operator pem", func(l *tlstest.Lab) { l.Write(t, transport.OperatorCAFile, []byte("nope")) }},
		{"classical operator root", func(l *tlstest.Lab) {
			r, _, e := transport.NewP384Root("classical", time.Hour)
			must(t, e)
			l.Write(t, transport.OperatorCAFile, tlstest.PEM(r))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := tlstest.NewLab(t, tlstest.Options{})
			tc.mutate(l)
			if _, e := transport.LoadServerBundle(l.Dir, l.Name); e == nil {
				t.Fatal("bundle accepted")
			}
		})
	}
}

// intermediate signs a variant issuing CA under the lab's listener root.
func intermediate(t *testing.T, l *tlstest.Lab, mutate func(*x509.Certificate)) (*x509.Certificate, *mldsa.PrivateKey) {
	t.Helper()
	k, e := mldsa.GenerateKey(mldsa.MLDSA65())
	must(t, e)
	now := time.Now()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(77), Subject: pkix.Name{CommonName: "variant"}, IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true,
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(20 * time.Hour), KeyUsage: x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	mutate(tmpl)
	der, e := x509.CreateCertificate(rand.Reader, tmpl, l.ListenerRoot, k.Public(), l.ListenerRootKey)
	must(t, e)
	c, e := x509.ParseCertificate(der)
	must(t, e)
	return c, k
}

func TestClassifyAndRootSeparation(t *testing.T) {
	lab := tlstest.NewLab(t, tlstest.Options{})
	b := lab.Bundle(t)
	addr, ran := serve(t, b.Main)
	device := lab.Listener(t, "urn:neptone:device:phone")
	op := lab.Operator(t, "urn:neptone:operator:ops")
	console := lab.Operator(t, "urn:neptone:console:web")
	issued, _, e := b.Issuer.IssueDevice(device.Key.PublicKey(), "urn:neptone:device:phone", time.Hour, time.Now())
	must(t, e)
	issuedCert, e := tls.X509KeyPair(issued, tlstest.KeyPEM(t, device.Key))
	must(t, e)
	for _, tc := range []struct {
		name string
		cert tls.Certificate
		ok   bool
	}{
		{"device under listener root", device.TLS, true},
		{"issued device under intermediate", issuedCert, true},
		{"operator under operator root", op.TLS, true},
		{"console under operator root", console.TLS, true},
		{"operator URI under listener root", lab.Listener(t, "urn:neptone:operator:ops").TLS, false},
		{"console URI under listener root", lab.Listener(t, "urn:neptone:console:web").TLS, false},
		{"device URI under operator root", lab.Operator(t, "urn:neptone:device:phone").TLS, false},
		{"collector URI under listener root", lab.Listener(t, "urn:neptone:collector:x").TLS, false},
		{"device under server root", tlstest.Client(t, lab.ServerRoot, lab.ServerRootKey, "urn:neptone:device:phone").TLS, false},
		{"issued chain without intermediate", tls.Certificate{Certificate: issuedCert.Certificate[:1], PrivateKey: device.Key}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := ran.Load()
			_, e := tlstest.Attempt(addr, transport.StrictClientConfig(&tc.cert, lab.ServerPool(), lab.Name))
			if (e == nil) != tc.ok {
				t.Fatalf("accepted=%v want %v: %v", e == nil, tc.ok, e)
			}
			if !tc.ok && ran.Load() != before {
				t.Fatal("handler ran for a refused client")
			}
		})
	}
	ch := func(c Credential, root *x509.Certificate) [][]*x509.Certificate {
		return [][]*x509.Certificate{{c.Leaf, root}}
	}
	if got := b.Trust.Classify(ch(Credential(device), lab.ListenerRoot)); got != transport.ClassListener {
		t.Fatal(got)
	}
	if got := b.Trust.Classify(ch(Credential(op), lab.OperatorRoot)); got != transport.ClassOperator {
		t.Fatal(got)
	}
	if got := b.Trust.Classify([][]*x509.Certificate{{device.Leaf, lab.ListenerRoot}, {op.Leaf, lab.OperatorRoot}}); got != transport.ClassNone {
		t.Fatalf("mixed anchors classified %v", got)
	}
	if got := b.Trust.Classify([][]*x509.Certificate{{device.Leaf}}); got != transport.ClassNone {
		t.Fatalf("rootless chain classified %v", got)
	}
	if got := b.Trust.Classify(ch(Credential(device), lab.ServerRoot)); got != transport.ClassNone {
		t.Fatalf("server root classified %v", got)
	}
	for c, want := range map[transport.Class][2]bool{transport.ClassListener: {true, false}, transport.ClassOperator: {false, true}, transport.ClassLegacy: {true, true}, transport.ClassNone: {false, false}} {
		if c.AcceptsRole("listener") != want[0] || c.AcceptsRole("operator") != want[1] {
			t.Fatalf("%v roles", c)
		}
	}
}

type Credential = tlstest.Credential

func TestIssuerLeafProperties(t *testing.T) {
	lab := tlstest.NewLab(t, tlstest.Options{})
	b := lab.Bundle(t)
	k, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	now := time.Now()
	chainPEM, leaf, e := b.Issuer.IssueDevice(k.PublicKey(), "urn:neptone:device:a", 90*24*time.Hour, now)
	must(t, e)
	if leaf.IsCA || len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth || len(leaf.URIs) != 1 || leaf.URIs[0].String() != "urn:neptone:device:a" ||
		len(leaf.DNSNames)+len(leaf.EmailAddresses)+len(leaf.IPAddresses) != 0 || leaf.KeyUsage != x509.KeyUsageDigitalSignature || !leaf.NotAfter.Equal(b.Issuer.NotAfter()) {
		t.Fatalf("leaf properties %+v", leaf)
	}
	if strings.Count(string(chainPEM), "BEGIN CERTIFICATE") != 2 {
		t.Fatal("chain must be leaf + intermediate")
	}
	inter := x509.NewCertPool()
	inter.AddCert(b.Issuer.Certificate())
	pool := func(c *x509.Certificate) *x509.CertPool { p := x509.NewCertPool(); p.AddCert(c); return p }
	verify := func(roots *x509.CertPool, eku x509.ExtKeyUsage) error {
		_, e := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{eku}})
		return e
	}
	if verify(pool(lab.ListenerRoot), x509.ExtKeyUsageClientAuth) != nil {
		t.Fatal("issued leaf does not verify under the listener root")
	}
	if verify(pool(lab.OperatorRoot), x509.ExtKeyUsageClientAuth) == nil || verify(pool(lab.ServerRoot), x509.ExtKeyUsageClientAuth) == nil || verify(pool(lab.ListenerRoot), x509.ExtKeyUsageServerAuth) == nil {
		t.Fatal("issued leaf verifies outside the listener client pool")
	}
	short, _, e := b.Issuer.IssueDevice(k.PublicKey(), "urn:neptone:device:a", 2*time.Hour, now)
	must(t, e)
	p, _ := pem.Decode(short)
	sl, _ := x509.ParseCertificate(p.Bytes)
	if sl.NotAfter.Sub(now) > 2*time.Hour+time.Second {
		t.Fatal("validity not honoured")
	}
	for name, f := range map[string]func() error{
		"operator URI": func() error {
			_, _, e := b.Issuer.IssueDevice(k.PublicKey(), "urn:neptone:operator:x", time.Hour, now)
			return e
		},
		"console URI": func() error {
			_, _, e := b.Issuer.IssueDevice(k.PublicKey(), "urn:neptone:console:x", time.Hour, now)
			return e
		},
		"ML-DSA-44 key": func() error {
			k44, _ := mldsa.GenerateKey(mldsa.MLDSA44())
			_, _, e := b.Issuer.IssueDevice(k44.PublicKey(), "urn:neptone:device:a", time.Hour, now)
			return e
		},
		"after intermediate expiry": func() error {
			_, _, e := b.Issuer.IssueDevice(k.PublicKey(), "urn:neptone:device:a", time.Hour, b.Issuer.NotAfter().Add(-time.Minute))
			return e
		},
		"nil issuer": func() error {
			var i *transport.Issuer
			_, _, e := i.IssueDevice(k.PublicKey(), "urn:neptone:device:a", time.Hour, now)
			return e
		},
	} {
		if f() == nil {
			t.Fatalf("%s issued", name)
		}
	}
	// Even a stolen issuing key cannot produce a server leaf a verifier accepts:
	// the intermediate's EKU and path length constrain it.
	sk, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	srv, e := transport.SignLeaf(lab.Issuing, lab.IssuingKey, sk.Public(), true, "localhost", time.Hour)
	must(t, e)
	if _, e = srv.Verify(x509.VerifyOptions{Roots: pool(lab.ListenerRoot), Intermediates: inter, DNSName: "localhost"}); e == nil {
		t.Fatal("server leaf under the issuing CA verified")
	}
	sub, _, e := transport.NewRoot("x", 0, time.Hour)
	must(t, e)
	_ = sub
}

func TestMainListenerRefusalSuite(t *testing.T) {
	lab := tlstest.NewLab(t, tlstest.Options{})
	b := lab.Bundle(t)
	addr, _ := serve(t, b.Main)
	device := lab.Listener(t, "urn:neptone:device:phone")
	k44, _ := mldsa.GenerateKey(mldsa.MLDSA44())
	k87, _ := mldsa.GenerateKey(mldsa.MLDSA87())
	leaf44, e := transport.SignLeaf(lab.ListenerRoot, lab.ListenerRootKey, k44.Public(), false, "urn:neptone:device:x", time.Hour)
	must(t, e)
	leaf87, e := transport.SignLeaf(lab.ListenerRoot, lab.ListenerRootKey, k87.Public(), false, "urn:neptone:device:x", time.Hour)
	must(t, e)
	ecKey, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	ecLeaf, e := transport.SignLeaf(lab.ListenerRoot, lab.ListenerRootKey, &ecKey.PublicKey, false, "urn:neptone:device:x", time.Hour)
	must(t, e)
	tlstest.RunRefusalSuite(t, tlstest.Target{
		Name: "main", Addr: addr, ServerName: lab.Name, Roots: lab.ServerPool(), ClientCert: &device.TLS, ClientAuth: true,
		RefusedClientCerts: map[string]tls.Certificate{
			"mldsa44_under_listener_root":      {Certificate: [][]byte{leaf44.Raw}, PrivateKey: k44},
			"mldsa87_under_listener_root":      {Certificate: [][]byte{leaf87.Raw}, PrivateKey: k87},
			"ecdsa_key_under_listener_root":    {Certificate: [][]byte{ecLeaf.Raw}, PrivateKey: ecKey},
			"device_uri_under_operator_root":   lab.Operator(t, "urn:neptone:device:phone").TLS,
			"operator_uri_under_listener_root": lab.Listener(t, "urn:neptone:operator:x").TLS,
		},
	})
}

func TestEnrollListenerRefusalSuiteAndPinning(t *testing.T) {
	lab := tlstest.NewLab(t, tlstest.Options{})
	b := lab.Bundle(t)
	addr, ran := serve(t, b.Enroll)
	tlstest.RunRefusalSuite(t, tlstest.Target{Name: "enroll", Addr: addr, ServerName: lab.Name, Roots: lab.ServerPool()})
	var pinned *x509.Certificate
	cs, e := tlstest.Attempt(addr, transport.PinnedEnrollClientConfig(lab.Name, lab.ServerRootSHA256(), func(c *x509.Certificate) { pinned = c }))
	if e != nil || pinned == nil || !pinned.Equal(lab.ServerRoot) || len(cs.PeerCertificates) != 2 {
		t.Fatalf("pinned enrollment handshake: %v", e)
	}
	before := ran.Load()
	wrong := lab.ServerRootSHA256()
	wrong[0] ^= 1
	if _, e = tlstest.Attempt(addr, transport.PinnedEnrollClientConfig(lab.Name, wrong, nil)); e == nil {
		t.Fatal("wrong pin accepted")
	}
	if _, e = tlstest.Attempt(addr, transport.PinnedEnrollClientConfig("other.example", lab.ServerRootSHA256(), nil)); e == nil {
		t.Fatal("wrong name accepted")
	}
	if ran.Load() != before {
		t.Fatal("handler ran before trust")
	}
	// An impostor presenting the right root certificate but its own leaf
	// cannot sign for that root.
	other := tlstest.NewLab(t, tlstest.Options{})
	ob := other.Bundle(t)
	impostor := ob.Enroll.Clone()
	ic := impostor.Certificates[0]
	ic.Certificate = [][]byte{ic.Certificate[0], lab.ServerRoot.Raw}
	impostor.Certificates = []tls.Certificate{ic}
	iaddr, _ := serve(t, impostor)
	if _, e = tlstest.Attempt(iaddr, transport.PinnedEnrollClientConfig(lab.Name, lab.ServerRootSHA256(), nil)); e == nil {
		t.Fatal("impostor leaf accepted under pinned root")
	}
	// The main listener does not send the root, so pinning alone fails there.
	maddr, _ := serve(t, b.Main)
	if _, e = tlstest.Attempt(maddr, transport.PinnedEnrollClientConfig(lab.Name, lab.ServerRootSHA256(), nil)); e == nil {
		t.Fatal("pinned client accepted a chain without the root")
	}
	if _, e = tlstest.Attempt(addr, &tls.Config{MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}, RootCAs: lab.ServerPool(), ServerName: lab.Name, Certificates: []tls.Certificate{lab.Listener(t, "urn:neptone:device:x").TLS}}); e != nil {
		t.Fatalf("enrollment listener must ignore client certificates: %v", e)
	}
}

func browserLab(t *testing.T) (*tls.Config, *x509.CertPool, string, string) {
	t.Helper()
	root, rk, e := transport.NewP384Root("Neptone console browser root", 24*time.Hour)
	must(t, e)
	leaf, lk, e := transport.NewP384Server(root, rk, "console.localhost", 12*time.Hour)
	must(t, e)
	d := t.TempDir()
	cp, kp := filepath.Join(d, "cert.pem"), filepath.Join(d, "key.pem")
	must(t, os.WriteFile(cp, tlstest.PEM(leaf), 0600))
	must(t, os.WriteFile(kp, tlstest.KeyPEM(t, lk), 0600))
	pool := x509.NewCertPool()
	pool.AddCert(root)
	cfg, e := transport.LoadBrowserServer(cp, kp, "console.localhost", pool)
	must(t, e)
	return cfg, pool, cp, kp
}

func TestBrowserConsoleRefusalSuite(t *testing.T) {
	cfg, pool, _, _ := browserLab(t)
	addr, _ := serve(t, cfg)
	tlstest.RunRefusalSuite(t, tlstest.Target{Name: "console_browser", Addr: addr, ServerName: "console.localhost", Roots: pool, Browser: true})
	if cfg.ClientAuth != tls.NoClientCert || !cfg.SessionTicketsDisabled || len(cfg.CurvePreferences) != 1 {
		t.Fatal("browser config shape")
	}
}

func TestBrowserConsoleRejectsWrongCertificates(t *testing.T) {
	_, pool, cp, kp := browserLab(t)
	if _, e := transport.LoadBrowserServer(cp, kp, "other.localhost", pool); e == nil {
		t.Fatal("wrong name accepted")
	}
	if _, e := transport.LoadBrowserServer(cp, kp, "console.localhost", x509.NewCertPool()); e == nil {
		t.Fatal("unanchored chain accepted")
	}
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(3), DNSNames: []string{"console.localhost"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	leaf, _ := x509.ParseCertificate(der)
	if _, e := transport.BrowserServerConfig(tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: leaf}, "console.localhost"); e == nil {
		t.Fatal("P-256 console certificate accepted")
	}
	mk, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	lab := tlstest.NewLab(t, tlstest.Options{})
	ml, _ := transport.SignLeaf(lab.ServerRoot, lab.ServerRootKey, mk.Public(), true, "console.localhost", time.Hour)
	if _, e := transport.BrowserServerConfig(tls.Certificate{Certificate: [][]byte{ml.Raw}, PrivateKey: mk, Leaf: ml}, "console.localhost"); e == nil {
		t.Fatal("ML-DSA certificate accepted for the browser leg")
	}
}

func TestConsoleClientConfig(t *testing.T) {
	lab := tlstest.NewLab(t, tlstest.Options{})
	b := lab.Bundle(t)
	addr, _ := serve(t, b.Main)
	d := t.TempDir()
	n := 0
	write := func(c tlstest.Credential) (string, string) {
		n++
		cp, kp := filepath.Join(d, fmt.Sprint(n, ".pem")), filepath.Join(d, fmt.Sprint(n, ".key"))
		must(t, os.WriteFile(cp, tlstest.PEM(c.Leaf), 0600))
		must(t, os.WriteFile(kp, tlstest.KeyPEM(t, c.Key), 0600))
		return cp, kp
	}
	opRoot, srvRoot, listenerRoot := filepath.Join(lab.Dir, transport.OperatorCAFile), filepath.Join(lab.Dir, transport.ServerCAFile), filepath.Join(lab.Dir, transport.ListenerCAFile)
	cp, kp := write(lab.Operator(t, "urn:neptone:console:web"))
	cfg, e := transport.LoadConsoleClient(cp, kp, opRoot, srvRoot, lab.Name)
	must(t, e)
	if _, e = tlstest.Attempt(addr, cfg); e != nil {
		t.Fatalf("console client refused: %v", e)
	}
	for name, c := range map[string]tlstest.Credential{
		"operator URI":  lab.Operator(t, "urn:neptone:operator:ops"),
		"device URI":    lab.Operator(t, "urn:neptone:device:x"),
		"listener root": lab.Listener(t, "urn:neptone:console:web"),
	} {
		cp, kp := write(c)
		if _, e := transport.LoadConsoleClient(cp, kp, opRoot, srvRoot, lab.Name); e == nil {
			t.Fatalf("%s accepted as console credential", name)
		}
	}
	if _, e := transport.LoadConsoleClient(cp, kp, listenerRoot, srvRoot, lab.Name); e == nil {
		t.Fatal("console chain accepted under listener root")
	}
	if _, e := transport.LoadConsoleClient(cp, kp, opRoot, opRoot, lab.Name); e == nil {
		t.Fatal("identical own and peer roots accepted")
	}
}

func TestIdentityPatterns(t *testing.T) {
	for uri, want := range map[string][4]bool{ // device, operator identity, client identity, console
		"urn:neptone:device:a":                          {true, false, true, false},
		"urn:neptone:operator:a":                        {false, true, true, false},
		"urn:neptone:console:a":                         {false, true, true, true},
		"urn:neptone:collector:a":                       {false, false, false, false},
		"urn:neptone:device:A":                          {false, false, false, false},
		"urn:neptone:device:-a":                         {false, false, false, false},
		"urn:neptone:operator:a/b":                      {false, false, false, false},
		"urn:neptone:device:" + strings.Repeat("a", 64): {false, false, false, false},
	} {
		got := [4]bool{transport.IsDevice(uri), transport.IsOperatorIdentity(uri), transport.IsClientIdentity(uri), transport.IsConsole(uri)}
		if got != want {
			t.Fatalf("%s: %v want %v", uri, got, want)
		}
	}
	_ = url.URL{}
	_ = sha256.Sum256
}

func quietLog() *log.Logger { return log.New(io.Discard, "", 0) }
