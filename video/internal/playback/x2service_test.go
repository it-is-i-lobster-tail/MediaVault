package playback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback/playbacktest"
)

func (fx *fixture) x2SetProbe(fileID string, p worker.ProbeResult) {
	fx.t.Helper()
	ctx := context.Background()
	b, err := json.Marshal(p)
	if err != nil {
		fx.t.Fatal(err)
	}
	var d *int64
	if p.DurationMS > 0 {
		v := p.DurationMS
		d = &v
	}
	if err := fx.f.Store.Write(ctx, func(w *library.Writer) error {
		return w.SetProbeResult(ctx, fileID, library.ProbeData{Container: p.Container, DurationMs: d, Probe: b})
	}); err != nil {
		fx.t.Fatal(err)
	}
}

// ------------------------------------------------------------- subtitles

// x2SubsWorker wraps the fake worker, dropping chosen streams from
// /v1/subtitles answers (as the worker does for a stream it will not
// convert) and counting calls.
type x2SubsWorker struct {
	*playbacktest.FakeWorker
	drop map[int]bool
	vtt  func(stream int) string
}

func (w *x2SubsWorker) Subtitles(ctx context.Context, r worker.SubtitlesRequest) (*worker.SubtitlesResult, error) {
	res, err := w.FakeWorker.Subtitles(ctx, r)
	if err != nil {
		return nil, err
	}
	out := &worker.SubtitlesResult{}
	for _, tr := range res.Subtitles {
		if w.drop[tr.Stream] {
			continue
		}
		if w.vtt != nil {
			tr.VTT = w.vtt(tr.Stream)
		}
		out.Subtitles = append(out.Subtitles, tr)
	}
	return out, nil
}

func x2TextSubs(from, n int) []worker.SubtitleStream {
	var out []worker.SubtitleStream
	for i := 0; i < n; i++ {
		out = append(out, worker.SubtitleStream{Index: from + i, Codec: "subrip", Text: true, Language: "en"})
	}
	return out
}

// TestX2SubtitlesManyTracksAllDeliverable: every track the session lists
// as deliverable (with a URL) must be served. More text tracks than one
// /v1/subtitles call may carry (worker.MaxSubtitleStreams) must not leave
// advertised tracks that 404 forever.
func TestX2SubtitlesManyTracksAllDeliverable(t *testing.T) {
	ctx := context.Background()
	fx := newFixtureWith(t, func(d *Deps) { d.PrepareWait = 2 * time.Second })
	p := hlsProbe()
	// The scan keeps at most 64 streams of a kind (scan.maxProbeStreams) which
	// equals worker.MaxSubtitleStreams; this pins that coupling: with 65 text
	// tracks the 65th would be advertised and never served.
	n := worker.MaxSubtitleStreams
	p.Subtitles = x2TextSubs(10, n)
	fx.x2SetProbe(fx.hlsFileID, p)
	fx.f.Store.SetKeyframes(ctx, fx.hlsFileID, 0, x2Index(1, 1)) // not current: forces nothing
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	fx.drain()
	sess := mustResolve(t, fx, v)
	var bad []string
	for _, st := range v.SubtitleTracks {
		if !st.Deliverable || st.URL == "" {
			continue
		}
		if _, err := fx.svc.SubtitleVTT(ctx, sess, st.Key); err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", st.Key, err))
		}
	}
	if len(bad) > 0 {
		t.Fatalf("%d advertised deliverable subtitle tracks cannot be served (first: %s)", len(bad), bad[0])
	}
}

// TestX2SubtitlesOnePrefetchCallForConcurrentSessions: many sessions for
// one file make one /v1/subtitles call and no more after the cache is
// written.
func TestX2SubtitlesOnePrefetchCallForConcurrentSessions(t *testing.T) {
	ctx := context.Background()
	nw := &x2NoTxWorker{FakeWorker: playbacktest.New()}
	fx := newFixtureWith(t, func(d *Deps) { d.Worker = nw })
	nw.dbExec = func(ctx context.Context) error {
		_, err := fx.f.DB.ExecContext(ctx, `UPDATE users SET updated_at = updated_at WHERE id = ''`)
		return err
	}
	fx.w = nw.FakeWorker
	gate := make(chan struct{})
	fx.w.SubtitlesGate = gate
	ps := fx.x2Principals(10)
	for _, p := range ps {
		if _, err := fx.svc.Create(ctx, p, CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.hlsFileID, Capabilities: appleTVCaps()}); err != nil {
			t.Fatal(err)
		}
	}
	close(gate)
	fx.drain()
	if n := len(fx.w.Counts().SubtitlesReqs); n != 1 {
		t.Fatalf("%d /v1/subtitles calls for 10 concurrent sessions, want 1", n)
	}
	if nw.violations.Load() != 0 {
		t.Fatal("subtitle worker call ran with a database connection held")
	}
	// Cache layout: directories 0700, files 0600.
	root := filepath.Join(fx.dataDir, "subtitles")
	found := 0
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		perm := info.Mode().Perm()
		if info.IsDir() && perm != 0o700 {
			t.Errorf("%s is %o, want 0700", path, perm)
		}
		if !info.IsDir() {
			found++
			if perm != 0o600 {
				t.Errorf("%s is %o, want 0600", path, perm)
			}
			if strings.HasPrefix(info.Name(), ".") {
				t.Errorf("temporary file %s left behind", path)
			}
		}
		return nil
	})
	if found == 0 {
		t.Fatal("nothing cached")
	}
}

