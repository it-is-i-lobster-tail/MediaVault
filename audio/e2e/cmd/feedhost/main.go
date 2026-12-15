//go:build neptone_system

// Command feedhost is the system tests' controllable podcast publisher. It
// runs on the compose network (e2e.compose.yaml) and serves whatever the
// tests describe in DIR/routes.json:
//
//   - a strict listener: TLS 1.3, X25519MLKEM768 only, an ML-DSA-65 server
//     certificate for feeds.systest.test, and a required collector client
//     certificate (urn:neptone:collector:*) under DIR/tls/collector-ca.pem;
//   - a classical listener (ECDSA P-256 certificate, TLS 1.2+) the strict
//     collector must refuse;
//   - a plain HTTP listener.
//
// Each route can delay headers, trickle the body, pad it past a size cap,
// redirect, or answer any status. Every request is appended to
// DIR/requests.jsonl (path, listener, client identity, whether cookies,
// credentials or Referer arrived) so the tests can assert what the
// collector did and did not fetch.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"flag"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type route struct {
	File          string            `json:"file"`
	Body          string            `json:"body"`
	Type          string            `json:"type"`
	Status        int               `json:"status"`
	Redirect      string            `json:"redirect"`
	Headers       map[string]string `json:"headers"`
	HeaderDelayMS int               `json:"header_delay_ms"`
	BodyDelayMS   int               `json:"body_delay_ms"`
	Chunk         int               `json:"chunk"`
	PadBytes      int64             `json:"pad_bytes"`
	ETag          string            `json:"etag"`
}

var (
	dir   string
	logMu sync.Mutex
)

func main() {
	flag.StringVar(&dir, "dir", "/feeds", "feed directory")
	strict := flag.String("strict", ":8443", "strict mTLS listen address")
	classical := flag.String("classical", ":8444", "classical TLS listen address")
	plain := flag.String("plain", ":8080", "plain HTTP listen address")
	flag.Parse()
	go serve("plain", *plain, nil)
	go serve("classical", *classical, classicalConfig())
	for {
		cfg, e := strictConfig()
		if e == nil {
			serve("strict", *strict, cfg)
			return
		}
		log.Printf("feedhost: strict credentials not ready (%v); retrying", e)
		time.Sleep(2 * time.Second)
	}
}

func serve(name, addr string, cfg *tls.Config) {
	srv := &http.Server{Addr: addr, Handler: handler(name), ReadHeaderTimeout: 10 * time.Second, TLSConfig: cfg}
	log.Printf("feedhost: %s listener on %s", name, addr)
	raw, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatal(err)
	}
	var ln net.Listener = acceptLog{raw, name}
	if cfg != nil {
		ln = tls.NewListener(ln, cfg)
	}
	e := srv.Serve(ln)
	log.Fatalf("feedhost: %s: %v", name, e)
}

