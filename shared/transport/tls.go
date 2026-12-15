package transport

import (
	"bytes"
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"regexp"
	"time"
)

// Client identity URI forms. Devices (listeners) are issued under the listener
// root; operators and the admin console under the operator root; collectors
// use their own outbound namespace.
var (
	deviceURI    = regexp.MustCompile(`^urn:neptone:device:[a-z0-9][a-z0-9-]{0,62}$`)
	operatorURI  = regexp.MustCompile(`^urn:neptone:operator:[a-z0-9][a-z0-9-]{0,62}$`)
	consoleURI   = regexp.MustCompile(`^urn:neptone:console:[a-z0-9][a-z0-9-]{0,62}$`)
	collectorURI = regexp.MustCompile(`^urn:neptone:collector:[a-z0-9][a-z0-9-]{0,62}$`)
	// operatorSideURI is any identity the operator root may carry.
	operatorSideURI = regexp.MustCompile(`^urn:neptone:(operator|console):[a-z0-9][a-z0-9-]{0,62}$`)
	// anyClientURI is any API client identity (legacy single client root).
	anyClientURI = regexp.MustCompile(`^urn:neptone:(device|operator|console):[a-z0-9][a-z0-9-]{0,62}$`)
)

func IsDevice(s string) bool    { return deviceURI.MatchString(s) }
func IsCollector(s string) bool { return collectorURI.MatchString(s) }
func IsOperator(s string) bool  { return operatorURI.MatchString(s) }
func IsConsole(s string) bool   { return consoleURI.MatchString(s) }

// IsOperatorIdentity reports an identity the operator root may certify:
// urn:neptone:operator:<label> or urn:neptone:console:<label>.
func IsOperatorIdentity(s string) bool { return operatorSideURI.MatchString(s) }

// IsClientIdentity reports any API client identity (device, operator, console).
func IsClientIdentity(s string) bool { return anyClientURI.MatchString(s) }

func ml65(c *x509.Certificate) bool {
	p, ok := c.PublicKey.(*mldsa.PublicKey)
	return ok && p.Parameters() == mldsa.MLDSA65() && c.SignatureAlgorithm == x509.MLDSA65
}

// IsMLDSA65 reports whether c has an ML-DSA-65 key and is ML-DSA-65 signed.
func IsMLDSA65(c *x509.Certificate) bool { return ml65(c) }

func verifyPath(chain []*x509.Certificate, server bool, name string, now time.Time) error {
	return verifyPathIdentity(chain, server, name, now, deviceURI)
}

func verifyPathIdentity(chain []*x509.Certificate, server bool, name string, now time.Time, clientURI *regexp.Regexp) error {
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
	} else if len(leaf.URIs) != 1 || !clientURI.MatchString(leaf.URIs[0].String()) || len(leaf.DNSNames) != 0 || len(leaf.IPAddresses) != 0 || len(leaf.EmailAddresses) != 0 {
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

func loadPool(path string) (*x509.CertPool, map[[32]byte]bool, error) {
	roots, e := loadRoots(path)
	if e != nil {
		return nil, nil, e
	}
	return poolOf(roots), spkiSet(roots), nil
}

// Load validates the local presented chain separately from the peer trust pool.
// As a server it accepts device identities only (legacy single-pool use); as a
// client it presents any API client identity (device, operator or console).
func Load(certPath, keyPath, ownRoot, peerRoot, name string, server bool) (*tls.Config, error) {
	if server {
		return load(certPath, keyPath, ownRoot, peerRoot, name, true, deviceURI)
	}
	return load(certPath, keyPath, ownRoot, peerRoot, name, false, anyClientURI)
}

// LoadCollector accepts only collector identities, so reusing an enrolled
// listener's certificate as an outbound credential fails before dialing.
func LoadCollector(certPath, keyPath, ownRoot, peerRoot, name string) (*tls.Config, error) {
	return load(certPath, keyPath, ownRoot, peerRoot, name, false, collectorURI)
}

// LoadConsoleClient builds the admin console's client configuration for the
// console→API leg: the strict profile with an operator-root client
// certificate whose single URI SAN is urn:neptone:console:<label>.
// operatorRoot validates the console's own chain; serverRoot is the API's root.
func LoadConsoleClient(certPath, keyPath, operatorRoot, serverRoot, name string) (*tls.Config, error) {
	return load(certPath, keyPath, operatorRoot, serverRoot, name, false, consoleURI)
}

// ownCertificate loads a key pair and verifies it against its own roots with
// the identity rules for its side.
func ownCertificate(certPath, keyPath string, own []*x509.Certificate, name string, server bool, idPattern *regexp.Regexp) (tls.Certificate, []*x509.Certificate, error) {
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
		if e = verifyPathIdentity(ch, server, name, time.Now(), idPattern); e != nil {
			return tls.Certificate{}, nil, e
		}
	}
	return cert, chains[0], nil
}

func load(certPath, keyPath, ownRoot, peerRoot, name string, server bool, idPattern *regexp.Regexp) (*tls.Config, error) {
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
	cert, _, e := ownCertificate(certPath, keyPath, own, name, server, idPattern)
	if e != nil {
		return nil, e
	}
	if server {
		return config(cert, poolOf(peers), name, true, idPattern), nil
	}
	return config(cert, poolOf(peers), name, false, idPattern), nil
}
func Config(cert tls.Certificate, peers *x509.CertPool, name string, server bool) *tls.Config {
	return config(cert, peers, name, server, deviceURI)
}

func config(cert tls.Certificate, peers *x509.CertPool, name string, server bool, clientIdentity *regexp.Regexp) *tls.Config {
	return strictConfig(cert, peers, name, server, func(ch []*x509.Certificate) error {
		return verifyPathIdentity(ch, !server, name, time.Now(), clientIdentity)
	})
}

// strictConfig is the one Neptone mTLS profile: TLS 1.3 only, X25519MLKEM768
// only, ML-DSA-65 certificates only, no tickets, no resumption. check validates
// each verified peer chain (server side: the client chain; client side: the
// server chain).
func strictConfig(cert tls.Certificate, peers *x509.CertPool, name string, server bool, check func([]*x509.Certificate) error) *tls.Config {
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
func SelfTest() error {
	s, c, e := Disposable()
	if e != nil {
		return e
	}
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	_ = a.SetDeadline(time.Now().Add(5 * time.Second))
	_ = b.SetDeadline(time.Now().Add(5 * time.Second))
	done := make(chan error, 1)
	go func() { done <- tls.Server(a, s).Handshake() }()
	if e = tls.Client(b, c).Handshake(); e != nil {
		return e
	}
	return <-done
}