// TestX2SubtitlesPartialFailureAndUndeliverable: a track the worker leaves
// out is a plain not-found for that track only; the others are served; a
// bitmap track, an unknown key and a key of another form are not-found
// without a worker call; and a track the worker keeps omitting does not
// make every request re-read the whole file.
func TestX2SubtitlesPartialFailureAndUndeliverable(t *testing.T) {
	ctx := context.Background()
	nw := &x2SubsWorker{FakeWorker: playbacktest.New(), drop: map[int]bool{4: true}}
	fx := newFixtureWith(t, func(d *Deps) { d.Worker = nw; d.PrepareWait = time.Second })
	p := hlsProbe()
	p.Subtitles = []worker.SubtitleStream{
		{Index: 3, Codec: "subrip", Text: true, Language: "en"},
		{Index: 4, Codec: "ass", Text: true, Language: "de"},
		{Index: 5, Codec: "hdmv_pgs_subtitle", Language: "fr"},
	}
	fx.x2SetProbe(fx.hlsFileID, p)
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	fx.drain()
	sess := mustResolve(t, fx, v)
	if b, err := fx.svc.SubtitleVTT(ctx, sess, "e3"); err != nil || len(b) == 0 {
		t.Fatalf("e3: %v", err)
	}
	for _, key := range []string{"e5", "e99", "x1", "E3", "e3/../e3", "e03", ""} {
		before := len(nw.Counts().SubtitlesReqs)
		if _, err := fx.svc.SubtitleVTT(ctx, sess, key); !errors.Is(err, ErrNotFound) {
			t.Errorf("key %q: %v, want ErrNotFound", key, err)
		}
		if len(nw.Counts().SubtitlesReqs) != before {
			t.Errorf("key %q caused a worker call", key)
		}
	}
	before := len(nw.Counts().SubtitlesReqs)
	for i := 0; i < 6; i++ {
		if _, err := fx.svc.SubtitleVTT(ctx, sess, "e4"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("omitted track: %v, want ErrNotFound", err)
		}
	}
	if calls := len(nw.Counts().SubtitlesReqs) - before; calls > 1 {
		t.Errorf("6 requests for a track the worker omits made %d worker calls that each read the whole file", calls)
	}
}

