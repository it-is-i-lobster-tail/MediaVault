// Disposable PKI helpers are used by the self-test and local test tooling only.
package transport

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/url"
	"time"
)

type Pair struct {
	Cert, Key, Root []byte
	leaf            tls.Certificate
	ca              *x509.Certificate
}

func Fixture(name string, server bool) (Pair, error) {
	var p Pair
	k, e := mldsa.GenerateKey(mldsa.MLDSA65())
	if e != nil {
		return p, e
	}
	serial := func() (*big.Int, error) { return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120)) }
	s, e := serial()
	if e != nil {
		return p, e
	}
	now := time.Now()
	root := &x509.Certificate{SerialNumber: s, Subject: pkix.Name{CommonName: "Neptone disposable " + name}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, SignatureAlgorithm: x509.MLDSA65}
	der, e := x509.CreateCertificate(rand.Reader, root, root, k.Public(), k)
	if e != nil {
		return p, e
	}
	p.ca, e = x509.ParseCertificate(der)
	if e != nil {
		return p, e
	}
	p.Root = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	lk, e := mldsa.GenerateKey(mldsa.MLDSA65())
	if e != nil {
		return p, e
	}
	s, e = serial()
	if e != nil {
		return p, e
	}
	leaf := &x509.Certificate{SerialNumber: s, NotBefore: root.NotBefore, NotAfter: now.Add(12 * time.Hour), BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature, SignatureAlgorithm: x509.MLDSA65}
	if server {
		leaf.DNSNames = []string{name}
		leaf.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	} else {
		u, e := url.Parse(name)
		if e != nil {
			return p, e
		}
		leaf.URIs = []*url.URL{u}
		leaf.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}
	ld, e := x509.CreateCertificate(rand.Reader, leaf, p.ca, lk.Public(), k)
	if e != nil {
		return p, e
	}
	kd, e := x509.MarshalPKCS8PrivateKey(lk)
	if e != nil {
		return p, e
	}
	p.Cert = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ld})
	p.Key = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd})
	p.leaf, e = tls.X509KeyPair(p.Cert, p.Key)
	return p, e
}
func Disposable() (*tls.Config, *tls.Config, error) {
	s, e := Fixture("localhost", true)
	if e != nil {
		return nil, nil, e
	}
	c, e := Fixture("urn:neptone:device:fixture", false)
	if e != nil {
		return nil, nil, e
	}
	sp, cp := x509.NewCertPool(), x509.NewCertPool()
	sp.AddCert(s.ca)
	cp.AddCert(c.ca)
	return Config(s.leaf, cp, "localhost", true), Config(c.leaf, sp, "localhost", false), nil
}

// DisposableCollector configures a controlled publisher to authorize only the
// separate collector certificate namespace; use the production registry and
// independently qualified publisher for network deployments.
func DisposableCollector() (*tls.Config, *tls.Config, error) {
	s, e := Fixture("localhost", true)
	if e != nil {
		return nil, nil, e
	}
	c, e := Fixture("urn:neptone:collector:fixture", false)
	if e != nil {
		return nil, nil, e
	}
	sp, cp := x509.NewCertPool(), x509.NewCertPool()
	sp.AddCert(s.ca)
	cp.AddCert(c.ca)
	return config(s.leaf, cp, "localhost", true, collectorURI), Config(c.leaf, sp, "localhost", false), nil
}
