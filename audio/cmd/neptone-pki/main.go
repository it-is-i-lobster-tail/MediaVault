// neptone-pki prepares private roots and issues ML-DSA-65 leaf credentials.
// Transfer CSRs and certificates inside an independently authenticated channel.
package main

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

func fail(e error) {
	if e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
func serial() (*big.Int, error) { return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120)) }
func put(path, typ string, b []byte, mode os.FileMode) error {
	f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if e != nil {
		return e
	}
	_, e = f.Write(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: b}))
	if e == nil {
		e = f.Sync()
	}
	return errors.Join(e, f.Close())
}
func parse(path, typ string) ([]byte, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, 65537))
	if e != nil {
		return nil, e
	}
	v, r := pem.Decode(b)
	if len(b) > 65536 || v == nil || v.Type != typ || strings.TrimSpace(string(r)) != "" {
		return nil, errors.New("invalid PEM")
	}
	return v.Bytes, nil
}

var dns = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$`)

func validName(role, name string) bool {
	switch role {
	case "server":
		return len(name) <= 253 && dns.MatchString(name) && net.ParseIP(name) == nil
	case "listener":
		return transport.IsDevice(name)
	case "operator":
		return transport.IsOperatorIdentity(name)
	case "client": // legacy shared client root
		return transport.IsClientIdentity(name)
	case "collector":
		return transport.IsCollector(name)
	}
	return false
}

var roles = map[string]bool{"server": true, "listener": true, "operator": true, "client": true, "collector": true}

func fingerprint(pub []byte) string { d := sha256.Sum256(pub); return hex.EncodeToString(d[:]) }

const usage = `usage: neptone-pki COMMAND [flags]; run a command with -h for its flags.
  ca            create an offline ML-DSA-65 root (-role server|listener|operator|client|collector)
  csr           create a key and CSR for an identity
  sign          issue a leaf from a root for an approved identity
  intermediate  create the online issuing intermediate under the listener root
  console-ca    create the classical ECDSA P-384 CA for the console's browser-facing certificate
  console-cert  issue the console's P-384 browser-facing server certificate
  redeem        enroll a simulated device from a QR payload (test and system tooling)
  renew         renew an enrolled device's certificate with a fresh key over mTLS`

func main() {
	if len(os.Args) < 2 {
		fail(errors.New(usage))
	}
	f := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	dir := f.String("dir", "", "new directory for generated material")
	role := f.String("role", "", "server, listener, operator, client (legacy) or collector")
	name := f.String("name", "", "DNS name, or device, operator, console or collector URI")
	rootDir := f.String("ca", "", "offline CA directory")
	csrPath := f.String("csr", "", "request.pem path")
	out := f.String("out", "", "new destination certificate file")
	hours := f.Int("hours", 24, "leaf validity hours (1–168)")
	days := f.Int("days", 0, "validity days (intermediate default 180, max 200; console-ca default 825; console-cert default 90, max 397)")
	qr := f.String("qr", "", "enrollment QR payload (neptone://enroll?...)")
	connect := f.String("connect", "", "address to dial instead of the payload's address (redeem, renew)")
	clientCA := f.String("client-ca", "", "optional listener root to copy as client-ca.pem for neptone-player")
	tlsDir := f.String("tls", "", "enrolled credential directory (renew)")
	_ = f.Parse(os.Args[2:])
	switch os.Args[1] {
	case "ca", "csr", "sign":
		if !roles[*role] {
			fail(errors.New("choose server, listener, operator, client or collector role"))
		}
	}
	switch os.Args[1] {
	case "ca":
		fail(createCA(*dir, *role))
	case "csr":
		if !validName(*role, *name) {
			fail(errors.New("invalid requested identity"))
		}
		fail(request(*dir, *role, *name))
	case "sign":
		if !validName(*role, *name) || *hours < 1 || *hours > 168 {
			fail(errors.New("invalid identity or validity"))
		}
		fail(issue(*rootDir, *csrPath, *out, *role, *name, time.Duration(*hours)*time.Hour))
	case "intermediate":
		fail(createIntermediate(*rootDir, *dir, orDefault(*days, 180)))
	case "console-ca":
		fail(createConsoleCA(*dir, orDefault(*days, 825)))
	case "console-cert":
		fail(createConsoleCert(*rootDir, *dir, *name, orDefault(*days, 90)))
	case "redeem":
		fail(redeem(*qr, *dir, *connect, *clientCA))
	case "renew":
		fail(renew(*tlsDir, *dir, *name, *connect))
	default:
		fail(errors.New(usage))
	}
}

func orDefault(v, d int) int {
	if v == 0 {
		return d
	}
	return v
}

