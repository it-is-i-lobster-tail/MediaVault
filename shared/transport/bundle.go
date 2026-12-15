package transport

import (
	"bytes"
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"hash"
	"io/fs"
	"path/filepath"
	"slices"
	"time"
)

// File names inside the API's TLS directory.
const (
	CertFile       = "cert.pem"        // server leaf (+ intermediates)
	KeyFile        = "key.pem"         // server key
	ServerCAFile   = "server-ca.pem"   // server root(s)
	ListenerCAFile = "listener-ca.pem" // listener root: enrolled devices
	OperatorCAFile = "operator-ca.pem" // operator root: operators and the console
	LegacyCAFile   = "client-ca.pem"   // legacy shared client root (migration only)
	IssuingCAFile  = "issuing-ca.pem"  // online issuing intermediate (under listener root)
	IssuingKeyFile = "issuing-key.pem" // its ML-DSA-65 private key
)

// ServerBundle is everything the API derives from its TLS directory.
type ServerBundle struct {
	Main       *tls.Config // main listener: strict mTLS
	Enroll     *tls.Config // enrollment listener: strict, no client certificate, root in chain
	Trust      *ClientTrust
	Issuer     *Issuer           // nil when the issuing files are absent
	ServerRoot *x509.Certificate // root anchoring the server's own chain
	NotAfter   time.Time         // server leaf expiry
	Tag        [32]byte          // digest of every file read, for rotation
	// CoreTag digests every file except the issuing pair: a rotation that
	// changes only the issuing intermediate leaves it equal, and open
	// connections need not be dropped.
	CoreTag [32]byte
	// ForbiddenKeys holds the SPKI SHA-256 (hex) of the server leaf and chain,
	// every configured root and the issuing intermediate. A CSR for one of
	// these keys is refused.
	ForbiddenKeys map[string]bool
	Warnings      []string // operator-visible migration warnings
	certs         []RoleCertificate
}

// RoleCertificate is one public certificate of the server's TLS material.
type RoleCertificate struct {
	Role string // server, server_intermediate, server_root, listener_root, operator_root, legacy_root, issuing
	Cert *x509.Certificate
}

// Certificates lists the bundle's public certificates by role: the server
// leaf, its intermediates and root, the client roots and the issuing
// intermediate. It never exposes key material.
func (b *ServerBundle) Certificates() []RoleCertificate { return slices.Clone(b.certs) }

// ServerRootPEM is the PEM of the server root that the enrollment listener
// sends and that enrollment responses return.
func (b *ServerBundle) ServerRootPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: b.ServerRoot.Raw})
}

// ServerRootSHA256 is the SHA-256 of the server root's DER encoding.
func (b *ServerBundle) ServerRootSHA256() [32]byte { return sha256.Sum256(b.ServerRoot.Raw) }

// BundleError is a rejected TLS directory, with a stable reason code for logs
// and metrics: unreadable, server_roots, client_roots, root_overlap,
// server_certificate, issuer_incomplete or issuer_invalid.
type BundleError struct {
	Reason string
	Err    error
}

func (e *BundleError) Error() string { return e.Reason + ": " + e.Err.Error() }
func (e *BundleError) Unwrap() error { return e.Err }

func rejected(reason string, e error) error { return &BundleError{reason, e} }

// ResolveDir follows Kubernetes' projected volume "..data" link once so every
// open reads one snapshot.
func ResolveDir(dir string) string {
	if v, e := filepath.EvalSymlinks(filepath.Join(dir, "..data")); e == nil {
		return v
	}
	return dir
}

func optional(path string) ([]byte, bool, error) {
	b, e := bounded(path)
	if errors.Is(e, fs.ErrNotExist) {
		return nil, false, nil
	}
	return b, e == nil, e
}

