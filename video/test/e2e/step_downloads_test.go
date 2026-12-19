package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Downloads: grants on the fixture library, fetched whole through
// `mediavaultctl download fetch` (every playlist, init section, segment and
// subtitle, with their headers and containers checked) while play sessions
// start and stop on the same device, and the downloaded media decoded.

type downloadJSON struct {
	ID              string `json:"id"`
	State           string `json:"state"`
	URL             string `json:"url"`
	DeviceID        string `json:"device_id"`
	TotalSegments   int    `json:"total_segments"`
	EncodedSegments *int   `json:"encoded_segments"`
	Level           string `json:"level"`
	RevokedReason   string `json:"revoked_reason"`
	AudioTracks     []struct {
		Stream   int    `json:"stream"`
		Codec    string `json:"codec"`
		Channels int    `json:"channels"`
		Delivery string `json:"delivery"`
		Name     string `json:"name"`
	} `json:"audio_tracks"`
}

type downloadOptionsJSON struct {
	Levels []struct {
		Level     string `json:"level"`
		Available bool   `json:"available"`
		Reason    string `json:"reason"`
	} `json:"levels"`
	Audio []struct {
		Stream      int    `json:"stream"`
		SourceCodec string `json:"source_codec"`
		Channels    int    `json:"channels"`
		Modes       []struct {
			Mode     string `json:"mode"`
			Codec    string `json:"codec"`
			Channels int    `json:"channels"`
			Delivery string `json:"delivery"`
		} `json:"modes"`
	} `json:"audio"`
}

// dlSignature is the token segment of a download URL.
func dlSignature(u string) string {
	parts := strings.Split(strings.TrimPrefix(u, "/api/v1/dl/"), "/")
	if len(parts) < 3 {
		return ""
	}
	return parts[1]
}

func (st *stack) createDownload(profile string, args ...string) downloadJSON {
	st.t.Helper()
	var d downloadJSON
	st.ctlJSON(profile, &d, append([]string{"download", "create"}, args...)...)
	if sig := dlSignature(d.URL); sig != "" {
		st.mu.Lock()
		st.playSigs = append(st.playSigs, sig)
		st.mu.Unlock()
	}
	return d
}

// fetchInBackground runs `download fetch` without touching the test from
// another goroutine.
func (st *stack) fetchInBackground(profile, id, dir string) <-chan ctlRes {
	done := make(chan ctlRes, 1)
	env := st.ctlEnvFor(profile)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, filepath.Join(binDir, "mediavaultctl"), "--profile", profile, "download", "fetch", id, "--out", dir)
		cmd.Env = env
		var o, e bytes.Buffer
		cmd.Stdout, cmd.Stderr = &o, &e
		code := 0
		if err := cmd.Run(); err != nil {
			code = -1
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			}
			e.WriteString(err.Error())
		}
		done <- ctlRes{code, o.String(), e.String()}
	}()
	return done
}

