package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Phase 2: play sessions, signed media, HLS, progress and events, driven
// through mediavaultctl as the stand-in for the app. Profiles pa, pa2, pa3 and
// pa4 are user A (admin, all libraries) on four further devices.

type playSessionJSON struct {
	ID              string `json:"id"`
	ItemID          string `json:"item_id"`
	MediaFileID     string `json:"media_file_id"`
	Mode            string `json:"mode"`
	State           string `json:"state"`
	DeviceID        string `json:"device_id"`
	CreatedAt       int64  `json:"created_at"`
	URL             string `json:"url"`
	ExpiresAt       int64  `json:"expires_at"`
	DurationMS      int64  `json:"duration_ms"`
	NextItemID      string `json:"next_item_id"`
	PartIndex       int    `json:"part_index"`
	PartCount       int    `json:"part_count"`
	PartOffsetMS    int64  `json:"part_offset_ms"`
	NextMediaFileID string `json:"next_media_file_id"`
	Video           struct {
		Codec        string         `json:"codec"`
		Width        int            `json:"width"`
		Height       int            `json:"height"`
		Delivery     string         `json:"delivery"`
		Encoder      string         `json:"encoder"`
		SourceCodec  string         `json:"source_codec"`
		SourceWidth  int            `json:"source_width"`
		SourceHeight int            `json:"source_height"`
		Variants     []videoVariant `json:"variants"`
	} `json:"video"`
	AudioTracks []struct {
		Stream   int    `json:"stream"`
		Codec    string `json:"codec"`
		Channels int    `json:"channels"`
		Default  bool   `json:"default"`
		Delivery string `json:"delivery"`
		Selected bool   `json:"selected"`
	} `json:"audio_tracks"`
	SubtitleTracks []struct {
		Key         string `json:"key"`
		Format      string `json:"format"`
		External    bool   `json:"external"`
		Deliverable bool   `json:"deliverable"`
		URL         string `json:"url"`
	} `json:"subtitle_tracks"`
}

// testGPU is the GPU under test, as gpu_real_test.go reads it:
// MEDIAVAULT_TEST_GPU names nvidia, vaapi or videotoolbox
// (MEDIAVAULT_TEST_NVIDIA=1 means nvidia). It returns the worker's
// MEDIAVAULT_MEDIA_HWACCEL mode and the encoder a session reports, or ""
// when no GPU is under test.
func testGPU() (mode, encoder string) {
	v := os.Getenv("MEDIAVAULT_TEST_GPU")
	if v == "" && os.Getenv("MEDIAVAULT_TEST_NVIDIA") == "1" {
		v = "nvidia"
	}
	switch v {
	case "nvidia":
		return "nvidia", "nvenc"
	case "vaapi", "videotoolbox":
		return v, v
	}
	return "", ""
}

// encoderProblem checks a session's video encoder: none for a copy;
// software for a transcode, or the encoder of the GPU under test (testGPU).
// The worker runs with MEDIAVAULT_MEDIA_HWACCEL=none otherwise, so the
// host's own GPU (VideoToolbox on a Mac) never stands in for software.
func encoderProblem(ps playSessionJSON) string {
	v := ps.Video
	_, gpu := testGPU()
	switch {
	case v.Delivery != "transcode" && v.Encoder != "":
		return fmt.Sprintf("a %s session with encoder %q", v.Delivery, v.Encoder)
	case v.Delivery != "transcode":
		return ""
	case v.Encoder == "software", gpu != "" && v.Encoder == gpu:
		return ""
	}
	return fmt.Sprintf("transcode with encoder %q, want software", v.Encoder)
}

// videoVariant is one rung of a transcoded session's ladder.
type videoVariant struct {
	Name       string  `json:"name"`
	Width      int     `json:"width"`
	Height     int     `json:"height"`
	BitRate    int64   `json:"bit_rate"`
	MaxBitRate int64   `json:"max_bit_rate"`
	FrameRate  float64 `json:"frame_rate"`
	Codecs     string  `json:"codecs"`
}