func createCA(dir, role string) error {
	if dir == "" {
		return errors.New("choose a new CA directory")
	}
	if e := os.Mkdir(dir, 0700); e != nil {
		return e
	}
	k, e := mldsa.GenerateKey(mldsa.MLDSA65())
	if e != nil {
		return e
	}
	s, e := serial()
	if e != nil {
		return e
	}
	now := time.Now()
	ca := &x509.Certificate{SerialNumber: s, Subject: pkix.Name{CommonName: transport.RootCN(role)}, IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, NotBefore: now.Add(-time.Minute), NotAfter: now.AddDate(3, 0, 0), KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, SignatureAlgorithm: x509.MLDSA65}
	if role == "listener" {
		// Room for exactly one level: the online issuing intermediate.
		ca.MaxPathLen, ca.MaxPathLenZero = 1, false
	}
	der, e := x509.CreateCertificate(rand.Reader, ca, ca, k.Public(), k)
	if e != nil {
		return e
	}
	raw, e := x509.MarshalPKCS8PrivateKey(k)
	if e != nil {
		return e
	}
	if e = put(filepath.Join(dir, "ca-key.pem"), "PRIVATE KEY", raw, 0600); e != nil {
		return e
	}
	return put(filepath.Join(dir, "ca.pem"), "CERTIFICATE", der, 0644)
}
func request(dir, role, name string) error {
	if dir == "" {
		return errors.New("choose a new device key directory")
	}
	if e := os.Mkdir(dir, 0700); e != nil {
		return e
	}
	k, e := mldsa.GenerateKey(mldsa.MLDSA65())
	if e != nil {
		return e
	}
	t := &x509.CertificateRequest{SignatureAlgorithm: x509.MLDSA65}
	if role == "server" {
		t.DNSNames = []string{name}
	} else {
		u, _ := url.Parse(name)
		t.URIs = []*url.URL{u}
	}
	csr, e := x509.CreateCertificateRequest(rand.Reader, t, k)
	if e != nil {
		return e
	}
	key, e := x509.MarshalPKCS8PrivateKey(k)
	if e != nil {
		return e
	}
	if e = put(filepath.Join(dir, "key.pem"), "PRIVATE KEY", key, 0600); e != nil {
		return e
	}
	if e = put(filepath.Join(dir, "request.pem"), "CERTIFICATE REQUEST", csr, 0644); e != nil {
		return e
	}
	pub, e := x509.MarshalPKIXPublicKey(k.Public())
	if e != nil {
		return e
	}
	fmt.Println(fingerprint(pub))
	return nil
}
func issue(dir, path, out, role, name string, valid time.Duration) error {
	if dir == "" || path == "" || out == "" {
		return errors.New("-ca, -csr and -out are required")
	}
	b, e := parse(filepath.Join(dir, "ca.pem"), "CERTIFICATE")
	if e != nil {
		return e
	}
	root, e := x509.ParseCertificate(b)
	if e != nil || !root.IsCA || root.SignatureAlgorithm != x509.MLDSA65 || root.CheckSignatureFrom(root) != nil || root.Subject.CommonName != "Neptone "+role+" root" {
		return errors.New("invalid root or mismatched role")
	}
	b, e = parse(filepath.Join(dir, "ca-key.pem"), "PRIVATE KEY")
	if e != nil {
		return e
	}
	v, e := x509.ParsePKCS8PrivateKey(b)
	if e != nil {
		return e
	}
	key, ok := v.(*mldsa.PrivateKey)
	if !ok || key.Public().(*mldsa.PublicKey).Parameters() != mldsa.MLDSA65() {
		return errors.New("invalid CA key")
	}
	b, e = parse(path, "CERTIFICATE REQUEST")
	if e != nil {
		return e
	}
	req, e := x509.ParseCertificateRequest(b)
	if e != nil || req.SignatureAlgorithm != x509.MLDSA65 || req.CheckSignature() != nil {
		return errors.New("invalid CSR signature")
	}
	pub, ok := req.PublicKey.(*mldsa.PublicKey)
	if !ok || pub.Parameters() != mldsa.MLDSA65() {
		return errors.New("invalid CSR public key")
	}
	if len(req.EmailAddresses) != 0 || len(req.IPAddresses) != 0 {
		return errors.New("unexpected CSR identity")
	}
	now := time.Now()
	s, e := serial()
	if e != nil {
		return e
	}
	t := &x509.Certificate{SerialNumber: s, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(valid), BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature, SignatureAlgorithm: x509.MLDSA65}
	if t.NotAfter.After(root.NotAfter) || now.Before(root.NotBefore) {
		return errors.New("CA validity does not cover leaf")
	}
	if role == "server" {
		if len(req.DNSNames) != 1 || req.DNSNames[0] != name || len(req.URIs) != 0 {
			return errors.New("request DNS name differs from approved identity")
		}
		t.DNSNames = []string{name}
		t.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	} else {
		if len(req.URIs) != 1 || req.URIs[0].String() != name || len(req.DNSNames) != 0 {
			return errors.New("request URI differs from approved identity")
		}
		t.URIs = req.URIs
		t.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}
	der, e := x509.CreateCertificate(rand.Reader, t, root, pub, key)
	if e != nil {
		return e
	}
	c, e := x509.ParseCertificate(der)
	if e != nil || c.CheckSignatureFrom(root) != nil {
		return errors.New("issued leaf did not verify")
	}
	if e = put(out, "CERTIFICATE", der, 0644); e != nil {
		return e
	}
	fmt.Println(fingerprint(req.RawSubjectPublicKeyInfo))
	return nil
}
