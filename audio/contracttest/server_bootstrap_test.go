package contracttest

// This is the only file that depends on how the server is packaged, built,
// seeded and how it registers routes. When internal/server is restructured,
// fix startServer, the seed helpers and registeredRoutes here.

import (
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
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/audio/server"
	"github.com/it-is-i-lobster-tail/mediavault/podcasts/feed"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport/tlstest"
)

// fixture is a running in-process server with seeded audiobook and podcast
// content in one library ("demo") and a bootstrapped operator device.
type fixture struct {
	app      *server.App
	cfg      server.Config
	handler  http.Handler
	operator *x509.Certificate
	// enroll serves the enrollment listener (the second server in the
	// contract); lab holds its TLS material, including the issuing CA.
	enroll http.Handler
	lab    *tlstest.Lab
	// Audiobook media seeded by seedAudiobook.
	trackPayload []byte
	trackDigest  string
}

// startServer creates disposable state, a bootstrap operator and the real
// handler, the same way internal/server's own tests do.
func startServer(t *testing.T) *fixture {
	t.Helper()
	return startServerWith(t, nil)
}

// startServerWith is startServer with a hook that adjusts the configuration
// (d is the fixture's state directory) before the server opens.
// A build-tagged integration harness selects fresh PostgreSQL databases.
var selectStorage func(*server.Config)

func startServerWith(t *testing.T, tune func(c *server.Config, d string)) *fixture {
	t.Helper()
	d := t.TempDir()
	c := server.Config{
		ServerName: "localhost", StateDir: d + "/state", BackupDir: d + "/backup", ExchangeDir: d + "/exchange",
		TLSDir: d + "/tls", ScratchDir: d + "/scratch", Libraries: map[string]string{"demo": d + "/media"},
		BootstrapFile: d + "/enroll",
		Podcasts: &server.PodcastConfig{
			Staging: d + "/pod-input", Reports: d + "/pod-reports", Store: d + "/pod-store", MaxBytes: 512 << 20,
			Sources: []server.PodcastSource{{ID: "source", Library: "demo", Title: "Fixture"}},
		},
	}
	for _, p := range []string{c.StateDir, c.BackupDir, c.ExchangeDir, c.TLSDir, c.ScratchDir, c.Libraries["demo"], c.Podcasts.Staging, c.Podcasts.Reports, c.Podcasts.Store} {
		must(t, os.Mkdir(p, 0700))
	}
	must(t, os.WriteFile(c.Libraries["demo"]+"/.neptone-library", []byte("demo"), 0600))
	op, fp := newDeviceCert(t, "operator")
	b, _ := json.Marshal(server.Enrollment{URI: op.URIs[0].String(), Fingerprint: fp, AccountID: "operator", Role: "operator"})
	must(t, os.WriteFile(c.BootstrapFile, b, 0600))
	if selectStorage != nil {
		selectStorage(&c)
	}
	must(t, server.Initialize(c))
	c.BootstrapFile = ""
	if c.Storage.PostgreSQL() && os.Getenv("NEPTONE_TEST_ACTIVE_ACTIVE") == "1" {
		c.Storage.ActiveActive = true
	}
	// A mixed library: the music root of "demo" (seeded by seedMusic).
	c.LibraryRoots = map[string]map[string]string{"demo": {"music": d + "/music"}}
	must(t, os.Mkdir(d+"/music", 0700))
	must(t, os.WriteFile(d+"/music/.neptone-library", []byte("demo"), 0600))
	if ff, e := exec.LookPath("ffmpeg"); e == nil {
		c.FFmpeg = ff
	}
	c.Enrollment = &server.EnrollmentConfig{Listen: "127.0.0.1:8444", EnrollAddress: "neptone.internal:8444", APIAddress: "neptone.internal:8443"}
	if tune != nil {
		tune(&c, d)
	}
	a, e := server.Open(c)
	must(t, e)
	t.Cleanup(a.Close)
	// Online issuing for enrollment and renewal. Client trust stays unset, so
	// the fixture's single-certificate fake TLS states authenticate as under
	// the legacy shared root.
	lab := tlstest.NewLab(t, tlstest.Options{})
	a.Enroll.SetBundle(lab.Bundle(t))
	return &fixture{app: a, cfg: c, handler: a.Handler(), operator: op, enroll: a.Enroll.RedeemHandler(), lab: lab}
}