// TestX2SubtitleCacheFollowsTheFile: a changed media file (mtime) never
// serves the old cached conversion, and older versions are removed.
func TestX2SubtitleCacheFollowsTheFile(t *testing.T) {
	ctx := context.Background()
	nw := &x2SubsWorker{FakeWorker: playbacktest.New()}
	gen := 1
	nw.vtt = func(int) string { return fmt.Sprintf("WEBVTT\n\nversion %d\n", gen) }
	fx := newFixtureWith(t, func(d *Deps) { d.Worker = nw; d.PrepareWait = time.Second })
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	fx.drain()
	sess := mustResolve(t, fx, v)
	b, err := fx.svc.SubtitleVTT(ctx, sess, "e3")
	if err != nil || !strings.Contains(string(b), "version 1") {
		t.Fatalf("v1: %q %v", b, err)
	}
	path := filepath.Join(fx.films, "The Matrix (1999)", "The Matrix (1999) - 4K.mkv")
	later := time.Now().Add(2 * time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	gen = 2
	b, err = fx.svc.SubtitleVTT(ctx, sess, "e3")
	if err != nil || !strings.Contains(string(b), "version 2") {
		t.Fatalf("after the file changed: %q %v (stale cache?)", b, err)
	}
	fx.drain()
	var files []string
	_ = filepath.Walk(filepath.Join(fx.dataDir, "subtitles"), func(p string, i os.FileInfo, err error) error {
		if err == nil && !i.IsDir() && strings.Contains(i.Name(), "-e3-") {
			files = append(files, i.Name())
		}
		return nil
	})
	if len(files) != 1 {
		t.Errorf("cache files for e3: %v, want only the current version", files)
	}
}

// ------------------------------------------------------- multivariant playlist

func x2Attrs(t *testing.T, line string) map[string]string {
	t.Helper()
	i := strings.Index(line, ":")
	s := line[i+1:]
	out := map[string]string{}
	for len(s) > 0 {
		eq := strings.Index(s, "=")
		if eq < 0 {
			t.Fatalf("attribute without value in %q", line)
		}
		key := s[:eq]
		s = s[eq+1:]
		var val string
		if strings.HasPrefix(s, `"`) {
			end := strings.Index(s[1:], `"`)
			if end < 0 {
				t.Fatalf("unterminated quote in %q", line)
			}
			val = s[1 : 1+end]
			s = s[2+end:]
			out[key+"/q"] = "1"
		} else {
			end := strings.Index(s, ",")
			if end < 0 {
				end = len(s)
			}
			val = s[:end]
			s = s[end:]
		}
		if _, dup := out[key]; dup {
			t.Fatalf("duplicate attribute %s in %q", key, line)
		}
		out[key] = val
		if len(s) > 0 {
			if s[0] != ',' {
				t.Fatalf("junk after %s in %q", key, line)
			}
			s = s[1:]
		}
	}
	return out
}

var x2AllowedMedia = map[string]bool{"TYPE": true, "GROUP-ID": true, "NAME": true, "LANGUAGE": true, "DEFAULT": true,
	"AUTOSELECT": true, "CHANNELS": true, "URI": true, "FORCED": true, "CHARACTERISTICS": true}

var x2Hostile = []string{
	"", "English", "English", `Say "hi"`, "line\nbreak\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"x\",NAME=\"evil\",DEFAULT=YES,URI=\"http://evil/x.m3u8\"",
	"cr\rlf", `",DEFAULT=YES,FORCED=YES,URI="//evil`, strings.Repeat("long ", 60), " sep ", "tab\tnul\x00", "  ", "English (3)",
	"English (2)", "back\\slash", "comma,comma", "emoji \U0001F600", "\x7f del", "\u0085nel",
}

// TestX2MasterPlaylistAudioProperty: for random audio layouts (none, one,
// two, many; mixed codecs; duplicate and hostile titles and languages) the
// multivariant playlist is well formed: one audio group, NAMEs unique and
// equal to the session's reported names, exactly one DEFAULT=YES, one
// STREAM-INF whose CODECS lists the video codec and each delivered audio
// codec exactly once, and no injected lines or attributes.
func TestX2MasterPlaylistAudioProperty(t *testing.T) {
	ctx := context.Background()
	codecs := []string{"aac", "ac3", "eac3", "dts", "truehd", "flac", "opus", "mp3", "alac", "vorbis", "pcm_s16le"}
	langs := []string{"", "en", "eng", "und", "de", "fr-CA", "en\"x", "e n", "zho", "x-klingon-123456789"}
	rng := rand.New(rand.NewSource(42))
	fx := newFixtureWith(t, func(d *Deps) { d.PrepareWait = time.Second })
	iterations := 120
	if testing.Short() {
		iterations = 30
	}
	for it := 0; it < iterations; it++ {
		p := hlsProbe()
		na := []int{0, 1, 2, 3, 5, 9, 17}[rng.Intn(7)]
		p.Audio = nil
		for i := 0; i < na; i++ {
			a := worker.AudioStream{
				Index: 1 + i*2, Codec: codecs[rng.Intn(len(codecs))], Channels: []int{1, 2, 6, 8}[rng.Intn(4)],
				BitRate: int64(rng.Intn(2_000_000)), Language: langs[rng.Intn(len(langs))],
				Title: x2Hostile[rng.Intn(len(x2Hostile))], Default: rng.Intn(3) == 0,
			}
			p.Audio = append(p.Audio, a)
		}
		p.Subtitles = nil
		for i := 0; i < rng.Intn(4); i++ {
			p.Subtitles = append(p.Subtitles, worker.SubtitleStream{Index: 40 + i, Codec: "subrip", Text: true,
				Language: langs[rng.Intn(len(langs))], Title: x2Hostile[rng.Intn(len(x2Hostile))], Forced: rng.Intn(2) == 0, SDH: rng.Intn(2) == 0})
		}
		fx.x2SetProbe(fx.hlsFileID, p)
		req := CreateRequest{MediaFileID: fx.hlsFileID, Capabilities: appleTVCaps()}
		if na > 0 && rng.Intn(2) == 0 {
			sel := p.Audio[rng.Intn(na)].Index
			req.AudioStream = &sel
		}
		dev := fx.signIn(fx.f.AliceID, fmt.Sprintf("dev-prop-%d", it))
		v := fx.create(dev, req)
		sess := mustResolve(t, fx, v)
		b, err := fx.svc.MasterPlaylist(ctx, sess)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
		var audioNames []string
		defaults, audioLines, streamInf := 0, 0, 0
		var inf map[string]string
		subNames := map[string]bool{}
		for i, ln := range lines {
			switch {
			case ln == "" || strings.ContainsAny(ln, "\r\x00  \u0085"):
				t.Fatalf("iteration %d: bad line %d %q in\n%s", it, i, ln, b)
			case strings.HasPrefix(ln, "#EXT-X-MEDIA:"):
				a := x2Attrs(t, ln)
				for k := range a {
					if !strings.HasSuffix(k, "/q") && !x2AllowedMedia[k] {
						t.Fatalf("iteration %d: unexpected attribute %s in %q", it, k, ln)
					}
				}
				if a["TYPE"] == "AUDIO" {
					audioLines++
					if a["GROUP-ID"] != "audio" {
						t.Fatalf("iteration %d: group %q", it, a["GROUP-ID"])
					}
					audioNames = append(audioNames, a["NAME"])
					if a["DEFAULT"] == "YES" {
						defaults++
					}
				} else if a["TYPE"] == "SUBTITLES" {
					if subNames[a["NAME"]] {
						t.Fatalf("iteration %d: duplicate subtitle NAME %q", it, a["NAME"])
					}
					subNames[a["NAME"]] = true
				} else {
					t.Fatalf("iteration %d: TYPE %q", it, a["TYPE"])
				}
			case strings.HasPrefix(ln, "#EXT-X-STREAM-INF:"):
				streamInf++
				inf = x2Attrs(t, ln)
			case strings.HasPrefix(ln, "#EXT"):
			default:
				if ln != "v/media.m3u8" {
					t.Fatalf("iteration %d: stray line %q", it, ln)
				}
			}
		}
		if streamInf != 1 {
			t.Fatalf("iteration %d: %d STREAM-INF lines", it, streamInf)
		}
		if audioLines != len(v.AudioTracks) || audioLines != na {
			t.Fatalf("iteration %d: %d audio lines, %d tracks, %d streams", it, audioLines, len(v.AudioTracks), na)
		}
		if na > 0 && defaults != 1 {
			t.Fatalf("iteration %d: %d DEFAULT=YES\n%s", it, defaults, b)
		}
		if na == 0 && (inf["AUDIO"] != "" || defaults != 0) {
			t.Fatalf("iteration %d: audio attributes without audio", it)
		}
		seen := map[string]bool{}
		for i, n := range audioNames {
			if seen[n] || n == "" {
				t.Fatalf("iteration %d: NAME %q duplicated or empty in %v", it, n, audioNames)
			}
			seen[n] = true
			if v.AudioTracks[i].Name != n {
				t.Fatalf("iteration %d: playlist NAME %q != session name %q", it, n, v.AudioTracks[i].Name)
			}
		}
		// Every reported subtitle name equals the playlist's for deliverable tracks.
		for _, st := range v.SubtitleTracks {
			if st.Deliverable && !subNames[st.Name] {
				t.Fatalf("iteration %d: session subtitle name %q not in the playlist", it, st.Name)
			}
		}
		// CODECS: video once, then each distinct delivered audio codec once.
		parts := strings.Split(inf["CODECS"], ",")
		want := map[string]bool{}
		for _, a := range sess.Plan.Audio {
			want[a.Codecs] = true
		}
		if len(parts) != 1+len(want) {
			t.Fatalf("iteration %d: CODECS %q for audio codecs %v", it, inf["CODECS"], want)
		}
		got := map[string]bool{}
		for _, c := range parts[1:] {
			if got[c] || !want[c] {
				t.Fatalf("iteration %d: CODECS %q: %q repeated or unexpected (want %v)", it, inf["CODECS"], c, want)
			}
			got[c] = true
		}
		if strings.Contains(inf["CODECS"], "mp4a.40.2") != want["mp4a.40.2"] {
			t.Fatalf("iteration %d: aac mismatch in %q", it, inf["CODECS"])
		}
		// The delivered codec of each track must be one the client declared.
		for _, a := range v.AudioTracks {
			if !(a.Codec == "aac" || a.Codec == "ac3" || a.Codec == "eac3") {
				t.Fatalf("iteration %d: delivered codec %q is not one the client declared", it, a.Codec)
			}
		}
		runtime.Gosched()
	}
}

// ---------------------------------------------------- states, keep-alive, caps

// TestX2MediaKeepAliveBoundaries: media requests alone keep a session alive
// only up to MediaKeepAlive after the last authenticated request, then
// the idle timeout runs. Observed behaviour, asserted at the boundaries:
// the cap moves last_seen_at to last_api+2h, so the session still
// resolves until last_api+2h+30min and not after.
func TestX2MediaKeepAliveBoundaries(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{})
	psid, tok := tokenOf(t, v.URL)
	t0 := fx.clock.Now()
	// Media requests every 5 minutes up to api+2h.
	for fx.clock.Now().Before(t0.Add(MediaKeepAlive)) {
		fx.clock.Add(5 * time.Minute)
		if _, err := fx.svc.ResolveSigned(ctx, psid, tok); err != nil {
			t.Fatalf("at +%v: %v", fx.clock.Now().Sub(t0), err)
		}
	}
	// Media requests continue past the cap: they no longer extend it.
	for fx.clock.Now().Before(t0.Add(MediaKeepAlive + IdleTimeout - 5*time.Minute)) {
		fx.clock.Add(5 * time.Minute)
		if _, err := fx.svc.ResolveSigned(ctx, psid, tok); err != nil {
			t.Fatalf("at +%v: %v (the cap leaves the idle window)", fx.clock.Now().Sub(t0), err)
		}
	}
	fx.clock.Add(5*time.Minute + time.Millisecond)
	if _, err := fx.svc.ResolveSigned(ctx, psid, tok); !errors.Is(err, ErrNotFound) {
		t.Fatalf("media requests kept the session beyond api+2h30m: %v", err)
	}
	// An authenticated request resets the window.
	fx2 := newFixture(t)
	v2 := fx2.create(fx2.alice, CreateRequest{})
	p2, k2 := tokenOf(t, v2.URL)
	for i := 0; i < 3; i++ {
		for j := 0; j < 6; j++ {
			fx2.clock.Add(20 * time.Minute)
			if _, err := fx2.svc.ResolveSigned(ctx, p2, k2); err != nil {
				t.Fatalf("round %d step %d: %v", i, j, err)
			}
		}
		if _, err := fx2.svc.Get(ctx, fx2.alice, v2.ID); err != nil {
			t.Fatalf("round %d get: %v", i, err)
		}
	}
}

