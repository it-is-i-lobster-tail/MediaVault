package contracttest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/server"
)

// transcodeScenarios drives representations, transcoded audio, downloads and
// the transcode admin views on a second server that has a transcode section.
// With a working ffmpeg (always in the Linux reference image; required there
// by NEPTONE_REQUIRE_FFMPEG=1) a real FLAC track is transcoded, streamed
// live, cached and downloaded; without one the server runs original-only and
// every operation is still driven through success and error paths.
func transcodeScenarios(t *testing.T, c *contract) {
	// The server runs NEPTONE_FFMPEG/NEPTONE_FFPROBE (the production build in
	// the Linux toolbox); PATH ffmpeg synthesizes the FLAC source.
	lab, _ := exec.LookPath("ffmpeg")
	tool := func(env, name string) string {
		if p := os.Getenv(env); p != "" {
			return p
		}
		p, _ := exec.LookPath(name)
		return p
	}
	ffmpeg, ffprobe := tool("NEPTONE_FFMPEG", "ffmpeg"), tool("NEPTONE_FFPROBE", "ffprobe")
	f := startServerWith(t, func(cfg *server.Config, d string) {
		must(t, os.Mkdir(d+"/transcode", 0700))
		cfg.Transcode = &server.TranscodeConfig{CacheDir: d + "/transcode", CacheMaxBytes: 1 << 30, FFmpeg: ffmpeg, FFprobe: ffprobe, Workers: 1, LiveStreams: 2}
	})
	s := &suite{t: t, c: c, f: f}
	op := f.operator
	real := f.app.Downloads.Service().Enabled()
	if !real && os.Getenv("NEPTONE_REQUIRE_FFMPEG") == "1" {
		t.Fatalf("NEPTONE_REQUIRE_FFMPEG=1 but the transcoder is unavailable: %s", f.app.Downloads.Service().EncErr)
	}
	hex0 := strings.Repeat("0", 32)
	hdr := func(kv ...string) map[string]string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}

	listener, lfp := newDeviceCert(t, "transcode-listener")
	s.do(call{cert: op, method: "POST", target: "/v1/admin/devices", body: fmt.Sprintf(`{"uri":%q,"fingerprint":%q,"account_id":"listener","role":"listener"}`, listener.URIs[0], lfp)}, 201)
	s.do(call{cert: op, method: "PUT", target: "/v1/admin/accounts/listener/grants", body: `{"libraries":["demo"]}`}, 200)

	// Media: a fake MP3 book track, podcast episodes (one pending), and an
	// album of a real 6 s FLAC (when ffmpeg works) and a fake MP3.
	f.seedAudiobook(t)

	flac := []byte("fLaC-not-really")
	if fixture := os.Getenv("NEPTONE_TEST_FLAC"); real && fixture != "" {
		// The isolated PostgreSQL image carries only production codecs.
		// The toolbox generated the same tone before the network was removed.
		var err error
		flac, err = os.ReadFile(fixture)
		must(t, err)
	} else if real {
		out := filepath.Join(t.TempDir(), "tone.flac")
		cmd := exec.Command(lab, "-nostdin", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=6", "-ac", "2", "-c:a", "flac", "-sample_fmt", "s16", out)
		if b, e := cmd.CombinedOutput(); e != nil {
			t.Fatalf("ffmpeg: %v %s", e, b)
		}
		var e error
		flac, e = os.ReadFile(out)
		must(t, e)
	}
	f.seedPodcastBatch(t, "first", 1, podEpisode{key: "ep-a", title: "Episode A", audio: "episode a audio"}, podEpisode{key: "ep-b", title: "Episode B"}, podEpisode{key: "ep-flac", title: "Lossless", audio: string(flac), codec: "flac"})
	tracks := []musicFile{
		{path: "Tone/Album/01 Tone.flac", payload: string(flac), title: "Tone", artist: "Tone", album: "Album", number: 1, codec: "flac", container: "flac", durationMS: 6000, lossless: true},
		{path: "Tone/Album/02 Fake.mp3", payload: "fake-mp3-bytes", title: "Fake", artist: "Tone", album: "Album", number: 2},
	}
	f.seedMusic(t, 1, nil, tracks...)
	musicTracks := decode[struct {
		Tracks []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"tracks"`
	}](t, s.do(call{cert: listener, method: "GET", target: "/v1/music/tracks"}, 200)).Tracks
	ids := map[string]string{}
	for _, x := range musicTracks {
		ids[x.Title] = x.ID
	}
	tone, fake := ids["Tone"], ids["Fake"]
	album := decode[struct {
		Albums []struct{ ID string } `json:"albums"`
	}](t, s.do(call{cert: listener, method: "GET", target: "/v1/albums"}, 200)).Albums[0].ID
	book := decode[struct {
		Books []struct{ ID string } `json:"books"`
	}](t, s.do(call{cert: listener, method: "GET", target: "/v1/books"}, 200)).Books[0].ID
	bookTrack := decode[struct {
		Tracks []struct{ ID string } `json:"tracks"`
	}](t, s.do(call{cert: listener, method: "GET", target: "/v1/books/" + book}, 200)).Tracks[0].ID
	show := decode[struct {
		Shows []struct{ ID string } `json:"shows"`
	}](t, s.do(call{cert: listener, method: "GET", target: "/v1/shows"}, 200)).Shows[0].ID
	eps := map[string]string{}
	for _, e := range decode[struct {
		Episodes []struct{ ID, Title string } `json:"episodes"`
	}](t, s.do(call{cert: listener, method: "GET", target: "/v1/shows/" + show + "/episodes"}, 200)).Episodes {
		eps[e.Title] = e.ID
	}

	// --- GET /me reports the transcoder.
	me := decode[struct {
		Features    []string `json:"features"`
		Transcoding *struct {
			LossyCodec string              `json:"lossy_codec"`
			Profiles   map[string][]string `json:"profiles"`
		} `json:"transcoding"`
	}](t, s.do(call{cert: listener, method: "GET", target: "/v1/me"}, 200))
	if real != (me.Transcoding != nil) || real && (me.Transcoding.LossyCodec != "opus-mp4" || !slices.Contains(me.Features, "transcoding") || len(me.Transcoding.Profiles["music"]) != 6) {
		t.Errorf("GET /me transcoding %+v features %v", me.Transcoding, me.Features)
	}

	// --- representations
	type reps struct {
		Representations []struct {
			Profile string  `json:"profile"`
			Ready   bool    `json:"ready"`
			SHA256  *string `json:"sha256"`
		} `json:"representations"`
	}
	offered := func(target string) []string {
		var out []string
		for _, r := range decode[reps](t, s.do(call{cert: listener, method: "GET", target: target}, 200)).Representations {
			out = append(out, r.Profile)
		}
		return out
	}
	want := []string{"original"}
	if real {
		want = []string{"original", "flac", "320", "160", "96", "24"}
	}
	if got := offered("/v1/music/tracks/" + tone + "/representations"); !slices.Equal(got, want) {
		t.Errorf("tone representations %v, want %v", got, want)
	}
	if got := offered("/v1/music/tracks/" + fake + "/representations"); !slices.Equal(got, []string{"original"}) {
		t.Errorf("unreadable source offers %v", got)
	}
	s.do(call{cert: listener, method: "GET", target: "/v1/music/tracks/" + hex0 + "/representations"}, 404)
	s.do(call{cert: listener, method: "GET", target: "/v1/books/" + book + "/representations"}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/books/" + hex0 + "/representations"}, 404)
	s.do(call{cert: listener, method: "GET", target: "/v1/episodes/" + eps["Episode A"] + "/representations"}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/episodes/" + eps["Episode B"] + "/representations"}, 409)
	s.do(call{cert: listener, method: "GET", target: "/v1/episodes/" + hex0 + "/representations"}, 404)

	// --- transcoded audio
	toneAudio := "/v1/music/tracks/" + tone + "/audio"
	s.do(call{cert: listener, method: "GET", target: "/v1/music/tracks/" + fake + "/audio?profile=96"}, 409)
	s.do(call{cert: listener, method: "HEAD", target: "/v1/music/tracks/" + fake + "/audio?profile=96"}, 409)
	s.do(call{cert: listener, method: "GET", target: "/v1/tracks/" + bookTrack + "/audio?profile=32"}, 409)
	s.do(call{cert: listener, method: "HEAD", target: "/v1/tracks/" + bookTrack + "/audio?profile=32"}, 409)
	s.do(call{cert: listener, method: "GET", target: "/v1/episodes/" + eps["Episode A"] + "/audio?profile=32"}, 409)
	s.do(call{cert: listener, method: "GET", target: "/v1/episodes/" + eps["Episode A"] + "/audio?profile=32&edition=" + hex0}, 409)
	s.do(call{cert: listener, method: "HEAD", target: "/v1/episodes/" + eps["Episode A"] + "/audio?profile=32"}, 409)
	s.do(call{cert: listener, method: "GET", target: toneAudio + "?profile=original&t=1"}, 400)
	s.do(call{cert: listener, method: "GET", target: "/v1/tracks/" + bookTrack + "/audio?profile=original&t=1"}, 400)
	s.do(call{cert: listener, method: "GET", target: "/v1/episodes/" + eps["Episode A"] + "/audio?profile=original&t=1"}, 400)
	s.do(call{cert: listener, method: "GET", target: toneAudio + "?profile=24&t=x", invalid: true}, 400)
	if real {
		// A mid-file range on an uncached profile: not ready yet (this starts
		// the background encode of 96).
		if w := s.do(call{cert: listener, method: "GET", target: toneAudio + "?profile=96", headers: hdr("Range", "bytes=100-")}, 409); w.Header().Get("Retry-After") == "" {
			t.Error("representation_not_ready without Retry-After")
		}
		// Live from the start and from an offset.
		w := s.do(call{cert: listener, method: "GET", target: toneAudio + "?profile=160"}, 200)
		if h := w.Header(); h.Get("X-Neptone-Representation-State") != "streaming" || h.Get("X-Neptone-Profile") != "160" || h.Get("ETag") != "" ||
			h.Get("Accept-Ranges") != "none" || h.Get("Trailer") != "X-Neptone-Representation-Final" || w.Body.Len() == 0 {
			t.Errorf("live headers %v", h)
		}
		if w := s.do(call{cert: listener, method: "GET", target: toneAudio + "?profile=24&t=2"}, 200); w.Header().Get("X-Neptone-Start-Time") == "" {
			t.Errorf("live ?t= headers %v", w.Header())
		}
		s.do(call{cert: listener, method: "GET", target: toneAudio + "?profile=24&t=999"}, 400)
		s.do(call{cert: listener, method: "HEAD", target: toneAudio + "?profile=24"}, 200)
		// Once cached, the profile is a complete file with ranges.
		deadline := time.Now().Add(60 * time.Second)
		for {
			r := decode[reps](t, s.do(call{cert: listener, method: "GET", target: "/v1/music/tracks/" + tone + "/representations"}, 200))
			if i := slices.IndexFunc(r.Representations, func(x struct {
				Profile string  `json:"profile"`
				Ready   bool    `json:"ready"`
				SHA256  *string `json:"sha256"`
			}) bool {
				return x.Profile == "96"
			}); i >= 0 && r.Representations[i].Ready {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("96 never became ready")
			}
			time.Sleep(50 * time.Millisecond)
		}
		w = s.do(call{cert: listener, method: "GET", target: toneAudio + "?profile=96"}, 200)
		tag := w.Header().Get("ETag")
		if w.Header().Get("X-Neptone-Representation-State") != "cached" || tag == "" {
			t.Errorf("cached headers %v", w.Header())
		}
		s.do(call{cert: listener, method: "GET", target: toneAudio + "?profile=96", headers: hdr("Range", "bytes=0-99")}, 206)
		s.do(call{cert: listener, method: "GET", target: toneAudio + "?profile=96", headers: hdr("If-None-Match", tag)}, 304)
		s.do(call{cert: listener, method: "HEAD", target: toneAudio + "?profile=96", headers: hdr("Range", "bytes=0-99")}, 206)
	}

	// --- downloads
	key := hdr("Idempotency-Key", "0190f3c4-8a2b-7c3d-9e4f-123456789abc")
	body := `{"items":[{"kind":"album","id":"` + album + `","profile":"96"}]}`
	w := s.do(call{cert: listener, method: "POST", target: "/v1/me/downloads", body: body, headers: key}, 201)
	if r := s.do(call{cert: listener, method: "POST", target: "/v1/me/downloads", body: body, headers: key}, 201); r.Header().Get("Idempotent-Replayed") != "true" || r.Body.String() != w.Body.String() {
		t.Error("download create replay")
	}
	s.do(call{cert: listener, method: "POST", target: "/v1/me/downloads", body: strings.Replace(body, `"96"`, `"24"`, 1), headers: key}, 422)
	s.do(call{cert: listener, method: "POST", target: "/v1/me/downloads", body: `{"items":[]}`, invalid: true}, 400)
	s.do(call{cert: listener, method: "POST", target: "/v1/me/downloads", body: `{"items":[{"kind":"album","id":"` + hex0 + `","profile":"96"}]}`}, 404)
	s.do(call{cert: listener, method: "POST", target: "/v1/me/downloads", body: `{"items":[{"kind":"episode","id":"` + eps["Episode B"] + `","profile":"32"}]}`}, 404) // no audio yet: not downloadable
	type file struct {
		ID      string  `json:"file_id"`
		Profile string  `json:"profile"`
		SHA256  *string `json:"sha256"`
		URL     string  `json:"url"`
		Failure *string `json:"failure_code"`
	}
	type download struct {
		ID       string `json:"id"`
		State    string `json:"state"`
		Revision string `json:"revision"`
		Files    []file `json:"files"`
	}
	d := decode[struct{ Downloads []download }](t, w).Downloads[0]
	if len(d.Files) != 2 || (real && d.Files[0].Profile != "96") || d.Files[1].Profile != "original" {
		t.Errorf("album download files %+v", d.Files)
	}
	url := "/v1/me/downloads/" + d.ID
	deadline := time.Now().Add(60 * time.Second)
	for d.State != "ready" {
		if time.Now().After(deadline) || d.State == "failed" {
			t.Fatalf("download %+v", d)
		}
		r := s.do(call{cert: listener, method: "GET", target: url + "?wait=2", headers: hdr("If-None-Match", `"`+d.Revision+`"`)}, 0)
		if r.Code == 200 {
			d = decode[download](t, r)
		}
	}
	s.do(call{cert: listener, method: "GET", target: url, headers: hdr("If-None-Match", `"`+d.Revision+`"`)}, 304)
	s.do(call{cert: listener, method: "GET", target: url + "?wait=31", invalid: true}, 400)
	s.do(call{cert: listener, method: "GET", target: "/v1/me/downloads/" + hex0}, 404)
	s.do(call{cert: listener, method: "GET", target: "/v1/me/downloads"}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/me/downloads?device=all&state=ready&limit=1"}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/me/downloads?state=bogus", invalid: true}, 400)

	first := d.Files[0]
	fileURL := first.URL
	if real && f.cfg.Storage.ActiveActive {
		// A request may land on a peer that has never seen this file.
		// Use two real service instances, separate workers and cold caches.
		cfg := f.cfg
		cache := *cfg.Transcode
		cache.CacheDir = t.TempDir()
		cfg.Transcode = &cache
		cfg.StateDir = t.TempDir()
		cfg.ScratchDir = t.TempDir()
		other, err := server.Open(cfg)
		must(t, err)
		defer other.Close()
		peer := suite{t: t, c: c, f: &fixture{app: other, cfg: cfg, handler: other.Handler()}}
		get := call{cert: listener, method: "GET", target: fileURL}
		cold := peer.do(get, 409)
		if cold.Header().Get("Retry-After") == "" || !strings.Contains(cold.Body.String(), "download_not_ready") {
			t.Fatal("cold replica did not signal temporary cache miss")
		}
		until := time.Now().Add(30 * time.Second)
		for {
			time.Sleep(100 * time.Millisecond)
			local := peer.do(get, 0)
			if local.Code == 200 {
				digest := sha256.Sum256(local.Body.Bytes())
				if hex.EncodeToString(digest[:]) != *first.SHA256 {
					t.Fatal("peer changed the published download")
				}
				break
			}
			if local.Code != 409 || time.Now().After(until) {
				t.Fatalf("cold cache recovery failed: %d", local.Code)
			}
		}
		peer.do(call{cert: listener, method: "GET", target: fileURL, headers: hdr("Range", "bytes=0-9")}, 206)
		peer.do(call{cert: listener, method: "GET", target: url, headers: hdr("If-None-Match", `"`+d.Revision+`"`)}, 304)
		t.Log("peer regenerated verified bytes from a cold cache without changing download revision")
	}
	full := s.do(call{cert: listener, method: "GET", target: fileURL}, 200)
	sum := sha256.Sum256(full.Body.Bytes())
	if hex.EncodeToString(sum[:]) != *first.SHA256 || full.Header().Get("ETag") != `"`+*first.SHA256+`"` {
		t.Error("download file bytes or ETag differ from sha256")
	}
	s.do(call{cert: listener, method: "GET", target: fileURL, headers: hdr("Range", "bytes=0-9")}, 206)
	s.do(call{cert: listener, method: "GET", target: fileURL, headers: hdr("If-None-Match", `"`+*first.SHA256+`"`)}, 304)
	s.do(call{cert: listener, method: "GET", target: fileURL, headers: hdr("If-Match", `"stale"`)}, 412)
	s.do(call{cert: listener, method: "GET", target: fileURL, headers: hdr("Range", fmt.Sprintf("bytes=%d-", full.Body.Len()+10))}, 416)
	s.do(call{cert: listener, method: "GET", target: url + "/files/" + hex0}, 404)
	s.do(call{cert: listener, method: "HEAD", target: fileURL}, 200)
	s.do(call{cert: listener, method: "HEAD", target: url + "/files/" + hex0}, 404)

	confirm := func(id, sha string) string { return fmt.Sprintf(`{"files":[{"file_id":%q,"sha256":%q}]}`, id, sha) }
	s.do(call{cert: listener, method: "POST", target: url + "/confirm", body: confirm(first.ID, strings.Repeat("a", 64))}, 409)
	s.do(call{cert: listener, method: "POST", target: url + "/confirm", body: confirm(hex0, *first.SHA256)}, 404)
	s.do(call{cert: listener, method: "POST", target: url + "/confirm", body: `{"files":[]}`, invalid: true}, 400)
	s.do(call{cert: listener, method: "POST", target: url + "/confirm", body: confirm(first.ID, *first.SHA256)}, 200)

	// The operator sees holdings and the transcoder.
	devices := decode[struct {
		Devices []struct {
			URI      string `json:"uri"`
			Holdings *struct {
				Downloads      int `json:"downloads"`
				ConfirmedFiles int `json:"confirmed_files"`
			} `json:"holdings"`
		} `json:"devices"`
	}](t, s.do(call{cert: op, method: "GET", target: "/v1/admin/devices?account_id=listener"}, 200)).Devices
	if len(devices) != 1 || devices[0].Holdings == nil || devices[0].Holdings.Downloads != 1 || devices[0].Holdings.ConfirmedFiles != 1 {
		t.Errorf("device holdings %+v", devices)
	}
	const settingsPath = "/v1/admin/transcodes/settings"
	view := decode[map[string]any](t, s.do(call{cert: op, method: "GET", target: settingsPath}, 200))
	delete(view, "ceiling_bytes")
	delete(view, "usage")
	view["settings"].(map[string]any)["podcast"].(map[string]any)["rules"] = []map[string]string{{"source": "flac", "encoder": "aac", "profile": "64"}}
	policyBody, err := json.Marshal(view)
	must(t, err)
	s.do(call{cert: listener, method: "GET", target: settingsPath}, 403)
	s.do(call{cert: op, method: "PUT", target: settingsPath, body: string(policyBody)}, 200)
	s.do(call{cert: op, method: "PUT", target: settingsPath, body: string(policyBody)}, 409)
	if real {
		episode := "/v1/episodes/" + eps["Lossless"]
		if got := offered(episode + "/representations"); !slices.Equal(got, []string{"original", "64"}) {
			t.Fatalf("FLAC rule offered %v", got)
		}
		w := s.do(call{cert: listener, method: "GET", target: episode + "/audio?profile=64"}, 200)
		if !strings.Contains(w.Header().Get("Content-Type"), "mp4a") || w.Body.Len() == 0 {
			t.Fatalf("expected AAC stream: %v", w.Header())
		}
		s.do(call{cert: listener, method: "GET", target: episode + "/audio?profile=32"}, 409)
		if w := s.do(call{cert: listener, method: "GET", target: episode + "/audio"}, 200); w.Header().Get("Content-Type") != "audio/flac" {
			t.Fatal("missing FLAC content type")
		}
	}
	s.do(call{cert: op, method: "POST", target: "/v1/admin/transcodes/clear", body: `{"kind":"podcast"}`}, 200)
	s.do(call{cert: listener, method: "POST", target: "/v1/admin/transcodes/clear", body: `{"kind":"all"}`}, 403)
	s.do(call{cert: op, method: "GET", target: "/v1/admin/transcodes"}, 200)
	s.do(call{cert: op, method: "GET", target: "/v1/admin/transcodes?state=done&limit=1"}, 200)
	s.do(call{cert: op, method: "GET", target: "/v1/admin/transcodes?state=bogus", invalid: true}, 400)
	s.do(call{cert: listener, method: "GET", target: "/v1/admin/transcodes"}, 403)
	s.do(call{cert: op, method: "GET", target: "/v1/admin/downloads"}, 200)
	s.do(call{cert: op, method: "GET", target: "/v1/admin/downloads?account=listener&state=ready&limit=1"}, 200)
	s.do(call{cert: op, method: "GET", target: "/v1/admin/downloads?state=bogus", invalid: true}, 400)
	s.do(call{cert: listener, method: "GET", target: "/v1/admin/downloads"}, 403)

	// A changed source turns its file stale with a reason.
	root := f.cfg.LibraryRoots["demo"]["music"]
	tracks[1].payload = "fake-mp3-bytes, second version"
	must(t, os.WriteFile(filepath.Join(root, tracks[1].path), []byte(tracks[1].payload), 0600))
	f.seedMusic(t, 2, nil, tracks...)
	d = decode[download](t, s.do(call{cert: listener, method: "GET", target: url}, 200))
	if d.State != "stale" || d.Files[1].Failure == nil || *d.Files[1].Failure != "media_revision_changed" {
		t.Errorf("stale download %+v", d)
	}
	s.do(call{cert: listener, method: "GET", target: d.Files[1].URL}, 409)
	s.do(call{cert: listener, method: "HEAD", target: d.Files[1].URL}, 409)

	dk := hdr("Idempotency-Key", "4b1f3c4d-8a2b-4c3d-9e4f-123456789abc")
	s.do(call{cert: listener, method: "DELETE", target: url, headers: dk}, 204)
	if r := s.do(call{cert: listener, method: "DELETE", target: url, headers: dk}, 204); r.Header().Get("Idempotent-Replayed") != "true" {
		t.Error("delete replay")
	}
	s.do(call{cert: listener, method: "DELETE", target: url}, 404)
}
