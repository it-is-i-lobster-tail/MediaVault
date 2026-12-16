package transport

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"time"
)

// Class is the client trust root that anchors a verified client chain.
type Class int

const (
	ClassNone     Class = iota // no or ambiguous anchor: refuse
	ClassListener              // listener root: devices of listener accounts only
	ClassOperator              // operator root: operators and the admin console only
	ClassLegacy                // legacy shared client-ca.pem: role decided by the database binding only
)

func (c Class) String() string {
	switch c {
	case ClassListener:
		return "listener"
	case ClassOperator:
		return "operator"
	case ClassLegacy:
		return "legacy"
	}
	return "none"
}

// Accepts reports whether a client URI is allowed under this anchor class.
func (c Class) Accepts(uri string) bool {
	switch c {
	case ClassListener:
		return IsDevice(uri)
	case ClassOperator:
		return IsOperatorIdentity(uri)
	case ClassLegacy:
		return IsClientIdentity(uri)
	}
	return false
}

// AcceptsRole reports whether a database role may authenticate under this class.
func (c Class) AcceptsRole(role string) bool {
	switch c {
	case ClassListener:
		return role == "listener"
	case ClassOperator:
		return role == "operator"
	case ClassLegacy:
		return role == "listener" || role == "operator"
	}
	return false
}

// ClientTrust holds the client roots of the main API listener: a listener
// pool and an operator pool with distinct keys, plus optional legacy roots
// (the old single client-ca.pem) that are members of both.
type ClientTrust struct {
	pool                       *x509.CertPool
	listener, operator, legacy map[[32]byte]bool
	listenerRoots              []*x509.Certificate
	operatorRoots, legacyRoots []*x509.Certificate
}

// NewClientTrust builds trust from root certificates. listener and operator
// roots must have distinct keys; legacy roots must differ from both.
func NewClientTrust(listener, operator, legacy []*x509.Certificate) (*ClientTrust, error) {
	if (len(listener) == 0) != (len(operator) == 0) {
		return nil, errors.New("listener-ca.pem and operator-ca.pem must be configured together")
	}
	if len(listener) == 0 && len(legacy) == 0 {
		return nil, errors.New("no client roots configured")
	}
	t := &ClientTrust{pool: poolOf(listener, operator, legacy), listener: spkiSet(listener), operator: spkiSet(operator), legacy: spkiSet(legacy), listenerRoots: listener, operatorRoots: operator, legacyRoots: legacy}
	for id := range t.listener {
		if t.operator[id] || t.legacy[id] {
			return nil, errors.New("listener, operator and legacy client roots must have distinct keys")
		}
	}
	for id := range t.operator {
		if t.legacy[id] {
			return nil, errors.New("listener, operator and legacy client roots must have distinct keys")
		}
	}
	return t, nil
}

// Pool is the union of every client root, used for the TLS handshake.
func (t *ClientTrust) Pool() *x509.CertPool { return t.pool }

// Legacy reports whether a legacy shared client root is configured.
func (t *ClientTrust) Legacy() bool { return len(t.legacy) > 0 }

// Split reports whether separate listener and operator roots are configured.
func (t *ClientTrust) Split() bool { return len(t.listener) > 0 }

func (t *ClientTrust) has(id [32]byte) bool { return t.listener[id] || t.operator[id] || t.legacy[id] }

// Classify returns the anchor class of the verified chains. Every chain must
// end at a configured root of the same class; otherwise ClassNone.
func (t *ClientTrust) Classify(chains [][]*x509.Certificate) Class {
	if t == nil || len(chains) == 0 {
		return ClassNone
	}
	got := ClassNone
	for _, ch := range chains {
		if len(ch) < 2 {
			return ClassNone
		}
		id := sha256.Sum256(ch[len(ch)-1].RawSubjectPublicKeyInfo)
		var c Class
		switch {
		case t.listener[id]:
			c = ClassListener
		case t.operator[id]:
			c = ClassOperator
		case t.legacy[id]:
			c = ClassLegacy
		default:
			return ClassNone
		}
		if got != ClassNone && got != c {
			return ClassNone
		}
		got = c
	}
	return got
}

// checkClientChain applies the strict path rules with the identity form the
// anchoring root permits.
func (t *ClientTrust) checkClientChain(ch []*x509.Certificate, now time.Time) error {
	c := t.Classify([][]*x509.Certificate{ch})
	var pattern = deviceURI
	switch c {
	case ClassListener:
	case ClassOperator:
		pattern = operatorSideURI
	case ClassLegacy:
		pattern = anyClientURI
	default:
		return errors.New("client chain anchors at no single configured root")
	}
	return verifyPathIdentity(ch, false, "", now, pattern)
}

