//go:build neptone_system

// Command systool is the system tests' operator-side and in-network helper.
//
//	systool feed-pki -feeds DIR -collector DIR
//	    (host) publisher root + server leaf for feeds.systest.test and a
//	    collector root + urn:neptone:collector:systest leaf.
//	systool mint -root listener|operator|issuing -uri URI -out DIR
//	        [-not-before -1h] [-not-after 12h] [-owner UID:GID]
//	    (devtools container, /pki read-only) a client certificate with
//	    arbitrary validity, e.g. already expired, under a stack root.
//	systool rotate-server -name localhost      new server key + leaf in /tls
//	systool rotate-issuing [-days 30]          new issuing intermediate in /tls
//	systool steps -connect api:8444 -name localhost -ca /out/server-ca.pem
//	    (probe container) reads a JSON array of steps on stdin and prints one
//	    JSON result per step: redeem attempts and raw HTTP requests against
//	    the enrollment listener, from the probe's own source address.
package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/enroll"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

func main() {
	if len(os.Args) < 2 {
		fail(errors.New("usage: systool feed-pki|mint|rotate-server|rotate-issuing|steps ..."))
	}
	var e error
	switch os.Args[1] {
	case "feed-pki":
		e = feedPKI(os.Args[2:])
	case "mint":
		e = mint(os.Args[2:])
	case "rotate-server":
		e = rotateServer(os.Args[2:])
	case "rotate-issuing":
		e = rotateIssuing(os.Args[2:])
	case "steps":
		e = steps(os.Args[2:])
	default:
		e = fmt.Errorf("unknown command %q", os.Args[1])
	}
	fail(e)
}

func fail(e error) {
	if e != nil {
		fmt.Fprintln(os.Stderr, "systool:", e)
		os.Exit(1)
	}
}

func pemCert(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func pemKey(k any) []byte {
	b, e := x509.MarshalPKCS8PrivateKey(k)
	if e != nil {
		panic(e)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b})
}

func write(path string, b []byte, mode os.FileMode) error {
	if e := os.MkdirAll(filepath.Dir(path), 0o755); e != nil {
		return e
	}
	tmp := path + ".tmp"
	if e := os.WriteFile(tmp, b, mode); e != nil {
		return e
	}
	return os.Rename(tmp, path)
}

// ---------------------------------------------------------------- feed-pki --

func feedPKI(args []string) error {
	fs := flag.NewFlagSet("feed-pki", flag.ExitOnError)
	feeds := fs.String("feeds", "", "feedhost directory")
	coll := fs.String("collector", "", "collector config directory")
	_ = fs.Parse(args)
	if _, e := os.Stat(filepath.Join(*feeds, "tls", "server-cert.pem")); e == nil {
		return nil
	}
	pubRoot, pubKey, e := transport.NewRoot(transport.RootCN("server"), 0, 30*24*time.Hour)
	if e != nil {
		return e
	}
	collRoot, collKey, e := transport.NewRoot(transport.RootCN("collector"), 0, 30*24*time.Hour)
	if e != nil {
		return e
	}
	sk, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	leaf, e := transport.SignLeaf(pubRoot, pubKey, sk.Public(), true, "feeds.systest.test", 29*24*time.Hour)
	if e != nil {
		return e
	}
	ck, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	cleaf, e := transport.SignLeaf(collRoot, collKey, ck.Public(), false, "urn:neptone:collector:systest", 29*24*time.Hour)
	if e != nil {
		return e
	}
	files := map[string][]byte{
		filepath.Join(*feeds, "tls", "server-cert.pem"):     pemCert(leaf.Raw),
		filepath.Join(*feeds, "tls", "server-key.pem"):      pemKey(sk),
		filepath.Join(*feeds, "tls", "collector-ca.pem"):    pemCert(collRoot.Raw),
		filepath.Join(*coll, "creds", "collector-cert.pem"): pemCert(cleaf.Raw),
		filepath.Join(*coll, "creds", "collector-key.pem"):  pemKey(ck),
		filepath.Join(*coll, "creds", "collector-ca.pem"):   pemCert(collRoot.Raw),
		filepath.Join(*coll, "creds", "publisher-ca.pem"):   pemCert(pubRoot.Raw),
	}
	for p, b := range files {
		// Throwaway test credentials read by containers running as other
		// users: world-readable on purpose, under a git-ignored directory.
		if e := write(p, b, 0o644); e != nil {
			return e
		}
	}
	return nil
}

