package podfeed

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/podcasts/collectortls"
)

// ---- lab: classical web-PKI style TLS servers on loopback ----

type labCA struct {
	pool *x509.CertPool
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newLabCA(t *testing.T) *labCA {
	t.Helper()
	k, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "podfeed lab root"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, e := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if e != nil {
		t.Fatal(e)
	}
	c, _ := x509.ParseCertificate(der)
	p := x509.NewCertPool()
	p.AddCert(c)
	return &labCA{p, c, k}
}

func (c *labCA) leaf(t *testing.T, names ...string) tls.Certificate {
	t.Helper()
	k, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		t.Fatal(e)
	}
	n, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{SerialNumber: n, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: names, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, e := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &k.PublicKey, c.key)
	if e != nil {
		t.Fatal(e)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}
}

type lab struct {
	t     *testing.T
	ca    *labCA
	mu    sync.Mutex
	addrs map[string][]netip.AddrPort
}

func newLab(t *testing.T) *lab {
	return &lab{t: t, ca: newLabCA(t), addrs: map[string][]netip.AddrPort{}}
}

// serve starts an HTTPS server for host on 127.0.0.1 and routes host to it.
func (l *lab) serve(host string, h http.Handler, mod ...func(*tls.Config)) *httptest.Server {
	s := httptest.NewUnstartedServer(h)
	s.TLS = &tls.Config{Certificates: []tls.Certificate{l.ca.leaf(l.t, host)}, ClientAuth: tls.RequestClientCert}
	for _, m := range mod {
		m(s.TLS)
	}
	s.StartTLS()
	l.t.Cleanup(s.Close)
	l.route(host, netip.MustParseAddrPort(s.Listener.Addr().String()))
	return s
}

func (l *lab) route(host string, ap ...netip.AddrPort) {
	l.mu.Lock()
	l.addrs[host] = ap
	l.mu.Unlock()
}

func (l *lab) opts() publicOptions {
	o := defaultPublicOptions()
	o.roots = l.ca.pool
	o.minInterval = 0
	o.headerTimeout, o.idleTimeout, o.dialTimeout = 2*time.Second, 2*time.Second, 2*time.Second
	o.feedTimeout, o.artworkTimeout, o.mediaTimeout = 10*time.Second, 10*time.Second, 10*time.Second
	o.testResolve = func(_ context.Context, host string, _ int) ([]netip.AddrPort, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if ap, ok := l.addrs[host]; ok {
			return ap, nil
		}
		return nil, errors.New("nxdomain")
	}
	// Only the exact lab loopback address is permitted, never 127.0.0.2,
	// private or link-local ranges.
	o.testAllowAddr = func(a netip.Addr) bool { return a == netip.MustParseAddr("127.0.0.1") }
	return o
}

func (l *lab) fetcher(src Source, mod ...func(*publicOptions)) *publicFetcher {
	o := l.opts()
	for _, m := range mod {
		m(&o)
	}
	return newPublicFetcher(src, o, newHostLimiter(o.minInterval), &runReport{Version: 1})
}

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, e := url.Parse(s)
	if e != nil {
		t.Fatal(e)
	}
	return u
}

var allowedRequestHeaders = map[string]bool{"User-Agent": true, "Accept": true, "Accept-Encoding": true, "If-None-Match": true, "If-Modified-Since": true, "Connection": true}

// assertClean checks, on the server side, that a request carries no
// credentials, cookies, Referer or client certificate and an unmodified query.
func assertClean(t *testing.T, r *http.Request, wantQuery string) {
	t.Helper()
	for k := range r.Header {
		if !allowedRequestHeaders[k] {
			t.Errorf("unexpected request header %q on %s", k, r.Host)
		}
	}
	for _, k := range []string{"Cookie", "Authorization", "Proxy-Authorization", "Referer", "Origin", "Forwarded", "X-Forwarded-For"} {
		if r.Header.Get(k) != "" {
			t.Errorf("forbidden header %s sent to %s", k, r.Host)
		}
	}
	if got := r.Header.Get("User-Agent"); got != "MediaVault-Podcasts-Collector/"+Version {
		t.Errorf("user agent %q", got)
	}
	if r.TLS == nil || len(r.TLS.PeerCertificates) != 0 {
		t.Errorf("client certificate presented to %s", r.Host)
	}
	if r.URL.RawQuery != wantQuery {
		t.Errorf("query changed: %q want %q", r.URL.RawQuery, wantQuery)
	}
	if r.URL.User != nil || strings.Contains(r.RequestURI, "#") {
		t.Errorf("userinfo or fragment sent")
	}
}

var mp3Body = append([]byte("ID3\x03\x00\x00\x00\x00\x00\x00"), bytes.Repeat([]byte{0xff, 0xfb, 0x90, 0x64}, 1024)...)

func pngBytes(t *testing.T) []byte {
	var b bytes.Buffer
	if e := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 4, 4))); e != nil {
		t.Fatal(e)
	}
	return b.Bytes()
}