// probeRendition joins a fetched rendition's init section and segments in
// playlist order and asks ffprobe for its first stream's codec and
// channels.
func probeRendition(t *testing.T, dir string) (codec string, channels int) {
	t.Helper()
	pl, err := os.ReadFile(filepath.Join(dir, "media.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "init.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(pl), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(line)))
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, b...)
	}
	f := filepath.Join(t.TempDir(), "joined.mp4")
	if err := os.WriteFile(f, data, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-show_streams", "-of", "json", f).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", dir, err)
	}
	var p struct {
		Streams []struct {
			CodecName string `json:"codec_name"`
			Channels  int    `json:"channels"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &p); err != nil || len(p.Streams) == 0 {
		t.Fatalf("ffprobe %s: %v %s", dir, err, out)
	}
	// Decode it all: a segment that does not decode fails here.
	if out, err := exec.Command("ffmpeg", "-v", "error", "-i", f, "-f", "null", "-").CombinedOutput(); err != nil {
		t.Errorf("ffmpeg decode %s: %v %s", dir, err, out)
	}
	return p.Streams[0].CodecName, p.Streams[0].Channels
}

// audioDirs lists a fetched download's audio rendition directories.
func audioDirs(t *testing.T, root string) []string {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(root, "hls"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() && strings.HasPrefix(e.Name(), "a") {
			out = append(out, filepath.Join(root, "hls", e.Name()))
		}
	}
	return out
}

func stepDownloads(t *testing.T, st *stack) {
	st.t = t
	ss := st.itemByTitle("pa", "Movies", "movie", "Surround Sound")

	var opts downloadOptionsJSON
	st.ctlJSON("pa", &opts, "download", "options", ss.ID)
	ac3 := -1
	for _, l := range opts.Levels {
		// Highest copies; the encoded levels of this small film are above
		// the source but low, which a worker with libx265 encodes.
		if (l.Level == "highest" && !l.Available) || (!l.Available && l.Reason == "") ||
			(l.Level == "high" || l.Level == "medium") && l.Reason != "above_source" {
			t.Errorf("level %+v", l)
		}
	}
	for _, a := range opts.Audio {
		if a.SourceCodec == "ac3" {
			ac3 = a.Stream
			for _, m := range a.Modes {
				if m.Mode == "surround" && (m.Codec != "aac" || m.Channels != 6) {
					t.Errorf("ac3 5.1 in surround mode: %+v", m)
				}
			}
		}
	}
	if ac3 < 0 {
		t.Fatalf("no AC-3 stream in the options: %+v", opts.Audio)
	}

	// The default grant: the video and the AC-3 copied.
	g := st.createDownload("pa", ss.ID)
	if g.URL == "" || (g.State != "ready" && g.State != "preparing") {
		t.Fatalf("grant %+v", g)
	}
	dir1 := t.TempDir()
	fetch := st.fetchInBackground("pa", g.ID, dir1)
	// Meanwhile the same device plays the same film and stops, twice.
	for range 2 {
		ps := st.play("pa", ss.ID)
		st.mustCtl("pa", "progress", ps.ID, "3000")
		st.mustCtl("pa", "stop", ps.ID)
	}
	r := <-fetch
	if r.code != 0 || !strings.Contains(r.out, "Fetched ") {
		t.Fatalf("download fetch during play sessions: %s", r)
	}
	t.Logf("fetch: %s", strings.TrimSpace(r.out))

	// The grant is untouched, and is not a play session.
	var cur downloadJSON
	st.ctlJSON("pa", &cur, "download", "get", g.ID)
	if cur.State != "ready" || cur.URL != g.URL {
		t.Errorf("after play sessions: %+v", cur)
	}
	if sessions := st.apiAs("pa", "GET", "/api/v1/playback/sessions", nil); strings.Contains(string(sessions.body), g.ID) {
		t.Errorf("the grant is listed among play sessions")
	}

	// A second full fetch finds the same playlists, byte for byte.
	dir2 := t.TempDir()
	if r := st.ctlTimeout(5*time.Minute, "pa", "download", "fetch", g.ID, "--out", dir2); r.code != 0 {
		t.Fatalf("second fetch: %s", r)
	}
	for _, f := range []string{"hls/master.m3u8", "hls/v/media.m3u8"} {
		a, _ := os.ReadFile(filepath.Join(dir1, f))
		b, _ := os.ReadFile(filepath.Join(dir2, f))
		if len(a) == 0 || !bytes.Equal(a, b) {
			t.Errorf("%s differs between fetches", f)
		}
	}
	if c, _ := probeRendition(t, filepath.Join(dir1, "hls", "v")); c != "h264" && c != "hevc" {
		t.Errorf("video rendition codec %q", c)
	}
	codecs := map[string]int{}
	for _, d := range audioDirs(t, dir1) {
		c, ch := probeRendition(t, d)
		codecs[c] = ch
	}
	if codecs["ac3"] != 6 {
		t.Errorf("lossless audio renditions: %v, want AC-3 5.1 copied", codecs)
	}

	// Surround: the AC-3 converted to AAC 5.1 by the worker.
	sur := st.createDownload("pa", ss.ID, "--audio-mode", "surround", "--audio", itoa(ac3))
	dir3 := t.TempDir()
	if r := st.ctlTimeout(5*time.Minute, "pa", "download", "fetch", sur.ID, "--out", dir3); r.code != 0 {
		t.Fatalf("surround fetch: %s", r)
	}
	if ds := audioDirs(t, dir3); len(ds) != 1 {
		t.Errorf("surround: %d audio renditions", len(ds))
	} else if c, ch := probeRendition(t, ds[0]); c != "aac" || ch != 6 {
		t.Errorf("surround audio: %s %dch, want aac 6ch", c, ch)
	}
	// Stereo: AAC with two channels.
	ste := st.createDownload("pa", ss.ID, "--audio-mode", "stereo", "--audio", itoa(ac3), "--subtitles", "none")
	dir4 := t.TempDir()
	if r := st.ctlTimeout(5*time.Minute, "pa", "download", "fetch", ste.ID, "--out", dir4); r.code != 0 {
		t.Fatalf("stereo fetch: %s", r)
	}
	if ds := audioDirs(t, dir4); len(ds) != 1 {
		t.Errorf("stereo: %d audio renditions", len(ds))
	} else if c, ch := probeRendition(t, ds[0]); c != "aac" || ch != 2 {
		t.Errorf("stereo audio: %s %dch, want aac 2ch", c, ch)
	}

	// Another user cannot see the grants; deleting one ends its URL.
	if r := st.ctl("b", "download", "get", g.ID); r.code == 0 || !strings.Contains(r.err, "not_found") {
		t.Errorf("B reads A's grant: %s", r)
	}
	st.mustCtl("pa", "download", "delete", ste.ID)
	if r := st.rawAPI("", "GET", ste.URL, nil); r.status != 404 {
		t.Errorf("deleted grant's URL: %d", r.status)
	}
	// Narrow B's share while a grant is live, then restore download access.
	shared := st.createDownload("b", ss.ID)
	change := func(rev int, action string) {
		r := st.apiAs("a", "PATCH", "/core/v1/shares/"+st.ids["moviesShare"], map[string]any{"revision": rev, "action": action})
		if r.status != 200 {
			t.Fatalf("change share: %d", r.status)
		}
	}
	change(1, "view")
	if r := st.rawAPI("", "GET", shared.URL, nil); r.status != 404 {
		t.Errorf("revoked URL: %d", r.status)
	}
	st.ctlJSON("b", &cur, "download", "get", shared.ID)
	if cur.State != "revoked" || cur.RevokedReason != "access_removed" {
		t.Error("grant survived downgrade")
	}
	if r := st.ctl("b", "download", "create", ss.ID); r.code == 0 || !strings.Contains(r.err, "downloads_not_permitted") {
		t.Errorf("view-only create: %s", r)
	}
	change(2, "download")
	if r := st.ctl("b", "download", "renew", shared.ID); r.code == 0 || !strings.Contains(r.err, "download_ended") {
		t.Errorf("renew revoked grant: %s", r)
	}
}

// stepEncodedDownloads: a low grant (HEVC encoded by the worker's
// libx265), fetched by a client that disconnects and comes back, first
// with no download cache (the worker encodes only while a device fetches),
// then with one (the encode goes on in the background after the device
// fetched only the init section, until every segment is encoded).
func stepEncodedDownloads(t *testing.T, st *stack) {
	st.t = t
	ss := st.itemByTitle("pa", "Movies", "movie", "Surround Sound")
	var opts downloadOptionsJSON
	st.ctlJSON("pa", &opts, "download", "options", ss.ID)
	for _, l := range opts.Levels {
		if l.Level == "low" && !l.Available {
			if l.Reason == "encoder_unavailable" {
				t.Skip("this ffmpeg has no libx265")
			}
			t.Fatalf("low level %+v", l)
		}
	}

	fetchAll := func(label string, g downloadJSON) string {
		t.Helper()
		dir := t.TempDir()
		r := st.ctlTimeout(10*time.Minute, "pa", "download", "fetch", g.ID, "--out", dir)
		if r.code != 0 {
			t.Fatalf("%s: full fetch: %s", label, r)
		}
		if c, _ := probeRendition(t, filepath.Join(dir, "hls", "v0")); c != "hevc" {
			t.Errorf("%s: video rendition codec %q, want hevc", label, c)
		}
		var cur downloadJSON
		st.ctlJSON("pa", &cur, "download", "get", g.ID)
		if cur.State != "ready" || cur.EncodedSegments == nil || *cur.EncodedSegments != cur.TotalSegments || cur.TotalSegments < 2 {
			t.Errorf("%s: after the fetch %+v", label, cur)
		}
		return dir
	}

	// No cache: the device goes away mid-fetch and comes back.
	g := st.createDownload("pa", ss.ID, "--level", "low", "--audio-mode", "stereo")
	if g.State != "ready" || g.Level != "low" || g.EncodedSegments == nil || *g.EncodedSegments != 0 {
		t.Fatalf("low grant %+v", g)
	}
	if r := st.ctlTimeout(300*time.Millisecond, "pa", "download", "fetch", g.ID, "--out", t.TempDir()); r.code == 0 {
		t.Fatalf("the interrupted fetch finished: %s", r)
	}
	first := fetchAll("no cache", g)
	// A second device-side fetch gets the same bytes: every run of the
	// grant's job writes the same init section.
	second := fetchAll("no cache, again", g)
	for _, f := range []string{"hls/master.m3u8", "hls/v0/media.m3u8", "hls/v0/init.mp4"} {
		a, _ := os.ReadFile(filepath.Join(first, f))
		b, _ := os.ReadFile(filepath.Join(second, f))
		if len(a) == 0 || !bytes.Equal(a, b) {
			t.Errorf("%s differs between fetches", f)
		}
	}
	st.mustCtl("pa", "download", "delete", g.ID)

	// With a cache: the worker restarts with one.
	st.stopWorker(false)
	st.workerExtra = []string{"MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES=268435456"}
	st.startWorker()
	defer func() {
		st.stopWorker(false)
		st.workerExtra = nil
		st.startWorker()
	}()
	g = st.createDownload("pa", ss.ID, "--level", "low", "--audio-mode", "stereo")
	if g.State != "ready" {
		t.Fatalf("cached low grant %+v", g)
	}
	// The device fetches the playlists and the init section, then goes
	// away; the encode carries on by itself.
	master := st.rawAPI("", "GET", g.URL, nil)
	base := strings.TrimSuffix(g.URL, "master.m3u8")
	media := st.rawAPI("", "GET", base+"v0/media.m3u8", nil)
	if master.status != 200 || media.status != 200 {
		t.Fatalf("playlists: %d %d", master.status, media.status)
	}
	mapURI := ""
	for _, line := range strings.Split(string(media.body), "\n") {
		if v, ok := strings.CutPrefix(line, `#EXT-X-MAP:URI="`); ok {
			mapURI, _, _ = strings.Cut(v, `"`)
		}
	}
	if init := st.rawAPI("", "GET", base+"v0/"+mapURI, nil); mapURI == "" || init.status != 200 {
		t.Fatalf("init section %q: %d", mapURI, init.status)
	}
	deadline := time.Now().Add(5 * time.Minute)
	for {
		var cur downloadJSON
		st.ctlJSON("pa", &cur, "download", "get", g.ID)
		if cur.EncodedSegments != nil && *cur.EncodedSegments == cur.TotalSegments {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background encode did not finish: %+v", cur)
		}
		time.Sleep(time.Second)
	}
	var status struct {
		Downloads struct {
			MaxEncodes    *int   `json:"max_encodes"`
			CacheMaxBytes *int64 `json:"cache_max_bytes"`
		} `json:"downloads"`
	}
	deadline = time.Now().Add(30 * time.Second)
	for {
		st.ctlJSON("a", &status, "admin", "status")
		if d := status.Downloads; d.MaxEncodes != nil && *d.MaxEncodes == 1 && d.CacheMaxBytes != nil && *d.CacheMaxBytes == 268435456 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("admin status downloads %+v", status.Downloads)
		}
		time.Sleep(time.Second)
	}
	// An interrupted fetch, then a full one, served from the cache.
	if r := st.ctlTimeout(300*time.Millisecond, "pa", "download", "fetch", g.ID, "--out", t.TempDir()); r.code == 0 {
		t.Logf("the interrupted fetch finished from the cache: %s", strings.TrimSpace(r.out))
	}
	fetchAll("cache", g)
	st.mustCtl("pa", "download", "delete", g.ID)

	// The scripted check: every level refused with its reason or fetched
	// whole, the encoded one ready at once and its estimate under its
	// ceiling.
	if r := st.ctlTimeout(10*time.Minute, "pa", "check", "downloads", "--item", ss.ID); r.code != 0 || !strings.Contains(r.out, "level low: fetched") {
		t.Errorf("check downloads: %s", r)
	}
}