// -------------------------------------------------------------------- mint --

func loadRootDir(dir string) (*x509.Certificate, crypto.Signer, error) {
	return loadPair(filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca-key.pem"))
}

func loadPair(certPath, keyPath string) (*x509.Certificate, crypto.Signer, error) {
	cb, e := os.ReadFile(certPath)
	if e != nil {
		return nil, nil, e
	}
	b, _ := pem.Decode(cb)
	if b == nil {
		return nil, nil, errors.New(certPath + ": no certificate")
	}
	c, e := x509.ParseCertificate(b.Bytes)
	if e != nil {
		return nil, nil, e
	}
	kb, e := os.ReadFile(keyPath)
	if e != nil {
		return nil, nil, e
	}
	b, _ = pem.Decode(kb)
	if b == nil {
		return nil, nil, errors.New(keyPath + ": no key")
	}
	k, e := x509.ParsePKCS8PrivateKey(b.Bytes)
	if e != nil {
		return nil, nil, e
	}
	s, ok := k.(crypto.Signer)
	if !ok {
		return nil, nil, errors.New("not a signer")
	}
	return c, s, nil
}

func mint(args []string) error {
	fs := flag.NewFlagSet("mint", flag.ExitOnError)
	root := fs.String("root", "listener", "listener|operator|issuing")
	uri := fs.String("uri", "", "URI SAN")
	out := fs.String("out", "", "output directory")
	nb := fs.Duration("not-before", -time.Hour, "notBefore offset from now")
	na := fs.Duration("not-after", 12*time.Hour, "notAfter offset from now")
	keyType := fs.String("key", "mldsa65", "mldsa65|mldsa44|mldsa87|p256")
	owner := fs.String("owner", "", "chown UID:GID")
	_ = fs.Parse(args)
	var parent *x509.Certificate
	var signer crypto.Signer
	var e error
	var chain []*x509.Certificate
	clientCA := ""
	switch *root {
	case "listener", "operator":
		parent, signer, e = loadRootDir("/pki/" + *root + "-ca")
		clientCA = "/pki/" + *root + "-ca/ca.pem"
	case "issuing":
		parent, signer, e = loadPair("/pki/issuing/issuing-ca.pem", "/pki/issuing/issuing-key.pem")
		chain = append(chain, parent)
		clientCA = "/pki/listener-ca/ca.pem"
	default:
		e = fmt.Errorf("unknown root %q", *root)
	}
	if e != nil {
		return e
	}
	var pub crypto.PublicKey
	var priv any
	switch *keyType {
	case "p256":
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		pub, priv = &k.PublicKey, k
	case "mldsa44", "mldsa87":
		params := mldsa.MLDSA44()
		if *keyType == "mldsa87" {
			params = mldsa.MLDSA87()
		}
		k, _ := mldsa.GenerateKey(params)
		pub, priv = k.Public(), k
	default:
		k, _ := mldsa.GenerateKey(mldsa.MLDSA65())
		pub, priv = k.Public(), k
	}
	u, e := url.Parse(*uri)
	if e != nil {
		return e
	}
	now := time.Now()
	tpl := &x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), NotBefore: now.Add(*nb), NotAfter: now.Add(*na), BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, URIs: []*url.URL{u}, SignatureAlgorithm: x509.MLDSA65}
	der, e := x509.CreateCertificate(rand.Reader, tpl, parent, pub, signer)
	if e != nil {
		return e
	}
	leaf, _ := x509.ParseCertificate(der)
	certPEM := pemCert(der)
	for _, c := range chain {
		certPEM = append(certPEM, pemCert(c.Raw)...)
	}
	fp := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	sca, _ := os.ReadFile("/pki/server-ca/ca.pem")
	cca, _ := os.ReadFile(clientCA)
	files := map[string][]byte{"cert.pem": certPEM, "key.pem": pemKey(priv), "fingerprint": []byte(hex.EncodeToString(fp[:]) + "\n"), "server-ca.pem": sca, "client-ca.pem": cca, "uri": []byte(*uri + "\n")}
	for n, b := range files {
		if e := write(filepath.Join(*out, n), b, 0o644); e != nil {
			return e
		}
	}
	if *owner != "" {
		uid, gid, _ := strings.Cut(*owner, ":")
		ui, _ := strconv.Atoi(uid)
		gi, _ := strconv.Atoi(gid)
		_ = filepath.Walk(*out, func(p string, _ os.FileInfo, _ error) error { return os.Lchown(p, ui, gi) })
	}
	fmt.Println(hex.EncodeToString(fp[:]))
	return nil
}