const publicFeed = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>Public Show</title>
<itunes:image href="https://img.example.com/cover.png"/>
<item><guid>p1</guid><title>Episode P1</title><pubDate>Mon, 7 Dec 2026 01:30:00 +0000</pubDate>
<enclosure url="https://tracker.example.com/redirect.mp3/cdn.example.com/audio/p1.mp3?id=abc&amp;x=1" length="1" type="audio/mpeg"/></item>
</channel></rss>`

func linuxOnly(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("collector staging requires Linux openat2 confinement")
	}
}

// ---- policy unit tests ----

func TestPublicURLValidation(t *testing.T) {
	ok := []string{"https://feeds.example.com/show.xml", "https://feeds.example.com:443/a?b=c", "https://cdn.example.com/a%20b.mp3", "https://feeds.example.com:8443/x"}
	for _, s := range ok {
		ports := []int(nil)
		if strings.Contains(s, "8443") {
			ports = []int{8443}
		}
		if e := validatePublicURL(mustURL(t, s), ports); e != nil {
			t.Errorf("%s refused: %v", s, e)
		}
	}
	bad := []string{
		"http://feeds.example.com/show.xml", "ftp://feeds.example.com/x", "https://user:pw@feeds.example.com/x", "https://user@feeds.example.com/x",
		"https://feeds.example.com:8443/x", "https://feeds.example.com:0443/x", "https://127.0.0.1/x", "https://[::1]/x", "https://10.0.0.1/x",
		"https://169.254.169.254/latest/meta-data", "https://localhost/x", "https://intranet/x", "https://metadata.google.internal/x",
		"https://printer.local/x", "https://xn--e1a.example.com\\x/", "https:feeds.example.com", "https://" + strings.Repeat("a", 4100) + ".com/",
		"https://kubernetes.default.svc.cluster.local/x", "https://1.1.1.1/x",
	}
	for _, s := range bad {
		u, e := url.Parse(s)
		if e != nil {
			continue // unparseable is refused earlier
		}
		if validatePublicURL(u, nil) == nil {
			t.Errorf("%s accepted", s)
		}
	}
}

func TestPublicAddressPolicy(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "127.0.0.2", "10.0.0.1", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "0.0.0.0", "255.255.255.255", "224.0.0.1", "240.0.0.1", "192.0.2.1", "198.18.0.1",
		"::1", "fe80::1", "fc00::1", "fd00:ec2::254", "::ffff:127.0.0.1", "::ffff:8.8.8.8", "64:ff9b::a00:1", "2002:a00:1::1", "2001::1", "2001:db8::1", "ff02::1", "168.63.129.16"} {
		if publicAddress(netip.MustParseAddr(s)) {
			t.Errorf("%s allowed", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111", "207.241.224.2"} {
		if !publicAddress(netip.MustParseAddr(s)) {
			t.Errorf("%s refused", s)
		}
	}
}

func TestSourceModeValidation(t *testing.T) {
	cases := []struct {
		src Source
		ok  bool
	}{
		{Source{ID: "p", Mode: "public", Feed: "https://feeds.example.com/a.xml"}, true},
		{Source{ID: "p", Mode: "public", Feed: "https://feeds.example.com:8443/a.xml", AllowPorts: []int{8443}}, true},
		{Source{ID: "p", Mode: "public", Feed: "https://feeds.example.com:8443/a.xml"}, false},
		{Source{ID: "p", Mode: "public", Feed: "http://feeds.example.com/a.xml"}, false},
		{Source{ID: "p", Mode: "public", Feed: "https://u:p@feeds.example.com/a.xml"}, false},
		{Source{ID: "p", Mode: "public", Feed: "https://feeds.example.com/a.xml#frag"}, false},
		{Source{ID: "p", Mode: "public", Feed: "https://feeds.example.com/a.xml", FeedOrigin: "edge"}, false},
		{Source{ID: "p", Mode: "public", Feed: "https://feeds.example.com/a.xml", MediaOrigins: []string{"edge"}}, false},
		{Source{ID: "p", Mode: "public", Feed: "https://feeds.example.com/a.xml", AllowPorts: []int{443}}, false},
		{Source{ID: "p", Mode: "public", Feed: "https://feeds.example.com/a.xml", AllowPorts: []int{70000}}, false},
		{Source{ID: "b", Mode: "bundle"}, true},
		{Source{ID: "b", Mode: "bundle", Feed: "https://feeds.example.com/a.xml"}, false},
		{Source{ID: "s", Mode: "relay", Feed: "https://feeds.example.com/a.xml"}, false},
		// Legacy configs without mode are strict: a public-looking source with
		// no qualified origin is still refused.
		{Source{ID: "s", Feed: "https://feeds.example.com/a.xml"}, false},
		{Source{ID: "s", Mode: "strict", Feed: "https://feeds.example.com/a.xml"}, false},
		{Source{ID: "s", Feed: "https://pod.example/feeds/a.xml", FeedOrigin: "edge", MediaOrigins: []string{"edge"}}, true},
		{Source{ID: "s", Feed: "https://pod.example/feeds/a.xml", FeedOrigin: "edge", AllowPorts: []int{8443}}, false},
	}
	origins := map[string]*endpoint{"edge": {registry: Origin{ID: "edge", Host: "pod.example", Port: 443, Prefixes: []string{"/feeds/"}}}}
	for i, c := range cases {
		if e := validateSource(c.src, origins); (e == nil) != c.ok {
			t.Errorf("case %d (%+v): got %v", i, c.src, e)
		}
	}
	var s Source
	if e := strictJSON(strings.NewReader(`{"id":"x","feed":"https://pod.example/feeds/a.xml","feed_origin":"edge","media_origins":["edge"]}`), 4096, &s); e != nil || s.mode() != ModeStrict {
		t.Fatalf("legacy source: %v %q", e, s.mode())
	}
	// The test-only network overrides have no JSON spelling.
	for _, extra := range []string{`"allow_loopback":true`, `"test_allow_addr":"127.0.0.1"`, `"roots":"/tmp/ca.pem"`, `"allow_private":true`} {
		if strictJSON(strings.NewReader(`{"id":"x","mode":"public","feed":"https://a.example.com/f",`+extra+`}`), 4096, &s) == nil {
			t.Errorf("unknown field accepted: %s", extra)
		}
	}
}

// ---- network behaviour ----

func stageDirs(t *testing.T) (stage, state string, req *os.Root) {
	stage, state = t.TempDir(), t.TempDir()
	rq := t.TempDir()
	r, e := os.OpenRoot(rq)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { r.Close() })
	return stage, state, r
}

func TestPublicHappyPathNoCredentials(t *testing.T) {
	linuxOnly(t)
	l := newLab(t)
	cover := pngBytes(t)
	var feedHits, cdnHits atomic.Int64
	l.serve("feeds.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertClean(t, r, "")
		feedHits.Add(1)
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "tracking"})
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		w.Header().Set("ETag", `"v1"`)
		io.WriteString(w, publicFeed)
	}))
	l.serve("tracker.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertClean(t, r, "id=abc&x=1")
		http.SetCookie(w, &http.Cookie{Name: "track", Value: "me", Path: "/"})
		w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
		if r.URL.Path != "/second" {
			// Same-host hop: a cookie jar would replay the cookie here.
			http.Redirect(w, r, "/second?id=abc&x=1", http.StatusFound)
			return
		}
		http.Redirect(w, r, "https://cdn.example.com/audio/p1.mp3?id=abc&x=1#frag", http.StatusFound)
	}))
	l.serve("cdn.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertClean(t, r, "id=abc&x=1")
		cdnHits.Add(1)
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Write(mp3Body)
	}))
	l.serve("img.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertClean(t, r, "")
		w.Header().Set("Content-Type", "image/png")
		w.Write(cover)
	}))
	src := Source{ID: "public-show", Mode: ModePublic, Feed: "https://feeds.example.com/show.xml"}
	f := l.fetcher(src)
	stage, state, req := stageDirs(t)
	if e := atomicJSON(filepath.Join(req.Name()), src.ID+".json", Reservation{Source: src.ID, ID: "r1", Bytes: 1 << 20, Expires: time.Now().Add(time.Hour).Unix()}); e != nil {
		t.Fatal(e)
	}
	st, e := acquireWith(t.Context(), src, f, checkpoint{Resource: src.Feed, Ledger: map[string]Ledger{}}, stage, state, req)
	if e != nil {
		t.Fatal(e)
	}
	k := ItemKey("p1", "")
	if !st.Ledger[k].Acquired || st.Generation != 1 || st.ETag != `"v1"` || st.ArtworkURL == "" {
		t.Fatalf("unexpected checkpoint %+v", st)
	}
	file, e := os.Open(filepath.Join(stage, st.LastBatch, "batch.json"))
	if e != nil {
		t.Fatal(e)
	}
	b, e := readBatch(file, true)
	file.Close()
	if e != nil {
		t.Fatal(e)
	}
	if len(b.Episodes) != 1 || b.Episodes[0].Status != "available" || b.Episodes[0].Digest != hashText(string(mp3Body)) || b.Reservation != "r1" {
		t.Fatalf("unexpected batch %+v", b)
	}
	if b.Artwork == nil || b.Artwork.Type != "image/png" || b.Artwork.Digest != hashText(string(cover)) {
		t.Fatalf("artwork not staged: %+v", b.Artwork)
	}
	if got, _ := os.ReadFile(filepath.Join(stage, b.Artwork.File)); !bytes.Equal(got, cover) {
		t.Fatal("artwork bytes differ")
	}
	if feedHits.Load() != 1 || cdnHits.Load() != 1 {
		t.Fatalf("hits feed=%d cdn=%d", feedHits.Load(), cdnHits.Load())
	}
	seen := map[string]fetchRecord{}
	for _, r := range f.report.snapshot() {
		seen[r.Kind+"@"+r.Host] = r
		if r.TLSVersion != "TLS 1.3" || r.Group != "X25519MLKEM768" {
			t.Errorf("TLS not recorded as hybrid PQ: %+v", r)
		}
	}
	for _, want := range []string{"feed@feeds.example.com", "enclosure@tracker.example.com", "enclosure@cdn.example.com", "artwork@img.example.com"} {
		if _, ok := seen[want]; !ok {
			t.Errorf("run report missing %s: %+v", want, seen)
		}
	}
	if r := seen["enclosure@cdn.example.com"]; r.Hop != 2 || r.Status != 200 {
		t.Errorf("redirect hop not recorded: %+v", r)
	}
}

func TestPublicTLSVersionsAndGroups(t *testing.T) {
	l := newLab(t)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, publicFeed) })
	l.serve("tls12.example.com", h, func(c *tls.Config) { c.MaxVersion = tls.VersionTLS12 })
	l.serve("classical.example.com", h, func(c *tls.Config) { c.CurvePreferences = []tls.CurveID{tls.CurveP256} })
	l.serve("tls11.example.com", h, func(c *tls.Config) { c.MinVersion, c.MaxVersion = tls.VersionTLS10, tls.VersionTLS11 })
	other := newLabCA(t)
	l.serve("untrusted.example.com", h, func(c *tls.Config) { c.Certificates = []tls.Certificate{other.leaf(t, "untrusted.example.com")} })
	l.serve("wrongname.example.com", h, func(c *tls.Config) { c.Certificates = []tls.Certificate{l.ca.leaf(t, "other.example.com")} })
	for _, c := range []struct{ host, version, group string }{
		{"tls12.example.com", "TLS 1.2", ""}, // classical group of the server's choosing
		{"classical.example.com", "TLS 1.3", "CurveP256"},
	} {
		f := l.fetcher(Source{ID: "s"})
		resp, e := f.getFeed(t.Context(), mustURL(t, "https://"+c.host+"/f.xml"), "", "")
		if e != nil {
			t.Fatalf("%s: %v", c.host, e)
		}
		resp.Body.Close()
		r := f.report.snapshot()[0]
		if r.TLSVersion != c.version || r.Group == "" || r.Group == "X25519MLKEM768" && c.version == "TLS 1.2" || c.group != "" && r.Group != c.group {
			t.Errorf("%s recorded %s/%s", c.host, r.TLSVersion, r.Group)
		}
	}
	for _, host := range []string{"tls11.example.com", "untrusted.example.com", "wrongname.example.com"} {
		f := l.fetcher(Source{ID: "s"})
		if resp, e := f.getFeed(t.Context(), mustURL(t, "https://"+host+"/f.xml"), "", ""); e == nil {
			resp.Body.Close()
			t.Errorf("%s accepted", host)
		}
	}
}

func TestPublicConditionalGet(t *testing.T) {
	l := newLab(t)
	var hits atomic.Int64
	modified := "Mon, 07 Dec 2026 01:30:00 GMT"
	l.serve("feeds.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		assertClean(t, r, "")
		if r.Header.Get("If-None-Match") == `"v1"` && r.Header.Get("If-Modified-Since") == modified {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if hits.Load() > 1 {
			t.Errorf("second request lacked validators: %v", r.Header)
		}
		w.Header().Set("ETag", `"v1"`)
		w.Header().Set("Last-Modified", modified)
		w.Header().Set("Content-Type", "text/xml")
		io.WriteString(w, strings.Replace(publicFeed, `<itunes:image href="https://img.example.com/cover.png"/>`, "", 1))
	}))
	src := Source{ID: "cond", Mode: ModePublic, Feed: "https://feeds.example.com/show.xml"}
	stage, state, req := stageDirs(t)
	first, e := acquireWith(t.Context(), src, l.fetcher(src), checkpoint{Resource: src.Feed, Ledger: map[string]Ledger{}}, stage, state, req)
	if e != nil {
		t.Fatal(e)
	}
	if first.ETag != `"v1"` || first.Modified != modified {
		t.Fatalf("validators not stored: %+v", first)
	}
	second, e := acquireWith(t.Context(), src, l.fetcher(src), first, stage, state, req)
	if e != nil {
		t.Fatal(e)
	}
	if hits.Load() != 2 || second.Generation != first.Generation || second.Title != "Public Show" {
		t.Fatalf("304 handling: hits=%d gen %d->%d", hits.Load(), first.Generation, second.Generation)
	}
}

func TestPublicRedirectPolicy(t *testing.T) {
	l := newLab(t)
	var plainHits, privateHits atomic.Int64
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { plainHits.Add(1) }))
	defer plain.Close()
	l.route("plain.example.com", netip.MustParseAddrPort(plain.Listener.Addr().String()))
	// Loopback but not the single permitted lab address: stands in for a
	// rebinding answer pointing at an internal service.
	inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { privateHits.Add(1) }))
	defer inner.Close()
	_, innerPort, _ := net.SplitHostPort(inner.Listener.Addr().String())
	ip, _ := strconv.Atoi(innerPort)
	l.route("rebind.example.com", netip.AddrPortFrom(netip.MustParseAddr("127.0.0.2"), uint16(ip)))
	l.route("intra.example.com", netip.MustParseAddrPort("10.0.0.7:443"))
	l.route("meta.example.com", netip.MustParseAddrPort("169.254.169.254:443"))
	l.route("v6meta.example.com", netip.MustParseAddrPort("[fd00:ec2::254]:443"))
	l.route("mapped.example.com", netip.MustParseAddrPort("[::ffff:127.0.0.1]:443"))
	l.serve("r.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertClean(t, r, r.URL.RawQuery)
		switch {
		case strings.HasPrefix(r.URL.Path, "/hop/"):
			n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/hop/"))
			if n == 0 {
				io.WriteString(w, publicFeed)
				return
			}
			http.Redirect(w, r, "/hop/"+strconv.Itoa(n-1), http.StatusMovedPermanently)
		case r.URL.Path == "/to":
			w.Header().Set("Location", r.URL.Query().Get("u"))
			w.WriteHeader(http.StatusTemporaryRedirect)
		case r.URL.Path == "/nolocation":
			w.WriteHeader(http.StatusFound)
		case r.URL.Path == "/twolocations":
			w.Header().Add("Location", "/hop/0")
			w.Header().Add("Location", "/hop/0")
			w.WriteHeader(http.StatusFound)
		}
	}))
	f := l.fetcher(Source{ID: "s"})
	resp, e := f.getFeed(t.Context(), mustURL(t, "https://r.example.com/hop/5"), "", "")
	if e != nil {
		t.Fatalf("5 redirects should pass: %v", e)
	}
	resp.Body.Close()
	expect := func(target, code string) {
		t.Helper()
		f := l.fetcher(Source{ID: "s"})
		start := time.Now()
		resp, e := f.getFeed(t.Context(), mustURL(t, target), "", "")
		if e == nil {
			resp.Body.Close()
			t.Errorf("%s: followed", target)
			return
		}
		if !strings.Contains(e.Error(), code) {
			t.Errorf("%s: got %v want %s", target, e, code)
		}
		if time.Since(start) > time.Second {
			t.Errorf("%s: refusal took %v (connect attempted?)", target, time.Since(start))
		}
	}
	to := func(u string) string { return "https://r.example.com/to?u=" + url.QueryEscape(u) }
	expect("https://r.example.com/hop/6", "redirect_limit")
	expect(to("http://plain.example.com/feed.xml"), "redirect_refused")
	expect(to("https://127.0.0.1/feed.xml"), "redirect_refused")
	expect(to("https://[::1]/feed.xml"), "redirect_refused")
	expect(to("https://r.example.com:8443/feed.xml"), "redirect_refused")
	expect(to("https://user:pw@r.example.com/hop/0"), "redirect_refused")
	expect(to("https://localhost/feed.xml"), "redirect_refused")
	expect(to("file:///etc/passwd"), "redirect_refused")
	expect(to("https://intra.example.com/feed.xml"), "source_unavailable")
	expect(to("https://meta.example.com/latest/meta-data/"), "source_unavailable")
	expect(to("https://v6meta.example.com/"), "source_unavailable")
	expect(to("https://mapped.example.com/"), "source_unavailable")
	expect(to("https://rebind.example.com/feed.xml"), "source_unavailable")
	expect("https://r.example.com/nolocation", "redirect_invalid")
	expect("https://r.example.com/twolocations", "redirect_invalid")
	if plainHits.Load() != 0 || privateHits.Load() != 0 {
		t.Fatalf("refused targets were contacted: plain=%d private=%d", plainHits.Load(), privateHits.Load())
	}
	// A direct configured URL resolving to a private address is refused too.
	f = l.fetcher(Source{ID: "s"})
	if _, e := f.getFeed(t.Context(), mustURL(t, "https://intra.example.com/feed.xml"), "", ""); e == nil {
		t.Fatal("private feed address dialed")
	}
}

func TestPublicDialControlRefusesForbiddenAddresses(t *testing.T) {
	// Exercise the dialer without the lab allowance: even loopback is refused.
	l := newLab(t)
	srv := l.serve("feeds.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("connected") }))
	_ = srv
	f := l.fetcher(Source{ID: "s"}, func(o *publicOptions) { o.testAllowAddr = nil })
	if _, e := f.getFeed(t.Context(), mustURL(t, "https://feeds.example.com/f.xml"), "", ""); e == nil {
		t.Fatal("loopback dial allowed without test override")
	}
}

func TestPublicSizeLimits(t *testing.T) {
	l := newLab(t)
	big := bytes.Repeat([]byte("x"), MaxFeed+10)
	l.serve("s.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/declared.xml":
			w.Header().Set("Content-Length", strconv.Itoa(MaxFeed+1))
			w.Write(append([]byte("<rss>"), big[:MaxFeed-4]...))
		case "/chunked.xml":
			w.Header().Set("Content-Type", "application/rss+xml")
			w.Write([]byte(`<rss version="2.0"><channel><title>`))
			w.(http.Flusher).Flush()
			w.Write(big)
		case "/audio-declared.mp3":
			w.Header().Set("Content-Length", "5000")
			w.Write(append(mp3Body[:10:10], make([]byte, 4990)...))
		case "/audio-chunked.mp3":
			w.Write(mp3Body[:10])
			w.(http.Flusher).Flush()
			w.Write(make([]byte, 5000))
		case "/audio-short.mp3":
			// Content-Length claims more than is sent; truncated inside the sniff window.
			w.Header().Set("Content-Length", "100000")
			w.Write(mp3Body[:500])
		case "/audio-short-late.mp3":
			// Truncated after the sniff window, so stageBody sees it.
			w.Header().Set("Content-Length", "100000")
			w.Write(mp3Body[:2000])
		case "/cover.png":
			w.Header().Set("Content-Length", strconv.Itoa(MaxArtwork+1))
			w.Write(make([]byte, 1024))
		}
	}))
	f := l.fetcher(Source{ID: "s"})
	if _, e := f.getFeed(t.Context(), mustURL(t, "https://s.example.com/declared.xml"), "", ""); e == nil || e.Error() != "feed_size_limit" {
		t.Errorf("declared oversize feed: %v", e)
	}
	resp, e := f.getFeed(t.Context(), mustURL(t, "https://s.example.com/chunked.xml"), "", "")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = Parse(resp.Body); e == nil || e.Error() != "input_too_large" {
		t.Errorf("chunked oversize feed: %v", e)
	}
	resp.Body.Close()
	dir := t.TempDir()
	for i, c := range []struct {
		path, want string
		max        int64
	}{
		{"/audio-declared.mp3", "audio_size_limit", 1000},
		{"/audio-chunked.mp3", "audio_incomplete", 1000},
		{"/audio-short.mp3", "source_unavailable", 1 << 20},
		{"/audio-short-late.mp3", "audio_incomplete", 1 << 20},
	} {
		_, _, e := stageAudio(t.Context(), f, mustURL(t, "https://s.example.com"+c.path), dir, fmt.Sprint(i), c.max)
		if e == nil || e.Error() != c.want {
			t.Errorf("%s: %v want %s", c.path, e, c.want)
		}
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("partial files left: %v", left)
	}
	if _, e := f.getArtwork(t.Context(), mustURL(t, "https://s.example.com/cover.png")); e == nil {
		t.Error("oversize artwork accepted")
	}
}

// TestPublicSlowServers isolates each cut-off mechanism: the timeout under
// test is short and every other one is 30 s, so only that mechanism can end
// the fetch. Assertions are on the error and on a lower time bound (a timer
// never fires early), not on tight wall-clock margins.
func TestPublicSlowServers(t *testing.T) {
	l := newLab(t)
	prefix := append([]byte(`<rss version="2.0"><channel><title>`), bytes.Repeat([]byte("x"), 600)...)
	l.serve("slow.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/headers" {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		w.Write(prefix) // enough for the sniff, so getFeed returns
		w.(http.Flusher).Flush()
		if r.URL.Path == "/idle" {
			<-r.Context().Done()
			return
		}
		// "/total": a trickle that always makes progress, so the idle timer
		// never fires; only the total deadline can stop it.
		for {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
			if _, e := w.Write([]byte("x")); e != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}))
	const long = 30 * time.Second
	for _, c := range []struct {
		path       string
		set        func(*publicOptions)
		atLeast    time.Duration
		headerFail bool
	}{
		{"/headers", func(o *publicOptions) { o.headerTimeout = 200 * time.Millisecond }, 200 * time.Millisecond, true},
		{"/idle", func(o *publicOptions) { o.idleTimeout = 200 * time.Millisecond }, 200 * time.Millisecond, false},
		{"/total", func(o *publicOptions) { o.feedTimeout = 500 * time.Millisecond }, 500 * time.Millisecond, false},
	} {
		f := l.fetcher(Source{ID: "s"}, func(o *publicOptions) {
			o.headerTimeout, o.idleTimeout, o.feedTimeout = long, long, long
			c.set(o)
		})
		start := time.Now()
		resp, e := f.getFeed(t.Context(), mustURL(t, "https://slow.example.com"+c.path), "", "")
		if c.headerFail {
			if e == nil {
				resp.Body.Close()
				t.Errorf("%s: no error before headers", c.path)
			}
		} else {
			if e != nil {
				t.Fatalf("%s: headers and sniff should succeed: %v", c.path, e)
			}
			var n int64
			n, e = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if e == nil {
				t.Errorf("%s: body ended cleanly after %d bytes; slow server not cut off", c.path, n)
			}
		}
		if d := time.Since(start); d < c.atLeast || d >= long/2 {
			t.Errorf("%s: cut off after %v, want the %v mechanism", c.path, d, c.atLeast)
		}
	}
}

// A server that answers our cancellation by ending its chunked stream
// cleanly must not make a body cut off by the deadline read as complete.
func TestCancelledBodyNeverEndsCleanly(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	b := cancelBody{strings.NewReader("<rss>"), io.NopCloser(nil), ctx, cancel}
	if got, e := io.ReadAll(b); e != nil || string(got) != "<rss>" {
		t.Fatalf("live body: %q %v", got, e)
	}
	ctx, cancel = context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	b = cancelBody{strings.NewReader("<rss>"), io.NopCloser(nil), ctx, cancel}
	if _, e := io.ReadAll(b); !errors.Is(e, context.DeadlineExceeded) {
		t.Fatalf("body after the deadline ended with %v, want the deadline", e)
	}
}

type scriptedBody struct {
	data []byte
	end  error
}

func (b *scriptedBody) Read(p []byte) (int, error) {
	if len(b.data) == 0 {
		return 0, b.end
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	return n, nil
}
func (b *scriptedBody) Close() error { return nil }

// A body cut short (truncated chunked stream, deadline, reset) must never pass
// the sniff as a complete short file; only a clean io.EOF may.
func TestSniffDistinguishesTruncationFromShortBody(t *testing.T) {
	for _, c := range []struct {
		end error
		ok  bool
	}{
		{io.EOF, true},
		{io.ErrUnexpectedEOF, false},
		{context.DeadlineExceeded, false},
		{errors.New("connection reset"), false},
	} {
		resp := &http.Response{Header: http.Header{"Content-Type": {"application/rss+xml"}}, Body: &scriptedBody{[]byte("<rss>"), c.end}}
		e := sniff(resp, feedTypeCheck)
		if (e == nil) != c.ok {
			t.Errorf("end %v: sniff err %v", c.end, e)
			continue
		}
		if e == nil {
			if b, e := io.ReadAll(resp.Body); e != nil || string(b) != "<rss>" {
				t.Errorf("short body replay: %q %v", b, e)
			}
		}
	}
	// After a full 512-byte head, a later truncation still reaches the reader.
	resp := &http.Response{Header: http.Header{}, Body: &scriptedBody{bytes.Repeat([]byte("<"), 600), io.ErrUnexpectedEOF}}
	if e := sniff(resp, feedTypeCheck); e != nil {
		t.Fatal(e)
	}
	if _, e := io.ReadAll(resp.Body); !errors.Is(e, io.ErrUnexpectedEOF) {
		t.Fatalf("truncation after the head was swallowed: %v", e)
	}
}

func TestPublicContentTypes(t *testing.T) {
	l := newLab(t)
	cover := pngBytes(t)
	jpeg := append([]byte{0xff, 0xd8, 0xff, 0xe0}, make([]byte, 64)...)
	html := "<!DOCTYPE html><html><body>login</body></html>"
	l.serve("t.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		typ, body := r.URL.Query().Get("t"), r.URL.Query().Get("b")
		w.Header().Set("Content-Type", typ)
		switch body {
		case "feed":
			io.WriteString(w, publicFeed)
		case "html":
			io.WriteString(w, html)
		case "json":
			io.WriteString(w, `{"rss":1}`)
		case "mp3":
			w.Write(mp3Body)
		case "png":
			w.Write(cover)
		case "jpeg":
			w.Write(jpeg)
		case "svg":
			io.WriteString(w, `<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"><script>x</script></svg>`)
		case "gzip":
			w.Header().Set("Content-Encoding", "gzip")
			w.Write([]byte{0x1f, 0x8b, 0x08, 0, 0, 0, 0, 0})
		}
	}))
	f := l.fetcher(Source{ID: "s"})
	u := func(kind, typ, body string) *url.URL {
		return mustURL(t, "https://t.example.com/"+kind+"?t="+url.QueryEscape(typ)+"&b="+body)
	}
	try := func(get func(context.Context, *url.URL) (*http.Response, error), x *url.URL, ok bool) {
		t.Helper()
		resp, e := get(t.Context(), x)
		if e == nil {
			resp.Body.Close()
		}
		if (e == nil) != ok {
			t.Errorf("%s: err=%v want ok=%v", x.RawQuery, e, ok)
		}
	}
	feed := func(c context.Context, x *url.URL) (*http.Response, error) { return f.getFeed(c, x, "", "") }
	try(feed, u("f", "application/rss+xml", "feed"), true)
	try(feed, u("f", "", "feed"), true)
	try(feed, u("f", "text/plain", "feed"), true)
	try(feed, u("f", "text/html", "feed"), false)
	try(feed, u("f", "application/xml", "html"), false)
	try(feed, u("f", "application/json", "json"), false)
	try(feed, u("f", "application/rss+xml", "json"), false)
	try(feed, u("f", "audio/mpeg", "feed"), false)
	try(feed, u("f", "application/rss+xml", "gzip"), false)
	try(f.getMedia, u("a", "audio/mpeg", "mp3"), true)
	try(f.getMedia, u("a", "application/octet-stream", "mp3"), true)
	try(f.getMedia, u("a", "audio/mpeg", "html"), false)
	try(f.getMedia, u("a", "text/html", "mp3"), false)
	try(f.getMedia, u("a", "audio/mpeg", "png"), false)
	try(f.getMedia, u("a", "audio/mpeg", "feed"), false)
	try(f.getArtwork, u("i", "image/png", "png"), true)
	try(f.getArtwork, u("i", "image/jpeg", "jpeg"), true)
	try(f.getArtwork, u("i", "", "png"), true)
	try(f.getArtwork, u("i", "image/png", "jpeg"), false)
	try(f.getArtwork, u("i", "image/svg+xml", "svg"), false)
	try(f.getArtwork, u("i", "image/png", "svg"), false)
	try(f.getArtwork, u("i", "image/png", "html"), false)
}

