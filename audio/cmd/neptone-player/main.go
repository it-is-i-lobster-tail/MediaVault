// neptone-player is a reference desktop CLI, not a general-purpose HTTP client.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
func run() error {
	dir := flag.String("tls", "", "directory with cert.pem, key.pem, client-ca.pem and server-ca.pem")
	name := flag.String("name", "", "certificate DNS name")
	endpoint := flag.String("endpoint", "", "fixed host:port, preferably a literal IP")
	seek := flag.Float64("seek", 0, "decoder seek in seconds")
	decodeOnly := flag.Bool("decode-only", false, "test a full decode without audio hardware")
	match := flag.String("if-match", "", "current quoted server ETag for PUT")
	create := flag.Bool("create", false, "send If-None-Match: * for first progress update")
	idem := flag.String("idempotency-key", "", "Idempotency-Key (lowercase UUID) for a POST, PUT or DELETE")
	flag.Parse()
	if *dir == "" || *name == "" || *endpoint == "" || flag.NArg() != 2 {
		return errors.New("usage: neptone-player [flags] get|post|put|delete /v1/path OR play TRACK_ID OR play-music MUSIC_TRACK_ID OR resume BOOK_ID OR play-episode EPISODE_ID OR resume-episode EPISODE_ID OR batch -")
	}
	host, port, e := net.SplitHostPort(*endpoint)
	if e != nil || net.ParseIP(host) == nil {
		return errors.New("explicit literal IP:port endpoint required")
	}
	if _, e = strconv.ParseUint(port, 10, 16); e != nil {
		return errors.New("invalid port")
	}
	cfg, e := transport.Load(filepath.Join(*dir, "cert.pem"), filepath.Join(*dir, "key.pem"), filepath.Join(*dir, "client-ca.pem"), filepath.Join(*dir, "server-ca.pem"), *name, false)
	if e != nil {
		return e
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{TLSClientConfig: cfg, TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 20 * time.Second, IdleConnTimeout: 20 * time.Second,
		MaxIdleConns: 2, MaxConnsPerHost: 2, DisableCompression: true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.DialContext(ctx, network, *endpoint)
		},
	}
	defer tr.CloseIdleConnections()
	cl := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	base := "https://" + net.JoinHostPort(*name, port)
	action, path := flag.Arg(0), flag.Arg(1)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if action == "play-episode" || action == "resume-episode" {
		if !opaqueID(path) || *seek < 0 {
			return errors.New("invalid episode ID or seek")
		}
		target := base + "/v1/episodes/" + path + "/audio"
		seconds := *seek
		if action == "resume-episode" {
			lookup, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			req, e := http.NewRequestWithContext(lookup, http.MethodGet, base+"/v1/me/episodes/"+path+"/progress", nil)
			if e != nil {
				return e
			}
			resp, e := cl.Do(req)
			if e != nil {
				return e
			}
			var pos struct {
				Edition string `json:"edition_id"`
				MS      int64  `json:"position_ms"`
			}
			if resp.StatusCode != 200 {
				resp.Body.Close()
				return fmt.Errorf("resume lookup HTTP %d", resp.StatusCode)
			}
			e = json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&pos)
			resp.Body.Close()
			if e != nil || !opaqueID(pos.Edition) || pos.MS < 0 {
				return errors.New("invalid episode resume position")
			}
			target += "?edition=" + pos.Edition
			seconds = float64(pos.MS) / 1000
		}
		return play(ctx, cl, target, seconds, *decodeOnly, "")
	}
	if action == "resume" {
		if len(path) != 32 {
			return errors.New("invalid book ID")
		}
		if _, e := hex.DecodeString(path); e != nil {
			return e
		}
		lookup, cancel := context.WithTimeout(ctx, 30*time.Second)
		req, e := http.NewRequestWithContext(lookup, http.MethodGet, base+"/v1/me/progress/"+path, nil)
		if e != nil {
			cancel()
			return e
		}
		response, e := cl.Do(req)
		if e != nil {
			cancel()
			return e
		}
		var pos struct {
			TrackID  string `json:"track_id"`
			MS       int64  `json:"position_ms"`
			Revision string `json:"media_revision"`
		}
		if response.StatusCode != 200 {
			response.Body.Close()
			cancel()
			return fmt.Errorf("resume lookup HTTP %d", response.StatusCode)
		}
		e = json.NewDecoder(io.LimitReader(response.Body, 8192)).Decode(&pos)
		response.Body.Close()
		cancel()
		if e != nil || pos.MS < 0 || len(pos.TrackID) != 32 || len(pos.Revision) != 64 {
			return errors.New("invalid server resume position")
		}
		if _, e = hex.DecodeString(pos.TrackID); e != nil {
			return e
		}
		return play(ctx, cl, base+"/v1/tracks/"+pos.TrackID+"/audio", float64(pos.MS)/1000, *decodeOnly, strconv.Quote(pos.Revision))
	}

	if action == "play" || action == "play-music" {
		if len(path) != 32 || *seek < 0 {
			return errors.New("invalid track ID or seek")
		}
		if _, e = hex.DecodeString(path); e != nil {
			return e
		}
		route := "/v1/tracks/"
		if action == "play-music" {
			route = "/v1/music/tracks/"
		}
		return play(ctx, cl, base+route+path+"/audio", *seek, *decodeOnly, "")
	}
	if action == "batch" {
		if path != "-" {
			return errors.New("batch reads requests from stdin: batch -")
		}
		return batch(ctx, cl, base, os.Stdin, os.Stdout)
	}
	u, e := url.Parse(path)
	if e != nil || u.IsAbs() || u.Host != "" || !strings.HasPrefix(u.Path, "/v1/") {
		return errors.New("expected a /v1/ path")
	}
	switch action {
	case "get", "head", "post", "put", "patch", "delete":
	default:
		return errors.New("invalid action")
	}
	var body io.Reader
	if action == "post" || action == "put" || action == "patch" {
		b, e := io.ReadAll(io.LimitReader(os.Stdin, 16385))
		if e != nil || len(b) > 16384 {
			return errors.New("could not read bounded request")
		}
		body = strings.NewReader(string(b))
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, e := http.NewRequestWithContext(ctx, strings.ToUpper(action), base+path, body)
	if e != nil {
		return e
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if *match != "" {
		req.Header.Set("If-Match", *match)
	}
	if *create {
		req.Header.Set("If-None-Match", "*")
	}
	if *idem != "" {
		req.Header.Set("Idempotency-Key", *idem)
	}
	res, e := cl.Do(req)
	if e != nil {
		return e
	}
	defer res.Body.Close()
	if tag := res.Header.Get("ETag"); tag != "" {
		fmt.Fprintln(os.Stderr, "ETag:", tag)
	}
	if res.Header.Get("Idempotent-Replayed") == "true" {
		fmt.Fprintln(os.Stderr, "Idempotent-Replayed: true")
	}
	if _, e = io.Copy(os.Stdout, io.LimitReader(res.Body, 16<<20)); e != nil {
		return e
	}
	if res.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", res.StatusCode)
	}
	return nil
}