// TestX2TokenExpiryNeverOutlivesSession: the token expires at
// created_at+24h (whole seconds, rounded down) and the session ends at
// created_at+24h; at every millisecond around the boundary the token is
// never valid while the session is dead, and the view of an ended session
// has no url or expires_at.
func TestX2TokenExpiryNeverOutlivesSession(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{})
	psid, tok := tokenOf(t, v.URL)
	created := time.UnixMilli(v.CreatedAt)
	if want := created.Add(MaxSessionAge).Truncate(time.Second).UnixMilli(); v.ExpiresAt != want {
		t.Fatalf("expires_at %d, want %d", v.ExpiresAt, want)
	}
	fx.clock.Add(MaxSessionAge - time.Second - time.Duration(v.CreatedAt%1000)*time.Millisecond)
	for ms := -1500; ms <= 1500; ms += 50 {
		fx.clock.t = created.Add(MaxSessionAge + time.Duration(ms)*time.Millisecond)
		_, err := fx.svc.ResolveSigned(ctx, psid, tok)
		live := fx.clock.Now().UnixMilli()-v.CreatedAt <= MaxSessionAge.Milliseconds()
		if err == nil && !live {
			t.Fatalf("token resolved %d ms after the session's 24 h cap", ms)
		}
	}
	// Ended: no url, no expires_at.
	if n, err := fx.svc.Sweep(ctx); err != nil || n != 1 {
		t.Fatalf("sweep: %d %v", n, err)
	}
	item, err := fx.f.Store.GetItem(ctx, fx.f.Alice(), fx.f.MatrixID)
	if err != nil {
		t.Fatal(err)
	}
	ev := fx.svc.view(fx.row(v.ID), item)
	if ev.URL != "" || ev.ExpiresAt != 0 {
		t.Fatalf("ended session view has url %q expires_at %d", ev.URL, ev.ExpiresAt)
	}
	for _, st := range ev.SubtitleTracks {
		if st.URL != "" {
			t.Fatalf("ended session subtitle %s still has a url", st.Key)
		}
	}
	if ev.State != StateEnded {
		t.Fatalf("state %q", ev.State)
	}
}

