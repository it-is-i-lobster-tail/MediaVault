package podfeed

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/podcasts/collectortls"
)

const feedXML = `<?xml version="1.0"?><rss version="2.0" xmlns:i="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>Show</title><i:author>Someone</i:author><ttl>90</ttl><item><guid>e1</guid><title>Episode One</title><description>&lt;b&gt;hi&lt;/b&gt; &amp; fiction</description><pubDate>Mon, 7 Dec 2026 01:30:00 +0000</pubDate><i:duration>01:20</i:duration><enclosure url="https://pod.example/audio/e1.mp3" type="audio/mpeg"/></item></channel></rss>`

func TestFeedParsingAndRefusals(t *testing.T) {
	f, e := Parse(strings.NewReader(feedXML))
	if e != nil {
		t.Fatal(e)
	}
	if f.TTL != 90*time.Minute || f.Publisher != "Someone" || len(f.Items) != 1 || f.Items[0].Notes != "hi & fiction" || f.Items[0].Published != "2026-12-07T01:30:00Z" || f.Items[0].DurationMS != 80000 {
		t.Fatalf("unexpected feed: %#v", f)
	}
	bad := []string{
		strings.Replace(feedXML, `<rss version`, `<!DOCTYPE rss [<!ENTITY pwd SYSTEM "file:///var/run/secrets">]><rss version`, 1),
		strings.Replace(feedXML, `</channel>`, `<item><guid>e1</guid><title>Another</title></item></channel>`, 1),
		strings.Replace(strings.Replace(feedXML, `<guid>e1</guid>`, ``, 1), `e1.mp3`, `e1.mp3?rotating=123`, 1),
		strings.Replace(feedXML, `Episode One`, strings.Repeat("x", 8193), 1),
		strings.Replace(feedXML, `<title>Episode One</title>`, strings.Repeat("<x>", 33)+strings.Repeat("</x>", 33), 1),
		feedXML + `<rss version="2.0"/>`,
	}
	for i, s := range bad {
		if _, e := Parse(strings.NewReader(s)); e == nil {
			t.Errorf("dangerous feed %d accepted", i)
		}
	}
}
func TestOnlyExactAllowlistedPaths(t *testing.T) {
	o := Origin{Host: "pod.example", Port: 443, Prefixes: []string{"/audio/"}}
	for _, s := range []string{"https://pod.example/audio/f.mp3", "https://pod.example:443/audio/f.mp3?key=23"} {
		u, _ := url.Parse(s)
		if !o.matches(u) {
			t.Errorf("blocked allowed %s", s)
		}
	}
	for _, s := range []string{"http://pod.example/audio/f.mp3", "https://pod.example:0443/audio/f.mp3", "https://pod.example:444/audio/f.mp3", "https://pod.example.fake/audio/f.mp3", "https://pod.example/audio/f.mp3#x", "https://pod.example/audio-bypass/f.mp3", "https://user@pod.example/audio/f.mp3", "https://pod.example/audio/../config/secret", "https://pod.example/audio/%2e%2e/secret", "https://pod.example/audio/%2Fsecret"} {
		u, _ := url.Parse(s)
		if o.matches(u) {
			t.Errorf("allowed blocked %s", s)
		}
	}
	for _, s := range []string{"127.1.2.3", "0.0.0.0", "::1", "fe80::1", "169.254.169.254", "fd00:ec2::254", "168.63.129.16", "::ffff:127.0.0.1", "100.100.100.200"} {
		if validAddress(netip.MustParseAddr(s), true) {
			t.Errorf("allowed forbidden %s", s)
		}
	}
	if validAddress(netip.MustParseAddr("10.5.4.3"), false) || !validAddress(netip.MustParseAddr("10.5.4.3"), true) {
		t.Fatal("private origin policy broken")
	}
}
func TestPublisherMustRequestCertificate(t *testing.T) {
	server, client, e := collectortls.DisposableCollector()
	if e != nil {
		t.Fatal(e)
	}
	for _, a := range []struct {
		name    string
		modify  func(*tls.Config)
		success bool
	}{
		{"strict", func(_ *tls.Config) {}, true},
		{"no-client-request", func(s *tls.Config) { s.ClientAuth = tls.NoClientCert; s.VerifyConnection = nil }, false},
		{"classical-only", func(s *tls.Config) { s.CurvePreferences = []tls.CurveID{tls.X25519} }, false},
	} {
		t.Run(a.name, func(t *testing.T) {
			s := server.Clone()
			a.modify(s)
			c, g := net.Pipe()
			defer c.Close()
			defer g.Close()
			deadline := time.Now().Add(3 * time.Second)
			_ = c.SetDeadline(deadline)
			_ = g.SetDeadline(deadline)
			got := make(chan error, 1)
			go func() {
				c := tls.Server(g, s)
				if e := c.Handshake(); e != nil {
					got <- e
					return
				}
				buf := make([]byte, 3)
				_, e := io.ReadFull(c, buf)
				if e == nil && string(buf) != "GET" {
					e = errors.New("unexpected_data")
				}
				got <- e
			}()
			ctx, cancel := context.WithDeadline(context.Background(), deadline)
			defer cancel()
			conn, e := dialPublisher(ctx, c, client)
			if a.success {
				if e != nil {
					t.Fatal(e)
				}
				if _, e = io.WriteString(conn, "GET"); e != nil {
					t.Fatal(e)
				}
				if e = <-got; e != nil {
					t.Fatal(e)
				}
			} else {
				if e == nil {
					t.Fatal("publisher policy unexpectedly passed")
				}
				if e = <-got; e == nil {
					t.Fatal("bytes arrived despite certificate/group refusal")
				}
			}
		})
	}
}
func TestOfflineBundleInspection(t *testing.T) {
	linuxOnly(t)
	ffmpeg, e := exec.LookPath("ffmpeg")
	if e != nil {
		t.Skip("ffmpeg unavailable")
	}
	ffprobe, e := exec.LookPath("ffprobe")
	if e != nil {
		t.Skip("ffprobe unavailable")
	}
	stage, reports := t.TempDir(), t.TempDir()
	dir := filepath.Join(stage, "local-01")
	if e = os.Mkdir(dir, 0750); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(dir, "feed.xml"), []byte(feedXML), 0640); e != nil {
		t.Fatal(e)
	}
	if e = atomicJSON(dir, "offline.json", Offline{Version: 1, Source: "test-show", Generation: 1, Feed: "feed.xml", Audio: map[string]string{"e1": "fixture.mp3"}}); e != nil {
		t.Fatal(e)
	}
	if b, e := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "sine=frequency=600:duration=1", "-c:a", "libmp3lame", filepath.Join(dir, "fixture.mp3")).CombinedOutput(); e != nil {
		t.Fatalf("%v %s", e, b)
	}
	if e = Inspect(t.Context(), stage, reports, ffprobe); e != nil {
		t.Fatal(e)
	}
	f, e := os.Open(filepath.Join(reports, "local-01.json"))
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	b, e := ReadBatch(f)
	if e != nil {
		t.Fatal(e)
	}
	if len(b.Episodes) != 1 || b.Episodes[0].Status != "available" || b.Episodes[0].Codec != "mp3" || b.Episodes[0].DurationMS < 900 || b.Episodes[0].Digest == "" || b.Episodes[0].File != "local-01/fixture.mp3" {
		t.Fatalf("unexpected inspection result: %#v", b)
	}
	if e = Inspect(t.Context(), stage, reports, ffprobe); e != nil {
		t.Fatal(e)
	}
}

