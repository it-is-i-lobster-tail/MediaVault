package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/enroll"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

// loadRoot reads an offline ML-DSA-65 root directory of the given role.
func loadRoot(dir, role string) (*x509.Certificate, *mldsa.PrivateKey, error) {
	if dir == "" {
		return nil, nil, errors.New("-ca is required")
	}
	b, e := parse(filepath.Join(dir, "ca.pem"), "CERTIFICATE")
	if e != nil {
		return nil, nil, e
	}
	root, e := x509.ParseCertificate(b)
	if e != nil || !root.IsCA || !transport.IsMLDSA65(root) || root.CheckSignatureFrom(root) != nil || root.Subject.CommonName != transport.RootCN(role) {
		return nil, nil, errors.New("invalid root or mismatched role")
	}
	b, e = parse(filepath.Join(dir, "ca-key.pem"), "PRIVATE KEY")
	if e != nil {
		return nil, nil, e
	}
	v, e := x509.ParsePKCS8PrivateKey(b)
	if e != nil {
		return nil, nil, e
	}
	key, ok := v.(*mldsa.PrivateKey)
	if !ok || !key.PublicKey().Equal(root.PublicKey) {
		return nil, nil, errors.New("invalid CA key")
	}
	return root, key, nil
}

func newDir(dir string) error {
	if dir == "" {
		return errors.New("choose a new -dir")
	}
	return os.Mkdir(dir, 0700)
}

func writeKey(path string, k any) error {
	raw, e := x509.MarshalPKCS8PrivateKey(k)
	if e != nil {
		return e
	}
	return put(path, "PRIVATE KEY", raw, 0600)
}

// createIntermediate signs the online issuing intermediate with the offline
// listener root. Copy issuing-ca.pem and issuing-key.pem into the API's TLS
// directory through the same private channel as the server key.
func createIntermediate(rootDir, dir string, days int) error {
	if days < 1 || days > 200 {
		return errors.New("intermediate validity must be 1–200 days")
	}
	root, key, e := loadRoot(rootDir, "listener")
	if e != nil {
		return e
	}
	if e = newDir(dir); e != nil {
		return e
	}
	c, k, e := transport.NewIssuingIntermediate(root, key, time.Duration(days)*24*time.Hour)
	if e != nil {
		return e
	}
	if e = writeKey(filepath.Join(dir, transport.IssuingKeyFile), k); e != nil {
		return e
	}
	if e = put(filepath.Join(dir, transport.IssuingCAFile), "CERTIFICATE", c.Raw, 0644); e != nil {
		return e
	}
	fmt.Println(c.NotAfter.UTC().Format(time.RFC3339))
	return nil
}

const consoleCACN = "Neptone console browser root"

// createConsoleCA creates the classical P-384 CA that browsers are told to
// trust for the console's browser-facing certificate.
func createConsoleCA(dir string, days int) error {
	if days < 1 || days > 3650 {
		return errors.New("console CA validity must be 1–3650 days")
	}
	if e := newDir(dir); e != nil {
		return e
	}
	c, k, e := transport.NewP384Root(consoleCACN, time.Duration(days)*24*time.Hour)
	if e != nil {
		return e
	}
	if e = writeKey(filepath.Join(dir, "ca-key.pem"), k); e != nil {
		return e
	}
	return put(filepath.Join(dir, "ca.pem"), "CERTIFICATE", c.Raw, 0644)
}

func createConsoleCert(caDir, dir, name string, days int) error {
	if !validName("server", name) || days < 1 || days > 397 {
		return errors.New("invalid console name or validity (1–397 days)")
	}
	b, e := parse(filepath.Join(caDir, "ca.pem"), "CERTIFICATE")
	if e != nil {
		return e
	}
	root, e := x509.ParseCertificate(b)
	if e != nil || root.Subject.CommonName != consoleCACN || root.CheckSignatureFrom(root) != nil {
		return errors.New("invalid console CA")
	}
	b, e = parse(filepath.Join(caDir, "ca-key.pem"), "PRIVATE KEY")
	if e != nil {
		return e
	}
	v, e := x509.ParsePKCS8PrivateKey(b)
	if e != nil {
		return e
	}
	key, ok := v.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P384() {
		return errors.New("invalid console CA key")
	}
	if e = newDir(dir); e != nil {
		return e
	}
	c, k, e := transport.NewP384Server(root, key, name, time.Duration(days)*24*time.Hour)
	if e != nil {
		return e
	}
	if e = writeKey(filepath.Join(dir, "key.pem"), k); e != nil {
		return e
	}
	return put(filepath.Join(dir, "cert.pem"), "CERTIFICATE", c.Raw, 0644)
}