func TestPublicRetryAfterAndBackoff(t *testing.T) {
	l := newLab(t)
	var hits atomic.Int64
	date := time.Now().Add(10 * time.Minute).UTC().Format(http.TimeFormat)
	l.serve("busy.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/date" {
			w.Header().Set("Retry-After", date)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	f := l.fetcher(Source{ID: "s"})
	_, e := f.getFeed(t.Context(), mustURL(t, "https://busy.example.com/feed"), "", "")
	var fe fetchError
	if !errors.As(e, &fe) || fe.code != "source_backoff" || time.Until(fe.retry) < 110*time.Second || time.Until(fe.retry) > 130*time.Second {
		t.Fatalf("429: %v %+v", e, fe)
	}
	// The same host is not contacted again during this run.
	if _, e = f.getMedia(t.Context(), mustURL(t, "https://busy.example.com/a.mp3")); !errors.As(e, &fe) || fe.code != "source_backoff" {
		t.Fatalf("backoff not shared: %v", e)
	}
	if hits.Load() != 1 {
		t.Fatalf("host contacted %d times during backoff", hits.Load())
	}
	g := l.fetcher(Source{ID: "s"})
	_, e = g.getFeed(t.Context(), mustURL(t, "https://busy.example.com/date"), "", "")
	if !errors.As(e, &fe) || time.Until(fe.retry) < 9*time.Minute {
		t.Fatalf("503 HTTP-date: %v %+v", e, fe)
	}
}

func TestPublicHostSpacing(t *testing.T) {
	// The limiter is checked where it acts, at request release: a timer never
	// fires early and the next slot is anchored on the actual release time, so
	// releases for one host are at least the gap apart however loaded the box.
	const gap = 100 * time.Millisecond
	l := newHostLimiter(gap)
	var last time.Time
	for i := range 4 {
		if e := l.wait(t.Context(), "polite.example.com"); e != nil {
			t.Fatal(e)
		}
		now := time.Now()
		if i > 0 && now.Sub(last) < gap {
			t.Errorf("release %d only %v after the previous one", i, now.Sub(last))
		}
		last = now
	}
	// Another host is not held back by the first.
	start := time.Now()
	if e := l.wait(t.Context(), "other.example.com"); e != nil || time.Since(start) >= gap {
		t.Errorf("unrelated host delayed: %v %v", time.Since(start), e)
	}
	// A cancelled wait returns promptly with an error.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if e := l.wait(ctx, "polite.example.com"); e == nil {
		t.Error("cancelled wait succeeded")
	}
	// The fetcher uses the limiter for every request it makes.
	lab := newLab(t)
	var hits atomic.Int64
	lab.serve("polite.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		io.WriteString(w, publicFeed)
	}))
	f := lab.fetcher(Source{ID: "s"}, func(o *publicOptions) { o.minInterval = gap })
	begin := time.Now()
	for range 3 {
		resp, e := f.getFeed(t.Context(), mustURL(t, "https://polite.example.com/f"), "", "")
		if e != nil {
			t.Fatal(e)
		}
		resp.Body.Close()
	}
	if hits.Load() != 3 || time.Since(begin) < 2*gap {
		t.Errorf("fetcher not spaced: %d requests in %v", hits.Load(), time.Since(begin))
	}
}

