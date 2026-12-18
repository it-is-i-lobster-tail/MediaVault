package downloads

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	audiobook "github.com/it-is-i-lobster-tail/mediavault/audiobooks"
	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode"
	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode/transcodetest"
	"github.com/it-is-i-lobster-tail/mediavault/music"
	podcast "github.com/it-is-i-lobster-tail/mediavault/podcasts"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

type fx struct {
	t     *testing.T
	x     *audiocoretest.Fixture
	app   *audiocore.App
	h     http.Handler
	fake  *transcodetest.Fake
	mod   *Module
	cache string
	// listener device on account "listener" with the demo grant
	leaf   *audiocoretest.Caller
	device string
	// music root of the demo library and its manifest state
	musicRoot   string
	musicGen    int64
	musicTracks map[string]catalog.MusicTrack
}

func newFx(t *testing.T, tune func(*audiocore.TranscodeConfig), run audiotranscode.Runner) *fx {
	t.Helper()
	f := &fx{t: t, fake: &transcodetest.Fake{}}
	if run == nil {
		run = f.fake
	}
	mods := func() []audiocore.Module {
		f.mod = NewWithRunner(func() audiotranscode.Runner { return run })
		return []audiocore.Module{audiobook.New(), podcast.New(), music.New(), f.mod}
	}
	f.x = audiocoretest.New(t, mods)
	f.x.App.Close()
	f.cache = filepath.Join(t.TempDir(), "cache")
	tc := &audiocore.TranscodeConfig{CacheDir: f.cache, CacheMaxBytes: 1 << 30, Workers: 1, LiveStreams: 2}
	if tune != nil {
		tune(tc)
	}
	f.x.Config.Transcode = tc
	f.musicRoot = filepath.Join(filepath.Dir(f.x.Config.Libraries["demo"]), "music")
	if e := os.Mkdir(f.musicRoot, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(f.musicRoot, ".mediavault-library"), []byte("demo"), 0600); e != nil {
		t.Fatal(e)
	}
	f.x.Config.LibraryRoots = map[string]map[string]string{"demo": {audiocore.KindMusic: f.musicRoot}}
	f.musicTracks = map[string]catalog.MusicTrack{}
	if e := f.x.Config.ValidateTranscode(); e != nil {
		t.Fatal(e)
	}
	f.open()
	f.leaf, f.device = f.x.Enroll(t, f.h, "listener", "listener")
	f.mustStatus(f.op("PUT", "/v1/admin/accounts/listener/grants", `{"libraries":["demo"]}`, nil), 200)
	return f
}

func (f *fx) open() {
	f.app = f.x.Open(f.t)
	f.h = f.x.Handler()
}

// restart closes and reopens the app with the same configuration.
func (f *fx) restart(run audiotranscode.Runner) {
	f.app.Close()
	if run != nil {
		f.fake = nil
		mods := func() []audiocore.Module {
			f.mod = NewWithRunner(func() audiotranscode.Runner { return run })
			return []audiocore.Module{audiobook.New(), podcast.New(), music.New(), f.mod}
		}
		f.x.Modules = mods
	}
	f.open()
}

func (f *fx) svc() *audiotranscode.Service { return f.mod.Service() }

func (f *fx) req(leaf *audiocoretest.Caller, method, path, body string, h map[string]string) *httptest.ResponseRecorder {
	return audiocoretest.Serve(f.h, audiocoretest.Request(leaf, method, path, body, h))
}
func (f *fx) as(method, path, body string, h map[string]string) *httptest.ResponseRecorder {
	return f.req(f.leaf, method, path, body, h)
}
func (f *fx) op(method, path, body string, h map[string]string) *httptest.ResponseRecorder {
	return f.req(f.x.Admin, method, path, body, h)
}

func (f *fx) mustStatus(w *httptest.ResponseRecorder, code int) *httptest.ResponseRecorder {
	f.t.Helper()
	if w.Code != code {
		f.t.Fatalf("status %d, want %d: %s", w.Code, code, w.Body)
	}
	return w
}

func (f *fx) problem(w *httptest.ResponseRecorder, code int, problem string) {
	f.t.Helper()
	var p struct{ Code string }
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	if w.Code != code || p.Code != problem {
		f.t.Fatalf("got %d %q, want %d %q (%s)", w.Code, p.Code, code, problem, w.Body)
	}
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if e := json.Unmarshal(w.Body.Bytes(), &v); e != nil {
		t.Fatalf("decode %s: %v", w.Body, e)
	}
	return v
}