// LoadServerBundle validates the TLS directory. Client trust uses
// listener-ca.pem plus operator-ca.pem (three-root layout) and/or the legacy
// client-ca.pem, which is accepted as both pools with a warning. All roots
// must have distinct keys. The issuing intermediate is optional; it is loaded
// only in the three-root layout and must chain to the listener root alone.
func LoadServerBundle(dir, name string) (*ServerBundle, error) {
	dir = ResolveDir(dir)
	sum, core := sha256.New(), sha256.New()
	read := func(file string, required bool) ([]byte, error) {
		b, ok, e := optional(filepath.Join(dir, file))
		if e != nil {
			return nil, e
		}
		if !ok && required {
			return nil, fs.ErrNotExist
		}
		for _, h := range []hash.Hash{sum, core} {
			if h == core && (file == IssuingCAFile || file == IssuingKeyFile) {
				continue
			}
			_, _ = h.Write([]byte(file))
			_, _ = h.Write([]byte{0, byte(len(b) >> 16), byte(len(b) >> 8), byte(len(b))})
			_, _ = h.Write(b)
		}
		return b, nil
	}
	files := map[string][]byte{}
	for _, f := range []struct {
		name     string
		required bool
	}{{CertFile, true}, {KeyFile, true}, {ServerCAFile, true}, {ListenerCAFile, false}, {OperatorCAFile, false}, {LegacyCAFile, false}, {IssuingCAFile, false}, {IssuingKeyFile, false}} {
		b, e := read(f.name, f.required)
		if e != nil {
			return nil, rejected("unreadable", errors.New("TLS directory: "+f.name+" unreadable"))
		}
		files[f.name] = b
	}
	b := &ServerBundle{ForbiddenKeys: map[string]bool{}}
	copy(b.Tag[:], sum.Sum(nil))
	copy(b.CoreTag[:], core.Sum(nil))
	serverRoots, e := parseRoots(files[ServerCAFile])
	if e != nil {
		return nil, rejected("server_roots", errors.New("server-ca.pem: "+e.Error()))
	}
	var listener, operator, legacy []*x509.Certificate
	for _, x := range []struct {
		file string
		into *[]*x509.Certificate
	}{{ListenerCAFile, &listener}, {OperatorCAFile, &operator}, {LegacyCAFile, &legacy}} {
		if files[x.file] == nil {
			continue
		}
		if *x.into, e = parseRoots(files[x.file]); e != nil {
			return nil, rejected("client_roots", errors.New(x.file+": "+e.Error()))
		}
	}
	if b.Trust, e = NewClientTrust(listener, operator, legacy); e != nil {
		return nil, rejected("client_roots", e)
	}
	if b.Trust.Legacy() {
		if b.Trust.Split() {
			b.Warnings = append(b.Warnings, "client-ca.pem accepted alongside listener-ca.pem and operator-ca.pem for migration: its certificates may authenticate either role; remove it once every device and operator is reissued")
		} else {
			b.Warnings = append(b.Warnings, "legacy client-ca.pem accepted as both the listener and the operator pool: root separation is not in force and online enrollment is disabled; migrate to listener-ca.pem and operator-ca.pem")
		}
	}
	serverIDs := spkiSet(serverRoots)
	for id := range serverIDs {
		if b.Trust.has(id) {
			return nil, rejected("root_overlap", errors.New("server and client roots must have distinct keys"))
		}
	}
	cert, chain, e := ownCertificate(filepath.Join(dir, CertFile), filepath.Join(dir, KeyFile), serverRoots, name, true, deviceURI)
	if e != nil {
		return nil, rejected("server_certificate", errors.New("server certificate: "+e.Error()))
	}
	forbid := func(certs ...*x509.Certificate) {
		for _, c := range certs {
			h := sha256.Sum256(c.RawSubjectPublicKeyInfo)
			b.ForbiddenKeys[hex.EncodeToString(h[:])] = true
		}
	}
	forbid(serverRoots...)
	forbid(listener...)
	forbid(operator...)
	forbid(legacy...)
	forbid(chain...)
	forbid(cert.Leaf)
	b.ServerRoot = chain[len(chain)-1]
	b.NotAfter = cert.Leaf.NotAfter
	b.Main = MainServerConfig(cert, b.Trust)
	// The enrollment listener presents leaf, intermediates and root so a client
	// holding only the root's SHA-256 can build and pin the chain.
	withRoot := cert
	withRoot.Certificate = append(append([][]byte{}, cert.Certificate...), b.ServerRoot.Raw)
	if len(cert.Certificate) > 0 && string(cert.Certificate[len(cert.Certificate)-1]) == string(b.ServerRoot.Raw) {
		withRoot.Certificate = cert.Certificate
	}
	b.Enroll = EnrollServerConfig(withRoot)
	ic, ik := files[IssuingCAFile], files[IssuingKeyFile]
	switch {
	case ic == nil && ik == nil:
	case ic == nil || ik == nil:
		return nil, rejected("issuer_incomplete", errors.New("issuing-ca.pem and issuing-key.pem must be configured together"))
	default:
		if b.Issuer, e = parseIssuer(ic, ik, b.Trust, serverRoots); e != nil {
			return nil, rejected("issuer_invalid", errors.New("issuing intermediate: "+e.Error()))
		}
		forbid(b.Issuer.Certificate())
	}
	add := func(role string, certs ...*x509.Certificate) {
		for _, c := range certs {
			b.certs = append(b.certs, RoleCertificate{role, c})
		}
	}
	add("server", cert.Leaf)
	if len(chain) > 2 {
		add("server_intermediate", chain[1:len(chain)-1]...)
	}
	add("server_root", b.ServerRoot)
	add("listener_root", listener...)
	add("operator_root", operator...)
	add("legacy_root", legacy...)
	if b.Issuer != nil {
		add("issuing", b.Issuer.Certificate())
	}
	return b, nil
}

func parseIssuer(certPEM, keyPEM []byte, trust *ClientTrust, serverRoots []*x509.Certificate) (*Issuer, error) {
	cb, rest := pem.Decode(certPEM)
	if cb == nil || cb.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("issuing-ca.pem must hold exactly one certificate")
	}
	kb, rest := pem.Decode(keyPEM)
	if kb == nil || kb.Type != "PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("issuing-key.pem must hold one PKCS#8 key")
	}
	c, e := x509.ParseCertificate(cb.Bytes)
	if e != nil {
		return nil, e
	}
	k, e := x509.ParsePKCS8PrivateKey(kb.Bytes)
	if e != nil {
		return nil, e
	}
	key, ok := k.(*mldsa.PrivateKey)
	if !ok {
		return nil, errors.New("issuing key is not ML-DSA")
	}
	return NewIssuer(c, key, trust, serverRoots, time.Now())
}