func TestPublicEnclosureLengthLiesAreIgnored(t *testing.T) {
	linuxOnly(t)
	l := newLab(t)
	feed := strings.NewReplacer(`length="1"`, `length="-99999999999999999999"`, `<itunes:image href="https://img.example.com/cover.png"/>`, "").Replace(publicFeed)
	feed = strings.Replace(feed, "https://tracker.example.com/redirect.mp3/cdn.example.com/audio/p1.mp3?id=abc&amp;x=1", "https://cdn.example.com/p1.mp3", 1)
	l.serve("feeds.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, feed) }))
	l.serve("cdn.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(mp3Body) }))
	src := Source{ID: "lies", Mode: ModePublic, Feed: "https://feeds.example.com/f.xml"}
	stage, state, req := stageDirs(t)
	if e := atomicJSON(req.Name(), src.ID+".json", Reservation{Source: src.ID, ID: "r1", Bytes: int64(len(mp3Body)), Expires: time.Now().Add(time.Hour).Unix()}); e != nil {
		t.Fatal(e)
	}
	st, e := acquireWith(t.Context(), src, l.fetcher(src), checkpoint{Resource: src.Feed, Ledger: map[string]Ledger{}}, stage, state, req)
	if e != nil {
		t.Fatal(e)
	}
	if !st.Ledger[ItemKey("p1", "")].Acquired {
		t.Fatalf("enclosure not acquired despite reservation: %+v", st.Ledger)
	}
	// A reservation smaller than the real body refuses it, whatever the feed claimed.
	src2 := Source{ID: "lies2", Mode: ModePublic, Feed: src.Feed}
	if e := atomicJSON(req.Name(), src2.ID+".json", Reservation{Source: src2.ID, ID: "r2", Bytes: 100, Expires: time.Now().Add(time.Hour).Unix()}); e != nil {
		t.Fatal(e)
	}
	st2, e := acquireWith(t.Context(), src2, l.fetcher(src2), checkpoint{Resource: src2.Feed, Ledger: map[string]Ledger{}}, stage, state, req)
	if e != nil {
		t.Fatal(e)
	}
	if v := st2.Ledger[ItemKey("p1", "")]; v.Acquired || v.Failed != 1 {
		t.Fatalf("oversize enclosure accepted: %+v", v)
	}
}

func TestPublicHTTPEnclosureBlocked(t *testing.T) {
	l := newLab(t)
	feed := strings.Replace(publicFeed, "https://tracker.example.com", "http://tracker.example.com", 1)
	l.serve("feeds.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, feed) }))
	src := Source{ID: "plain-enc", Mode: ModePublic, Feed: "https://feeds.example.com/f.xml"}
	stage, state, req := stageDirs(t)
	st, e := acquireWith(t.Context(), src, l.fetcher(src, func(o *publicOptions) { o.artworkTimeout = time.Second }), checkpoint{Resource: src.Feed, Ledger: map[string]Ledger{}}, stage, state, req)
	if e != nil {
		t.Fatal(e)
	}
	if st.Ledger[ItemKey("p1", "")].Episode.Status != "blocked" {
		t.Fatalf("http enclosure not blocked: %+v", st.Ledger)
	}
}

// ---- strict mode still demands the full profile ----

func TestStrictRefusesClassicalCertificateServer(t *testing.T) {
	_, client, e := collectortls.DisposableCollector()
	if e != nil {
		t.Fatal(e)
	}
	ca := newLabCA(t)
	server := &tls.Config{Certificates: []tls.Certificate{ca.leaf(t, "localhost")}, MinVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}, ClientAuth: tls.RequireAnyClientCert}
	c, g := net.Pipe()
	defer c.Close()
	defer g.Close()
	deadline := time.Now().Add(3 * time.Second)
	_ = c.SetDeadline(deadline)
	_ = g.SetDeadline(deadline)
	got := make(chan error, 1)
	go func() {
		s := tls.Server(g, server)
		if e := s.Handshake(); e != nil {
			got <- e
			return
		}
		_, e := s.Read(make([]byte, 1))
		got <- e
	}()
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	if conn, e := dialPublisher(ctx, c, client); e == nil {
		conn.Close()
		t.Fatal("strict collector accepted an ECDSA web-PKI server")
	}
	if e := <-got; e == nil {
		t.Fatal("server received application data")
	}
}

// ---- end to end through Collect ----

func TestCollectPublicAndBundleSources(t *testing.T) {
	linuxOnly(t)
	l := newLab(t)
	l.serve("feeds.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertClean(t, r, "")
		w.Header().Set("Content-Type", "application/rss+xml")
		io.WriteString(w, strings.Replace(publicFeed, `<itunes:image href="https://img.example.com/cover.png"/>`, "", 1))
	}))
	stage, state, reqs, cfgDir := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	write := func(v string) string {
		p := filepath.Join(cfgDir, "registry.json")
		if e := os.WriteFile(p, []byte(v), 0600); e != nil {
			t.Fatal(e)
		}
		return p
	}
	reg := write(`{"version":1,"origins":[],"sources":[{"id":"pub","mode":"public","feed":"https://feeds.example.com/show.xml"},{"id":"offline-show","mode":"bundle"}]}`)
	if e := collect(t.Context(), reg, stage, state, reqs, l.opts()); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(filepath.Join(state, "pub.json")); e != nil {
		t.Fatal("public checkpoint missing", e)
	}
	if _, e := os.Stat(filepath.Join(state, "offline-show.json")); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("bundle source was processed")
	}
	entries, _ := os.ReadDir(stage)
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), shortID("pub", 1)) {
		t.Fatalf("staging: %v", entries)
	}
	raw, e := os.ReadFile(filepath.Join(state, runReportName))
	if e != nil {
		t.Fatal(e)
	}
	var rep struct {
		Version int           `json:"version"`
		Fetches []fetchRecord `json:"fetches"`
	}
	if e = json.Unmarshal(raw, &rep); e != nil || len(rep.Fetches) != 1 || rep.Fetches[0].Group != "X25519MLKEM768" || rep.Fetches[0].TLSVersion != "TLS 1.3" || strings.Contains(string(raw), "show.xml") {
		t.Fatalf("run report: %s", raw)
	}
	for _, bad := range []string{
		`{"version":1,"sources":[{"id":"pub","mode":"public","feed":"http://feeds.example.com/show.xml"}]}`,
		`{"version":1,"sources":[{"id":"pub","mode":"public","feed":"https://u:p@feeds.example.com/show.xml"}]}`,
		`{"version":1,"sources":[{"id":"pub","mode":"public","feed":"https://feeds.example.com:8443/show.xml"}]}`,
		`{"version":1,"sources":[{"id":"pub","mode":"public","feed":"https://feeds.example.com/show.xml","allow_loopback":true}]}`,
		`{"version":1,"sources":[{"id":"pub","feed":"https://feeds.example.com/show.xml"}]}`,
		`{"version":1,"sources":[{"id":"pub","mode":"public","feed":"https://feeds.example.com/a"},{"id":"pub","mode":"bundle"}]}`,
	} {
		if e := collect(t.Context(), write(bad), stage, state, reqs, l.opts()); e == nil {
			t.Errorf("registry accepted: %s", bad)
		}
	}
	// An explicitly allowed non-default port is accepted.
	if e := collect(t.Context(), write(`{"version":1,"sources":[{"id":"pub2","mode":"public","feed":"https://feeds.example.com:8443/show.xml","allow_ports":[8443]}]}`), stage, state, reqs, l.opts()); e != nil {
		t.Errorf("allowed port refused: %v", e)
	}
}