// --------------------------------------------------------------- rotations --

func tlsPut(name string, b []byte, mode os.FileMode) error {
	p := filepath.Join("/tls", name)
	tmp := p + ".tmp"
	if e := os.WriteFile(tmp, b, mode); e != nil {
		return e
	}
	if e := os.Chown(tmp, 65532, 65532); e != nil {
		return e
	}
	return os.Rename(tmp, p)
}

func rotateServer(args []string) error {
	fs := flag.NewFlagSet("rotate-server", flag.ExitOnError)
	name := fs.String("name", "localhost", "server name")
	hours := fs.Int("hours", 168, "validity")
	_ = fs.Parse(args)
	root, key, e := loadRootDir("/pki/server-ca")
	if e != nil {
		return e
	}
	sk, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	leaf, e := transport.SignLeaf(root, key, sk.Public(), true, *name, time.Duration(*hours)*time.Hour)
	if e != nil {
		return e
	}
	if e = tlsPut("key.pem", pemKey(sk), 0o400); e != nil {
		return e
	}
	if e = tlsPut("cert.pem", pemCert(leaf.Raw), 0o444); e != nil {
		return e
	}
	fmt.Printf("%x\n", leaf.SerialNumber)
	return nil
}

func rotateIssuing(args []string) error {
	fs := flag.NewFlagSet("rotate-issuing", flag.ExitOnError)
	days := fs.Int("days", 30, "validity in days")
	part := fs.String("part", "both", "both | key (write the new key, stash the certificate) | cert (install the stashed certificate)")
	stash := fs.String("stash", "/out/issuing-stash", "where -part key keeps the certificate for -part cert")
	_ = fs.Parse(args)
	if *part == "cert" {
		b, e := os.ReadFile(filepath.Join(*stash, "issuing-ca.pem"))
		if e != nil {
			return e
		}
		if e = tlsPut("issuing-ca.pem", b, 0o444); e != nil {
			return e
		}
		fmt.Println(strings.TrimSpace(string(must(os.ReadFile(filepath.Join(*stash, "summary"))))))
		return os.RemoveAll(*stash)
	}
	root, key, e := loadRootDir("/pki/listener-ca")
	if e != nil {
		return e
	}
	c, k, e := transport.NewIssuingIntermediate(root, key, time.Duration(*days)*24*time.Hour)
	if e != nil {
		return e
	}
	summary := fmt.Sprintf("%x %d", c.SerialNumber, c.NotAfter.Unix())
	// Key first, certificate last (docs/enrollment.md).
	if e = tlsPut("issuing-key.pem", pemKey(k), 0o400); e != nil {
		return e
	}
	if *part == "key" {
		if e = write(filepath.Join(*stash, "issuing-ca.pem"), pemCert(c.Raw), 0o600); e != nil {
			return e
		}
		if e = write(filepath.Join(*stash, "summary"), []byte(summary+"\n"), 0o600); e != nil {
			return e
		}
	} else if e = tlsPut("issuing-ca.pem", pemCert(c.Raw), 0o444); e != nil {
		return e
	}
	fmt.Println(summary)
	return nil
}