func strictConfig() (*tls.Config, error) {
	cert, e := tls.LoadX509KeyPair(filepath.Join(dir, "tls", "server-cert.pem"), filepath.Join(dir, "tls", "server-key.pem"))
	if e != nil {
		return nil, e
	}
	cert.SupportedSignatureAlgorithms = []tls.SignatureScheme{tls.MLDSA65}
	caPEM, e := os.ReadFile(filepath.Join(dir, "tls", "collector-ca.pem"))
	if e != nil {
		return nil, e
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	return &tls.Config{
		MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
		Certificates:     []tls.Certificate{cert}, SessionTicketsDisabled: true,
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool, NextProtos: []string{"http/1.1"},
	}, nil
}

func classicalConfig() *tls.Config {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "feeds.systest.test"}, DNSNames: []string{"feeds.systest.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(48 * time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, _ := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: k}}, MinVersion: tls.VersionTLS12, ClientAuth: tls.RequestClientCert}
}

// loadRoutes merges DIR/routes.json and DIR/routes.d/*.json (name order,
// later files win). Tests never rewrite a routes file in place, but the
// VM's view of a fresh bind-mounted file can still be momentarily torn, so
// a file that does not parse is re-read a few times.
func loadRoutes() map[string]route {
	files := []string{filepath.Join(dir, "routes.json")}
	extra, _ := filepath.Glob(filepath.Join(dir, "routes.d", "*.json"))
	sort.Strings(extra)
	files = append(files, extra...)
	out := map[string]route{}
	for _, f := range files {
		for try := 0; try < 20; try++ {
			var t struct {
				Routes map[string]route `json:"routes"`
			}
			b, e := os.ReadFile(f)
			if e != nil {
				break
			}
			if json.Unmarshal(b, &t) == nil {
				for k, v := range t.Routes {
					out[k] = v
				}
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	return out
}

func lookup(path string) (route, bool) {
	// A route file written a moment ago may not be visible yet: the VM's
	// view of the bind mount lags the host by up to ~2 s.
	for try := 0; ; try++ {
		rt, ok := loadRoutes()[path]
		if ok || try == 12 {
			return rt, ok
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func handler(listener string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rt, ok := lookup(r.URL.Path)
		status := 404
		if ok {
			status = rt.Status
			if status == 0 {
				status = 200
			}
			if rt.Redirect != "" && status == 200 {
				status = 302
			}
		}
		record(listener, r, status)
		if !ok {
			http.NotFound(w, r)
			return
		}
		if rt.HeaderDelayMS > 0 {
			time.Sleep(time.Duration(rt.HeaderDelayMS) * time.Millisecond)
		}
		for k, v := range rt.Headers {
			w.Header().Set(k, v)
		}
		if rt.ETag != "" {
			w.Header().Set("ETag", rt.ETag)
			if r.Header.Get("If-None-Match") == rt.ETag {
				w.WriteHeader(304)
				return
			}
		}
		if rt.Redirect != "" {
			w.Header().Set("Location", rt.Redirect)
			w.WriteHeader(status)
			return
		}
		var body []byte
		if rt.File != "" {
			b, e := os.ReadFile(filepath.Join(dir, "files", filepath.FromSlash(rt.File)))
			if e != nil {
				http.Error(w, "missing file", 500)
				return
			}
			body = b
		} else {
			body = []byte(rt.Body)
		}
		if rt.Type != "" {
			w.Header().Set("Content-Type", rt.Type)
		}
		if rt.PadBytes == 0 && rt.BodyDelayMS == 0 {
			w.Header().Set("Content-Length", itoa(int64(len(body))))
		}
		w.WriteHeader(status)
		if r.Method == http.MethodHead {
			return
		}
		fl, _ := w.(http.Flusher)
		chunk := rt.Chunk
		if chunk <= 0 {
			chunk = len(body)
		}
		for i := 0; i < len(body); i += chunk {
			end := min(i+chunk, len(body))
			if _, e := w.Write(body[i:end]); e != nil {
				return
			}
			if rt.BodyDelayMS > 0 {
				if fl != nil {
					fl.Flush()
				}
				time.Sleep(time.Duration(rt.BodyDelayMS) * time.Millisecond)
			}
		}
		if rt.PadBytes > 0 {
			pad := []byte(strings.Repeat(" ", 64<<10))
			for n := int64(0); n < rt.PadBytes; n += int64(len(pad)) {
				if _, e := w.Write(pad); e != nil {
					return
				}
			}
		}
	})
}

// acceptLog records every accepted TCP connection (before any TLS), so a
// test can prove a client never connected at all.
type acceptLog struct {
	net.Listener
	name string
}

func (l acceptLog) Accept() (net.Conn, error) {
	c, e := l.Listener.Accept()
	if e == nil {
		host, _, _ := net.SplitHostPort(c.RemoteAddr().String())
		line, _ := json.Marshal(map[string]any{"t": time.Now().UnixMilli(), "event": "accept", "listener": l.name, "remote": host})
		appendLog(line)
	}
	return c, e
}

func appendLog(line []byte) {
	logMu.Lock()
	defer logMu.Unlock()
	f, e := os.OpenFile(filepath.Join(dir, "requests.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if e != nil {
		return
	}
	f.Write(append(line, '\n'))
	f.Close()
}

func itoa(n int64) string { return big.NewInt(n).String() }

func record(listener string, r *http.Request, status int) {
	client := ""
	if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
		for _, u := range r.TLS.PeerCertificates[0].URIs {
			client = u.String()
		}
		if client == "" {
			client = "certificate-without-uri"
		}
	}
	hs := map[string]string{"user-agent": r.Header.Get("User-Agent"), "accept-encoding": r.Header.Get("Accept-Encoding")}
	for _, k := range []string{"Cookie", "Authorization", "Referer", "Proxy-Authorization"} {
		if r.Header.Get(k) != "" {
			hs[strings.ToLower(k)] = "present"
		}
	}
	line, _ := json.Marshal(map[string]any{"t": time.Now().UnixMilli(), "listener": listener, "method": r.Method, "path": r.URL.Path, "client": client, "status": status, "headers": hs})
	appendLog(line)
}