// ---- regressions from the independent review ----

func TestPublicUppercaseHostsAreNormalised(t *testing.T) {
	for _, c := range []struct{ in, out string }{
		{"https://CDN.Example.com/a.mp3", "https://cdn.example.com/a.mp3"},
		{"https://Feeds.EXAMPLE.com:8443/Show.XML?Q=A", "https://feeds.example.com:8443/Show.XML?Q=A"},
	} {
		u, e := publicURL(mustURL(t, c.in), []int{8443})
		if e != nil || u.String() != c.out {
			t.Errorf("%s -> %v %v", c.in, u, e)
		}
	}
	for _, s := range []string{"https://LOCALHOST/x", "https://Printer.LOCAL/x", "https://METADATA.Google.Internal/x"} {
		if _, e := publicURL(mustURL(t, s), nil); e == nil {
			t.Errorf("%s accepted after lowercasing", s)
		}
	}
	if validateSource(Source{ID: "p", Mode: ModePublic, Feed: "https://Feeds.Example.com/a.xml"}, nil) != nil {
		t.Error("mixed-case feed host refused")
	}
	l := newLab(t)
	l.serve("r.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://CDN.Example.com/a.mp3?K=V", http.StatusFound)
	}))
	l.serve("cdn.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertClean(t, r, "K=V")
		w.Write(mp3Body)
	}))
	f := l.fetcher(Source{ID: "s"})
	if !f.mediaAllowed(mustURL(t, "https://CDN.Example.com/a.mp3")) {
		t.Fatal("mixed-case enclosure host would be blocked")
	}
	for _, s := range []string{"https://R.Example.COM/x.mp3", "https://CDN.EXAMPLE.COM/a.mp3?K=V"} {
		if _, _, e := stageAudio(t.Context(), f, mustURL(t, s), t.TempDir(), "a", 1<<20); e != nil {
			t.Errorf("%s: %v", s, e)
		}
	}
}