func TestCollectorStagesValidatedSnapshotAndConditionalRefresh(t *testing.T) {
	linuxOnly(t)
	server, client, e := collectortls.DisposableCollector()
	if e != nil {
		t.Fatal(e)
	}
	st, ch, rq := t.TempDir(), t.TempDir(), t.TempDir()
	body := "episode fixture bytes"
	var requests atomic.Int64
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.TLS.Version != tls.VersionTLS13 || r.TLS.CurveID != tls.X25519MLKEM768 || len(r.TLS.VerifiedChains) == 0 {
			t.Error("unexpected publisher transport")
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/feeds/show.xml":
			requests.Add(1)
			if r.Header.Get("If-None-Match") == `"feed-a"` {
				w.WriteHeader(304)
				return
			}
			w.Header().Set("ETag", `"feed-a"`)
			blocked := strings.Replace(feedXML, "</channel>", `<item><guid>blocked</guid><title>Blocked</title><enclosure url="https://unapproved.example/audio/secret.mp3" type="audio/mpeg"/></item></channel>`, 1)
			_, _ = io.WriteString(w, strings.ReplaceAll(blocked, "pod.example", r.Host))
		case "/audio/e1.mp3":
			_, _ = io.WriteString(w, body)
		default:
			http.Error(w, "not found", 404)
		}
	})
	// The lab publisher owns the local listener. The production registry
	// type rejects loopback addresses even with explicit private permission.
	pub := httptest.NewUnstartedServer(handler)
	pub.TLS = server
	pub.StartTLS()
	defer pub.Close()
	addr := pub.Listener.Addr().String()
	_, porttext, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(porttext)
	o := Origin{ID: "strict", Host: "localhost", Port: port, Prefixes: []string{"/feeds/", "/audio/"}}
	tr := &http.Transport{DisableKeepAlives: true, DialTLSContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		raw, e := (&net.Dialer{}).DialContext(ctx, network, addr)
		if e != nil {
			return nil, e
		}
		return dialPublisher(ctx, raw, client)
	}}
	origins := map[string]*endpoint{"strict": {o, &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}}
	src := Source{ID: "source-one", Feed: "https://localhost:" + porttext + "/feeds/show.xml", FeedOrigin: "strict", MediaOrigins: []string{"strict"}}
	// A client without enrolled collector credentials receives no HTTP result.
	raw, e := net.Dial("tcp", addr)
	if e != nil {
		t.Fatal(e)
	}
	noClient := client.Clone()
	noClient.Certificates = nil
	unc := tls.Client(raw, noClient)
	_ = raw.SetDeadline(time.Now().Add(2 * time.Second))
	hErr := unc.Handshake()
	if hErr == nil {
		_, _ = io.WriteString(unc, "GET /feeds/show.xml HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
		if n, _ := unc.Read(make([]byte, 64)); n != 0 {
			t.Error("unenrolled collector accepted")
		}
	}
	_ = raw.Close()

	req, e := os.OpenRoot(rq)
	if e != nil {
		t.Fatal(e)
	}
	defer req.Close()
	stateRoot, e := os.OpenRoot(ch)
	if e != nil {
		t.Fatal(e)
	}
	defer stateRoot.Close()
	stageRoot, e := os.OpenRoot(st)
	if e != nil {
		t.Fatal(e)
	}
	defer stageRoot.Close()
	cp := checkpoint{Resource: src.Feed, Ledger: map[string]Ledger{}}
	first, e := acquire(t.Context(), src, origins, cp, st, ch, req)
	if e != nil {
		t.Fatal(e)
	}
	if first.Generation != 1 || !first.Ledger[ItemKey("e1", "")].Needed || first.Ledger[ItemKey("blocked", "")].Episode.Status != "blocked" {
		t.Fatalf("wrong first snapshot %+v", first)
	}
	// Simulate losing the process after directory publication, before its private
	// state checkpoint is advanced; recovery must retain this exact batch.
	recovered, e := recoverCheckpoint(stateRoot, stageRoot, st, ch, src)
	if e != nil {
		t.Fatal(e)
	}
	if recovered.Generation != 1 || recovered.ETag != `"feed-a"` || recovered.LastBatch != first.LastBatch {
		t.Fatalf("checkpoint not recovered")
	}
	if e = atomicJSON(rq, "source-one.json", Reservation{Source: src.ID, ID: "r1", Bytes: 1000, Expires: time.Now().Add(time.Hour).Unix()}); e != nil {
		t.Fatal(e)
	}
	second, e := acquire(t.Context(), src, origins, recovered, st, ch, req)
	if e != nil {
		t.Fatal(e)
	}
	if second.Generation != 2 || second.Ledger[ItemKey("e1", "")].Needed || !second.Ledger[ItemKey("e1", "")].Acquired || requests.Load() != 2 {
		t.Fatalf("304 didn't keep pending acquisition: %+v", second)
	}
	f, e := OpenRegular(stageRoot, second.LastBatch+"/batch.json")
	if e != nil {
		t.Fatal(e)
	}
	b, e := readBatch(f, true)
	f.Close()
	if e != nil {
		t.Fatal(e)
	}
	for _, v := range b.Episodes {
		if v.Key == ItemKey("e1", "") && (v.Status != "available" || v.Digest != hashText(body) || v.Bytes != int64(len(body))) {
			t.Errorf("invalid staged edition %+v", v)
		}
		if v.Key == ItemKey("blocked", "") && v.Status != "blocked" {
			t.Errorf("unapproved origin not marked blocked")
		}
	}
	if b.Reservation != "r1" {
		t.Error("missing audio reservation")
	}
	if e = os.Mkdir(filepath.Join(rq, "acks"), 0750); e != nil {
		t.Fatal(e)
	}
	if e = atomicJSON(filepath.Join(rq, "acks"), second.LastBatch+".json", Ack{Source: src.ID, ID: second.LastBatch}); e != nil {
		t.Fatal(e)
	}
	if e = cleanup(stageRoot, req, st, src, second); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(filepath.Join(st, second.LastBatch)); !errors.Is(e, os.ErrNotExist) {
		t.Error("acknowledged batch remains")
	}
}

