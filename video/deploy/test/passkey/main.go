// Command passkey-tools is the test-only helper of deploy/test/passkey.sh,
// never shipped. It makes the test CA and the proxy's certificate, plays
// the TLS-terminating reverse proxy in front of MediaVault (which speaks plain
// HTTP) so that the server is https://mediavault.test, runs the fake SMTP
// relay (internal/mail/mailtest) and hands the codes it receives to the
// client through files, and rewrites a mediavaultctl passkey file to claim
// another origin.
//
//	passkey-tools certs -dir DIR -names mediavault.test,other.test
//	passkey-tools proxy -listen :443 -dir DIR -backend http://backend:8080
//	passkey-tools mail -dir DIR
//	passkey-tools waitcode -file FILE [-timeout 60s]
//	passkey-tools reorigin -file FILE -server URL -origin URL
//	passkey-tools jsonget -path a.b.c < JSON
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/mail/mailtest"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("passkey-tools: ")
	if len(os.Args) < 2 {
		log.Fatal("usage: passkey-tools certs|proxy|mail|waitcode|reorigin|jsonget ...")
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	var err error
	switch os.Args[1] {
	case "certs":
		dir := fs.String("dir", "", "output directory")
		names := fs.String("names", "", "comma-separated DNS names of the leaf")
		fs.Parse(os.Args[2:])
		err = certs(*dir, strings.Split(*names, ","))
	case "proxy":
		listen := fs.String("listen", ":443", "address")
		dir := fs.String("dir", "", "directory with cert.pem and key.pem")
		backend := fs.String("backend", "", "MediaVault base URL")
		fs.Parse(os.Args[2:])
		err = proxy(*listen, *dir, *backend)
	case "mail":
		dir := fs.String("dir", "", "shared directory")
		fs.Parse(os.Args[2:])
		err = mail(*dir)
	case "waitcode":
		file := fs.String("file", "", "code file to wait for")
		timeout := fs.Duration("timeout", 60*time.Second, "how long to wait")
		fs.Parse(os.Args[2:])
		err = waitCode(*file, *timeout)
	case "reorigin":
		file := fs.String("file", "", "mediavaultctl passkey file")
		server := fs.String("server", "", "server URL to record")
		origin := fs.String("origin", "", "origin the authenticator claims")
		fs.Parse(os.Args[2:])
		err = reorigin(*file, *server, *origin)
	case "jsonget":
		path := fs.String("path", "", "dot-separated member path")
		fs.Parse(os.Args[2:])
		err = jsonGet(*path)
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		log.Fatal(err)
	}
}

func writePEM(path, typ string, der []byte, mode os.FileMode) error {
	return os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), mode)
}

// certs makes a CA (ca.pem) and a leaf for names signed by it (cert.pem,
// key.pem), valid for a day.
func certs(dir string, names []string) error {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "MediaVault passkey test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		return err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	if err != nil {
		return err
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	if err := writePEM(filepath.Join(dir, "ca.pem"), "CERTIFICATE", caDER, 0o644); err != nil {
		return err
	}
	if err := writePEM(filepath.Join(dir, "cert.pem"), "CERTIFICATE", der, 0o644); err != nil {
		return err
	}
	return writePEM(filepath.Join(dir, "key.pem"), "EC PRIVATE KEY", kder, 0o600)
}

// proxy terminates TLS and forwards to MediaVault, adding X-Forwarded-For
// (MediaVault honours it from MEDIAVAULT_TRUSTED_PROXIES). Responses are
// flushed at once so the event stream passes.
func proxy(listen, dir, backend string) error {
	u, err := url.Parse(backend)
	if err != nil || u.Host == "" {
		return fmt.Errorf("backend %q: want a URL", backend)
	}
	rp := httputil.NewSingleHostReverseProxy(u)
	rp.FlushInterval = -1
	srv := &http.Server{Addr: listen, Handler: rp, ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
	log.Printf("proxy %s -> %s", listen, backend)
	return srv.ListenAndServeTLS(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"))
}

// mail runs the fake relay on 127.0.0.1 (MediaVault shares this container's
// network namespace), writes its address and CA for MediaVault, and puts the
// code of each message into codes/<recipient> for waitcode.
func mail(dir string) error {
	s, err := mailtest.New(mailtest.Options{})
	if err != nil {
		return err
	}
	codes := filepath.Join(dir, "codes")
	if err := os.MkdirAll(codes, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "smtp-ca.pem"), s.CAPEM, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "smtp-addr"), []byte(s.Addr), 0o644); err != nil {
		return err
	}
	log.Printf("fake relay on %s", s.Addr)
	for {
		m, ok := s.Wait(time.Hour)
		if !ok {
			continue
		}
		code := m.Code()
		for _, to := range m.To {
			if strings.ContainsAny(to, "/\\") || to == "" || to[0] == '.' {
				continue
			}
			tmp := filepath.Join(codes, "."+to)
			if err := os.WriteFile(tmp, []byte(code+"\n"), 0o600); err != nil {
				return err
			}
			if err := os.Rename(tmp, filepath.Join(codes, to)); err != nil {
				return err
			}
			if err := appendLine(filepath.Join(dir, "seen-codes"), code); err != nil {
				return err
			}
			// The recipient only; the code is for the client alone.
			log.Printf("message to %s (TLS %t)", to, m.TLS)
		}
	}
}

// appendLine adds a line to a 0600 file (the codes the relay has seen, so
// the script can check no log holds one without printing them).
func appendLine(path, line string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(line + "\n"); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// waitCode prints the code in file once it appears, then removes the file:
// it feeds `mediavaultctl login --email` through a pipe, never a terminal.
func waitCode(file string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(file)
		if err == nil {
			os.Remove(file)
			_, err = os.Stdout.Write(b)
			return err
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("no code in %s after %s", file, timeout)
}

// reorigin makes a mediavaultctl passkey file claim another server and
// origin: the same key and credential, presented from a page the relying
// party never named.
func reorigin(file, server, origin string) error {
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var k map[string]any
	if err := json.Unmarshal(b, &k); err != nil {
		return err
	}
	a, ok := k["authenticator"].(map[string]any)
	if !ok {
		return errors.New("no authenticator in the file")
	}
	k["server"], a["origin"] = server, origin
	out, err := json.MarshalIndent(k, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(file, out, 0o600)
}

// jsonGet prints one member of the JSON on stdin (strings bare).
func jsonGet(path string) error {
	b, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	if err != nil {
		return err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	for _, p := range strings.Split(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: not an object", p)
		}
		v = m[p]
	}
	if s, ok := v.(string); ok {
		fmt.Println(s)
		return nil
	}
	out, _ := json.Marshal(v)
	fmt.Println(string(out))
	return nil
}