func TestPublicArtworkJPGAliasAndHTTPCoverRecorded(t *testing.T) {
	l := newLab(t)
	jpeg := append([]byte{0xff, 0xd8, 0xff, 0xe0}, make([]byte, 64)...)
	l.serve("img.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpg")
		w.Write(jpeg)
	}))
	f := l.fetcher(Source{ID: "s"})
	resp, e := f.getArtwork(t.Context(), mustURL(t, "https://img.example.com/c.jpg"))
	if e != nil {
		t.Fatalf("image/jpg cover refused: %v", e)
	}
	resp.Body.Close()
	for _, alias := range []string{"image/jpg", "image/pjpeg"} {
		if artworkTypeCheck(alias, "image/jpeg", nil) != nil {
			t.Errorf("%s alias refused", alias)
		}
	}
	if artworkTypeCheck("image/jpg", "image/png", nil) == nil {
		t.Error("jpg alias accepted for a PNG body")
	}
	if _, e := f.getArtwork(t.Context(), mustURL(t, "http://img.example.com/c.jpg")); e == nil {
		t.Fatal("http cover fetched")
	}
	recs := f.report.snapshot()
	last := recs[len(recs)-1]
	if last.Kind != "artwork" || last.Host != "img.example.com" || last.Error != "public_https_required" {
		t.Fatalf("http cover skip not recorded: %+v", last)
	}
}