func TestAACMediaInspection(t *testing.T)  { testAudioInspection(t, "aac", "test.m4a") }
func TestFLACMediaInspection(t *testing.T) { testAudioInspection(t, "flac", "test.flac") }
func testAudioInspection(t *testing.T, codec, name string) {
	linuxOnly(t)
	encoder, e := exec.LookPath("ffmpeg")
	if e != nil {
		t.Skip("ffmpeg unavailable")
	}
	checker, e := exec.LookPath("ffprobe")
	if e != nil {
		t.Skip("ffprobe unavailable")
	}
	d := t.TempDir()
	if b, e := exec.Command(encoder, "-v", "error", "-f", "lavfi", "-i", "sine=frequency=500:duration=2", "-c:a", codec, filepath.Join(d, name)).CombinedOutput(); e != nil {
		t.Fatalf("%v %s", e, b)
	}
	r, e := os.OpenRoot(d)
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	var out Episode
	if e = inspectMedia(t.Context(), r, name, checker, &out); e != nil {
		t.Fatal(e)
	}
	if out.Codec != codec || out.DurationMS < 1900 || out.Digest == "" {
		t.Fatalf("invalid audio inspection: %+v", out)
	}
}
func TestPruneOnlyAcknowledgedReportAfterBatchGone(t *testing.T) {
	linuxOnly(t)
	stage, reports, requests := t.TempDir(), t.TempDir(), t.TempDir()
	id := shortID("s1", 1)
	if e := os.Mkdir(filepath.Join(stage, id), 0750); e != nil {
		t.Fatal(e)
	}
	if e := os.Mkdir(filepath.Join(requests, "acks"), 0750); e != nil {
		t.Fatal(e)
	}
	b := Batch{Version: 1, ID: id, Source: "s1", Generation: 1, Title: "Fixture"}
	if e := atomicJSON(reports, id+".json", b); e != nil {
		t.Fatal(e)
	}
	if e := atomicJSON(filepath.Join(requests, "acks"), id+".json", Ack{ID: id, Source: "s1"}); e != nil {
		t.Fatal(e)
	}
	if e := PruneReports(stage, reports, requests); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(filepath.Join(reports, id+".json")); e != nil {
		t.Fatal("pruned in-use report:", e)
	}
	if e := os.Remove(filepath.Join(stage, id)); e != nil {
		t.Fatal(e)
	}
	if e := PruneReports(stage, reports, requests); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(filepath.Join(reports, id+".json")); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("acknowledged report remains", e)
	}
}