func writeFile(path string, b []byte, mode os.FileMode) error {
	f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if e != nil {
		return e
	}
	_, e = f.Write(b)
	if e == nil {
		e = f.Sync()
	}
	return errors.Join(e, f.Close())
}

// redeem enrolls a simulated device: it generates an ML-DSA-65 key, redeems
// the QR payload against the enrollment listener with pinned trust and
// writes a credential directory usable by neptone-player.
func redeem(payload, dir, connect, clientCA string) error {
	q, e := enroll.ParseQR(payload)
	if e != nil {
		return e
	}
	k, e := mldsa.GenerateKey(mldsa.MLDSA65())
	if e != nil {
		return e
	}
	res, e := enroll.Redeem(context.Background(), q, k, enroll.ClientOptions{Connect: connect})
	if e != nil {
		return e
	}
	var ca []byte
	if clientCA != "" {
		if ca, e = os.ReadFile(clientCA); e != nil {
			return e
		}
	}
	return writeCredential(dir, k, res.Response.CertificateChainPEM, res.Response.ServerCAPEM, ca, res.Response)
}

func writeCredential(dir string, k *mldsa.PrivateKey, chain, serverCA string, clientCA []byte, meta any) error {
	if e := newDir(dir); e != nil {
		return e
	}
	if e := writeKey(filepath.Join(dir, "key.pem"), k); e != nil {
		return e
	}
	if e := writeFile(filepath.Join(dir, "cert.pem"), []byte(chain), 0644); e != nil {
		return e
	}
	if e := writeFile(filepath.Join(dir, "server-ca.pem"), []byte(serverCA), 0644); e != nil {
		return e
	}
	if clientCA != nil {
		if e := writeFile(filepath.Join(dir, "client-ca.pem"), clientCA, 0644); e != nil {
			return e
		}
	}
	m, _ := json.MarshalIndent(meta, "", "  ")
	m = stripPEM(m)
	if e := writeFile(filepath.Join(dir, "enrollment.json"), append(m, '\n'), 0644); e != nil {
		return e
	}
	fmt.Println(string(m))
	return nil
}

// stripPEM drops the PEM members from the JSON summary.
func stripPEM(b []byte) []byte {
	var v map[string]any
	if json.Unmarshal(b, &v) != nil {
		return b
	}
	delete(v, "certificate_chain_pem")
	delete(v, "server_ca_pem")
	out, _ := json.MarshalIndent(v, "", "  ")
	return out
}

// renew asks the main listener for a certificate for a fresh key using an
// enrolled credential directory, and writes the new credential to dir.
func renew(tlsDir, dir, name, connect string) error {
	if tlsDir == "" || name == "" || connect == "" {
		return errors.New("-tls, -name and -connect are required")
	}
	roots, e := os.ReadFile(filepath.Join(tlsDir, "server-ca.pem"))
	if e != nil {
		return e
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(roots) {
		return errors.New("invalid server-ca.pem")
	}
	cert, e := loadPair(filepath.Join(tlsDir, "cert.pem"), filepath.Join(tlsDir, "key.pem"))
	if e != nil {
		return e
	}
	k, e := mldsa.GenerateKey(mldsa.MLDSA65())
	if e != nil {
		return e
	}
	der, e := enroll.BuildCSR(k, "")
	if e != nil {
		return e
	}
	body, _ := json.Marshal(map[string]string{"csr_pem": enroll.EncodeCSR(der)})
	tr := &http.Transport{TLSClientConfig: transport.StrictClientConfig(&cert, pool, name), DisableKeepAlives: true,
		DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, n, connect)
		}}
	cl := &http.Client{Transport: tr, Timeout: 20 * time.Second}
	res, e := cl.Post("https://"+name+"/v1/me/certificate", "application/json", bytes.NewReader(body))
	if e != nil {
		return e
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode != 201 && res.StatusCode != 200 { // 200: replay of the pending renewal
		return fmt.Errorf("renewal refused: %d %s", res.StatusCode, raw)
	}
	var out struct {
		Chain    string `json:"certificate_chain_pem"`
		ServerCA string `json:"server_ca_pem"`
	}
	if e = json.Unmarshal(raw, &out); e != nil {
		return e
	}
	var meta map[string]any
	_ = json.Unmarshal(raw, &meta)
	ca, _ := os.ReadFile(filepath.Join(tlsDir, "client-ca.pem"))
	return writeCredential(dir, k, out.Chain, out.ServerCA, ca, meta)
}

func loadPair(certPath, keyPath string) (tls.Certificate, error) {
	c, e := os.ReadFile(certPath)
	if e != nil {
		return tls.Certificate{}, e
	}
	k, e := os.ReadFile(keyPath)
	if e != nil {
		return tls.Certificate{}, e
	}
	return tls.X509KeyPair(c, k)
}