// variantNames lists a session's variant names with their sizes.
func (ps playSessionJSON) variantNames() string {
	var out []string
	for _, v := range ps.Video.Variants {
		out = append(out, fmt.Sprintf("%s=%dx%d@%d", v.Name, v.Width, v.Height, v.BitRate))
	}
	return strings.Join(out, " ")
}

// playModeRE reads the per-session result lines of `check playback`.
var playModeRE = regexp.MustCompile(`(?m)^PASS item (\S+) "(.*)" profile (\S+)( prefer hls)?: (direct|hls|playback_unsupported)$`)

// signatureOf is the token segment of a signed media path.
func signatureOf(u string) string {
	parts := strings.Split(strings.TrimPrefix(u, "/api/v1/play/"), "/")
	if len(parts) < 3 {
		return ""
	}
	return parts[1]
}

func failLines(out string) string {
	var fails []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "FAIL") {
			fails = append(fails, l)
		}
	}
	return strings.Join(fails, "\n")
}

// itemByTitle finds a visible item of a kind in a library by its title.
func (st *stack) itemByTitle(profile, lib, kind, title string) aItem {
	st.t.Helper()
	for _, it := range listAll[aItem](st, profile, "items", "--library", lib, "--kind", kind) {
		if it.Title == title {
			return it
		}
	}
	st.t.Fatalf("no %s %q in library %s", kind, title, lib)
	return aItem{}
}

func (st *stack) play(profile string, args ...string) playSessionJSON {
	st.t.Helper()
	var ps playSessionJSON
	st.ctlJSON(profile, &ps, append([]string{"play"}, args...)...)
	if sig := signatureOf(ps.URL); sig != "" {
		st.mu.Lock()
		st.playSigs = append(st.playSigs, sig)
		st.mu.Unlock()
	}
	return ps
}

