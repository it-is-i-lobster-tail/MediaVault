package tlstest

import (
	"bufio"
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

// Target describes one listener for the refusal suite.
type Target struct {
	Name       string         // subtest name
	Addr       string         // host:port of a running listener
	ServerName string         // expected DNS name
	Roots      *x509.CertPool // roots that anchor the server chain
	// ClientCert is a valid client credential. Required when ClientAuth is set.
	ClientCert *tls.Certificate
	// ClientAuth: the listener requires a client certificate.
	ClientAuth bool
	// Browser: the listener presents a classical ECDSA P-384 chain (console
	// browser-facing config) instead of ML-DSA-65.
	Browser bool
	// RefusedClientCerts are extra client credentials that must be refused
	// (for example ML-DSA-44/87 leaves under a real root, or a credential of
	// the wrong root for this listener).
	RefusedClientCerts map[string]tls.Certificate
	// Positive optionally builds the approved client; default is the strict
	// profile with Roots, ServerName and ClientCert.
	Positive func() *tls.Config
	// Pace waits before each connection, for listeners that limit new
	// connections per second.
	Pace time.Duration
}

func (tg Target) positive() *tls.Config {
	if tg.Positive != nil {
		return tg.Positive()
	}
	if tg.Browser {
		return &tls.Config{MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}, RootCAs: tg.Roots, ServerName: tg.ServerName, NextProtos: []string{"http/1.1"}}
	}
	return transport.StrictClientConfig(tg.ClientCert, tg.Roots, tg.ServerName)
}