// addBook writes fake source files and inserts a book with one track each.
func (f *fx) addBook(title string, srcs ...audiotranscode.SourceInfo) (string, []string) {
	f.t.Helper()
	book := audiocore.NewID()
	var tracks []string
	e := f.app.Write(f.t.Context(), func(tx *sql.Tx) error {
		if _, e := tx.Exec("INSERT INTO books(id,library_id,title,author,narrator,series,available) VALUES(?,?,?,?,?,?,1)", book, "demo", title, "Author", "", ""); e != nil {
			return e
		}
		for i, s := range srcs {
			id := audiocore.NewID()
			rel := book + "-" + fmt.Sprint(i) + ".bin"
			digest, size, mtime := f.writeSource(rel, s)
			if _, e := tx.Exec("INSERT INTO tracks VALUES(?,?,?,?,?,?,?,?,?,?,1)", id, book, rel, digest, size, mtime, s.DurationMS, s.Codec, i, []byte("[]")); e != nil {
				return e
			}
			tracks = append(tracks, id)
		}
		return nil
	})
	if e != nil {
		f.t.Fatal(e)
	}
	return book, tracks
}

func (f *fx) writeSource(rel string, s audiotranscode.SourceInfo) (string, int64, int64) {
	f.t.Helper()
	p := filepath.Join(f.x.Config.Libraries["demo"], rel)
	b := transcodetest.Source(s)
	_ = os.Remove(p)
	if e := os.WriteFile(p, b, 0600); e != nil {
		f.t.Fatal(e)
	}
	st, _ := os.Stat(p)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), st.Size(), st.ModTime().UnixNano()
}

// replaceTrack simulates a re-import with new audio for a track.
func (f *fx) replaceTrack(track string, s audiotranscode.SourceInfo) {
	f.t.Helper()
	var rel string
	if e := f.app.Read().QueryRow("SELECT path FROM tracks WHERE id=?", track).Scan(&rel); e != nil {
		f.t.Fatal(e)
	}
	time.Sleep(10 * time.Millisecond)
	digest, size, mtime := f.writeSource(rel, s)
	if e := f.app.Write(f.t.Context(), func(tx *sql.Tx) error {
		_, e := tx.Exec("UPDATE tracks SET digest=?,size=?,mtime_ns=? WHERE id=?", digest, size, mtime, track)
		return e
	}); e != nil {
		f.t.Fatal(e)
	}
}

func mp3(kbps int, ms int64) audiotranscode.SourceInfo {
	return audiotranscode.SourceInfo{Container: "mp3", Codec: "mp3", BitRate: int64(kbps) * 1000, SampleRate: 44100, Channels: 2, DurationMS: ms}
}

// eventually polls cond for up to 5 s.
func (f *fx) eventually(what string, cond func() bool) {
	f.t.Helper()
	f.eventuallyFor(what, 5*time.Second, cond)
}

// eventuallyFor polls cond every 10 ms until d has passed.
func (f *fx) eventuallyFor(what string, d time.Duration, cond func() bool) {
	f.t.Helper()
	// The wait backs off to 200 ms: conditions that poll the API count
	// against the device's 600 requests a minute, which a slow ffmpeg run
	// polled every 10 ms used up.
	wait := 10 * time.Millisecond
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(wait) {
		if cond() {
			return
		}
		wait = min(2*wait, 200*time.Millisecond)
	}
	f.t.Fatalf("timed out waiting for %s", what)
}

func (f *fx) cached(src audiotranscode.SourceInfo, track, profile string) (audiotranscode.Entry, bool) {
	m, e := f.app.ResolveMedia(f.t.Context(), audiocore.Principal{AccountID: "listener"}, audiocore.MediaRef{Kind: audiocore.KindAudiobook, ID: track})
	if e != nil {
		f.t.Fatal(e)
	}
	info, plan, e := f.svc().PlanFor(f.t.Context(), audiocore.MediaRef{Kind: audiocore.KindAudiobook, ID: track}, m)
	if e != nil {
		f.t.Fatal(e)
	}
	rep, ok := audiotranscode.Find(plan, profile)
	if !ok {
		f.t.Fatalf("profile %s not offered", profile)
	}
	return f.svc().Cache.Peek(f.svc().Key(info, rep))
}

// server serves the handler over a real HTTP connection, every request as
// caller (for streaming tests).
func (f *fx) server(caller *audiocoretest.Caller) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+caller.Token)
		f.h.ServeHTTP(w, r)
	}))
	f.t.Cleanup(s.Close)
	return s
}

func jsonBody(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

var _ = strings.Contains