// batchRequest is one line of `batch -` input.
type batchRequest struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Body    json.RawMessage   `json:"body,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// batchHeaders are the request headers a batch line may set.
var batchHeaders = map[string]bool{"If-Match": true, "If-None-Match": true, "Idempotency-Key": true, "Range": true}

// batch runs JSON request lines from in over one kept-alive connection and
// writes one JSON result line per request: {"status","etag","replayed","body"}.
// Scripts use it instead of one process (and one TLS handshake) per call,
// which the server's new-connection rate limit would otherwise refuse.
func batch(ctx context.Context, cl *http.Client, base string, in io.Reader, out io.Writer) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 64<<10)
	enc := json.NewEncoder(out)
	failed := 0
	for n := 0; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if n >= 1000 {
			return errors.New("batch: at most 1000 requests")
		}
		var q batchRequest
		if e := json.Unmarshal([]byte(line), &q); e != nil {
			return fmt.Errorf("batch line %d: %v", n+1, e)
		}
		u, e := url.Parse(q.Path)
		m := strings.ToUpper(q.Method)
		if e != nil || u.IsAbs() || u.Host != "" || !strings.HasPrefix(u.Path, "/v1/") || !slices.Contains([]string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE"}, m) {
			return fmt.Errorf("batch line %d: method and /v1/ path required", n+1)
		}
		var body io.Reader
		if len(q.Body) > 0 {
			body = bytes.NewReader(q.Body)
		}
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		req, e := http.NewRequestWithContext(rctx, m, base+q.Path, body)
		if e != nil {
			cancel()
			return e
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range q.Headers {
			if !batchHeaders[http.CanonicalHeaderKey(k)] {
				cancel()
				return fmt.Errorf("batch line %d: header %s not allowed", n+1, k)
			}
			req.Header.Set(k, v)
		}
		res, e := cl.Do(req)
		if e != nil {
			cancel()
			return e
		}
		raw, e := io.ReadAll(io.LimitReader(res.Body, 16<<20))
		res.Body.Close()
		cancel()
		if e != nil {
			return e
		}
		r := map[string]any{"status": res.StatusCode, "etag": res.Header.Get("ETag"), "replayed": res.Header.Get("Idempotent-Replayed") == "true"}
		if json.Valid(raw) {
			r["body"] = json.RawMessage(raw)
		} else {
			r["body_bytes"] = len(raw)
		}
		if e = enc.Encode(r); e != nil {
			return e
		}
		if res.StatusCode >= 500 {
			failed++
		}
	}
	if e := sc.Err(); e != nil {
		return e
	}
	if failed > 0 {
		return fmt.Errorf("batch: %d server errors", failed)
	}
	return nil
}

func play(ctx context.Context, cl *http.Client, target string, seek float64, decode bool, etag string) error {
	digest := sha256.New()
	f, e := os.CreateTemp("", "neptone-decoder-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	defer f.Close()
	var length int64 = -1
	const max = 1 << 30
	const block = 4 << 20
	var offset int64
	for length < 0 || offset < length {
		end := offset + block - 1
		if length >= 0 && end >= length {
			end = length - 1
		}
		sub, cancel := context.WithTimeout(ctx, 60*time.Second)
		req, e := http.NewRequestWithContext(sub, http.MethodGet, target, nil)
		if e != nil {
			cancel()
			return e
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, end))
		if etag != "" {
			req.Header.Set("If-Range", etag)
		}
		res, e := cl.Do(req)
		if e != nil {
			cancel()
			return e
		}
		v := res.Header.Get("ETag")
		var lo, hi, total int64
		n, pe := fmt.Sscanf(res.Header.Get("Content-Range"), "bytes %d-%d/%d", &lo, &hi, &total)
		if res.StatusCode != 206 || pe != nil || n != 3 || lo != offset || hi < lo || hi > end || total <= hi || total > max || res.ContentLength != hi-lo+1 || len(v) != 66 || v[0] != '"' || v[65] != '"' || (etag != "" && etag != v) || (length >= 0 && length != total) {
			res.Body.Close()
			cancel()
			return errors.New("unexpected media status, revision, byte range or file length")
		}
		if _, e = hex.DecodeString(v[1:65]); e != nil {
			res.Body.Close()
			cancel()
			return errors.New("invalid media ETag")
		}
		etag = v
		length = total
		got, e := io.Copy(io.MultiWriter(f, digest), io.LimitReader(res.Body, hi-lo+2))
		res.Body.Close()
		cancel()
		if e != nil || got != hi-lo+1 {
			return errors.New("truncated or oversized media range")
		}
		offset += got
	}
	if hex.EncodeToString(digest.Sum(nil)) != etag[1:65] {
		return errors.New("download digest mismatch")
	}
	if e = f.Close(); e != nil {
		return e
	}
	sec := strconv.FormatFloat(seek, 'f', 3, 64)
	program, args := "ffplay", []string{"-hide_banner", "-loglevel", "error", "-protocol_whitelist", "file", "-nodisp", "-autoexit", "-ss", sec, "-i", f.Name()}
	if decode {
		program = "ffmpeg"
		args = []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-xerror", "-protocol_whitelist", "file", "-ss", sec, "-i", f.Name(), "-map", "0:a:0", "-f", "null", "-"}
	}
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func opaqueID(v string) bool {
	if len(v) != 32 {
		return false
	}
	_, e := hex.DecodeString(v)
	return e == nil
}