func TestPublicArtworkJPGStagedAsJPEG(t *testing.T) {
	linuxOnly(t)
	l := newLab(t)
	jpeg := append([]byte{0xff, 0xd8, 0xff, 0xe0}, make([]byte, 64)...)
	feed := strings.Replace(publicFeed, "cover.png", "cover.jpg", 1)
	l.serve("feeds.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, feed) }))
	l.serve("img.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpg")
		w.Write(jpeg)
	}))
	src := Source{ID: "jpg", Mode: ModePublic, Feed: "https://feeds.example.com/f.xml"}
	stage, state, req := stageDirs(t)
	st, e := acquireWith(t.Context(), src, l.fetcher(src), checkpoint{Resource: src.Feed, Ledger: map[string]Ledger{}}, stage, state, req)
	if e != nil {
		t.Fatal(e)
	}
	file, e := os.Open(filepath.Join(stage, st.LastBatch, "batch.json"))
	if e != nil {
		t.Fatal(e)
	}
	b, e := readBatch(file, true)
	file.Close()
	if e != nil || b.Artwork == nil || b.Artwork.Type != "image/jpeg" {
		t.Fatalf("jpg cover: %v %+v", e, b.Artwork)
	}
}

func TestPublicDialSkipsForbiddenAnswersWithoutCountingThem(t *testing.T) {
	l := newLab(t)
	srv := l.serve("padded.example.com", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, publicFeed) }))
	good := netip.MustParseAddrPort(srv.Listener.Addr().String())
	var answers []netip.AddrPort
	for _, s := range []string{"10.0.0.1", "10.0.0.2", "169.254.169.254", "192.168.0.1", "172.16.0.1", "127.0.0.2", "100.64.0.1", "fd00::1"} {
		answers = append(answers, netip.AddrPortFrom(netip.MustParseAddr(s), good.Port()))
	}
	l.route("padded.example.com", append(answers, good)...)
	f := l.fetcher(Source{ID: "s"})
	resp, e := f.getFeed(t.Context(), mustURL(t, "https://padded.example.com/f.xml"), "", "")
	if e != nil {
		t.Fatalf("public answer behind %d forbidden ones not tried: %v", len(answers), e)
	}
	resp.Body.Close()
	l.route("allbad.example.com", answers...)
	if _, e := f.getFeed(t.Context(), mustURL(t, "https://allbad.example.com/f.xml"), "", ""); e == nil {
		t.Fatal("dialed with only forbidden answers")
	}
}