// TestX2StateTransitions: playing/paused follow progress reports, stop sets
// stopped, sweep and new-session-on-device set ended; an ended session
// refuses reports; bad states are invalid; the other user's session is
// ErrNotFound and never ErrSessionEnded.
func TestX2StateTransitions(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{})
	if v.State != StatePlaying {
		t.Fatalf("state %q", v.State)
	}
	for _, st := range []string{StatePaused, StatePlaying, StatePaused} {
		if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 50_000, State: st}); err != nil {
			t.Fatal(err)
		}
		if got := fx.row(v.ID).State; got != st {
			t.Fatalf("state %q after reporting %q", got, st)
		}
	}
	for _, bad := range []string{"", "stopped", "ended", "PLAYING", "buffering"} {
		if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 1, State: bad}); !errors.Is(err, ErrInvalid) {
			t.Errorf("state %q: %v, want ErrInvalid", bad, err)
		}
	}
	if err := fx.svc.Progress(ctx, fx.bob, v.ID, ProgressReport{PositionMs: 1, State: StatePlaying}); !errors.Is(err, ErrNotFound) || errors.Is(err, ErrSessionEnded) {
		t.Fatalf("other user's progress: %v", err)
	}
	if err := fx.svc.Stop(ctx, fx.alice, v.ID, nil); err != nil {
		t.Fatal(err)
	}
	if r := fx.row(v.ID); r.State != StateStopped || r.EndedAt == nil {
		t.Fatalf("after stop: %q ended_at %v", r.State, r.EndedAt)
	}
	for name, err := range map[string]error{
		"progress": fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 1, State: StatePlaying}),
		"stop":     fx.svc.Stop(ctx, fx.alice, v.ID, nil),
	} {
		if !errors.Is(err, ErrSessionEnded) {
			t.Errorf("%s of a stopped session: %v", name, err)
		}
	}
	if _, err := fx.svc.Get(ctx, fx.alice, v.ID); !errors.Is(err, ErrSessionEnded) {
		t.Fatalf("get: %v", err)
	}
	if _, err := fx.svc.Get(ctx, fx.bob, v.ID); !errors.Is(err, ErrNotFound) || errors.Is(err, ErrSessionEnded) {
		t.Fatalf("other user's get of an ended session: %v (must not reveal that it exists)", err)
	}
	// Ended by the device starting another: state ended, event state ended.
	a := fx.create(fx.alice, CreateRequest{})
	b := fx.create(fx.alice, CreateRequest{})
	if r := fx.row(a.ID); r.State != StateEnded {
		t.Fatalf("replaced session state %q", r.State)
	}
	_ = b
	var stoppedStates []string
	for _, e := range fx.playEvents() {
		if e.Type == EventStopped && e.PlaySessionID == a.ID {
			stoppedStates = append(stoppedStates, e.State)
		}
	}
	if len(stoppedStates) != 1 || stoppedStates[0] != StateEnded {
		t.Fatalf("stopped events of the replaced session: %v", stoppedStates)
	}
	// Idle sweep: ended, one event.
	fx.clock.Add(IdleTimeout + time.Minute)
	if n, err := fx.svc.Sweep(ctx); err != nil || n != 1 {
		t.Fatalf("sweep: %d %v", n, err)
	}
	if n, _ := fx.svc.Sweep(ctx); n != 0 {
		t.Fatalf("second sweep ended %d", n)
	}
	cnt := 0
	for _, e := range fx.playEvents() {
		if e.Type == EventStopped && e.PlaySessionID == b.ID {
			cnt++
		}
	}
	if cnt != 1 {
		t.Fatalf("%d stopped events for the swept session", cnt)
	}
}