// Attempt dials addr with cfg, completes the handshake and sends one HTTP
// request. It succeeds only if an HTTP status line comes back, which in TLS
// 1.3 is the first point at which a server-side client-certificate refusal
// is observable.
func Attempt(addr string, cfg *tls.Config) (tls.ConnectionState, error) {
	d := &net.Dialer{Timeout: 3 * time.Second}
	conn, e := tls.DialWithDialer(d, "tcp", addr, cfg)
	if e != nil {
		return tls.ConnectionState{}, e
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, e = io.WriteString(conn, "GET /tlstest-probe HTTP/1.1\r\nHost: probe\r\nConnection: close\r\n\r\n"); e != nil {
		return tls.ConnectionState{}, e
	}
	line, e := bufio.NewReader(conn).ReadString('\n')
	if e != nil {
		return tls.ConnectionState{}, e
	}
	if !strings.HasPrefix(line, "HTTP/1.1 ") {
		return tls.ConnectionState{}, errors.New("no HTTP response")
	}
	return conn.ConnectionState(), nil
}

// RunRefusalSuite runs the strict handshake refusal suite against tg.
func RunRefusalSuite(t *testing.T, tg Target) {
	t.Helper()
	if tg.ClientAuth && tg.ClientCert == nil && tg.Positive == nil {
		t.Fatal("ClientAuth target needs a ClientCert")
	}
	t.Run(tg.Name, func(t *testing.T) {
		attempt := func(cfg *tls.Config) (tls.ConnectionState, error) {
			time.Sleep(tg.Pace)
			return Attempt(tg.Addr, cfg)
		}
		rawHello := func(sigs []tls.SignatureScheme, g tls.CurveID) (string, error) {
			time.Sleep(tg.Pace)
			return RawHello(tg.Addr, tg.ServerName, sigs, g)
		}
		t.Run("approved", func(t *testing.T) {
			cs, e := attempt(tg.positive())
			if e != nil {
				t.Fatalf("approved client refused: %v", e)
			}
			if cs.Version != tls.VersionTLS13 || cs.CurveID != tls.X25519MLKEM768 || cs.DidResume {
				t.Fatalf("negotiated %x group %v resume %v", cs.Version, cs.CurveID, cs.DidResume)
			}
			for _, c := range cs.PeerCertificates {
				if tg.Browser {
					if k, ok := c.PublicKey.(*ecdsa.PublicKey); !ok || k.Curve != elliptic.P384() {
						t.Fatalf("browser chain not P-384: %T", c.PublicKey)
					}
				} else if !transport.IsMLDSA65(c) {
					t.Fatalf("server chain not ML-DSA-65: %v", c.SignatureAlgorithm)
				}
			}
		})
		refuse := func(name string, mutate func(*tls.Config)) {
			t.Run(name, func(t *testing.T) {
				cfg := tg.positive()
				mutate(cfg)
				if _, e := attempt(cfg); e == nil {
					t.Fatal("handshake accepted")
				}
			})
		}
		refuse("tls12", func(c *tls.Config) {
			c.MinVersion, c.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
			c.VerifyConnection = nil
		})
		for name, g := range map[string]tls.CurveID{"classical_x25519": tls.X25519, "classical_p256": tls.CurveP256, "classical_p384": tls.CurveP384, "other_hybrid_p256mlkem": tls.SecP256r1MLKEM768} {
			refuse(name, func(c *tls.Config) { c.CurvePreferences = []tls.CurveID{g}; c.VerifyConnection = nil })
		}
		refuse("classical_chain_expected", func(c *tls.Config) {
			// A client that only trusts classical roots must not find a chain.
			c.RootCAs = classicalRoots(t)
			c.InsecureSkipVerify = false
			c.VerifyConnection = nil
		})
		if tg.ClientAuth {
			refuse("no_client_certificate", func(c *tls.Config) { c.Certificates = nil; c.GetClientCertificate = nil })
			refuse("ecdsa_client_certificate", func(c *tls.Config) { c.Certificates = []tls.Certificate{classicalClient(t, false)} })
			refuse("rsa_client_certificate", func(c *tls.Config) { c.Certificates = []tls.Certificate{classicalClient(t, true)} })
			for name, cert := range tg.RefusedClientCerts {
				refuse("client_"+name, func(c *tls.Config) { c.Certificates = []tls.Certificate{cert}; c.GetClientCertificate = nil })
			}
		}
		// Raw ClientHello: offer only the right group but signature schemes
		// that cannot verify the server's chain. The server must answer with
		// an alert, not a ServerHello.
		var wrongSigs, rightSigs []tls.SignatureScheme
		if tg.Browser {
			wrongSigs = []tls.SignatureScheme{tls.MLDSA65, tls.Ed25519, tls.ECDSAWithP256AndSHA256, tls.PSSWithSHA256, tls.PKCS1WithSHA256}
			rightSigs = []tls.SignatureScheme{tls.ECDSAWithP384AndSHA384}
		} else {
			wrongSigs = []tls.SignatureScheme{tls.ECDSAWithP256AndSHA256, tls.ECDSAWithP384AndSHA384, tls.Ed25519, tls.PSSWithSHA256, tls.PSSWithSHA384, tls.PKCS1WithSHA256, tls.MLDSA44, tls.MLDSA87}
			rightSigs = []tls.SignatureScheme{tls.MLDSA65}
		}
		t.Run("raw_hello_control", func(t *testing.T) {
			if got, e := rawHello(rightSigs, tls.X25519MLKEM768); e != nil || got != HelloServerHello {
				t.Fatalf("control ClientHello: %v %v", got, e)
			}
		})
		t.Run("raw_hello_wrong_signature_schemes", func(t *testing.T) {
			if got, e := rawHello(wrongSigs, tls.X25519MLKEM768); e == nil && got == HelloServerHello {
				t.Fatal("server continued with signature schemes it cannot satisfy")
			}
		})
		t.Run("raw_hello_x25519_only", func(t *testing.T) {
			if got, e := rawHello(rightSigs, tls.X25519); e == nil && got == HelloServerHello {
				t.Fatal("server accepted a classical-only key share")
			}
		})
		t.Run("no_resumption", func(t *testing.T) {
			cache := tls.NewLRUClientSessionCache(4)
			for i := 0; i < 2; i++ {
				cfg := tg.positive()
				cfg.ClientSessionCache = cache
				v := cfg.VerifyConnection
				cfg.VerifyConnection = func(cs tls.ConnectionState) error {
					if cs.DidResume {
						return errors.New("resumed")
					}
					if v != nil {
						return v(cs)
					}
					return nil
				}
				cs, e := attempt(cfg)
				if e != nil || cs.DidResume {
					t.Fatalf("attempt %d: resume=%v err=%v", i, cs.DidResume, e)
				}
			}
		})
	})
}

// Raw hello outcomes.
const (
	HelloAlert       = "alert"
	HelloServerHello = "server_hello"
	HelloOther       = "other"
)

// RawHello sends a hand-built TLS 1.3 ClientHello with one key share for
// group (X25519MLKEM768 or X25519) and the given signature schemes, and
// reports whether the server answered with a ServerHello or an alert.
func RawHello(addr, serverName string, sigs []tls.SignatureScheme, group tls.CurveID) (string, error) {
	var share []byte
	switch group {
	case tls.X25519MLKEM768:
		dk, e := mlkem.GenerateKey768()
		if e != nil {
			return "", e
		}
		xk, e := ecdh.X25519().GenerateKey(rand.Reader)
		if e != nil {
			return "", e
		}
		share = append(dk.EncapsulationKey().Bytes(), xk.PublicKey().Bytes()...)
	case tls.X25519:
		xk, e := ecdh.X25519().GenerateKey(rand.Reader)
		if e != nil {
			return "", e
		}
		share = xk.PublicKey().Bytes()
	default:
		return "", errors.New("unsupported raw group")
	}
	u16 := func(v int) []byte { return []byte{byte(v >> 8), byte(v)} }
	ext := func(typ int, body []byte) []byte { return append(append(u16(typ), u16(len(body))...), body...) }
	var exts []byte
	sn := append([]byte{0}, append(u16(len(serverName)), serverName...)...)
	exts = append(exts, ext(0, append(u16(len(sn)), sn...))...)
	exts = append(exts, ext(43, []byte{2, 3, 4})...)
	exts = append(exts, ext(10, append(u16(2), u16(int(group))...))...)
	var sl []byte
	for _, s := range sigs {
		sl = append(sl, u16(int(s))...)
	}
	exts = append(exts, ext(13, append(u16(len(sl)), sl...))...)
	ks := append(u16(int(group)), append(u16(len(share)), share...)...)
	exts = append(exts, ext(51, append(u16(len(ks)), ks...))...)
	exts = append(exts, ext(45, []byte{1, 1})...) // psk_dhe_ke
	alpn := append([]byte{8}, "http/1.1"...)
	exts = append(exts, ext(16, append(u16(len(alpn)), alpn...))...)
	body := []byte{3, 3}
	rnd := make([]byte, 32+32)
	_, _ = rand.Read(rnd)
	body = append(body, rnd[:32]...)
	body = append(body, 32)
	body = append(body, rnd[32:]...)
	body = append(body, 0, 6, 0x13, 0x01, 0x13, 0x02, 0x13, 0x03, 1, 0)
	body = append(body, u16(len(exts))...)
	body = append(body, exts...)
	hs := append([]byte{1, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}, body...)
	rec := append([]byte{22, 3, 1}, u16(len(hs))...)
	rec = append(rec, hs...)
	conn, e := net.DialTimeout("tcp", addr, 3*time.Second)
	if e != nil {
		return "", e
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, e = conn.Write(rec); e != nil {
		return "", e
	}
	hdr := make([]byte, 6)
	if _, e = io.ReadFull(conn, hdr); e != nil {
		return "", e // closed without a reply counts as refusal
	}
	switch {
	case hdr[0] == 21:
		return HelloAlert, nil
	case hdr[0] == 22 && binary.BigEndian.Uint16(hdr[3:5]) > 0 && hdr[5] == 2:
		return HelloServerHello, nil
	}
	return HelloOther, nil
}

func classicalRoots(t testing.TB) *x509.CertPool {
	p := x509.NewCertPool()
	_, root := classicalChain(t, false)
	p.AddCert(root)
	_, root = classicalChain(t, true)
	p.AddCert(root)
	return p
}

// classicalClient is an ECDSA P-256 or RSA client credential with a device URI.
func classicalClient(t testing.TB, useRSA bool) tls.Certificate {
	c, _ := classicalChain(t, useRSA)
	return c
}

func classicalChain(t testing.TB, useRSA bool) (tls.Certificate, *x509.Certificate) {
	t.Helper()
	var signer crypto.Signer
	var e error
	if useRSA {
		signer, e = rsa.GenerateKey(rand.Reader, 2048)
	} else {
		signer, e = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	}
	check(t, e)
	now := time.Now()
	root := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "classical refusal root"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour)}
	der, e := x509.CreateCertificate(rand.Reader, root, root, signer.Public(), signer)
	check(t, e)
	rc, e := x509.ParseCertificate(der)
	check(t, e)
	u, _ := url.Parse("urn:neptone:device:classical")
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), URIs: []*url.URL{u}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}, DNSNames: []string{"localhost"}, KeyUsage: x509.KeyUsageDigitalSignature, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour)}
	der, e = x509.CreateCertificate(rand.Reader, leaf, rc, signer.Public(), signer)
	check(t, e)
	return tls.Certificate{Certificate: [][]byte{der, rc.Raw}, PrivateKey: signer}, rc
}