func must(b []byte, e error) []byte {
	if e != nil {
		fail(e)
	}
	return b
}

// ------------------------------------------------------------------- steps --

type step struct {
	Kind    string            `json:"kind"`             // redeem | http | connect
	QR      string            `json:"qr,omitempty"`     // redeem: payload (pin, code)
	Code    string            `json:"code,omitempty"`   // redeem: override the code sent
	CSR     string            `json:"csr,omitempty"`    // redeem: valid|ecdsa|subject|nochallenge|mismatch
	KeyID   string            `json:"key,omitempty"`    // redeem: reuse a key across steps by name
	Repeat  int               `json:"repeat,omitempty"` // repeat the step
	PauseMS int               `json:"pause_ms,omitempty"`
	Method  string            `json:"method,omitempty"` // http
	Path    string            `json:"path,omitempty"`
	Body    string            `json:"body,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Count   int               `json:"count,omitempty"` // connect: parallel connections
}

type result struct {
	Step     int    `json:"step"`
	Status   int    `json:"status"`
	Code     string `json:"code,omitempty"`
	Error    string `json:"error,omitempty"`
	MS       int64  `json:"ms"`
	DeviceID string `json:"device_id,omitempty"`
	CT       string `json:"content_type,omitempty"`
	Body     string `json:"body,omitempty"`
	OK       int    `json:"ok,omitempty"`
}

func steps(args []string) error {
	fs := flag.NewFlagSet("steps", flag.ExitOnError)
	connect := fs.String("connect", "api:8444", "enrollment listener address")
	name := fs.String("name", "localhost", "server name")
	caPath := fs.String("ca", "/out/server-ca.pem", "server root")
	consoleAddr := fs.String("console", "console:8445", "console listener address")
	consoleCA := fs.String("console-ca", "/out/console/ca.pem", "console CA")
	consoleHost := fs.String("console-host", "localhost:8445", "Host header for console requests")
	_ = fs.Parse(args)
	var list []step
	if e := json.NewDecoder(os.Stdin).Decode(&list); e != nil {
		return e
	}
	caPEM, e := os.ReadFile(*caPath)
	if e != nil {
		return e
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	keys := map[string]*mldsa.PrivateKey{}
	enc := json.NewEncoder(os.Stdout)
	for i, s := range list {
		n := max(1, s.Repeat)
		for j := 0; j < n; j++ {
			start := time.Now()
			var r result
			switch s.Kind {
			case "redeem":
				r = redeemStep(s, *connect, keys)
			case "http":
				r = httpStep(s, *connect, *name, pool)
			case "connect":
				r = connectStep(s, *connect, *name, pool)
			case "console":
				r = consoleStep(s, *consoleAddr, *consoleCA, *consoleHost)
			default:
				r.Error = "unknown step"
			}
			r.Step, r.MS = i, time.Since(start).Milliseconds()
			_ = enc.Encode(r)
			if s.PauseMS > 0 {
				time.Sleep(time.Duration(s.PauseMS) * time.Millisecond)
			}
		}
	}
	return nil
}

func redeemStep(s step, connect string, keys map[string]*mldsa.PrivateKey) result {
	q, e := enroll.ParseQR(s.QR)
	if e != nil {
		return result{Error: "qr: " + e.Error()}
	}
	code := q.Code
	if s.Code != "" {
		code = s.Code
	}
	key := keys[s.KeyID]
	if key == nil {
		key, _ = mldsa.GenerateKey(mldsa.MLDSA65())
		if s.KeyID != "" {
			keys[s.KeyID] = key
		}
	}
	var csrPEM string
	switch s.CSR {
	case "", "valid":
		der, _ := enroll.BuildCSR(key, code)
		csrPEM = enroll.EncodeCSR(der)
	case "mismatch":
		der, _ := enroll.BuildCSR(key, strings.Repeat("a", 34))
		csrPEM = enroll.EncodeCSR(der)
	case "nochallenge":
		der, _ := enroll.BuildCSR(key, "")
		csrPEM = enroll.EncodeCSR(der)
	case "ecdsa":
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		der, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, k)
		csrPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
	case "garbage":
		csrPEM = "-----BEGIN CERTIFICATE REQUEST-----\nAAAA\n-----END CERTIFICATE REQUEST-----\n"
	}
	body, _ := json.Marshal(map[string]string{"code": code, "csr_pem": csrPEM})
	cfg := transport.PinnedEnrollClientConfig(q.ServerName, q.ServerCASHA256, nil)
	st, ct, b, e := post(connect, cfg, "https://"+q.EnrollAddress+"/v1/enrollments/redeem", body, nil, "POST")
	r := result{Status: st, CT: ct}
	if e != nil {
		r.Error = e.Error()
	}
	var p struct {
		Code     string `json:"code"`
		DeviceID string `json:"device_id"`
	}
	_ = json.Unmarshal(b, &p)
	r.Code, r.DeviceID = p.Code, p.DeviceID
	return r
}

func httpStep(s step, connect, name string, pool *x509.CertPool) result {
	cfg := transport.StrictClientConfig(nil, pool, name)
	st, ct, b, e := post(connect, cfg, "https://"+name+s.Path, []byte(s.Body), s.Headers, s.Method)
	r := result{Status: st, CT: ct}
	if e != nil {
		r.Error = e.Error()
	}
	var p struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(b, &p)
	r.Code = p.Code
	if len(b) > 300 {
		b = b[:300]
	}
	r.Body = string(b)
	return r
}

// connectStep opens Count connections at once and counts completed
// handshakes (the per-source concurrent connection budget).
func connectStep(s step, connect, name string, pool *x509.CertPool) result {
	cfg := transport.StrictClientConfig(nil, pool, name)
	type res struct{ ok bool }
	ch := make(chan res, s.Count)
	conns := make(chan net.Conn, s.Count)
	for i := 0; i < s.Count; i++ {
		go func() {
			d := net.Dialer{Timeout: 5 * time.Second}
			c, e := tls.DialWithDialer(&d, "tcp", connect, cfg)
			if e != nil {
				ch <- res{false}
				return
			}
			conns <- c
			ch <- res{true}
		}()
	}
	ok := 0
	for i := 0; i < s.Count; i++ {
		if (<-ch).ok {
			ok++
		}
	}
	close(conns)
	for c := range conns {
		c.Close()
	}
	return result{OK: ok}
}

// consoleStep sends one request to the console (browser-facing TLS: TLS 1.3,
// X25519MLKEM768, P-384 chain from the console CA) with an exact Host.
func consoleStep(s step, addr, caPath, host string) result {
	caPEM, e := os.ReadFile(caPath)
	if e != nil {
		return result{Error: e.Error()}
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	h, _, _ := net.SplitHostPort(host)
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}, RootCAs: pool, ServerName: h}
	st, ct, b, e := post(addr, cfg, "https://"+host+s.Path, []byte(s.Body), s.Headers, s.Method)
	r := result{Status: st, CT: ct}
	if e != nil {
		r.Error = e.Error()
	}
	var p struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(b, &p)
	r.Code = p.Code
	if len(b) > 300 {
		b = b[:300]
	}
	r.Body = string(b)
	return r
}

func post(connect string, cfg *tls.Config, u string, body []byte, headers map[string]string, method string) (int, string, []byte, error) {
	d := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true, Proxy: nil, DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return d.DialContext(ctx, network, connect)
	}}
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if method == "" {
		method = "POST"
	}
	var rd io.Reader
	if len(body) > 0 {
		rd = bytes.NewReader(body)
	}
	req, e := http.NewRequestWithContext(ctx, method, u, rd)
	if e != nil {
		return 0, "", nil, e
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, e := tr.RoundTrip(req)
	if e != nil {
		return 0, "", nil, e
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	return res.StatusCode, res.Header.Get("Content-Type"), b, nil
}