func stepPlayback(t *testing.T, st *stack) {
	st.t = t
	// Sign every device in first: the browser steps of a sign-in do not
	// wait out the per-address limiter that check playback drains.
	for _, p := range []struct{ profile, device string }{{"pa", "alice ipad"}, {"pa2", "alice tv"}, {"pa3", "alice phone"}, {"pa4", "alice watch"}} {
		if r := st.login(p.profile, "sub-alice", "Alice Admin", p.device); r.code != 0 {
			t.Fatalf("login %s: %s", p.profile, r)
		}
	}

	t.Run("check playback", func(t *testing.T) {
		st.t = t
		// Every playable item with every device profile: direct play with
		// ranges, or every rendition's playlist, init and segments, every
		// subtitle, and ffprobe on what was downloaded.
		r := st.ctlTimeout(20*time.Minute, "pa", "check", "playback")
		t.Logf("check playback:\n%s", tail(r.out, 4000))
		m := summaryRE.FindStringSubmatch(r.out)
		if m == nil {
			t.Fatalf("check playback printed no summary: %s", tail(r.String(), 3000))
		}
		if r.code != 0 || m[2] != "0" {
			t.Errorf("check playback: %s failed:\n%s", m[2], failLines(r.out))
		}
		modes := map[string]string{}
		for _, mm := range playModeRE.FindAllStringSubmatch(r.out, -1) {
			modes[mm[2]+"|"+mm[3]+mm[4]] = mm[5]
		}
		// The decisions the brief's rules give for the fixture files.
		for _, w := range []struct{ title, profile, mode string }{
			{"Big Buck Bunny", "iphone", "direct"}, // MP4, H.264, stereo AAC
			{"Big Buck Bunny", "limited", "direct"},
			{"Big Buck Bunny", "appletv-hd", "direct"},
			{"HEVC Direct", "iphone", "direct"}, // HEVC tagged hvc1 in MP4
			{"HEVC Direct", "appletv-4k", "direct"},
			{"HEVC Direct", "appletv-hd", "hls"}, // no HEVC: transcoded to H.264
			{"HEVC Direct", "limited", "hls"},
			{"HEVC Direct", "h264-1080", "hls"},
			{"Big Buck Bunny", "h264-1080", "direct"},
			{"Surround Sound", "appletv-4k", "hls"}, // MKV never plays directly
			{"Surround Sound", "iphone", "hls"},
			{"Surround Sound", "limited", "hls"},
			{"Film", "limited", "hls"}, // MKV, H.264 720p
		} {
			if got := modes[w.title+"|"+w.profile]; got != w.mode {
				t.Errorf("%q with profile %s: %q, want %s", w.title, w.profile, got, w.mode)
			}
		}
		forced := false
		for k, v := range modes {
			if strings.HasPrefix(k, "Big Buck Bunny|") && strings.HasSuffix(k, " prefer hls") && v == "hls" {
				forced = true
			}
		}
		if !forced {
			t.Error("Big Buck Bunny was never played as forced HLS")
		}
	})

	t.Run("audio delivery and subtitles", func(t *testing.T) {
		st.t = t
		sur := st.itemByTitle("pa", "Movies", "movie", "Surround Sound")
		// limited: AAC stereo only. The 5.1 AC-3 track becomes stereo AAC;
		// the stereo AAC track is copied.
		ps := st.play("pa", sur.ID, "--device-profile", "limited")
		if ps.Mode != "hls" || len(ps.AudioTracks) != 2 {
			t.Fatalf("limited session: %+v", ps)
		}
		a0, a1 := ps.AudioTracks[0], ps.AudioTracks[1]
		if a0.Delivery != "aac" || a0.Channels != 2 || a0.Codec != "aac" || !a0.Selected || a1.Delivery != "copy" || a1.Selected {
			t.Errorf("limited audio tracks: %+v", ps.AudioTracks)
		}
		var embedded, external int
		for _, s := range ps.SubtitleTracks {
			switch {
			case !s.Deliverable || !strings.HasPrefix(s.URL, ps.URL[:strings.LastIndex(ps.URL, "/hls/")+1]):
				t.Errorf("subtitle %s: deliverable %v, url %q not below the session's prefix", s.Key, s.Deliverable, s.URL)
			case s.External && strings.HasPrefix(s.Key, "x"):
				external++
			case !s.External && strings.HasPrefix(s.Key, "e"):
				embedded++
			default:
				t.Errorf("subtitle key %q external=%v", s.Key, s.External)
			}
		}
		if embedded != 2 || external != 1 {
			t.Errorf("subtitles: %d embedded, %d external, want 2 and 1: %+v", embedded, external, ps.SubtitleTracks)
		}
		if r := st.ctl("pa", "play", "fetch", ps.ID); r.code != 0 {
			t.Errorf("play fetch: %s", r)
		}
		// appletv-4k takes AC-3 5.1 as it is.
		ps = st.play("pa", sur.ID, "--device-profile", "appletv-4k")
		if len(ps.AudioTracks) != 2 || ps.AudioTracks[0].Delivery != "copy" || ps.AudioTracks[0].Codec != "ac3" || ps.AudioTracks[0].Channels != 6 {
			t.Errorf("appletv-4k audio tracks: %+v", ps.AudioTracks)
		}
		// --audio picks the second track.
		ps = st.play("pa", sur.ID, "--device-profile", "appletv-4k", "--audio", itoa(ps.AudioTracks[1].Stream))
		if len(ps.AudioTracks) != 2 || !ps.AudioTracks[1].Selected || ps.AudioTracks[0].Selected {
			t.Errorf("--audio: %+v", ps.AudioTracks)
		}
		st.mustCtl("pa", "stop", ps.ID)
	})

	t.Run("transcoding", func(t *testing.T) {
		st.t = t
		// HEVC for a device that plays only H.264: one rung, as the clip
		// is below the ladder's lowest height, at the source's size.
		hevc := st.itemByTitle("pa", "Movies", "movie", "HEVC Direct")
		ps := st.play("pa", hevc.ID, "--device-profile", "h264-1080")
		v := ps.Video
		if ps.Mode != "hls" || v.Delivery != "transcode" || v.Codec != "h264" || v.SourceCodec != "hevc" || len(v.Variants) != 1 ||
			v.Variants[0].Name != "v0" || v.Variants[0].Width != v.SourceWidth || v.Variants[0].Height != v.SourceHeight ||
			!strings.HasPrefix(v.Variants[0].Codecs, "avc1.6400") {
			t.Errorf("HEVC on h264-1080: mode %s, video %+v", ps.Mode, v)
		}
		if p := encoderProblem(ps); p != "" {
			t.Errorf("HEVC on h264-1080: %s", p)
		}
		if r := st.ctl("pa", "play", "fetch", "--segments", "99", ps.ID); r.code != 0 {
			t.Errorf("play fetch of a transcode: %s", r)
		}
		// The human output names the delivery and the variants.
		st.mustCtl("pa", "stop", ps.ID)
		r := st.mustCtl("pa", "play", hevc.ID, "--device-profile", "h264-1080")
		if !strings.Contains(r.out, "transcode") || !strings.Contains(r.out, "video encoder:") || !strings.Contains(r.out, "== Variants") || !strings.Contains(r.out, "avc1.6400") {
			t.Errorf("play output for a transcode:\n%s", r.out)
		}
		// (The next play on this device replaces that session.)

		// A height cap below the source's: the rungs that fit (720p H.264
		// that would otherwise be copied).
		film := st.itemByTitle("pa", "Movies", "movie", "Film")
		ps = st.play("pa", film.ID, "--device-profile", "h264-1080", "--max-height", "480")
		v = ps.Video
		if ps.Mode != "hls" || v.Delivery != "transcode" || v.SourceCodec != "h264" || len(v.Variants) == 0 {
			t.Fatalf("Film with --max-height 480: mode %s, video %+v", ps.Mode, v)
		}
		if p := encoderProblem(ps); p != "" {
			t.Errorf("Film with --max-height 480: %s", p)
		}
		for _, r := range v.Variants {
			if r.Height > 480 {
				t.Errorf("variant %s is %dx%d with --max-height 480 (%s)", r.Name, r.Width, r.Height, ps.variantNames())
			}
		}
		// Fetch from the middle of every variant so a transcoding ffmpeg runs.
		mi, err := st.walkMaster(ps.URL)
		if err != nil {
			t.Fatal(err)
		}
		videos := 0
		for _, rd := range mi.rends {
			if rd.kind == "subtitles" || len(rd.segs) == 0 {
				continue
			}
			if rd.kind == "video" {
				videos++
			}
			for _, p := range []string{rd.mapPath, rd.segs[len(rd.segs)/2].uri} {
				if f := st.fetchSigned("GET", p); f.status != 200 {
					t.Errorf("%s: %d %v", shortPath(p), f.status, f.err)
				}
			}
		}
		if videos != len(v.Variants) {
			t.Errorf("%d video renditions for %d variants", videos, len(v.Variants))
		}
		st.mustCtl("pa", "stop", ps.ID)
		// A minute after the stop the worker (a process this test owns)
		// runs no ffmpeg.
		deadline := time.Now().Add(time.Minute)
		var left []string
		for {
			left = left[:0]
			for _, p := range descendantsOf(st.worker.cmd.Process.Pid) {
				if strings.Contains(p, "ffmpeg") {
					left = append(left, p)
				}
			}
			if len(left) == 0 || time.Now().After(deadline) {
				break
			}
			time.Sleep(time.Second)
		}
		if len(left) > 0 {
			t.Errorf("ffmpeg still running under the worker a minute after stop: %v", left)
		}
	})

	t.Run("multi-part items", func(t *testing.T) {
		st.t = t
		for _, title := range []string{"Long Movie", "Old Epic"} {
			it := st.itemByTitle("pa", "Movies", "movie", title)
			first := st.play("pa", it.ID, "--device-profile", "appletv-4k")
			if first.PartIndex != 0 || first.PartCount != 2 || first.PartOffsetMS != 0 || first.NextMediaFileID == "" || first.NextMediaFileID == first.MediaFileID {
				t.Errorf("%s: first part %+v", title, first)
				continue
			}
			if first.State != "playing" || first.ExpiresAt != time.UnixMilli(first.CreatedAt).Add(24*time.Hour).Truncate(time.Second).UnixMilli() {
				t.Errorf("%s: state %q, expires_at %d for created_at %d", title, first.State, first.ExpiresAt, first.CreatedAt)
			}
			if r := st.ctl("pa", "play", "fetch", first.ID); r.code != 0 {
				t.Errorf("%s: fetch part one: %s", title, r)
			}
			second := st.play("pa", it.ID, "--device-profile", "appletv-4k", "--media-file", first.NextMediaFileID)
			if second.PartIndex != 1 || second.PartCount != 2 || second.NextMediaFileID != "" || second.MediaFileID != first.NextMediaFileID {
				t.Errorf("%s: second part %+v", title, second)
			}
			// The offset is the first part's length (about 2 s).
			if d := second.PartOffsetMS - first.DurationMS; second.PartOffsetMS <= 0 || d < -100 || d > 100 {
				t.Errorf("%s: part two starts at %d ms, part one is %d ms", title, second.PartOffsetMS, first.DurationMS)
			}
			if r := st.ctl("pa", "play", "fetch", second.ID); r.code != 0 {
				t.Errorf("%s: fetch part two: %s", title, r)
			}
			// The first session was replaced on this device.
			if r := st.ctl("pa", "stop", first.ID); r.code == 0 || !strings.Contains(r.err, "play_session_ended") {
				t.Errorf("%s: stop of the replaced session: %s", title, r)
			}
			st.mustCtl("pa", "stop", second.ID)
		}
	})

	t.Run("signed URLs", func(t *testing.T) {
		st.t = t
		bbb := st.itemByTitle("pa", "Movies", "movie", "Big Buck Bunny")
		ps := st.play("pa", bbb.ID, "--device-profile", "iphone")
		if ps.Mode != "direct" || !strings.HasPrefix(ps.URL, "/api/v1/play/"+ps.ID+"/") || strings.Contains(ps.URL, "://") {
			t.Fatalf("session: %+v", ps)
		}
		// The URL authorises itself; an Authorization header, even another
		// user's, changes nothing.
		pb, _ := st.readProfile("b")
		for _, tok := range []string{"", pb.AccessToken} {
			if r := st.rawAPI(tok, "GET", ps.URL, nil, "Range", "bytes=0-99"); r.status != 206 || len(r.body) != 100 {
				t.Errorf("signed file with token=%v: %d, %d bytes", tok != "", r.status, len(r.body))
			}
		}
		// Every failure is the same 404.
		sig := signatureOf(ps.URL)
		bad := strings.Replace(ps.URL, sig, sig[:len(sig)/2]+flip(sig[len(sig)/2])+sig[len(sig)/2+1:], 1)
		tampered := st.rawAPI("", "GET", bad, nil)
		st.mustCtl("pa", "stop", ps.ID)
		ended := st.rawAPI("", "GET", ps.URL, nil)
		var c1, c2 struct {
			Code string `json:"code"`
		}
		_ = tampered.json(&c1)
		_ = ended.json(&c2)
		if tampered.status != 404 || ended.status != 404 || c1.Code != c2.Code || c1.Code == "" {
			t.Errorf("tampered %d %q, ended %d %q: want the same 404", tampered.status, c1.Code, ended.status, c2.Code)
		}
		if ct := ended.hdr.Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
			t.Errorf("404 Content-Type %q", ct)
		}
		// Signing the device out ends its play sessions' URLs.
		ps3 := st.play("pa3", bbb.ID, "--device-profile", "iphone")
		if r := st.rawAPI("", "HEAD", ps3.URL, nil); r.status != 200 {
			t.Fatalf("HEAD before sign-out: %d", r.status)
		}
		st.mustCtl("pa3", "logout")
		if r := st.rawAPI("", "HEAD", ps3.URL, nil); r.status != 404 {
			t.Errorf("signed URL after its device signed out: %d, want 404", r.status)
		}
	})

	t.Run("access", func(t *testing.T) {
		st.t = t
		// B sees Movies only (step 5): an episode does not exist for B.
		series := st.itemByTitle("pa", "Shows", "series", "Progress Show")
		eps := listAll[aItem](st, "pa", "episodes", series.ID)
		if len(eps) == 0 {
			t.Fatal("Progress Show has no episodes")
		}
		if r := st.ctl("b", "play", eps[len(eps)-1].ID); r.code == 0 || !strings.Contains(r.err, "not_found") {
			t.Errorf("B plays an item in a library it cannot see: %s", r)
		}
		bbb := st.itemByTitle("pa", "Movies", "movie", "Big Buck Bunny")
		ps := st.play("pa", bbb.ID)
		for _, args := range [][]string{{"progress", ps.ID, "1000"}, {"stop", ps.ID}, {"play", "fetch", ps.ID}} {
			if r := st.ctl("b", args...); r.code == 0 || !strings.Contains(r.err, "not_found") {
				t.Errorf("B %v on A's play session: %s", args, r)
			}
		}
		st.mustCtl("pa", "stop", ps.ID)
	})

	t.Run("events close on sign-out", func(t *testing.T) {
		st.t = t
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, filepath.Join(binDir, "mediavaultctl"), "--profile", "pa4", "events", "--timeout", "60s")
		cmd.Env = st.ctlEnv()
		var out lockedBuf
		var errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		deadline := time.Now().Add(20 * time.Second)
		for !strings.Contains(out.String(), " hello ") && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		if !strings.Contains(out.String(), " hello ") {
			cancel()
			<-done
			t.Fatalf("no hello event: %q %q", out.String(), errb.String())
		}
		st.mustCtl("pa4", "logout")
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("events after sign-out: %v: %s", err, errb.String())
			}
		case <-time.After(15 * time.Second):
			cancel()
			<-done
			t.Errorf("the event stream stayed open after sign-out")
		}
		if !strings.Contains(out.String(), " session.revoked ") {
			t.Errorf("no session.revoked event before the stream closed: %q", out.String())
		}
	})

	t.Run("downloads", func(t *testing.T) { stepDownloads(t, st) })
	t.Run("encoded downloads", func(t *testing.T) { stepEncodedDownloads(t, st) })

	t.Run("no signatures in logs", func(t *testing.T) {
		st.t = t
		st.mu.Lock()
		sigs := append([]string(nil), st.playSigs...)
		st.mu.Unlock()
		logs := st.allServerLogs() + "\n" + st.allWorkerLogs()
		for _, s := range sigs {
			if s != "" && strings.Contains(logs, s) {
				t.Errorf("a signed URL's signature is in the logs")
				break
			}
		}
		if len(sigs) == 0 {
			t.Error("no signed URLs were collected")
		}
	})
}

