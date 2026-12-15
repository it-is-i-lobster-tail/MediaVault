package transport

import (
	"bytes"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"net/url"
	"time"
)

// ErrIssuerUnavailable means no usable online issuing intermediate is loaded.
var ErrIssuerUnavailable = errors.New("issuing intermediate unavailable")

// MinIssuerRemaining is the least intermediate lifetime left for issuing; a
// leaf never outlives its intermediate, so issuing closer to expiry would hand
// out credentials that die almost at once.
const MinIssuerRemaining = time.Hour

// Issuer is the online issuing intermediate under the listener root. It can
// sign only device leaves: clientAuth EKU, one urn:neptone:device: URI SAN,
// digitalSignature key usage, never a CA. The certificate itself carries
// pathlen 0 and the clientAuth EKU, so even a stolen key cannot mint a server
// or sub-CA certificate that a conforming verifier accepts, and its chain ends
// at the listener root, which the server and operator pools never contain.
type Issuer struct {
	cert *x509.Certificate
	key  *mldsa.PrivateKey
}

// Certificate is the intermediate certificate.
func (i *Issuer) Certificate() *x509.Certificate { return i.cert }

// NotAfter is the intermediate's expiry; device leaves never outlive it.
func (i *Issuer) NotAfter() time.Time { return i.cert.NotAfter }

// NewIssuer validates an intermediate and its key against the client trust:
// it must chain directly to a listener root and to no operator, legacy or
// server root.
func NewIssuer(cert *x509.Certificate, key *mldsa.PrivateKey, trust *ClientTrust, serverRoots []*x509.Certificate, now time.Time) (*Issuer, error) {
	if trust == nil || !trust.Split() {
		return nil, errors.New("online issuing requires separate listener and operator roots")
	}
	if !ml65(cert) || !cert.IsCA || !cert.BasicConstraintsValid || cert.MaxPathLen != 0 ||
		cert.KeyUsage&x509.KeyUsageCertSign == 0 || len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth || len(cert.UnknownExtKeyUsage) != 0 ||
		len(cert.DNSNames)+len(cert.URIs)+len(cert.IPAddresses)+len(cert.EmailAddresses) != 0 || bytes.Equal(cert.RawIssuer, cert.RawSubject) {
		return nil, errors.New("issuing intermediate must be an ML-DSA-65 pathlen-0 clientAuth-only CA without SANs")
	}
	if now.Before(cert.NotBefore) || !now.Add(MinIssuerRemaining).Before(cert.NotAfter) {
		return nil, errors.New("issuing intermediate is not valid now or expires within an hour")
	}
	if key == nil || key.PublicKey().Parameters() != mldsa.MLDSA65() || !key.PublicKey().Equal(cert.PublicKey) {
		return nil, errors.New("issuing key does not match the intermediate")
	}
	id := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	if trust.has(id) {
		return nil, errors.New("issuing intermediate key equals a root key")
	}
	for _, r := range serverRoots {
		if sha256.Sum256(r.RawSubjectPublicKeyInfo) == id {
			return nil, errors.New("issuing intermediate key equals a root key")
		}
	}
	signed := 0
	for _, r := range trust.listenerRoots {
		if cert.CheckSignatureFrom(r) == nil && bytes.Equal(cert.RawIssuer, r.RawSubject) {
			if !cert.NotAfter.After(r.NotAfter) {
				signed++
			}
		}
	}
	if signed == 0 {
		return nil, errors.New("issuing intermediate is not signed by a listener root or outlives it")
	}
	// Anything under another pool would be a cross-pool mint.
	opts := x509.VerifyOptions{KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}, CurrentTime: now}
	opts.Roots = poolOf(serverRoots)
	if _, e := cert.Verify(opts); e == nil {
		return nil, errors.New("issuing intermediate chains to the server root")
	}
	for _, other := range [][]*x509.Certificate{trust.operatorRoots, trust.legacyRoots} {
		if len(other) == 0 {
			continue
		}
		opts.Roots = poolOf(other)
		if _, e := cert.Verify(opts); e == nil {
			return nil, errors.New("issuing intermediate chains to an operator or legacy root")
		}
	}
	return &Issuer{cert: cert, key: key}, nil
}

// IssueDevice signs a device leaf for pub with exactly one URI SAN. Nothing
// else is taken from the caller: no subject, no extensions, no CA bit. The
// leaf expires at now+validity or the intermediate's expiry, whichever is
// sooner. It returns the PEM chain (leaf, intermediate) and the leaf.
func (i *Issuer) IssueDevice(pub *mldsa.PublicKey, uri string, validity time.Duration, now time.Time) ([]byte, *x509.Certificate, error) {
	if i == nil {
		return nil, nil, ErrIssuerUnavailable
	}
	if pub == nil || pub.Parameters() != mldsa.MLDSA65() {
		return nil, nil, errors.New("device key must be ML-DSA-65")
	}
	if !IsDevice(uri) || validity < time.Hour {
		return nil, nil, errors.New("invalid device identity or validity")
	}
	if !now.Add(MinIssuerRemaining).Before(i.cert.NotAfter) || now.Before(i.cert.NotBefore) {
		return nil, nil, ErrIssuerUnavailable
	}
	u, e := url.Parse(uri)
	if e != nil {
		return nil, nil, e
	}
	s, e := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if e != nil {
		return nil, nil, e
	}
	notBefore := now.Add(-time.Minute)
	if notBefore.Before(i.cert.NotBefore) {
		notBefore = i.cert.NotBefore
	}
	notAfter := now.Add(validity)
	if notAfter.After(i.cert.NotAfter) {
		notAfter = i.cert.NotAfter
	}
	tmpl := &x509.Certificate{
		SerialNumber: s.Add(s, big.NewInt(1)), NotBefore: notBefore, NotAfter: notAfter,
		BasicConstraintsValid: true, IsCA: false, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, URIs: []*url.URL{u},
		SignatureAlgorithm: x509.MLDSA65,
	}
	der, e := x509.CreateCertificate(rand.Reader, tmpl, i.cert, pub, i.key)
	if e != nil {
		return nil, nil, e
	}
	leaf, e := x509.ParseCertificate(der)
	if e != nil {
		return nil, nil, e
	}
	if e = leaf.CheckSignatureFrom(i.cert); e != nil {
		return nil, nil, e
	}
	if e = verifyPathIdentity([]*x509.Certificate{leaf, i.cert}, false, "", now, deviceURI); e != nil {
		return nil, nil, e
	}
	chain := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: i.cert.Raw})...)
	return chain, leaf, nil
}
