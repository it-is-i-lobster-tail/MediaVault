package transport

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net/url"
	"time"
)

// Minting helpers shared by neptone-pki and tests. They never transfer keys.

func serialNumber() (*big.Int, error) {
	s, e := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if e != nil {
		return nil, e
	}
	return s.Add(s, big.NewInt(1)), nil
}

// RootCN is the subject common name of a Neptone root of the given role.
func RootCN(role string) string { return "Neptone " + role + " root" }

// IssuingCN is the subject common name of the online issuing intermediate.
const IssuingCN = "Neptone listener issuing CA"

// NewRoot creates a self-signed ML-DSA-65 root. pathLen 0 forbids
// intermediates; the listener root uses 1 for the issuing intermediate.
func NewRoot(cn string, pathLen int, validity time.Duration) (*x509.Certificate, *mldsa.PrivateKey, error) {
	k, e := mldsa.GenerateKey(mldsa.MLDSA65())
	if e != nil {
		return nil, nil, e
	}
	s, e := serialNumber()
	if e != nil {
		return nil, nil, e
	}
	now := time.Now()
	t := &x509.Certificate{SerialNumber: s, Subject: pkix.Name{CommonName: cn}, IsCA: true, BasicConstraintsValid: true, MaxPathLen: pathLen, MaxPathLenZero: pathLen == 0,
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(validity), KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, SignatureAlgorithm: x509.MLDSA65}
	der, e := x509.CreateCertificate(rand.Reader, t, t, k.Public(), k)
	if e != nil {
		return nil, nil, e
	}
	c, e := x509.ParseCertificate(der)
	return c, k, e
}

// NewIssuingIntermediate creates the online issuing intermediate under the
// listener root: pathlen 0, clientAuth EKU only, no SANs.
func NewIssuingIntermediate(root *x509.Certificate, rootKey crypto.Signer, validity time.Duration) (*x509.Certificate, *mldsa.PrivateKey, error) {
	if root.MaxPathLen < 1 && !(root.MaxPathLen == -1 && !root.MaxPathLenZero) {
		return nil, nil, errors.New("listener root does not permit an intermediate (pathlen 0)")
	}
	k, e := mldsa.GenerateKey(mldsa.MLDSA65())
	if e != nil {
		return nil, nil, e
	}
	s, e := serialNumber()
	if e != nil {
		return nil, nil, e
	}
	now := time.Now()
	t := &x509.Certificate{SerialNumber: s, Subject: pkix.Name{CommonName: IssuingCN}, IsCA: true, BasicConstraintsValid: true, MaxPathLen: 0, MaxPathLenZero: true,
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(validity), KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, SignatureAlgorithm: x509.MLDSA65}
	if t.NotAfter.After(root.NotAfter) {
		return nil, nil, errors.New("intermediate would outlive the listener root")
	}
	der, e := x509.CreateCertificate(rand.Reader, t, root, k.Public(), rootKey)
	if e != nil {
		return nil, nil, e
	}
	c, e := x509.ParseCertificate(der)
	return c, k, e
}

// SignLeaf issues an ML-DSA-65 leaf: a server leaf with one DNS name, or a
// client leaf with one URI.
func SignLeaf(parent *x509.Certificate, parentKey crypto.Signer, pub crypto.PublicKey, server bool, name string, validity time.Duration) (*x509.Certificate, error) {
	s, e := serialNumber()
	if e != nil {
		return nil, e
	}
	now := time.Now()
	t := &x509.Certificate{SerialNumber: s, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(validity), BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature, SignatureAlgorithm: x509.MLDSA65}
	if t.NotAfter.After(parent.NotAfter) {
		return nil, errors.New("CA validity does not cover leaf")
	}
	if server {
		t.DNSNames = []string{name}
		t.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	} else {
		u, e := url.Parse(name)
		if e != nil {
			return nil, e
		}
		t.URIs = []*url.URL{u}
		t.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}
	der, e := x509.CreateCertificate(rand.Reader, t, parent, pub, parentKey)
	if e != nil {
		return nil, e
	}
	return x509.ParseCertificate(der)
}

// NewP384Root creates the classical private CA for the console's
// browser-facing certificate.
func NewP384Root(cn string, validity time.Duration) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	k, e := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if e != nil {
		return nil, nil, e
	}
	s, e := serialNumber()
	if e != nil {
		return nil, nil, e
	}
	now := time.Now()
	t := &x509.Certificate{SerialNumber: s, Subject: pkix.Name{CommonName: cn}, IsCA: true, BasicConstraintsValid: true, MaxPathLen: 0, MaxPathLenZero: true,
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(validity), KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, SignatureAlgorithm: x509.ECDSAWithSHA384}
	der, e := x509.CreateCertificate(rand.Reader, t, t, &k.PublicKey, k)
	if e != nil {
		return nil, nil, e
	}
	c, e := x509.ParseCertificate(der)
	return c, k, e
}

// NewP384Server issues a P-384 serverAuth leaf for the console's DNS name.
func NewP384Server(root *x509.Certificate, rootKey *ecdsa.PrivateKey, name string, validity time.Duration) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	k, e := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if e != nil {
		return nil, nil, e
	}
	s, e := serialNumber()
	if e != nil {
		return nil, nil, e
	}
	now := time.Now()
	t := &x509.Certificate{SerialNumber: s, Subject: pkix.Name{CommonName: name}, DNSNames: []string{name}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(validity),
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, SignatureAlgorithm: x509.ECDSAWithSHA384}
	if t.NotAfter.After(root.NotAfter) {
		return nil, nil, errors.New("CA validity does not cover leaf")
	}
	der, e := x509.CreateCertificate(rand.Reader, t, root, &k.PublicKey, rootKey)
	if e != nil {
		return nil, nil, e
	}
	c, e := x509.ParseCertificate(der)
	return c, k, e
}
