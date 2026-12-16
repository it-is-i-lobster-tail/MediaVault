// Command pilot is the HTTP client of scripts/transcode-pilot.sh. Unlike
// neptone-player it sends arbitrary request headers (Range, If-Range,
// If-None-Match, Idempotency-Key) and reports the status and response
// headers, which the transcoding pilot needs. It is a test tool only.
//
//	pilot -tls DIR -name localhost -endpoint 127.0.0.1:PORT [-H 'K: V']... [-o FILE] [-max N] METHOD /v1/path
//
// The status line ("HTTP 206") and response headers ("Name: value") go to
// stderr, the body to stdout or -o. A request body is read from stdin for
// POST, PUT and PATCH. HTTP error statuses do not change the exit code.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

type headers []string

func (h *headers) String() string     { return strings.Join(*h, ", ") }
func (h *headers) Set(v string) error { *h = append(*h, v); return nil }

func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, "pilot:", e)
		os.Exit(1)
	}
}

func run() error {
	dir := flag.String("tls", "", "directory with cert.pem, key.pem, client-ca.pem and server-ca.pem")
	name := flag.String("name", "", "server certificate name")
	endpoint := flag.String("endpoint", "", "literal IP:port")
	out := flag.String("o", "", "write the body to this file")
	max := flag.Int64("max", 64<<20, "stop after this many body bytes")
	timeout := flag.Duration("timeout", 60*time.Second, "request timeout")
	var hs headers
	flag.Var(&hs, "H", "request header 'Name: value' (repeatable)")
	flag.Parse()
	if *dir == "" || *name == "" || *endpoint == "" || flag.NArg() != 2 || !strings.HasPrefix(flag.Arg(1), "/v1/") {
		return errors.New("usage: pilot -tls DIR -name NAME -endpoint IP:PORT [-H 'K: V'] [-o FILE] METHOD /v1/path")
	}
	cfg, e := transport.Load(filepath.Join(*dir, "cert.pem"), filepath.Join(*dir, "key.pem"), filepath.Join(*dir, "client-ca.pem"), filepath.Join(*dir, "server-ca.pem"), *name, false)
	if e != nil {
		return e
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{TLSClientConfig: cfg, DisableCompression: true, DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return d.DialContext(ctx, network, *endpoint)
	}}
	defer tr.CloseIdleConnections()
	_, port, _ := net.SplitHostPort(*endpoint)
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	method := strings.ToUpper(flag.Arg(0))
	var body io.Reader
	if method == "POST" || method == "PUT" || method == "PATCH" {
		b, e := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
		if e != nil {
			return e
		}
		body = strings.NewReader(string(b))
	}
	req, e := http.NewRequestWithContext(ctx, method, "https://"+net.JoinHostPort(*name, port)+flag.Arg(1), body)
	if e != nil {
		return e
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, h := range hs {
		k, v, ok := strings.Cut(h, ":")
		if !ok {
			return fmt.Errorf("bad header %q", h)
		}
		req.Header.Set(strings.TrimSpace(k), strings.TrimSpace(v))
	}
	start := time.Now()
	res, e := (&http.Client{Transport: tr}).Do(req)
	if e != nil {
		return e
	}
	defer res.Body.Close()
	fmt.Fprintf(os.Stderr, "HTTP %d\n", res.StatusCode)
	keys := make([]string, 0, len(res.Header))
	for k := range res.Header {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(os.Stderr, "%s: %s\n", k, strings.Join(res.Header[k], ", "))
	}
	var w io.Writer = os.Stdout
	if *out != "" {
		f, e := os.Create(*out)
		if e != nil {
			return e
		}
		defer f.Close()
		w = f
	}
	fw := &firstByte{w: w}
	n, e := io.Copy(fw, io.LimitReader(res.Body, *max))
	if e != nil && n < *max {
		return e
	}
	for k, v := range res.Trailer {
		fmt.Fprintf(os.Stderr, "Trailer-%s: %s\n", k, strings.Join(v, ", "))
	}
	if !fw.at.IsZero() {
		fmt.Fprintf(os.Stderr, "X-Pilot-First-Byte-Ms: %d\n", fw.at.Sub(start).Milliseconds())
	}
	fmt.Fprintf(os.Stderr, "X-Pilot-Body-Bytes: %d\n", n)
	return nil
}

type firstByte struct {
	w  io.Writer
	at time.Time
}

func (f *firstByte) Write(p []byte) (int, error) {
	if f.at.IsZero() && len(p) > 0 {
		f.at = time.Now()
	}
	return f.w.Write(p)
}