// newDeviceCert returns a disposable ML-DSA-65 client leaf for
// urn:neptone:device:<name> and its SPKI SHA-256 fingerprint.
func newDeviceCert(t *testing.T, name string) (*x509.Certificate, string) {
	t.Helper()
	p, e := transport.Fixture("urn:neptone:device:"+name, false)
	must(t, e)
	block, _ := pem.Decode(p.Cert)
	cert, e := x509.ParseCertificate(block.Bytes)
	must(t, e)
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return cert, hex.EncodeToString(sum[:])
}

// serve sends one request through the handler. A nil cert sends no client
// certificate; otherwise the request carries a verified TLS state for it.
func (f *fixture) serve(cert *x509.Certificate, r *http.Request) *httptest.ResponseRecorder {
	if cert != nil {
		r.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}, VerifiedChains: [][]*x509.Certificate{{cert}}}
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

// serveEnroll sends one request to the enrollment listener's handler from
// the given source address (empty: the httptest default).
func (f *fixture) serveEnroll(remote string, r *http.Request) *httptest.ResponseRecorder {
	if remote != "" {
		r.RemoteAddr = remote
	}
	w := httptest.NewRecorder()
	f.enroll.ServeHTTP(w, r)
	return w
}

// seedAudiobook publishes one book with one MP3 track and imports it.
func (f *fixture) seedAudiobook(t *testing.T) {
	t.Helper()
	root := f.cfg.Libraries["demo"]
	f.trackPayload = []byte("0123456789")
	must(t, os.WriteFile(filepath.Join(root, "one.mp3"), f.trackPayload, 0600))
	st, e := os.Stat(filepath.Join(root, "one.mp3"))
	must(t, e)
	sum := sha256.Sum256(f.trackPayload)
	f.trackDigest = hex.EncodeToString(sum[:])
	m := catalog.Manifest{Version: 1, LibraryID: "demo", Generation: 1, Complete: true, Books: []catalog.Book{{
		Title: "Été fixture", Author: "Author", Narrator: "Narrator", Series: "Series",
		Tracks: []catalog.Track{{Path: "one.mp3", Size: int64(len(f.trackPayload)), Digest: f.trackDigest, Codec: "mp3",
			MTimeNS: st.ModTime().UnixNano(), DurationMS: 1000, Disc: 1, Number: 1,
			Chapters: []catalog.Chapter{{Title: "First", StartMS: 0, EndMS: 600}, {Title: "Second", StartMS: 600, EndMS: 1000}}}},
	}}}
	raw, e := json.Marshal(m)
	must(t, e)
	must(t, os.WriteFile(filepath.Join(f.cfg.ExchangeDir, "demo.json"), raw, 0600))
	must(t, f.app.Import(context.Background(), "demo"))
}

// musicFile is one seeded music file.
type musicFile struct {
	path, payload, title, artist, album string
	number                              int
	artwork                             string
	// codec and container default to mp3; durationMS to 1000.
	codec, container string
	durationMS       int64
	lossless         bool
}