func TestPublicPortAndNumericHostHardening(t *testing.T) {
	for _, p := range []int{20, 21, 22, 23, 25, 53, 80, 110, 143, 443, 465, 587, 993, 995, 1023, 2375, 2376, 3306, 5432, 6379, 9200, 11211, 27017, 0, 65536} {
		if validateSource(Source{ID: "p", Mode: ModePublic, Feed: "https://feeds.example.com/a.xml", AllowPorts: []int{p}}, nil) == nil {
			t.Errorf("allow_ports %d accepted", p)
		}
	}
	for _, p := range []int{1443, 4443, 8080, 8443, 9443} {
		if e := validateSource(Source{ID: "p", Mode: ModePublic, Feed: "https://feeds.example.com/a.xml", AllowPorts: []int{p}}, nil); e != nil {
			t.Errorf("allow_ports %d refused: %v", p, e)
		}
	}
	for _, h := range []string{"127.1", "0x7f.0.0.1", "0177.0.0.1", "0x7f000001.0x", "2130706433.0", "a.b.0x10", "feeds.example.123"} {
		if _, e := publicURL(&url.URL{Scheme: "https", Host: h, Path: "/x"}, nil); e == nil {
			t.Errorf("numeric host %s accepted", h)
		}
	}
	for _, h := range []string{"1password.com", "3com.example.com", "0x.example.org", "cafe.beef.example"} {
		if _, e := publicURL(&url.URL{Scheme: "https", Host: h, Path: "/x"}, nil); e != nil {
			t.Errorf("host %s refused: %v", h, e)
		}
	}
	for _, s := range []string{"3fff::1", "3fff:fff::1", "192.88.99.1"} {
		if publicAddress(netip.MustParseAddr(s)) {
			t.Errorf("%s allowed", s)
		}
	}
}