// ------------------------------------------------ item or file deleted by a scan

// TestX2ItemDeletedUnderLiveSession: with no foreign keys on item_id and
// media_file_id, deleting the item (or the file) stops signed URLs at once,
// the API answers 404s and no 5xx-class errors, Stop still works, the
// sweep (or stop) emits exactly one stopped event and deletes the worker
// jobs, and no row outlives the retention.
func TestX2ItemDeletedUnderLiveSession(t *testing.T) {
	for _, what := range []string{"item", "file"} {
		t.Run(what, func(t *testing.T) {
			ctx := context.Background()
			fx := newFixtureWith(t, func(d *Deps) { d.PrepareWait = time.Second })
			v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
			psid, tok := tokenOf(t, v.URL)
			if _, err := fx.svc.ResolveSigned(ctx, psid, tok); err != nil {
				t.Fatal(err)
			}
			jobs := jobIDs(fx.row(v.ID).Plan)
			if what == "item" {
				if _, err := fx.f.DB.Exec(`DELETE FROM items WHERE id = ?`, fx.f.MatrixID); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := fx.f.DB.Exec(`DELETE FROM media_files WHERE id = ?`, fx.hlsFileID); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := fx.svc.ResolveSigned(ctx, psid, tok); !errors.Is(err, ErrNotFound) {
				t.Fatalf("signed URL after the %s was deleted: %v", what, err)
			}
			if _, err := fx.svc.Live(ctx, psid); err != nil {
				t.Fatalf("Live: %v", err)
			}
			for name, err := range map[string]error{
				"progress": fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 40_000, State: StatePlaying}),
			} {
				if err != nil && !errors.Is(err, ErrNotFound) {
					t.Errorf("%s with the %s gone: %v (must be a 404, not a server error)", name, what, err)
				}
			}
			pg, err := fx.svc.List(ctx, fx.alice, "", 10)
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if what == "item" && len(pg.Sessions) != 0 {
				t.Errorf("list shows a session of a deleted item")
			}
			n, err := fx.svc.Sweep(ctx)
			if err != nil || n != 1 {
				t.Fatalf("sweep ended %d: %v", n, err)
			}
			fx.drain()
			del := map[string]bool{}
			for _, d := range fx.w.Counts().Deleted {
				del[d] = true
			}
			for _, j := range jobs {
				if !del[j] {
					t.Errorf("job %s not deleted", j)
				}
			}
			stopped := 0
			for _, e := range fx.playEvents() {
				if e.Type == EventStopped && e.PlaySessionID == v.ID {
					stopped++
				}
			}
			if stopped != 1 {
				t.Errorf("%d stopped events, want 1", stopped)
			}
			if err := fx.svc.Stop(ctx, fx.alice, v.ID, nil); err != nil && !errors.Is(err, ErrNotFound) {
				t.Errorf("stop after the sweep: %v", err)
			}
			// A new session on the device works (unique index freed).
			if what == "file" {
				if _, err := fx.svc.Create(ctx, fx.alice, CreateRequest{ItemID: fx.f.MatrixID, Capabilities: appleTVCaps()}); err != nil && !errors.Is(err, ErrNotFound) {
					t.Errorf("create after: %v", err)
				}
			}
			fx.clock.Add(endedRetention + time.Hour)
			if _, err := fx.svc.Sweep(ctx); err != nil {
				t.Fatal(err)
			}
			var rows int
			if err := fx.f.DB.QueryRow(`SELECT COUNT(*) FROM play_sessions WHERE id = ?`, v.ID).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			if rows != 0 {
				t.Errorf("%d orphan play session rows after the retention", rows)
			}
		})
	}
}