// seedMusic publishes one generation of the music root of "demo" and
// imports it. art is an optional folder cover (PNG bytes) at Cover/cover.png.
func (f *fixture) seedMusic(t *testing.T, generation int64, art []byte, files ...musicFile) {
	t.Helper()
	root := f.cfg.LibraryRoots["demo"]["music"]
	m := catalog.Manifest{Version: 1, LibraryID: "demo", MediaKind: "music", Generation: generation, Complete: true}
	if art != nil {
		must(t, os.MkdirAll(filepath.Join(root, "Cover"), 0700))
		must(t, os.WriteFile(filepath.Join(root, "Cover/cover.png"), art, 0600))
		st, e := os.Stat(filepath.Join(root, "Cover/cover.png"))
		must(t, e)
		h := fmt.Sprintf("%x", sha256.Sum256(art))
		m.Artwork = []catalog.Artwork{{Hash: h, Path: "Cover/cover.png", Digest: h, Size: int64(len(art)), MTimeNS: st.ModTime().UnixNano()}}
	}
	for _, x := range files {
		if x.codec == "" {
			x.codec, x.container = "mp3", "mp3"
		}
		if x.durationMS == 0 {
			x.durationMS = 1000
		}
		full := filepath.Join(root, x.path)
		must(t, os.MkdirAll(filepath.Dir(full), 0700))
		if _, e := os.Stat(full); e != nil {
			must(t, os.WriteFile(full, []byte(x.payload), 0600))
		}
		st, e := os.Stat(full)
		must(t, e)
		m.Tracks = append(m.Tracks, catalog.MusicTrack{Path: x.path, Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(x.payload))), Size: int64(len(x.payload)), MTimeNS: st.ModTime().UnixNano(),
			DurationMS: x.durationMS, Codec: x.codec, Container: x.container, BitrateKbps: 320, SampleRate: 44100, Channels: 2, Lossless: x.lossless,
			Title: x.title, Artists: []string{x.artist}, Album: x.album, Disc: 1, Number: x.number, Year: 2020, Genres: []string{"Ambient"}, Artwork: x.artwork})
	}
	must(t, m.Validate())
	raw, e := json.Marshal(m)
	must(t, e)
	must(t, os.WriteFile(filepath.Join(f.cfg.ExchangeDir, catalog.ManifestFile("demo", "music", false)), raw, 0600))
	must(t, f.app.Import(context.Background(), "demo"))
}

// podEpisode describes one episode in a staged podcast batch; empty audio
// means a pending episode without media.
type podEpisode struct{ key, title, published, audio, codec string }

// seedPodcastBatch stages and imports one offline podcast batch for "source".
func (f *fixture) seedPodcastBatch(t *testing.T, id string, generation int64, eps ...podEpisode) {
	t.Helper()
	p := f.cfg.Podcasts
	must(t, os.Mkdir(filepath.Join(p.Staging, id), 0700))
	b := podfeed.Batch{Version: 1, ID: id, Source: "source", Generation: generation, Title: "Fixture show", Publisher: "Fixture publisher"}
	for i, ep := range eps {
		x := podfeed.Episode{Key: ep.key, Title: ep.title, Published: ep.published, InFeed: true, Status: "pending", DurationMS: 1000}
		if ep.audio != "" {
			if ep.codec == "" {
				ep.codec = "mp3"
			}
			name := fmt.Sprintf("%s/episode-%d.%s", id, i, ep.codec)
			must(t, os.WriteFile(filepath.Join(p.Staging, name), []byte(ep.audio), 0600))
			x.Status, x.Codec, x.File, x.Bytes = "available", ep.codec, name, int64(len(ep.audio))
			x.Digest = fmt.Sprintf("%x", sha256.Sum256([]byte(ep.audio)))
		}
		b.Episodes = append(b.Episodes, x)
	}
	raw, e := json.Marshal(b)
	must(t, e)
	must(t, os.WriteFile(filepath.Join(p.Reports, id+".json"), raw, 0600))
	must(t, f.app.ImportPodcasts(context.Background()))
}

// registeredRoutes returns "METHOD /v1/path" for every route the live
// router registered when the fixture built its handler.
func (f *fixture) registeredRoutes(t *testing.T) []string {
	t.Helper()
	out := f.app.Routes()
	if len(out) == 0 {
		t.Fatal("the server registered no routes; update server_bootstrap_test.go")
	}
	return out
}

func must(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}
