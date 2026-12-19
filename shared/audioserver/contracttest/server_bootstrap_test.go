package contracttest

// This is the only file that depends on how the server is packaged, built,
// seeded and how it registers routes. When internal/server is restructured,
// fix startServer, the seed helpers and registeredRoutes here.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
	podfeed "github.com/it-is-i-lobster-tail/mediavault/podcasts/feed"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audioserver"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

// fixture is a running in-process server with seeded audiobook and podcast
// content in one library ("demo") and a signed-in admin.
type fixture struct {
	app      *audioserver.App
	cfg      audioserver.Config
	handler  http.Handler
	x        *audiocoretest.Fixture
	operator *audiocoretest.Caller
	// Audiobook media seeded by seedAudiobook.
	trackPayload []byte
	trackDigest  string
}

// startServer creates disposable state, an admin and the real handler.
func startServer(t *testing.T) *fixture {
	t.Helper()
	return startServerWith(t, nil)
}

// startServerWith is startServer with a hook that adjusts the configuration
// (d is the fixture's state directory) before the server opens.
func startServerWith(t *testing.T, tune func(c *audioserver.Config, d string)) *fixture {
	t.Helper()
	return serverWithClock(t, tune, nil)
}
func serverWithClock(t *testing.T, tune func(c *audioserver.Config, d string), now func() time.Time) *fixture {
	t.Helper()
	d := t.TempDir()
	c := audioserver.Config{
		StateDir: d + "/state", ExchangeDir: d + "/exchange", ScratchDir: d + "/scratch", MediaRoots: map[string]string{"demo": d + "/media"},
		SyncCursorKey: audiocoretest.SyncCursorKey(t, vault.GenerateKeyFile()),
		Podcasts: &audioserver.PodcastConfig{
			Staging: d + "/pod-input", Reports: d + "/pod-reports", Store: d + "/pod-store", MaxBytes: 512 << 20,
			Sources: []audioserver.PodcastSource{{ID: "source", Library: "pods", Title: "Fixture"}},
		},
	}
	for _, p := range []string{c.StateDir, c.ExchangeDir, c.ScratchDir, c.MediaRoots["demo"], c.Podcasts.Staging, c.Podcasts.Reports, c.Podcasts.Store} {
		must(t, os.Mkdir(p, 0700))
	}
	must(t, os.WriteFile(c.MediaRoots["demo"]+"/.mediavault-library", []byte("demo"), 0600))
	// A mixed library: the music root of "demo" (seeded by seedMusic).
	c.MediaRoots["music"] = d + "/music"
	must(t, os.Mkdir(d+"/music", 0700))
	must(t, os.WriteFile(d+"/music/.mediavault-library", []byte("demo"), 0600))
	if ff, e := exec.LookPath("ffmpeg"); e == nil {
		c.FFmpeg = ff
	}
	if tune != nil {
		tune(&c, d)
	}
	database, e := db.OpenTest(context.Background(), c.StateDir+"/mediavault.db")
	must(t, e)
	t.Cleanup(func() { database.Close() })
	for id, dir := range c.MediaRoots {
		k := "music"
		if id == "demo" {
			k = "audiobooks"
		}
		audiocoretest.SeedLibrary(t, database, id, k, dir)
	}
	audiocoretest.SeedLibrary(t, database, "pods", "podcasts", "")
	a, e := audioserver.Open(c, database, access.New(database, accesstest.Keys{}, now), audiocoretest.Quiet())
	must(t, e)
	t.Cleanup(a.Close)
	x := audiocoretest.On(c, database)
	x.App = a.App
	return &fixture{app: a, cfg: c, handler: a.Handler(x.Check), x: x, operator: x.SignIn(t, "admin-device", "admin")}
}

// serve sends one request through the handler as the caller (nil: no
// access token).
func (f *fixture) serve(c *audiocoretest.Caller, r *http.Request) *httptest.ResponseRecorder {
	if c != nil {
		r.Header.Set("Authorization", "Bearer "+c.Token)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

// seedAudiobook publishes one book with one MP3 track and imports it.
func (f *fixture) seedAudiobook(t *testing.T) {
	t.Helper()
	root := f.cfg.MediaRoots["demo"]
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
	must(t, f.app.CatchUpSearch(context.Background()))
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
	root := f.cfg.MediaRoots["music"]
	m := catalog.Manifest{Version: 1, LibraryID: "music", MediaKind: "music", Generation: generation, Complete: true}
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
	must(t, os.WriteFile(filepath.Join(f.cfg.ExchangeDir, "music.json"), raw, 0600))
	must(t, f.app.Import(context.Background(), "music"))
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