func flip(c byte) string {
	if c == 'A' {
		return "B"
	}
	return "A"
}

func stepProgress(t *testing.T, st *stack) {
	st.t = t
	if _, err := st.readProfile("pa2"); err != nil {
		t.Fatalf("profile pa2 missing (step playback signs it in): %v", err)
	}
	series := st.itemByTitle("pa", "Shows", "series", "Progress Show")
	eps := listAll[aItem](st, "pa", "episodes", series.ID)
	if len(eps) != 3 || eps[0].IndexNumber == nil || *eps[0].IndexNumber != 1 {
		t.Fatalf("Progress Show episodes: %+v", eps)
	}
	first, second := eps[0], eps[1]
	r := st.ctlTimeout(5*time.Minute, "pa", "check", "progress", "--peer", "pa2", "--item", first.ID)
	t.Logf("check progress:\n%s", r.out)
	m := summaryRE.FindStringSubmatch(r.out)
	if m == nil {
		t.Fatalf("check progress printed no summary: %s", r)
	}
	if r.code != 0 || m[2] != "0" {
		t.Errorf("check progress: %s failed:\n%s", m[2], failLines(r.out))
	}
	for _, want := range []string{
		"PASS peer sees playback.started",
		"PASS peer sees the resume position",
		"in the peer's continue watching",
		"PASS peer sees the item played",
		"next up is the next episode " + second.ID,
		"progress on a stopped play session is 404",
	} {
		if !strings.Contains(r.out, want) {
			t.Errorf("check progress did not report %q", want)
		}
	}
	if strings.Contains(r.out, "NOTE ") {
		t.Errorf("check progress skipped part of the flow:\n%s", r.out)
	}
}
