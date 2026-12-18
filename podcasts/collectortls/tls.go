// Package collectortls is the mutual TLS profile of the podcast
// collector's link to a publisher: the only outbound media connection the
// server side makes.
package collectortls

import (
	"bytes"
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"regexp"
	"time"
)

// collectorURI is the one client identity this link accepts: a collector's
// own namespace, so no other credential can stand in for it.
var collectorURI = regexp.MustCompile(`^urn:mediavault:podcasts:collector:[a-z0-9][a-z0-9-]{0,62}$`)

func ml65(c *x509.Certificate) bool {
	p, ok := c.PublicKey.(*mldsa.PublicKey)
	return ok && p.Parameters() == mldsa.MLDSA65() && c.SignatureAlgorithm == x509.MLDSA65
}

func verifyPath(chain []*x509.Certificate, server bool, name string, now time.Time) error {
	if len(chain) < 2 {
		return errors.New("expected private CA chain")
	}
	for i, c := range chain {
		if !ml65(c) || now.Before(c.NotBefore) || !now.Before(c.NotAfter) || (i > 0 && !c.IsCA) {
			return errors.New("invalid ML-DSA-65 path")
		}
	}
	leaf := chain[0]
	eku := x509.ExtKeyUsageClientAuth
	if server {
		eku = x509.ExtKeyUsageServerAuth
	}
	if leaf.IsCA || len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != eku || len(leaf.UnknownExtKeyUsage) != 0 || leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		return errors.New("invalid leaf usage")
	}
	if server {
		if len(leaf.DNSNames) == 0 || len(leaf.IPAddresses) != 0 || len(leaf.URIs) != 0 || leaf.VerifyHostname(name) != nil {
			return errors.New("invalid server SAN")
		}
	} else if len(leaf.URIs) != 1 || !collectorURI.MatchString(leaf.URIs[0].String()) || len(leaf.DNSNames) != 0 || len(leaf.IPAddresses) != 0 || len(leaf.EmailAddresses) != 0 {
		return errors.New("invalid client SAN")
	}
	return nil
}

func bounded(path string) ([]byte, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, 262145))
	if e != nil {
		return nil, e
	}
	if len(b) > 262144 {
		return nil, errors.New("TLS material too large")
	}
	return b, nil
}

// parseRoots parses one or more self-signed ML-DSA-65 CA certificates.
func parseRoots(b []byte) ([]*x509.Certificate, error) {
	var out []*x509.Certificate
	for len(bytes.TrimSpace(b)) > 0 {
		b = bytes.TrimSpace(b)
		if !bytes.HasPrefix(b, []byte("-----BEGIN CERTIFICATE-----")) {
			return nil, errors.New("invalid CA PEM")
		}
		p, rest := pem.Decode(b)
		if p == nil || p.Type != "CERTIFICATE" {
			return nil, errors.New("invalid CA PEM")
		}
		c, e := x509.ParseCertificate(p.Bytes)
		if e != nil || !ml65(c) || !c.IsCA || c.KeyUsage&x509.KeyUsageCertSign == 0 || !bytes.Equal(c.RawIssuer, c.RawSubject) || c.CheckSignatureFrom(c) != nil {
			return nil, errors.New("invalid configured CA")
		}
		out = append(out, c)
		b = rest
	}
	if len(out) == 0 {
		return nil, errors.New("empty CA pool")
	}
	return out, nil
}

func loadRoots(path string) ([]*x509.Certificate, error) {
	b, e := bounded(path)
	if e != nil {
		return nil, e
	}
	return parseRoots(b)
}

func spkiSet(certs []*x509.Certificate) map[[32]byte]bool {
	m := map[[32]byte]bool{}
	for _, c := range certs {
		m[sha256.Sum256(c.RawSubjectPublicKeyInfo)] = true
	}
	return m
}

func poolOf(certs ...[]*x509.Certificate) *x509.CertPool {
	p := x509.NewCertPool()
	for _, set := range certs {
		for _, c := range set {
			p.AddCert(c)
		}
	}
	return p
}

