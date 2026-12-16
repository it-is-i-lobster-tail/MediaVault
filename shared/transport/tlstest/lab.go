// Package tlstest builds disposable Neptone PKI layouts and runs the strict
// handshake refusal suite against real listeners. Other packages call it from
// their tests; it never touches real credentials.
package tlstest

import (
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

// Lab is a disposable three-root PKI with a TLS directory for the API.
type Lab struct {
	Dir  string // the API TLS directory
	Name string // server DNS name

	ServerRoot, ListenerRoot, OperatorRoot          *x509.Certificate
	ServerRootKey, ListenerRootKey, OperatorRootKey *mldsa.PrivateKey
	Issuing                                         *x509.Certificate
	IssuingKey                                      *mldsa.PrivateKey
}

// Options select the layout.
type Options struct {
	Legacy          bool          // write a single client-ca.pem (listener root used as both pools) and no split files
	NoIssuer        bool          // omit issuing-ca.pem / issuing-key.pem
	IssuerValidity  time.Duration // default 30 days
	ListenerPathLen int           // default 1
}

func check(t testing.TB, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}

// PEM encodes a certificate.
func PEM(c *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
}

// KeyPEM encodes a PKCS#8 private key.
func KeyPEM(t testing.TB, k any) []byte {
	t.Helper()
	b, e := x509.MarshalPKCS8PrivateKey(k)
	check(t, e)
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b})
}

// NewLab creates roots, the issuing intermediate and a server certificate for
// "localhost" and writes the API TLS directory.
func NewLab(t testing.TB, o Options) *Lab {
	t.Helper()
	l := &Lab{Dir: filepath.Join(t.TempDir(), "tls"), Name: "localhost"}
	check(t, os.Mkdir(l.Dir, 0700))
	var e error
	l.ServerRoot, l.ServerRootKey, e = transport.NewRoot(transport.RootCN("server"), 0, 48*time.Hour)
	check(t, e)
	pl := o.ListenerPathLen
	if pl == 0 {
		pl = 1
	}
	l.ListenerRoot, l.ListenerRootKey, e = transport.NewRoot(transport.RootCN("listener"), pl, 48*time.Hour)
	check(t, e)
	l.OperatorRoot, l.OperatorRootKey, e = transport.NewRoot(transport.RootCN("operator"), 0, 48*time.Hour)
	check(t, e)
	sk, e := mldsa.GenerateKey(mldsa.MLDSA65())
	check(t, e)
	leaf, e := transport.SignLeaf(l.ServerRoot, l.ServerRootKey, sk.Public(), true, l.Name, 24*time.Hour)
	check(t, e)
	l.write(t, transport.CertFile, PEM(leaf))
	l.write(t, transport.KeyFile, KeyPEM(t, sk))
	l.write(t, transport.ServerCAFile, PEM(l.ServerRoot))
	if o.Legacy {
		l.write(t, transport.LegacyCAFile, PEM(l.ListenerRoot))
	} else {
		l.write(t, transport.ListenerCAFile, PEM(l.ListenerRoot))
		l.write(t, transport.OperatorCAFile, PEM(l.OperatorRoot))
	}
	v := o.IssuerValidity
	if v == 0 {
		v = 47 * time.Hour // inside the disposable roots' 48 hours
	}
	l.Issuing, l.IssuingKey, e = transport.NewIssuingIntermediate(l.ListenerRoot, l.ListenerRootKey, v)
	check(t, e)
	if !o.NoIssuer && !o.Legacy {
		l.write(t, transport.IssuingCAFile, PEM(l.Issuing))
		l.write(t, transport.IssuingKeyFile, KeyPEM(t, l.IssuingKey))
	}
	return l
}

func (l *Lab) write(t testing.TB, name string, b []byte) {
	t.Helper()
	check(t, os.WriteFile(filepath.Join(l.Dir, name), b, 0600))
}

// Write replaces a file in the TLS directory.
func (l *Lab) Write(t testing.TB, name string, b []byte) { l.write(t, name, b) }

// ServerPool trusts only the server root.
func (l *Lab) ServerPool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(l.ServerRoot)
	return p
}

// ServerRootSHA256 is the QR pin of the server root.
func (l *Lab) ServerRootSHA256() [32]byte { return sha256.Sum256(l.ServerRoot.Raw) }

// Credential is a client key pair with its chain.
type Credential struct {
	TLS         tls.Certificate
	Leaf        *x509.Certificate
	Key         *mldsa.PrivateKey
	URI         string
	Fingerprint string // hex SHA-256 of the SPKI
}

// Fingerprint is the hex SHA-256 of a certificate's SPKI.
func Fingerprint(c *x509.Certificate) string {
	s := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(s[:])
}

// Client issues an ML-DSA-65 client credential for uri directly under parent.
func Client(t testing.TB, parent *x509.Certificate, parentKey *mldsa.PrivateKey, uri string, extra ...*x509.Certificate) Credential {
	t.Helper()
	k, e := mldsa.GenerateKey(mldsa.MLDSA65())
	check(t, e)
	leaf, e := transport.SignLeaf(parent, parentKey, k.Public(), false, uri, 12*time.Hour)
	check(t, e)
	c := tls.Certificate{Certificate: [][]byte{leaf.Raw}, PrivateKey: k, Leaf: leaf}
	for _, x := range extra {
		c.Certificate = append(c.Certificate, x.Raw)
	}
	return Credential{TLS: c, Leaf: leaf, Key: k, URI: uri, Fingerprint: Fingerprint(leaf)}
}

// Listener issues a device credential directly under the listener root.
func (l *Lab) Listener(t testing.TB, uri string) Credential {
	return Client(t, l.ListenerRoot, l.ListenerRootKey, uri)
}

// Operator issues an operator or console credential under the operator root.
func (l *Lab) Operator(t testing.TB, uri string) Credential {
	return Client(t, l.OperatorRoot, l.OperatorRootKey, uri)
}

// ClientConfig is a strict client for the main listener presenting c.
func (l *Lab) ClientConfig(c *Credential) *tls.Config {
	if c == nil {
		return transport.StrictClientConfig(nil, l.ServerPool(), l.Name)
	}
	return transport.StrictClientConfig(&c.TLS, l.ServerPool(), l.Name)
}

// Bundle loads the lab's TLS directory as the API does.
func (l *Lab) Bundle(t testing.TB) *transport.ServerBundle {
	t.Helper()
	b, e := transport.LoadServerBundle(l.Dir, l.Name)
	check(t, e)
	return b
}