func TestOpaqueCaseSensitiveGUIDAndDuplicateMappings(t *testing.T) {
	raw := "https://source.example/private/token"
	if ItemKey(raw, "") == raw || ItemKey("A", "") == ItemKey("a", "") {
		t.Fatal("invalid episode key normalization")
	}
	for _, s := range []string{`{"version":1,"source":"s1","SOURCE":"s2","generation":1,"feed":"rss","audio":{}}`, `{"version":1,"source":"s1","generation":1,"feed":"rss","audio":{"x":"a","x":"b"}}`} {
		var b Offline
		if strictJSON(strings.NewReader(s), 1000, &b) == nil {
			t.Fatal("duplicate JSON key accepted")
		}
	}
	var b Offline
	if e := strictJSON(strings.NewReader(`{"version":1,"source":"s1","generation":1,"feed":"rss","audio":{"GUID":"a","guid":"b"}}`), 1000, &b); e != nil {
		t.Fatal("opaque case-sensitive keys rejected:", e)
	}
}

func TestFLACPodcast(t *testing.T) {
	xml := strings.NewReplacer("e1.mp3", "e1.flac", "audio/mpeg", "audio/flac").Replace(feedXML)
	feed, err := Parse(strings.NewReader(xml))
	if err != nil || len(feed.Items) != 1 {
		t.Fatalf("FLAC enclosure: %v, %v", feed, err)
	}
}
