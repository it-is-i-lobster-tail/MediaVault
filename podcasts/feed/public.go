package podfeed

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Version is reported in the public-mode User-Agent. Override it at link time
// with -ldflags "-X neptone/internal/podfeed.Version=1.2.3".
var Version = "0.1.0"

var versionToken = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+_-]{0,31}$`)

func userAgent() string {
	v := Version
	if !versionToken.MatchString(v) {
		v = "dev"
	}
	return "NeptoneD-collector/" + v
}

// Public-mode limits. Upstream hosts are untrusted; everything is bounded.
const (
	publicFeedRedirects  = 5
	publicMediaRedirects = 8 // tracking prefixes (podtrac, chartable, ...) chain several hops
	publicMaxURL         = 4096
)

// publicOptions are the knobs a public fetcher uses. Collect always uses
// defaultPublicOptions; the test-only fields are unexported and cannot be set
// from the registry file, flags or the environment.
type publicOptions struct {
	roots          *x509.CertPool // nil: system/web PKI roots
	feedTimeout    time.Duration  // total time for a feed request chain plus body
	artworkTimeout time.Duration
	mediaTimeout   time.Duration // total time for one enclosure
	headerTimeout  time.Duration
	idleTimeout    time.Duration // longest gap between two reads
	dialTimeout    time.Duration
	minInterval    time.Duration // politeness gap between requests to one host

	// Test-only seams.
	testResolve   func(ctx context.Context, host string, port int) ([]netip.AddrPort, error)
	testAllowAddr func(netip.Addr) bool
}

func defaultPublicOptions() publicOptions {
	return publicOptions{
		feedTimeout:    90 * time.Second,
		artworkTimeout: 2 * time.Minute,
		mediaTimeout:   30 * time.Minute,
		headerTimeout:  20 * time.Second,
		idleTimeout:    30 * time.Second,
		dialTimeout:    10 * time.Second,
		minInterval:    2 * time.Second,
	}
}

var deniedPublic = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/32", "2001:db8::/32", "2002::/16", "3fff::/20", "fc00::/7",
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// publicAddress reports whether a resolved address may be dialed for a public
// source: global unicast only, never private, loopback, link-local, metadata,
// shared-carrier, documentation, NAT64/6to4/Teredo or reserved ranges.
func publicAddress(a netip.Addr) bool {
	if !validAddress(a, false) {
		return false
	}
	for _, p := range deniedPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

func blockedHostName(h string) bool {
	if h == "localhost" || !strings.Contains(h, ".") {
		return true
	}
	for _, s := range []string{".localhost", ".local", ".internal", ".arpa", ".invalid", ".lan", ".home", ".corp", ".intranet"} {
		if strings.HasSuffix(h, s) {
			return true
		}
	}
	return false
}

// publicURL returns a validated copy of u with its host lowercased. Host
// names are case-insensitive and publishers and trackers do write
// "CDN.Example.com"; every public URL (feed, redirect, artwork, enclosure)
// goes through here before it is used.
func publicURL(u *url.URL, ports []int) (*url.URL, error) {
	if u == nil {
		return nil, errors.New("public_https_required")
	}
	c := *u
	c.Host = strings.ToLower(c.Host)
	if e := validatePublicURL(&c, ports); e != nil {
		return nil, e
	}
	return &c, nil
}

// numericLabel matches a label an IPv4 parser could read as a number in
// decimal, octal or hex (127, 0177, 0x7f, 0x).
var numericLabel = regexp.MustCompile(`^(0x[0-9a-f]*|[0-9]+)$`)

// numericHost refuses names such as 127.1, 0x7f.0.0.1 or 0177.0.0.1 that
// some resolvers and libraries turn into addresses. No real TLD is numeric.
// The dial-time check stays the real control; this is defence in depth.
func numericHost(h string) bool {
	labels := strings.Split(h, ".")
	return numericLabel.MatchString(labels[len(labels)-1])
}

// validatePublicURL checks one URL (configured feed, enclosure, artwork or
// redirect hop). It never rewrites the query; the fragment is never sent.
func validatePublicURL(u *url.URL, ports []int) error {
	if u == nil || u.Scheme != "https" {
		return errors.New("public_https_required")
	}
	if u.User != nil {
		return errors.New("public_userinfo_forbidden")
	}
	if u.Opaque != "" || u.Host == "" || len(u.String()) > publicMaxURL || strings.ContainsAny(u.Path, "\\\x00\r\n") || strings.ContainsAny(u.RawQuery, "\x00\r\n") {
		return errors.New("public_url_invalid")
	}
	h := u.Hostname()
	if h != strings.ToLower(h) || !hostname.MatchString(h) || strings.Contains(h, "..") {
		return errors.New("public_host_invalid")
	}
	if _, e := netip.ParseAddr(h); e == nil || net.ParseIP(h) != nil {
		return errors.New("public_ip_literal_forbidden")
	}
	if blockedHostName(h) || numericHost(h) {
		return errors.New("public_host_invalid")
	}
	if p := u.Port(); p != "" {
		n, e := strconv.Atoi(p)
		if e != nil || strconv.Itoa(n) != p || !portAllowed(n, ports) {
			return errors.New("public_port_forbidden")
		}
	}
	return nil
}

func portAllowed(n int, ports []int) bool {
	if n == 443 {
		return true
	}
	for _, p := range ports {
		if p == n {
			return true
		}
	}
	return false
}

func urlPort(u *url.URL) int {
	if p := u.Port(); p != "" {
		n, _ := strconv.Atoi(p)
		return n
	}
	return 443
}

// hostLimiter spaces requests to each host and remembers Retry-After backoff
// for the rest of the run. Durable backoff lives in the source checkpoint and
// the per-episode ledger.
type hostLimiter struct {
	mu      sync.Mutex
	next    map[string]time.Time
	backoff map[string]time.Time
	gap     time.Duration
}

func newHostLimiter(gap time.Duration) *hostLimiter {
	return &hostLimiter{next: map[string]time.Time{}, backoff: map[string]time.Time{}, gap: gap}
}

func (l *hostLimiter) wait(ctx context.Context, host string) error {
	l.mu.Lock()
	now := time.Now()
	if until := l.backoff[host]; until.After(now) {
		l.mu.Unlock()
		return fetchError{code: "source_backoff", retry: until}
	}
	at := l.next[host]
	if at.Before(now) {
		at = now
	}
	l.next[host] = at.Add(l.gap)
	l.mu.Unlock()
	if d := time.Until(at); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return fetchUnavailable
		case <-t.C:
		}
	}
	// Re-anchor on the actual release time, so a late wake-up (a loaded
	// node) can never let the following request start less than gap later.
	l.mu.Lock()
	if n := time.Now().Add(l.gap); n.After(l.next[host]) {
		l.next[host] = n
	}
	l.mu.Unlock()
	return nil
}

func (l *hostLimiter) defer_(host string, until time.Time) {
	if until.IsZero() {
		until = time.Now().Add(5 * time.Minute)
	}
	l.mu.Lock()
	if until.After(l.backoff[host]) {
		l.backoff[host] = until
	}
	l.mu.Unlock()
}

// publicFetcher fetches a public source with standard web PKI TLS and no
// credentials of any kind.
type publicFetcher struct {
	source  string
	ports   []int
	opts    publicOptions
	client  *http.Client
	limiter *hostLimiter
	report  *runReport
}

type idleConn struct {
	net.Conn
	idle time.Duration
}

func (c idleConn) Read(p []byte) (int, error) {
	if e := c.SetReadDeadline(time.Now().Add(c.idle)); e != nil {
		return 0, e
	}
	return c.Conn.Read(p)
}

func newPublicFetcher(src Source, opts publicOptions, limiter *hostLimiter, report *runReport) *publicFetcher {
	f := &publicFetcher{source: src.ID, ports: append([]int(nil), src.AllowPorts...), opts: opts, limiter: limiter, report: report}
	allow := func(a netip.Addr) bool {
		return publicAddress(a) || opts.testAllowAddr != nil && opts.testAllowAddr(a)
	}
	dialer := &net.Dialer{
		Timeout: opts.dialTimeout,
		// Authoritative check at connect time, after any DNS answer, so a
		// rebinding resolver cannot steer a connection to an internal address.
		ControlContext: func(_ context.Context, network, address string, _ syscall.RawConn) error {
			ap, e := netip.ParseAddrPort(address)
			if e != nil || (network != "tcp4" && network != "tcp6") || !allow(ap.Addr().Unmap()) || ap.Addr().Is4In6() {
				return errors.New("public_address_forbidden")
			}
			return nil
		},
	}
	resolve := opts.testResolve
	if resolve == nil {
		resolve = func(ctx context.Context, host string, port int) ([]netip.AddrPort, error) {
			addrs, e := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if e != nil {
				return nil, e
			}
			out := make([]netip.AddrPort, 0, len(addrs))
			for _, a := range addrs {
				out = append(out, netip.AddrPortFrom(a, uint16(port)))
			}
			return out, nil
		}
	}
	tr := &http.Transport{
		Proxy:                  nil, // never an ambient proxy
		DisableKeepAlives:      true,
		DisableCompression:     true,
		ForceAttemptHTTP2:      false,
		TLSNextProto:           map[string]func(string, *tls.Conn) http.RoundTripper{},
		MaxResponseHeaderBytes: 32 << 10,
		ResponseHeaderTimeout:  opts.headerTimeout,
		TLSHandshakeTimeout:    opts.dialTimeout,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    opts.roots,
			// Hybrid PQ first so capable hosts negotiate it; classical fallbacks after.
			CurvePreferences:       []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256, tls.CurveP384},
			SessionTicketsDisabled: true,
			NextProtos:             []string{"http/1.1"},
			// No Certificates and no GetClientCertificate: a certificate request
			// from the server is answered with an empty certificate list.
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, ps, e := net.SplitHostPort(addr)
			if e != nil || network != "tcp" {
				return nil, errors.New("public_dial_invalid")
			}
			port, e := strconv.Atoi(ps)
			if e != nil || !portAllowed(port, f.ports) || blockedHostName(host) {
				return nil, errors.New("public_port_forbidden")
			}
			ctx, cancel := context.WithTimeout(ctx, opts.dialTimeout)
			defer cancel()
			targets, e := resolve(ctx, host, port)
			if e != nil || len(targets) == 0 {
				return nil, errors.New("public_dns_failed")
			}
			last := errors.New("public_address_forbidden")
			tried := 0
			// Forbidden answers are skipped without using up an attempt, so a
			// DNS reply padded with internal addresses cannot crowd out the
			// public ones. ControlContext still re-checks every address that is
			// dialed, and the loop fails closed when nothing allowed remains.
			for i, t := range targets {
				if i >= 64 || tried >= 4 {
					break
				}
				if !allow(t.Addr().Unmap()) || t.Addr().Is4In6() {
					continue
				}
				tried++
				nw := "tcp4"
				if t.Addr().Is6() {
					nw = "tcp6"
				}
				c, e := dialer.DialContext(ctx, nw, t.String())
				if e == nil {
					return idleConn{c, opts.idleTimeout}, nil
				}
				last = e
			}
			return nil, last
		},
	}
	f.client = &http.Client{
		Transport: tr,
		Jar:       nil, // cookies are never stored or sent
		// Redirects are followed by hand so every hop is re-validated and no
		// Referer, cookie or auth header can be carried over.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return f
}

type cancelBody struct {
	io.Reader
	body   io.Closer
	ctx    context.Context
	cancel context.CancelFunc
}

// Read never reports a clean end once the request's deadline or caller has
// ended it. Cancelling closes the connection with a TLS close_notify; a
// server that answers by finishing its chunked stream gets the terminator
// to us before the socket closes, and a body cut off by the total deadline
// would then read as complete.
func (c cancelBody) Read(p []byte) (int, error) {
	n, e := c.Reader.Read(p)
	if e == io.EOF {
		if ce := context.Cause(c.ctx); ce != nil {
			return n, ce
		}
	}
	return n, e
}

func (c cancelBody) Close() error { e := c.body.Close(); c.cancel(); return e }

type fetchKind string

const (
	kindFeed    fetchKind = "feed"
	kindArtwork fetchKind = "artwork"
	kindMedia   fetchKind = "enclosure"
)

// do performs a GET with manual, re-validated redirects. Only 200 and 304
// are returned; the caller must close the body.
func (f *publicFetcher) do(ctx context.Context, kind fetchKind, u *url.URL, etag, modified string, hops int, total time.Duration) (*http.Response, error) {
	orig := u
	u, e := publicURL(u, f.ports)
	if e != nil {
		// Recorded, never silent: e.g. an http:// cover or enclosure is skipped.
		rec := fetchRecord{Source: f.source, Kind: string(kind), Error: e.Error(), Started: time.Now().Unix()}
		if orig != nil && len(orig.Hostname()) <= 253 {
			rec.Host = strings.ToLower(orig.Hostname())
		}
		f.report.add(rec)
		return nil, e
	}
	ctx, cancel := context.WithTimeout(ctx, total)
	done := false
	defer func() {
		if !done {
			cancel()
		}
	}()
	cur := *u
	cur.Fragment, cur.RawFragment = "", ""
	for hop := 0; ; hop++ {
		host := cur.Hostname()
		rec := fetchRecord{Source: f.source, Kind: string(kind), Host: host, Hop: hop, Started: time.Now().Unix()}
		if e := f.limiter.wait(ctx, host); e != nil {
			rec.Error = e.Error()
			f.report.add(rec)
			return nil, e
		}
		req, e := http.NewRequestWithContext(ctx, http.MethodGet, cur.String(), nil)
		if e != nil {
			return nil, errors.New("public_url_invalid")
		}
		// The complete header set. Nothing else is ever added.
		req.Header = http.Header{}
		req.Header.Set("User-Agent", userAgent())
		req.Header.Set("Accept-Encoding", "identity")
		switch kind {
		case kindFeed:
			req.Header.Set("Accept", "application/rss+xml, application/xml;q=0.9, text/xml;q=0.8")
			if etag != "" {
				req.Header.Set("If-None-Match", etag)
			}
			if modified != "" {
				req.Header.Set("If-Modified-Since", modified)
			}
		case kindArtwork:
			req.Header.Set("Accept", "image/jpeg, image/png")
		default:
			req.Header.Set("Accept", "audio/mpeg, audio/mp4, audio/*;q=0.9")
		}
		resp, e := f.client.Do(req)
		if e != nil {
			rec.Error = "source_unavailable"
			if ctx.Err() != nil {
				rec.Error = "source_timeout"
			}
			f.report.add(rec)
			return nil, fetchUnavailable
		}
		rec.Status = resp.StatusCode
		if resp.TLS != nil {
			rec.TLSVersion = tls.VersionName(resp.TLS.Version)
			rec.Group = resp.TLS.CurveID.String()
		}
		rec.Declared = resp.ContentLength
		switch resp.StatusCode {
		case 301, 302, 303, 307, 308:
			resp.Body.Close()
			loc := resp.Header.Values("Location")
			if len(loc) != 1 || len(loc[0]) > publicMaxURL {
				rec.Error = "redirect_invalid"
				f.report.add(rec)
				return nil, fetchError{code: "redirect_invalid"}
			}
			next, e := cur.Parse(loc[0])
			if e == nil {
				next, e = publicURL(next, f.ports)
			}
			if e != nil {
				rec.Error = "redirect_refused:" + e.Error()
				f.report.add(rec)
				return nil, fetchError{code: "redirect_refused"}
			}
			if hop+1 > hops {
				rec.Error = "redirect_limit"
				f.report.add(rec)
				return nil, fetchError{code: "redirect_limit"}
			}
			f.report.add(rec)
			cur = *next
			cur.Fragment, cur.RawFragment = "", ""
			continue
		case 200, 304:
			if ce := resp.Header.Get("Content-Encoding"); ce != "" && !strings.EqualFold(ce, "identity") {
				resp.Body.Close()
				rec.Error = "content_encoding_unsupported"
				f.report.add(rec)
				return nil, errors.New("content_encoding_unsupported")
			}
			f.report.add(rec)
			resp.Body = cancelBody{resp.Body, resp.Body, ctx, cancel}
			done = true
			return resp, nil
		case 429, 503:
			resp.Body.Close()
			retry := retryAfter(resp.Header.Get("Retry-After"))
			f.limiter.defer_(host, retry)
			rec.Error = "source_backoff"
			f.report.add(rec)
			return nil, fetchError{code: "source_backoff", retry: retry}
		case 410:
			resp.Body.Close()
			rec.Error = "source_removed"
			f.report.add(rec)
			return nil, fetchError{code: "source_removed", paused: kind == kindFeed}
		default:
			resp.Body.Close()
			rec.Error = "unexpected_source_status"
			f.report.add(rec)
			return nil, fetchError{code: "unexpected_source_status"}
		}
	}
}

func mediaType(h string) string {
	t, _, e := mime.ParseMediaType(h)
	if e != nil {
		return ""
	}
	return strings.ToLower(t)
}

// sniff reads the first bytes, applies check(declared, sniffed), and restores
// the body. A short body is fine: the sniff sees what there is.
func sniff(resp *http.Response, check func(declared, sniffed string, head []byte) error) error {
	head := make([]byte, 512)
	n := 0
	var e error
	for n < len(head) && e == nil {
		var k int
		k, e = resp.Body.Read(head[n:])
		n += k
	}
	// Only a clean io.EOF means a short body. A truncated chunked body, a
	// deadline or idle cut-off surfaces as io.ErrUnexpectedEOF or another
	// error and must fail the fetch, never pass as a complete short file.
	clean := errors.Is(e, io.EOF) && !errors.Is(e, io.ErrUnexpectedEOF)
	if e != nil && !clean {
		return fetchUnavailable
	}
	head = head[:n]
	if e := check(mediaType(resp.Header.Get("Content-Type")), http.DetectContentType(head), head); e != nil {
		return e
	}
	var rest io.Reader = resp.Body
	if clean {
		rest = eofReader{}
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), rest), resp.Body}
	return nil
}

type eofReader struct{}

func (eofReader) Read([]byte) (int, error) { return 0, io.EOF }

func feedTypeCheck(declared, sniffed string, head []byte) error {
	switch declared {
	case "", "application/rss+xml", "application/xml", "text/xml", "application/atom+xml", "text/plain", "application/octet-stream", "application/x-rss+xml":
	default:
		return errors.New("feed_content_type")
	}
	trimmed := bytes.TrimLeft(bytes.TrimPrefix(head, []byte("\xef\xbb\xbf")), " \t\r\n")
	if len(trimmed) == 0 || trimmed[0] != '<' || strings.HasPrefix(sniffed, "text/html") || !(strings.HasPrefix(sniffed, "text/") || sniffed == "application/octet-stream") {
		return errors.New("feed_content_sniff")
	}
	return nil
}

func mediaTypeCheck(declared, sniffed string, _ []byte) error {
	switch {
	case strings.HasPrefix(declared, "audio/"), declared == "video/mp4", declared == "", declared == "application/octet-stream", declared == "binary/octet-stream", declared == "application/x-download", declared == "application/download":
	default:
		return errors.New("enclosure_content_type")
	}
	// The inspector (ffprobe) makes the real decision; this only refuses
	// bodies that are clearly not audio, such as an HTML error page.
	if !(strings.HasPrefix(sniffed, "audio/") || sniffed == "video/mp4" || sniffed == "application/octet-stream") {
		return errors.New("enclosure_content_sniff")
	}
	return nil
}

func artworkTypeCheck(declared, sniffed string, _ []byte) error {
	switch declared {
	case "image/jpg", "image/pjpeg":
		declared = "image/jpeg" // common non-standard spellings
	case "image/x-png":
		declared = "image/png"
	}
	if sniffed != "image/jpeg" && sniffed != "image/png" {
		return errors.New("artwork_content_sniff")
	}
	if declared != "" && declared != "application/octet-stream" && declared != sniffed {
		return errors.New("artwork_content_type")
	}
	return nil
}

func (f *publicFetcher) getFeed(ctx context.Context, u *url.URL, etag, modified string) (*http.Response, error) {
	resp, e := f.do(ctx, kindFeed, u, etag, modified, publicFeedRedirects, f.opts.feedTimeout)
	if e != nil {
		return nil, e
	}
	if resp.StatusCode == 304 {
		return resp, nil
	}
	if resp.ContentLength > MaxFeed {
		resp.Body.Close()
		return nil, errors.New("feed_size_limit")
	}
	if e = sniff(resp, feedTypeCheck); e != nil {
		resp.Body.Close()
		return nil, e
	}
	return resp, nil
}

func (f *publicFetcher) mediaAllowed(u *url.URL) bool {
	_, e := publicURL(u, f.ports)
	return e == nil
}

func (f *publicFetcher) getMedia(ctx context.Context, u *url.URL) (*http.Response, error) {
	resp, e := f.do(ctx, kindMedia, u, "", "", publicMediaRedirects, f.opts.mediaTimeout)
	if e != nil {
		return nil, e
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
		return nil, errors.New("unexpected_source_status")
	}
	if e = sniff(resp, mediaTypeCheck); e != nil {
		resp.Body.Close()
		return nil, e
	}
	return resp, nil
}

func (f *publicFetcher) getArtwork(ctx context.Context, u *url.URL) (*http.Response, error) {
	resp, e := f.do(ctx, kindArtwork, u, "", "", publicFeedRedirects, f.opts.artworkTimeout)
	if e != nil {
		return nil, e
	}
	if resp.StatusCode != 200 || resp.ContentLength > MaxArtwork {
		resp.Body.Close()
		return nil, errors.New("artwork_size_limit")
	}
	if e = sniff(resp, artworkTypeCheck); e != nil {
		resp.Body.Close()
		return nil, e
	}
	return resp, nil
}

func (f *publicFetcher) artworkEnabled() bool { return true }

func sniffFile(name string) string {
	f, e := os.Open(name)
	if e != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	return http.DetectContentType(head[:n])
}
