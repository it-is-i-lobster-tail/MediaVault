package audiobook

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/core/coretest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

type testingApp struct {
	a       *core.App
	c       core.Config
	cert    *x509.Certificate
	payload []byte
	path    string
}

func modules() []core.Module { return []core.Module{New()} }
func Open(c core.Config) (*core.App, error) {
	a, e := core.Open(c, modules()...)
	if e == nil {
		a.Log = coretest.Quiet()
	}
	return a, e
}
func ApproveRemoval(c core.Config, lib, digest string) error {
	return core.ApproveRemoval(c, lib, digest, modules()...)
}
func fixture(t *testing.T) testingApp {
	t.Helper()
	x := coretest.New(t, modules)
	f := testingApp{a: x.App, c: x.Config, cert: x.Cert, payload: []byte("0123456789"), path: "one.mp3"}
	if e := os.WriteFile(filepath.Join(f.c.Libraries["demo"], f.path), f.payload, 0600); e != nil {
		t.Fatal(e)
	}
	return f
}
func (f testingApp) manifest(t *testing.T, n int64) catalog.Manifest {
	t.Helper()
	s, e := os.Stat(filepath.Join(f.c.Libraries["demo"], f.path))
	if e != nil {
		t.Fatal(e)
	}
	sum := sha256.Sum256(f.payload)
	return catalog.Manifest{Version: 1, LibraryID: "demo", Generation: n, Complete: true, Books: []catalog.Book{{Title: "Été fixture", Author: "Author", Tracks: []catalog.Track{{Path: f.path, Size: int64(len(f.payload)), Digest: hex.EncodeToString(sum[:]), Codec: "mp3", MTimeNS: s.ModTime().UnixNano(), DurationMS: 1000, Disc: 1, Number: 1, Chapters: []catalog.Chapter{{Title: "First", StartMS: 0, EndMS: 1000}}}}}}}
}
func (f testingApp) publish(t *testing.T, m catalog.Manifest) string {
	t.Helper()
	b, e := json.Marshal(m)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(f.c.ExchangeDir+"/demo.json", b, 0600); e != nil {
		t.Fatal(e)
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
func (f testingApp) req(h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{f.cert}, VerifiedChains: [][]*x509.Certificate{{f.cert}}}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func TestCatalogAndRanges(t *testing.T) {
	f := fixture(t)
	m := f.manifest(t, 1)
	f.publish(t, m)
	if e := f.a.Import(context.Background(), "demo"); e != nil {
		t.Fatal(e)
	}
	var track, book string
	if e := f.a.Read().QueryRow("SELECT id,book_id FROM tracks").Scan(&track, &book); e != nil {
		t.Fatal(e)
	}
	h := f.a.Handler()
	path := "/v1/tracks/" + track + "/audio"
	if w := f.req(h, "HEAD", path, "", nil); w.Code != 404 {
		t.Fatalf("operator without grant read media: %d", w.Code)
	}
	if w := f.req(h, "PUT", "/v1/admin/accounts/operator/grants", `{"libraries":["demo"]}`, nil); w.Code != 200 {
		t.Fatalf("grant: %d %s", w.Code, w.Body)
	}
	if w := f.req(h, "GET", "/v1/books?q=ete", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), book) {
		t.Fatalf("Unicode search %d %s", w.Code, w.Body)
	}
	full := f.req(h, "GET", path, "", nil)
	tag := full.Header().Get("ETag")
	if full.Code != 200 || !bytes.Equal(full.Body.Bytes(), f.payload) || tag == "" {
		t.Fatalf("full: %d", full.Code)
	}
	for _, v := range []struct {
		verb string
		hdr  map[string]string
		code int
		body string
	}{
		{"HEAD", nil, 200, ""},
		{"GET", map[string]string{"Range": "bytes=2-4"}, 206, "234"},
		{"GET", map[string]string{"Range": "bytes=-2"}, 206, "89"},
		{"GET", map[string]string{"Range": "bytes=30-40"}, 416, ""},
		{"GET", map[string]string{"Range": "bytes=0-1,3-4"}, 416, ""},
		{"GET", map[string]string{"Range": "bytes=2-4", "If-Range": tag}, 206, "234"},
		{"GET", map[string]string{"Range": "bytes=2-4", "If-Range": `"stale"`}, 200, "0123456789"},
		{"GET", map[string]string{"If-None-Match": tag}, 304, ""},
	} {
		w := f.req(h, v.verb, path, "", v.hdr)
		if w.Code != v.code || v.code != 416 && w.Body.String() != v.body {
			t.Fatalf("%v got %d %q", v, w.Code, w.Body.String())
		}
	}
	position := fmt.Sprintf(`{"track_id":%q,"position_ms":500,"media_revision":%q,"completed":false}`, track, m.Books[0].Tracks[0].Digest)
	if w := f.req(h, "PUT", "/v1/me/progress/"+book, position, nil); w.Code != 428 {
		t.Fatal(w.Code)
	}
	if w := f.req(h, "PUT", "/v1/me/progress/"+book, position, map[string]string{"If-None-Match": "*"}); w.Code != 200 {
		t.Fatalf("progress: %d %s", w.Code, w.Body)
	}
	// Immutable publication by rename preserves the IDs for a unique content match.
	oldPath := f.path
	f.path = "moved.mp3"
	root := f.c.Libraries["demo"]
	if e := os.Rename(filepath.Join(root, oldPath), filepath.Join(root, f.path)); e != nil {
		t.Fatal(e)
	}
	f.publish(t, f.manifest(t, 2))
	if e := f.a.Import(context.Background(), "demo"); e != nil {
		t.Fatal(e)
	}
	if w := f.req(h, "GET", path, "", nil); w.Code != 200 {
		t.Fatalf("stable track ID after move: %d", w.Code)
	}
	if w := f.req(h, "GET", "/v1/me/progress/"+book, "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), track) {
		t.Fatal("progress lost after move")
	}
	// Same-size replacement with the same mtime must not reuse the verified inode stamp.
	pathOnDisk := filepath.Join(root, f.path)
	st, e := os.Stat(pathOnDisk)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(pathOnDisk, []byte("abcdefghij"), 0600); e != nil {
		t.Fatal(e)
	}
	if e = os.Chtimes(pathOnDisk, st.ModTime(), st.ModTime()); e != nil {
		t.Fatal(e)
	}
	if w := f.req(h, "GET", path, "", nil); w.Code != 409 {
		t.Fatalf("changed media served: %d", w.Code)
	}
}
func TestImporterRetainsCatalog(t *testing.T) {
	f := fixture(t)
	m := f.manifest(t, 1)
	f.publish(t, m)
	ctx := context.Background()
	if e := f.a.Import(ctx, "demo"); e != nil {
		t.Fatal(e)
	}
	if e := f.a.Import(ctx, "demo"); e != nil {
		t.Fatal(e)
	}
	expect := func(g int64) {
		t.Helper()
		var n int64
		if e := f.a.Read().QueryRow("SELECT generation FROM audio_scans").Scan(&n); e != nil || n != g {
			t.Fatalf("scan generation=%d", n)
		}
	}
	m.Generation = 2
	m.Complete = false
	f.publish(t, m)
	if e := f.a.Import(ctx, "demo"); e == nil {
		t.Fatal("accepted partial")
	}
	expect(1)
	m.Complete = true
	f.publish(t, m)
	sentinel := filepath.Join(f.c.Libraries["demo"], ".neptone-library")
	if e := os.Remove(sentinel); e != nil {
		t.Fatal(e)
	}
	if e := f.a.Import(ctx, "demo"); e == nil {
		t.Fatal("accepted missing sentinel")
	}
	expect(1)
	if e := os.WriteFile(sentinel, []byte("demo"), 0600); e != nil {
		t.Fatal(e)
	}
	m.Books = nil
	digest := f.publish(t, m)
	if e := f.a.Import(ctx, "demo"); e == nil {
		t.Fatal("accepted all-removal")
	}
	expect(1)
	if e := ApproveRemoval(f.c, "demo", digest); e == nil {
		t.Fatal("allowed approval while API owns state")
	}
	f.a.Close()
	if e := ApproveRemoval(f.c, "demo", digest); e != nil {
		t.Fatal(e)
	}
	a, e := Open(f.c)
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
	if e = a.Import(ctx, "demo"); e != nil {
		t.Fatal(e)
	}
	var avail bool
	if e = a.Read().QueryRow("SELECT available FROM books").Scan(&avail); e != nil || avail {
		t.Fatalf("approved removal did not mark book unavailable")
	}
}

type stalledWriter struct {
	*httptest.ResponseRecorder
	started     chan struct{}
	interrupted chan struct{}
}

func (w *stalledWriter) SetWriteDeadline(deadline time.Time) error {
	if time.Until(deadline) < time.Second {
		select {
		case <-w.interrupted:
		default:
			close(w.interrupted)
		}
	}
	return nil
}
func (w *stalledWriter) Write([]byte) (int, error) {
	close(w.started)
	<-w.interrupted
	return 0, os.ErrDeadlineExceeded
}
func TestRevokeInterruptsActiveStream(t *testing.T) {
	f := fixture(t)
	f.publish(t, f.manifest(t, 1))
	if e := f.a.Import(context.Background(), "demo"); e != nil {
		t.Fatal(e)
	}
	h := f.a.Handler()
	q, e := transport.Fixture("urn:neptone:device:listener", false)
	if e != nil {
		t.Fatal(e)
	}
	p, _ := pem.Decode(q.Cert)
	leaf, e := x509.ParseCertificate(p.Bytes)
	if e != nil {
		t.Fatal(e)
	}
	d := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	b, _ := json.Marshal(core.Enrollment{URI: leaf.URIs[0].String(), Fingerprint: hex.EncodeToString(d[:]), AccountID: "listener", Role: "listener"})
	w := f.req(h, "POST", "/v1/admin/devices", string(b), nil)
	if w.Code != 201 {
		t.Fatalf("enroll %d: %s", w.Code, w.Body)
	}
	var result map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &result)
	if w = f.req(h, "PUT", "/v1/admin/accounts/listener/grants", `{"libraries":["demo"]}`, nil); w.Code != 200 {
		t.Fatal(w.Code)
	}
	var track string
	if e = f.a.Read().QueryRow("SELECT id FROM tracks").Scan(&track); e != nil {
		t.Fatal(e)
	}
	r := httptest.NewRequest("GET", "/v1/tracks/"+track+"/audio", nil)
	r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}, VerifiedChains: [][]*x509.Certificate{{leaf}}}
	stalled := &stalledWriter{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	done := make(chan struct{})
	go func() { defer close(done); h.ServeHTTP(stalled, r) }()
	select {
	case <-stalled.started:
	case <-time.After(time.Second):
		t.Fatal("stream never began")
	}
	if got := f.req(h, "DELETE", "/v1/admin/devices/"+result["device_id"], "", nil); got.Code != 200 {
		t.Fatal(got.Code)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stream not interrupted")
	}
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, r)
	if recorder.Code != 403 {
		t.Fatal("revoked device was allowed")
	}
}