// LoadCollector builds the collector's client configuration for the host
// name. The presented chain is checked against its own root and must carry
// a collector identity; the publisher is checked against peerRoot, whose
// key must differ from the collector's root.
func LoadCollector(certPath, keyPath, ownRoot, peerRoot, name string) (*tls.Config, error) {
	return load(certPath, keyPath, ownRoot, peerRoot, name, false)
}

// ownCertificate loads a key pair and verifies it against its own roots with
// the identity rules for its side.
func ownCertificate(certPath, keyPath string, own []*x509.Certificate, name string, server bool) (tls.Certificate, []*x509.Certificate, error) {
	a, e := bounded(certPath)
	if e != nil {
		return tls.Certificate{}, nil, e
	}
	b, e := bounded(keyPath)
	if e != nil {
		return tls.Certificate{}, nil, e
	}
	cert, e := tls.X509KeyPair(a, b)
	if e != nil {
		return tls.Certificate{}, nil, e
	}
	inter := x509.NewCertPool()
	for _, raw := range cert.Certificate[1:] {
		c, e := x509.ParseCertificate(raw)
		if e != nil || !ml65(c) || !c.IsCA {
			return tls.Certificate{}, nil, errors.New("invalid presented intermediate")
		}
		inter.AddCert(c)
	}
	eku := x509.ExtKeyUsageClientAuth
	if server {
		eku = x509.ExtKeyUsageServerAuth
	}
	opts := x509.VerifyOptions{Roots: poolOf(own), Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{eku}}
	if server {
		opts.DNSName = name
	}
	chains, e := cert.Leaf.Verify(opts)
	if e != nil {
		return tls.Certificate{}, nil, e
	}
	for _, ch := range chains {
		if e = verifyPath(ch, server, name, time.Now()); e != nil {
			return tls.Certificate{}, nil, e
		}
	}
	return cert, chains[0], nil
}

func load(certPath, keyPath, ownRoot, peerRoot, name string, server bool) (*tls.Config, error) {
	own, e := loadRoots(ownRoot)
	if e != nil {
		return nil, e
	}
	peers, e := loadRoots(peerRoot)
	if e != nil {
		return nil, e
	}
	ownIDs, peerIDs := spkiSet(own), spkiSet(peers)
	for id := range ownIDs {
		if peerIDs[id] {
			return nil, errors.New("server and client roots must have distinct keys")
		}
	}
	cert, _, e := ownCertificate(certPath, keyPath, own, name, server)
	if e != nil {
		return nil, e
	}
	return config(cert, poolOf(peers), name, server), nil
}

// config is the link's one profile: TLS 1.3 only, X25519MLKEM768 only,
// ML-DSA-65 certificates only, no tickets, no resumption. Each verified
// peer chain is checked as the other side's (a server checks the client
// chain, a client the server chain).
func config(cert tls.Certificate, peers *x509.CertPool, name string, server bool) *tls.Config {
	check := func(ch []*x509.Certificate) error { return verifyPath(ch, !server, name, time.Now()) }
	cert.SupportedSignatureAlgorithms = []tls.SignatureScheme{tls.MLDSA65}
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
		Certificates:     []tls.Certificate{cert}, SessionTicketsDisabled: true, NextProtos: []string{"http/1.1"},
		VerifyConnection: func(cs tls.ConnectionState) error {
			if cs.Version != tls.VersionTLS13 || cs.CurveID != tls.X25519MLKEM768 || cs.DidResume || len(cs.VerifiedChains) == 0 {
				return errors.New("TLS policy mismatch")
			}
			for _, p := range cs.PeerCertificates {
				if !ml65(p) {
					return errors.New("mixed peer certificates")
				}
			}
			for _, ch := range cs.VerifiedChains {
				if e := check(ch); e != nil {
					return e
				}
			}
			return nil
		},
	}
	if server {
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
		cfg.ClientCAs = peers
	} else {
		cfg.RootCAs = peers
		cfg.ServerName = name
	}
	return cfg
}
