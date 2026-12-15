package api_test

import (
	"net/http"
	"strings"
	"testing"
)

// transcodeVideo is the video member of a transcoded PlaySession.
type transcodeVideo struct {
	Codec        string `json:"codec"`
	Delivery     string `json:"delivery"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	SourceCodec  string `json:"source_codec"`
	SourceWidth  int    `json:"source_width"`
	SourceHeight int    `json:"source_height"`
	Variants     []struct {
		Name       string  `json:"name"`
		Width      int     `json:"width"`
		Height     int     `json:"height"`
		BitRate    int64   `json:"bit_rate"`
		MaxBitRate int64   `json:"max_bit_rate"`
		FrameRate  float64 `json:"frame_rate"`
		Codecs     string  `json:"codecs"`
	} `json:"variants"`
}

// TestSignedRoutesTranscode plays the direct fixture (H.264 1080p at
// 5 Mb/s) under a 4.5 Mb/s cap: the video is transcoded on three rungs,
// served as v0..v2, and a busy worker is a retryable 503.
func TestSignedRoutesTranscode(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	caps := capsJSON()
	caps["max_video_bit_rate"] = 4_500_000
	body := map[string]any{"item_id": e.f.MatrixID, "media_file_id": e.f.MatrixFileIDs[0], "capabilities": caps}
	var ps struct {
		Mode  string         `json:"mode"`
		URL   string         `json:"url"`
		Video transcodeVideo `json:"video"`
	}
	e.mustJSON(e.do("POST", "/api/v1/playback/sessions", alice.AccessToken, body), http.StatusCreated, &ps)
	v := ps.Video
	if ps.Mode != "hls" || v.Delivery != "transcode" || v.Codec != "h264" || v.Width != 1280 || v.Height != 720 ||
		v.SourceCodec != "h264" || v.SourceWidth != 1920 || v.SourceHeight != 1080 || len(v.Variants) != 3 {
		t.Fatalf("session %s video %+v", ps.Mode, v)
	}
	if r := v.Variants[0]; r.Name != "v0" || r.Width != 1280 || r.Height != 720 || r.BitRate != 4_000_000 ||
		r.MaxBitRate != 5_000_000 || r.FrameRate != 24 || r.Codecs != "avc1.64001F" {
		t.Fatalf("top variant %+v", r)
	}

	base := strings.TrimSuffix(ps.URL, "hls/master.m3u8")
	master := e.do("GET", ps.URL, "", nil)
	if master.status != 200 || strings.Count(string(master.body), "#EXT-X-STREAM-INF") != 3 {
		t.Fatalf("master %d:\n%s", master.status, master.body)
	}
	for _, c := range []struct{ res, ctype, body string }{
		{"hls/v0/media.m3u8", "application/vnd.apple.mpegurl", "#EXTM3U"},
		{"hls/v2/media.m3u8", "application/vnd.apple.mpegurl", "#EXTM3U"},
		{"hls/v1/init.mp4", "video/mp4", "init:"},
		{"hls/v2/99.m4s", "video/mp4", "seg:"},
		{"hls/a1/99.m4s", "audio/mp4", "seg:"},
	} {
		r := e.do("GET", base+c.res, "", nil)
		if r.status != 200 || r.header.Get("Content-Type") != c.ctype || !strings.HasPrefix(string(r.body), c.body) {
			t.Errorf("%s: %d %s %.40q", c.res, r.status, r.header.Get("Content-Type"), r.body)
		}
	}
	for _, bad := range []string{"hls/v/media.m3u8", "hls/v/init.mp4", "hls/v/0.m4s", "hls/v3/media.m3u8", "hls/v00/init.mp4", "hls/v01/0.m4s", "hls/v0/100.m4s"} {
		signedNotFoundBody(t, e.do("GET", base+bad, "", nil))
	}

	// The worker at its transcode cap: 503 worker_unavailable with
	// Retry-After, every time, and fine again once it has room.
	e.pw.SetBusyTranscode(true)
	for range 3 {
		r := e.do("GET", base+"hls/v0/5.m4s", "", nil)
		e.problem(r, http.StatusServiceUnavailable, "worker_unavailable")
		if r.header.Get("Retry-After") == "" {
			t.Fatal("busy without Retry-After")
		}
	}
	e.pw.SetBusyTranscode(false)
	if r := e.do("GET", base+"hls/v0/5.m4s", "", nil); r.status != 200 {
		t.Fatalf("after busy: %d %s", r.status, r.body)
	}
	if bad := e.pw.Counts().BadRequests; len(bad) != 0 {
		t.Fatalf("the worker refused requests: %v", bad)
	}
}

// TestCreatePlaySessionCopyReportsSource: a copied session reports its
// source and no variants.
func TestCreatePlaySessionCopyReportsSource(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	var ps struct {
		Video transcodeVideo `json:"video"`
	}
	body := map[string]any{"item_id": e.f.MatrixID, "media_file_id": e.f.MatrixFileIDs[1], "capabilities": capsJSON()}
	r := e.do("POST", "/api/v1/playback/sessions", alice.AccessToken, body)
	e.mustJSON(r, http.StatusCreated, &ps)
	if ps.Video.Delivery != "copy" || ps.Video.SourceCodec != "hevc" || ps.Video.SourceWidth != 3840 || ps.Video.Variants == nil || len(ps.Video.Variants) != 0 {
		t.Fatalf("video %+v", ps.Video)
	}
	if !strings.Contains(string(r.body), `"variants":[]`) {
		t.Fatalf("variants not an empty array: %s", r.body)
	}
}
