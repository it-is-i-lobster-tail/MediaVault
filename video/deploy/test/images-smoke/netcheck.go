package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth/oidctest"
)

// issuerCmd serves the e2e fake issuer over TLS at -url, the issuer
// identifier cuemarkd is configured with (cuemarkd wants https off
// loopback). The issuer itself listens on loopback; a reverse proxy
// terminates TLS in front of it. It signs in its default identity
// (subject user-1) on every authorize, so every run is the same user.
func issuerCmd(args []string) error {
	fs := flag.NewFlagSet("issuer", flag.ContinueOnError)
	listen := fs.String("listen", ":8443", "TLS listen address")
	pub := fs.String("url", "", "issuer URL, https://host:port (required)")
	cert := fs.String("cert", "", "PEM certificate chain")
	key := fs.String("key", "", "PEM private key")
	secretFile := fs.String("client-secret-file", "", "file holding the client secret")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *pub == "" || *cert == "" || *key == "" || *secretFile == "" {
		return errors.New("usage: issuer -url URL -cert FILE -key FILE -client-secret-file FILE")
	}
	secret, err := os.ReadFile(*secretFile)
	if err != nil {
		return err
	}
	is := oidctest.New()
	defer is.Close()
	inner, err := url.Parse(is.URL)
	if err != nil {
		return err
	}
	// Discovery and the iss claim use URL; set before the first request.
	is.URL = strings.TrimSuffix(*pub, "/")
	is.ClientSecret = strings.TrimSpace(string(secret))
	proxy := httputil.NewSingleHostReverseProxy(inner)
	logf("issuer %s on %s", is.URL, *listen)
	srv := &http.Server{Addr: *listen, Handler: proxy, ReadHeaderTimeout: 10 * time.Second}
	return srv.ListenAndServeTLS(*cert, *key)
}

// gencertCmd writes ca.crt, tls.crt and tls.key into -out: a throwaway CA
// and a server certificate for -hosts signed by it.
func gencertCmd(args []string) error {
	fs := flag.NewFlagSet("gencert", flag.ContinueOnError)
	out := fs.String("out", "", "directory to write into (required)")
	hosts := fs.String("hosts", "", "comma-separated DNS names (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" || *hosts == "" {
		return errors.New("usage: gencert -out DIR -hosts NAME[,NAME...]")
	}
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "cuemarkd kind test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(48 * time.Hour),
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
	names := strings.Split(*hosts, ",")
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(48 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}
	for name, b := range map[string]*pem.Block{
		"ca.crt":  {Type: "CERTIFICATE", Bytes: caDER},
		"tls.crt": {Type: "CERTIFICATE", Bytes: der},
		"tls.key": {Type: "PRIVATE KEY", Bytes: keyDER},
	} {
		if err := os.WriteFile(filepath.Join(*out, name), pem.EncodeToMemory(b), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// probeCmd runs reachability checks, each WANT:KIND:TARGET with WANT ok or
// blocked and KIND one of
//
//	dns:NAME          the name resolves through the pod's resolver
//	tcp:HOST:PORT     a TCP connection opens
//	http:URL          a GET answers 200
//
// and fails unless every check comes out as wanted. NetworkPolicy drops
// packets, so blocked means exactly that the check timed out within
// -timeout. Any other failure (connection refused, no route, a name that
// does not exist, a status other than 200) is neither ok nor blocked and
// fails the check whatever was wanted: a typo or a stopped target must not
// pass for a policy at work. Every target must be complete (an empty host
// would dial localhost): an incomplete one is a usage error.
func probeCmd(args []string) error {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	timeout := fs.Duration("timeout", 4*time.Second, "time allowed per check")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("usage: probe [-timeout D] WANT:KIND:TARGET [WANT:KIND:TARGET ...]")
	}
	for _, chk := range fs.Args() {
		if _, _, _, err := parseCheck(chk); err != nil {
			return err
		}
	}
	var wrong []string
	for _, chk := range fs.Args() {
		want, kind, target, _ := parseCheck(chk)
		got, detail := outcome(reach(kind, target, *timeout))
		mark := "PASS"
		if got != want {
			mark = "FAIL"
			wrong = append(wrong, chk)
		}
		fmt.Printf("probe: %s want %s, got %s: %s %s%s\n", mark, want, got, kind, target, detail)
	}
	if len(wrong) > 0 {
		return fmt.Errorf("unexpected: %s", strings.Join(wrong, ", "))
	}
	return nil
}

// parseCheck splits and validates WANT:KIND:TARGET.
func parseCheck(chk string) (want, kind, target string, err error) {
	want, rest, ok1 := strings.Cut(chk, ":")
	kind, target, ok2 := strings.Cut(rest, ":")
	if !ok1 || !ok2 || (want != "ok" && want != "blocked") {
		return "", "", "", fmt.Errorf("bad check %q: want WANT:KIND:TARGET with WANT ok or blocked", chk)
	}
	bad := func(why string) error { return fmt.Errorf("bad check %q: %s", chk, why) }
	switch kind {
	case "dns":
		if strings.TrimSpace(target) == "" {
			return "", "", "", bad("empty name")
		}
	case "tcp":
		host, port, err := net.SplitHostPort(target)
		if err != nil || host == "" || port == "" {
			return "", "", "", bad("want HOST:PORT with both parts")
		}
	case "http":
		u, err := url.Parse(target)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return "", "", "", bad("want an http(s) URL with a host")
		}
	default:
		return "", "", "", bad("unknown kind " + kind)
	}
	return want, kind, target, nil
}

// outcome classifies a check's result: ok, blocked (timed out), or error.
func outcome(err error) (got, detail string) {
	if err == nil {
		return "ok", ""
	}
	detail = " (" + oneLine(err.Error(), 160) + ")"
	if timedOut(err) {
		return "blocked", detail
	}
	return "error", detail
}

// timedOut reports whether err is a timeout (what dropped packets give),
// not a refusal or a lookup that got an answer.
func timedOut(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return dnsErr.IsTimeout
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func reach(kind, target string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	switch kind {
	case "dns":
		addrs, err := net.DefaultResolver.LookupHost(ctx, target)
		if err == nil && len(addrs) == 0 {
			err = errors.New("no addresses")
		}
		return err
	case "tcp":
		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", target)
		if err != nil {
			return err
		}
		return conn.Close()
	case "http":
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("status %s", resp.Status)
		}
		return nil
	}
	return fmt.Errorf("unknown check kind %q", kind)
}

// listenCmd answers 200 to every request on ADDR, forever.
func listenCmd(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: listen ADDR")
	}
	srv := &http.Server{Addr: args[0], ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })}
	return srv.ListenAndServe()
}

// lsCmd prints each entry of DIR with its size and mode.
func lsCmd(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: ls DIR")
	}
	ents, err := os.ReadDir(args[0])
	if err != nil {
		return err
	}
	for _, e := range ents {
		fi, err := e.Info()
		if err != nil {
			return err
		}
		fmt.Printf("%s %d %s\n", fi.Mode(), fi.Size(), e.Name())
	}
	return nil
}
