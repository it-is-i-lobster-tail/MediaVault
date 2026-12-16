package transport

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"time"
)

// The admin console has two legs. Console→API uses LoadConsoleClient (strict
// profile, operator-root urn:neptone:console: identity). Browser→console uses
// BrowserServerConfig: browsers cannot verify ML-DSA certificates yet, so the
// console presents a classical ECDSA P-384 chain, but key exchange is still
// X25519MLKEM768 only and only TLS 1.3 is offered. A browser that does not
// offer X25519MLKEM768 fails the handshake.

// LoadBrowserServer loads the console's browser-facing P-384 certificate
// chain and key, checks it for name and builds the server configuration.
// roots, when non-empty, must anchor the chain (a private console CA).
func LoadBrowserServer(certPath, keyPath, name string, roots *x509.CertPool) (*tls.Config, error) {
	a, e := bounded(certPath)
	if e != nil {
		return nil, e
	}
	b, e := bounded(keyPath)
	if e != nil {
		return nil, e
	}
	cert, e := tls.X509KeyPair(a, b)
	if e != nil {
		return nil, e
	}
	if roots != nil {
		inter := x509.NewCertPool()
		for _, raw := range cert.Certificate[1:] {
			c, e := x509.ParseCertificate(raw)
			if e != nil {
				return nil, e
			}
			inter.AddCert(c)
		}
		if _, e = cert.Leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter, DNSName: name, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); e != nil {
			return nil, e
		}
	}
	return BrowserServerConfig(cert, name)
}

func isP384(c *x509.Certificate) bool {
	k, ok := c.PublicKey.(*ecdsa.PublicKey)
	return ok && k.Curve == elliptic.P384()
}

// BrowserServerConfig is the browser-facing console listener: TLS 1.3 only,
// X25519MLKEM768 as the only group, an ECDSA P-384 leaf signed with
// ecdsa_secp384r1_sha384, no client certificate and no session tickets.
func BrowserServerConfig(cert tls.Certificate, name string) (*tls.Config, error) {
	leaf := cert.Leaf
	if leaf == nil || !isP384(leaf) || leaf.IsCA || len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageServerAuth || leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 || leaf.VerifyHostname(name) != nil || len(leaf.URIs) != 0 {
		return nil, errors.New("console certificate must be an ECDSA P-384 serverAuth leaf for the console name")
	}
	if k, ok := cert.PrivateKey.(*ecdsa.PrivateKey); !ok || k.Curve != elliptic.P384() {
		return nil, errors.New("console key must be ECDSA P-384")
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		return nil, errors.New("console certificate is not currently valid")
	}
	cert.SupportedSignatureAlgorithms = []tls.SignatureScheme{tls.ECDSAWithP384AndSHA384}
	return &tls.Config{
		MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
		Certificates:     []tls.Certificate{cert}, SessionTicketsDisabled: true,
		ClientAuth: tls.NoClientCert, NextProtos: []string{"h2", "http/1.1"},
		VerifyConnection: func(cs tls.ConnectionState) error {
			if cs.Version != tls.VersionTLS13 || cs.CurveID != tls.X25519MLKEM768 || cs.DidResume {
				return errors.New("TLS policy mismatch")
			}
			return nil
		},
	}, nil
}