// TestX2StopWithItemGoneEmitsOneStopped: when the item vanishes the
// caller loses view access. The sweep ends the session exactly once.
func TestX2StopWithItemGoneEmitsOneStopped(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{})
	if _, err := fx.f.DB.Exec(`DELETE FROM items WHERE id = ?`, fx.f.MatrixID); err != nil {
		t.Fatal(err)
	}
	pos := int64(1000)
	if err := fx.svc.Stop(ctx, fx.alice, v.ID, &pos); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stop: %v", err)
	}
	if _, err := fx.svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range fx.playEvents() {
		if e.Type == EventStopped && e.PlaySessionID == v.ID {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d stopped events", n)
	}
}

// TestX2OwnEndedWhileSignedIn: the owner is told ErrSessionEnded (the API's
// play_session_ended) on get, progress and stop for each way a play session
// ends while its sign-in session still exists: stop, idle, the 24 h cap and
// replacement by a new play session on the device. Another user is never
// told. A play session of an ended sign-in session is removed with it, so
// that case is ErrNotFound for everyone (TestEndAuthSessions and the API's
// TestX2OwnSessionEndedByNewSignInIsPlaySessionEnded).
func TestX2OwnEndedWhileSignedIn(t *testing.T) {
	ctx := context.Background()
	for name, end := range map[string]func(fx *fixture, v View){
		"stop": func(fx *fixture, v View) {
			if err := fx.svc.Stop(ctx, fx.alice, v.ID, nil); err != nil {
				t.Fatal(err)
			}
		},
		"idle before the sweep": func(fx *fixture, v View) {
			fx.clock.Add(IdleTimeout + time.Second)
		},
		"idle after the sweep": func(fx *fixture, v View) {
			fx.clock.Add(IdleTimeout + time.Second)
			if _, err := fx.svc.Sweep(ctx); err != nil {
				t.Fatal(err)
			}
		},
		"24 h cap": func(fx *fixture, v View) {
			for fx.clock.Now().Before(time.UnixMilli(v.CreatedAt).Add(MaxSessionAge + time.Second)) {
				fx.clock.Add(20 * time.Minute)
				_ = fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 100_000, State: StatePaused})
			}
			if _, err := fx.svc.Sweep(ctx); err != nil {
				t.Fatal(err)
			}
		},
		"replaced on the device": func(fx *fixture, v View) {
			fx.create(fx.alice, CreateRequest{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t)
			v := fx.create(fx.alice, CreateRequest{})
			end(fx, v)
			if _, err := fx.svc.Get(ctx, fx.alice, v.ID); !errors.Is(err, ErrSessionEnded) {
				t.Errorf("get: %v, want ErrSessionEnded", err)
			}
			if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 1, State: StatePlaying}); !errors.Is(err, ErrSessionEnded) {
				t.Errorf("progress: %v, want ErrSessionEnded", err)
			}
			if err := fx.svc.Stop(ctx, fx.alice, v.ID, nil); !errors.Is(err, ErrSessionEnded) {
				t.Errorf("stop: %v, want ErrSessionEnded", err)
			}
			if _, err := fx.svc.Get(ctx, fx.bob, v.ID); !errors.Is(err, ErrNotFound) || errors.Is(err, ErrSessionEnded) {
				t.Errorf("other user's get: %v, want plain ErrNotFound", err)
			}
		})
	}
}