// MainServerConfig is the main API listener: strict profile, a required
// client certificate from any client root, and per-root identity forms.
func MainServerConfig(cert tls.Certificate, trust *ClientTrust) *tls.Config {
	return strictConfig(cert, trust.Pool(), "", true, func(ch []*x509.Certificate) error {
		return trust.checkClientChain(ch, time.Now())
	})
}

// EnrollServerConfig is the enrollment listener: the same strict profile and
// ML-DSA server certificate but no client certificate. cert must already
// carry the server root as its last element (see ServerBundle), so a client
// that holds only the root's SHA-256 can validate the chain.
func EnrollServerConfig(cert tls.Certificate) *tls.Config {
	cert.SupportedSignatureAlgorithms = []tls.SignatureScheme{tls.MLDSA65}
	return &tls.Config{
		MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
		Certificates:     []tls.Certificate{cert}, SessionTicketsDisabled: true, NextProtos: []string{"http/1.1"},
		ClientAuth: tls.NoClientCert,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if cs.Version != tls.VersionTLS13 || cs.CurveID != tls.X25519MLKEM768 || cs.DidResume || len(cs.PeerCertificates) != 0 {
				return errors.New("TLS policy mismatch")
			}
			return nil
		},
	}
}

// StrictClientConfig is a client for a Neptone listener with the strict
// profile. cert may be nil for the enrollment listener.
func StrictClientConfig(cert *tls.Certificate, roots *x509.CertPool, name string) *tls.Config {
	var c tls.Certificate
	if cert != nil {
		c = *cert
	}
	cfg := strictConfig(c, roots, name, false, func(ch []*x509.Certificate) error {
		return verifyPathIdentity(ch, true, name, time.Now(), nil)
	})
	if cert == nil {
		cfg.Certificates = nil
	}
	return cfg
}

// PinnedEnrollClientConfig is the client side of trust establishment for
// enrollment, where the client holds only the SHA-256 of the server root's
// DER encoding (from the QR payload). The server sends leaf, intermediates and
// root. The client:
//  1. requires TLS 1.3 with X25519MLKEM768 and no resumption,
//  2. requires every presented certificate to be ML-DSA-65,
//  3. takes the LAST presented certificate as the candidate root and requires
//     SHA-256(DER) to equal the pin, the certificate to be a self-signed CA
//     whose self-signature verifies,
//  4. verifies the leaf against that root alone (the presented
//     intermediates as intermediates) for the expected DNS name and the
//     serverAuth EKU, with the strict path rules.
//
// Only then is the root stored in pinned. Nothing is fetched before trust.
func PinnedEnrollClientConfig(name string, rootSHA256 [32]byte, pinned func(*x509.Certificate)) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}, NextProtos: []string{"http/1.1"},
		ServerName: name,
		// Standard verification cannot run without a root; VerifyConnection
		// performs the complete pinned verification below.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			root, e := VerifyPinnedChain(cs, name, rootSHA256, time.Now())
			if e != nil {
				return e
			}
			if pinned != nil {
				pinned(root)
			}
			return nil
		},
	}
}

// VerifyPinnedChain implements steps 1–4 of PinnedEnrollClientConfig.
func VerifyPinnedChain(cs tls.ConnectionState, name string, rootSHA256 [32]byte, now time.Time) (*x509.Certificate, error) {
	if cs.Version != tls.VersionTLS13 || cs.CurveID != tls.X25519MLKEM768 || cs.DidResume {
		return nil, errors.New("TLS policy mismatch")
	}
	certs := cs.PeerCertificates
	if len(certs) < 2 || len(certs) > 4 {
		return nil, errors.New("server must send its chain including the root")
	}
	for _, c := range certs {
		if !ml65(c) {
			return nil, errors.New("non ML-DSA-65 certificate in server chain")
		}
	}
	root := certs[len(certs)-1]
	if sha256.Sum256(root.Raw) != rootSHA256 {
		return nil, errors.New("server root does not match the pinned SHA-256")
	}
	if !root.IsCA || root.KeyUsage&x509.KeyUsageCertSign == 0 || string(root.RawIssuer) != string(root.RawSubject) || root.CheckSignatureFrom(root) != nil {
		return nil, errors.New("pinned certificate is not a self-signed CA")
	}
	inter := x509.NewCertPool()
	for _, c := range certs[1 : len(certs)-1] {
		inter.AddCert(c)
	}
	chains, e := certs[0].Verify(x509.VerifyOptions{Roots: poolOf([]*x509.Certificate{root}), Intermediates: inter, DNSName: name, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	if e != nil {
		return nil, e
	}
	for _, ch := range chains {
		if e = verifyPathIdentity(ch, true, name, now, nil); e != nil {
			return nil, e
		}
	}
	return root, nil
}