// x2FailingSubsWorker fails every /v1/subtitles call with err.
type x2FailingSubsWorker struct {
	*playbacktest.FakeWorker
	mu  sync.Mutex
	err error
}

func (w *x2FailingSubsWorker) Subtitles(ctx context.Context, r worker.SubtitlesRequest) (*worker.SubtitlesResult, error) {
	res, err := w.FakeWorker.Subtitles(ctx, r)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return nil, w.err
	}
	return res, err
}

func (w *x2FailingSubsWorker) set(err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.err = err
}

// TestSubtitleFailureRemembered: a conversion the worker fails with a
// verdict on the file is remembered per track for renditionFailureTTL, so
// requests in that time make no worker call and get the same answer; after
// it the worker is asked again. A worker that could not answer is not
// remembered.
func TestSubtitleFailureRemembered(t *testing.T) {
	ctx := context.Background()
	nw := &x2FailingSubsWorker{FakeWorker: playbacktest.New()}
	nw.set(&worker.Error{Status: 200, Code: worker.CodeFailed, Message: "conversion failed"})
	fx := newFixtureWith(t, func(d *Deps) { d.Worker = nw; d.PrepareWait = time.Second })
	p := hlsProbe()
	p.Subtitles = []worker.SubtitleStream{{Index: 3, Codec: "subrip", Text: true, Language: "en"}}
	fx.x2SetProbe(fx.hlsFileID, p)
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	fx.drain()
	sess := mustResolve(t, fx, v)
	calls := func() int { return len(nw.Counts().SubtitlesReqs) }
	if calls() != 1 {
		t.Fatalf("%d calls after create, want the one prefetch", calls())
	}
	var unsup *UnsupportedError
	for i := 0; i < 5; i++ {
		if _, err := fx.svc.SubtitleVTT(ctx, sess, "e3"); !errors.As(err, &unsup) {
			t.Fatalf("request %d: %v, want the remembered UnsupportedError", i, err)
		}
	}
	if calls() != 1 {
		t.Fatalf("%d worker calls while the failure is remembered, want 1", calls())
	}
	fx.clock.Add(renditionFailureTTL + time.Second)
	nw.set(nil)
	if b, err := fx.svc.SubtitleVTT(ctx, sess, "e3"); err != nil || len(b) == 0 {
		t.Fatalf("after the failure expired: %v", err)
	}
	if calls() != 2 {
		t.Fatalf("%d worker calls after expiry, want 2", calls())
	}

	// A worker that is down is asked again on the next request.
	q := hlsProbe()
	q.Subtitles = []worker.SubtitleStream{{Index: 7, Codec: "subrip", Text: true, Language: "en"}}
	fx.x2SetProbe(fx.hlsFileID, q)
	nw.set(errors.New("connection refused"))
	w := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	fx.drain()
	sess = mustResolve(t, fx, w)
	before := calls()
	for i := 0; i < 3; i++ {
		if _, err := fx.svc.SubtitleVTT(ctx, sess, "e7"); !errors.Is(err, ErrWorkerUnavailable) {
			t.Fatalf("worker down: %v, want ErrWorkerUnavailable", err)
		}
	}
	if got := calls() - before; got != 3 {
		t.Fatalf("%d worker calls for 3 requests while the worker is down, want 3", got)
	}
}
