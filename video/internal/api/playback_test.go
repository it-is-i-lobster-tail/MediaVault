package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
	"github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback"
)

// signedNotFoundBody checks r is the signed routes' uniform 404 and returns
// its body.
func signedNotFoundBody(t *testing.T, r result) []byte {
	t.Helper()
	if r.status != http.StatusNotFound {
		t.Fatalf("status %d, want 404: %s", r.status, r.body)
	}
	if ct := r.header.Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("Content-Type %q", ct)
	}
	var p map[string]any
	if err := json.Unmarshal(r.body, &p); err != nil {
		t.Fatalf("decode %s: %v", r.body, err)
	}
	if p["code"] != "not_found" || p["status"] != float64(404) {
		t.Fatalf("problem %v", p)
	}
	if _, ok := p["request_id"]; ok {
		t.Fatalf("uniform 404 carries a request id: %s", r.body)
	}
	return r.body
}

func TestPlaybackHandlers(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	bob, alice, _ := e.personas()

	ps := e.startPlay(alice.AccessToken, map[string]any{})
	if ps.Mode != "direct" || !strings.HasPrefix(ps.URL, "/api/v1/play/"+ps.ID+"/") || !strings.HasSuffix(ps.URL, "/file") {
		t.Fatalf("play session %+v", ps)
	}
	// Bob cannot see the item: 404, and no session for him.
	e.problem(e.do("POST", "/api/v1/playback/sessions", bob.AccessToken, map[string]any{"item_id": e.f.MatrixID, "capabilities": capsJSON()}), 404, "not_found")
	// Nor alice's session.
	for _, r := range []result{
		e.do("GET", "/api/v1/playback/sessions/"+ps.ID, bob.AccessToken, nil),
		e.do("POST", "/api/v1/playback/sessions/"+ps.ID+"/progress", bob.AccessToken, map[string]any{"position_ms": 1, "state": "paused"}),
		e.do("DELETE", "/api/v1/playback/sessions/"+ps.ID, bob.AccessToken, nil),
	} {
		e.problem(r, 404, "not_found")
	}
	// Validation.
	for _, body := range []map[string]any{
		{"item_id": e.f.MatrixID},
		{"item_id": e.f.MatrixID, "capabilities": map[string]any{"video_codecs": []string{}, "audio_codecs": []string{"aac"}, "max_width": 1, "max_height": 1, "max_audio_channels": 2}},
		{"item_id": e.f.MatrixID, "capabilities": capsJSON(), "prefer": "sometimes"},
		{"item_id": e.f.MatrixID, "capabilities": capsJSON(), "audio_stream": 7},
		{"item_id": e.f.MatrixID, "capabilities": capsJSON(), "start_position_ms": -1},
		{"capabilities": capsJSON()},
	} {
		e.problem(e.do("POST", "/api/v1/playback/sessions", alice.AccessToken, body), 400, "invalid_request")
	}
	p := e.problem(e.do("POST", "/api/v1/playback/sessions", alice.AccessToken, map[string]any{
		"item_id": e.f.MatrixID, "media_file_id": e.f.MatrixFileIDs[1], "prefer": "direct", "capabilities": capsJSON(),
	}), 422, "playback_unsupported")
	if p.Detail == nil || *p.Detail == "" {
		t.Error("422 without a detail")
	}

	e.mustJSON(e.do("POST", "/api/v1/playback/sessions/"+ps.ID+"/progress", alice.AccessToken, map[string]any{"position_ms": 200_000, "state": "paused"}), 204, nil)
	var ud struct {
		PositionMs int64 `json:"position_ms"`
	}
	var item struct {
		UserData struct {
			PositionMs int64 `json:"position_ms"`
		} `json:"user_data"`
	}
	e.mustJSON(e.do("GET", "/api/v1/items/"+e.f.MatrixID, alice.AccessToken, nil), 200, &item)
	if item.UserData.PositionMs != 200_000 {
		t.Fatalf("resume position %d after progress", item.UserData.PositionMs)
	}
	var home struct {
		ContinueWatching []struct {
			ID string `json:"id"`
		} `json:"continue_watching"`
	}
	e.mustJSON(e.do("GET", "/api/v1/home", alice.AccessToken, nil), 200, &home)
	if len(home.ContinueWatching) != 1 || home.ContinueWatching[0].ID != e.f.MatrixID {
		t.Fatalf("continue watching %+v", home.ContinueWatching)
	}

	var got playSession
	e.mustJSON(e.do("GET", "/api/v1/playback/sessions/"+ps.ID, alice.AccessToken, nil), 200, &got)
	if got.URL != ps.URL || got.ExpiresAt != ps.ExpiresAt {
		t.Fatalf("get changed the URL: %q vs %q", got.URL, ps.URL)
	}
	if got.State != "paused" || got.PositionMs != 200_000 || got.DeviceID != alice.Device.ID || got.EndedAt != nil ||
		got.PartIndex != 0 || got.PartCount != 1 || got.PartOffsetMs != 0 || got.Video.Delivery != "copy" {
		t.Fatalf("get: %+v", got)
	}
	if d := time.UnixMilli(got.ExpiresAt).Sub(time.UnixMilli(got.CreatedAt)); d <= 23*time.Hour || d > 24*time.Hour {
		t.Fatalf("urls expire %s after creation, want 24 h", d)
	}
	var page struct {
		Sessions []playSession `json:"items"`
	}
	e.mustJSON(e.do("GET", "/api/v1/playback/sessions", alice.AccessToken, nil), 200, &page)
	if len(page.Sessions) != 1 || page.Sessions[0].ID != ps.ID {
		t.Fatalf("list: %+v", page.Sessions)
	}
	e.mustJSON(e.do("GET", "/api/v1/playback/sessions", bob.AccessToken, nil), 200, &page)
	if len(page.Sessions) != 0 {
		t.Fatalf("bob lists alice's sessions: %+v", page.Sessions)
	}
	e.mustJSON(e.do("DELETE", "/api/v1/playback/sessions/"+ps.ID, alice.AccessToken, map[string]any{"position_ms": 590_000}), 204, nil)
	// The owner is told the session ended; anyone else gets a plain 404.
	e.problem(e.do("DELETE", "/api/v1/playback/sessions/"+ps.ID, alice.AccessToken, nil), 404, "play_session_ended")
	e.problem(e.do("GET", "/api/v1/playback/sessions/"+ps.ID, alice.AccessToken, nil), 404, "play_session_ended")
	e.problem(e.do("POST", "/api/v1/playback/sessions/"+ps.ID+"/progress", alice.AccessToken, map[string]any{"position_ms": 1, "state": "playing"}), 404, "play_session_ended")
	e.problem(e.do("GET", "/api/v1/playback/sessions/"+ps.ID, bob.AccessToken, nil), 404, "not_found")
	e.mustJSON(e.do("GET", "/api/v1/playback/sessions", alice.AccessToken, nil), 200, &page)
	if len(page.Sessions) != 0 {
		t.Fatalf("ended session listed: %+v", page.Sessions)
	}
	e.mustJSON(e.do("GET", "/api/v1/items/"+e.f.MatrixID, alice.AccessToken, nil), 200, &item)
	var full struct {
		UserData struct {
			Played    bool  `json:"played"`
			PlayCount int64 `json:"play_count"`
		} `json:"user_data"`
	}
	e.mustJSON(e.do("GET", "/api/v1/items/"+e.f.MatrixID, alice.AccessToken, nil), 200, &full)
	if !full.UserData.Played || full.UserData.PlayCount != 1 || item.UserData.PositionMs != 0 {
		t.Fatalf("after finishing: %+v pos %d", full.UserData, item.UserData.PositionMs)
	}

	// Manual progress.
	e.mustJSON(e.do("PUT", "/api/v1/items/"+e.f.EpisodeIDs[0]+"/progress", alice.AccessToken, map[string]any{"position_ms": 1_000_000}), 200, &ud)
	if ud.PositionMs != 1_000_000 {
		t.Fatalf("manual progress %+v", ud)
	}
	e.problem(e.do("PUT", "/api/v1/items/"+e.f.EpisodeIDs[0]+"/progress", bob.AccessToken, map[string]any{"position_ms": 1}), 404, "not_found")
	e.problem(e.do("PUT", "/api/v1/items/"+e.f.SeriesID+"/progress", alice.AccessToken, map[string]any{"position_ms": 1}), 400, "invalid_request")
	e.problem(e.do("PUT", "/api/v1/items/"+e.f.EpisodeIDs[0]+"/progress", alice.AccessToken, map[string]any{"position_ms": -5}), 400, "invalid_request")
}

// TestNoAccountTokenInURL checks no URL the server hands out carries an
// account token, and that the media token is not one.
func TestNoAccountTokenInURL(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	for _, body := range []map[string]any{{}, {"media_file_id": e.f.MatrixFileIDs[1]}} {
		r := e.do("POST", "/api/v1/playback/sessions", alice.AccessToken, map[string]any{
			"item_id": e.f.MatrixID, "capabilities": capsJSON(), "media_file_id": body["media_file_id"],
		})
		if r.status != 201 {
			t.Fatalf("%d %s", r.status, r.body)
		}
		for _, secret := range []string{alice.AccessToken, alice.RefreshToken} {
			if strings.Contains(string(r.body), secret) {
				t.Fatal("an account token appears in the play session")
			}
		}
		var ps playSession
		_ = json.Unmarshal(r.body, &ps)
		urls := []string{ps.URL}
		for _, s := range ps.SubtitleTracks {
			if s.URL != "" {
				urls = append(urls, s.URL)
			}
		}
		for _, u := range urls {
			if strings.Contains(u, "?") || strings.Contains(u, "://") || !strings.HasPrefix(u, "/api/v1/play/") {
				t.Errorf("url %q is not a plain absolute path", u)
			}
			parts := strings.Split(strings.TrimPrefix(u, "/api/v1/play/"), "/")
			if len(parts) < 3 || len(parts[1]) == len(alice.AccessToken) {
				t.Errorf("url %q: token has the shape of an account token", u)
			}
		}
		// Playlists hold relative URIs only.
		if ps.Mode == "hls" {
			m := e.do("GET", ps.URL, "", nil)
			if strings.Contains(string(m.body), "/api/") || strings.Contains(string(m.body), "://") {
				t.Fatalf("master playlist has absolute URIs:\n%s", m.body)
			}
		}
	}
}

func TestSignedRoutesDirect(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	bob, alice, _ := e.personas()
	ps := e.startPlay(alice.AccessToken, map[string]any{})

	checkHeaders := func(r result, cache string) {
		t.Helper()
		h := r.header
		if h.Get("Cache-Control") != cache || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("headers: Cache-Control %q nosniff %q referrer %q", h.Get("Cache-Control"), h.Get("X-Content-Type-Options"), h.Get("Referrer-Policy"))
		}
		for k := range h {
			if strings.HasPrefix(strings.ToLower(k), "access-control-") {
				t.Errorf("CORS header %s", k)
			}
		}
	}

	// No bearer needed; one sent is ignored, whoever it belongs to.
	for _, hdr := range []map[string]string{nil, {"Authorization": "Bearer " + bob.AccessToken}, {"Authorization": "Bearer garbage"}, {"Authorization": "Basic Zm9vOmJhcg=="}} {
		r := e.doHeaders("GET", ps.URL, "", nil, hdr)
		if r.status != 200 || string(r.body) != directContent || r.header.Get("Content-Type") != "video/mp4" {
			t.Fatalf("direct GET with %v: %d %q %s", hdr, r.status, r.body, r.header.Get("Content-Type"))
		}
		checkHeaders(r, "private, max-age=3600")
	}
	r := e.doHeaders("GET", ps.URL, "", nil, map[string]string{"Range": "bytes=10-19"})
	if r.status != 206 || string(r.body) != directContent[10:20] || r.header.Get("Content-Range") != "bytes 10-19/36" {
		t.Fatalf("range: %d %q %q", r.status, r.body, r.header.Get("Content-Range"))
	}
	r = e.doHeaders("GET", ps.URL, "", nil, map[string]string{"Range": "bytes=100-"})
	if r.status != 416 {
		t.Fatalf("unsatisfiable range: %d", r.status)
	}
	r = e.doHeaders("GET", ps.URL, "", nil, map[string]string{"Range": "bytes=0-3", "If-Range": "Wed, 21 Oct 2015 07:28:00 GMT"})
	if r.status != 200 || string(r.body) != directContent {
		t.Fatalf("stale If-Range: %d %q", r.status, r.body)
	}
	lm := e.do("HEAD", ps.URL, "", nil)
	if lm.status != 200 || len(lm.body) != 0 || lm.header.Get("Content-Length") != "36" || lm.header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("HEAD: %d %q %v", lm.status, lm.body, lm.header)
	}
	r = e.doHeaders("GET", ps.URL, "", nil, map[string]string{"Range": "bytes=0-3", "If-Range": lm.header.Get("Last-Modified")})
	if r.status != 206 || string(r.body) != directContent[:4] {
		t.Fatalf("matching If-Range: %d %q", r.status, r.body)
	}
	// The subtitle sidecars of a direct session.
	for _, s := range ps.SubtitleTracks {
		r := e.do("GET", s.URL, "", nil)
		if r.status != 200 || !strings.HasPrefix(string(r.body), "WEBVTT") || r.header.Get("Content-Type") != "text/vtt; charset=utf-8" {
			t.Fatalf("subtitle %s: %d %q", s.Key, r.status, r.body)
		}
		checkHeaders(r, "private, max-age=3600")
	}
	// A direct session has no playlists.
	base := strings.TrimSuffix(ps.URL, "file")
	signedNotFoundBody(t, e.do("GET", base+"hls/master.m3u8", "", nil))
}

func TestSignedRoutesHLS(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	ps := e.startPlay(alice.AccessToken, map[string]any{"media_file_id": e.f.MatrixFileIDs[1]})
	if ps.Mode != "hls" {
		t.Fatalf("mode %s", ps.Mode)
	}
	base := strings.TrimSuffix(ps.URL, "hls/master.m3u8")
	cases := []struct {
		res, ctype, cache, body string
	}{
		{"hls/master.m3u8", "application/vnd.apple.mpegurl", "private, no-store", "#EXTM3U"},
		{"hls/v/media.m3u8", "application/vnd.apple.mpegurl", "private, no-store", "#EXTM3U"},
		{"hls/a1/media.m3u8", "application/vnd.apple.mpegurl", "private, no-store", "#EXTM3U"},
		{"hls/se3/media.m3u8", "application/vnd.apple.mpegurl", "private, no-store", "#EXTM3U"},
		{"hls/v/init.mp4", "video/mp4", "private, max-age=3600", "init:"},
		{"hls/a1/init.mp4", "audio/mp4", "private, max-age=3600", "init:"},
		{"hls/v/0.m4s", "video/mp4", "private, max-age=3600", "seg:"},
		{"hls/v/99.m4s", "video/mp4", "private, max-age=3600", "seg:"},
		{"hls/a1/42.m4s", "audio/mp4", "private, max-age=3600", "seg:"},
		{"subs/e3.vtt", "text/vtt; charset=utf-8", "private, max-age=3600", "WEBVTT"},
		{"subs/e4.sup", "application/octet-stream", "private, max-age=3600", "PG fake sup"},
	}
	for _, c := range cases {
		r := e.do("GET", base+c.res, "", nil)
		if r.status != 200 || r.header.Get("Content-Type") != c.ctype || r.header.Get("Cache-Control") != c.cache || !strings.HasPrefix(string(r.body), c.body) {
			t.Errorf("%s: %d %s %s %.40q", c.res, r.status, r.header.Get("Content-Type"), r.header.Get("Cache-Control"), r.body)
		}
	}
	// The PGS track is offered as an image track, and its file is served
	// from the cache with ranges; the worker is asked once.
	for _, st := range ps.SubtitleTracks {
		img := st.Image != nil && *st.Image
		if (st.Key == "e4") != img || (st.Key == "e4") != (st.ImageURL != nil) || st.ImageIndexURL != nil {
			t.Errorf("track %s: image %v url %v index %v", st.Key, img, st.ImageURL, st.ImageIndexURL)
		}
		if st.Key == "e4" && *st.ImageURL != base+"subs/e4.sup" {
			t.Errorf("image url %s", *st.ImageURL)
		}
	}
	if r := e.doHeaders("GET", base+"subs/e4.sup", "", nil, map[string]string{"Range": "bytes=3-6"}); r.status != 206 || string(r.body) != "fake" {
		t.Errorf("sup range: %d %q", r.status, r.body)
	}
	if n := len(e.pw.Counts().ImageReqs); n != 1 {
		t.Errorf("%d image extractions, want 1", n)
	}
	// The subtitle playlist points at the WebVTT resource relatively.
	sp := e.do("GET", base+"hls/se3/media.m3u8", "", nil)
	if !strings.Contains(string(sp.body), "../../subs/e3.vtt") {
		t.Errorf("subtitle playlist:\n%s", sp.body)
	}
	for _, bad := range []string{
		"file", "hls/v/100.m4s", "hls/v/01.m4s", "hls/v/-1.m4s", "hls/v/1.5.m4s", "hls/v/9999999.m4s", "hls/a2/init.mp4",
		"hls/a01/media.m3u8", "hls/se4/media.m3u8", "hls/se3/init.mp4", "hls/se3/0.m4s", "hls/x/media.m3u8", "hls/V/media.m3u8",
		"subs/e4.vtt", "subs/e3.srt", "subs/.vtt", "subs/e3.sup", "subs/e4.sub", "subs/e4.idx", "subs/e4.SUP", "subs/e9.sup", "subs/.sup", "hls/master.m3u8/x", "hls", "subs", "", "nope", "hls/v/media.m3u8/",
	} {
		signedNotFoundBody(t, e.do("GET", base+bad, "", nil))
	}
	// A busy worker after a valid signature is a retryable 503, not a 404.
	e.pw.SetErr(errWorkerDown)
	r := e.do("GET", base+"hls/v/init.mp4", "", nil)
	e.pw.SetErr(nil)
	e.problem(r, http.StatusServiceUnavailable, "worker_unavailable")
}

type workerDown struct{}

func (workerDown) Error() string { return "dial tcp: connection refused" }

var errWorkerDown error = workerDown{}

// TestSignedRoutesUniform404 sends every kind of bad signed URL and wants
// byte-identical 404 bodies.
func TestSignedRoutesUniform404(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	bob, alice, admin := e.personas()
	if err := e.auth.SetLibraryAccess(context.Background(), admin.User.ID, true, nil); err != nil {
		t.Fatal(err)
	}
	ps := e.startPlay(alice.AccessToken, map[string]any{})
	bobPS := e.startPlay(admin.AccessToken, map[string]any{}) // another user's session
	parts := strings.Split(strings.TrimPrefix(ps.URL, "/api/v1/play/"), "/")
	id, tok := parts[0], parts[1]
	otherTok := strings.Split(strings.TrimPrefix(bobPS.URL, "/api/v1/play/"), "/")[1]
	signer, _ := playback.NewSigner(testSigningKey)
	expired := signer.Sign(id, time.Now().Add(-time.Second))
	wrongKey, _ := playback.NewSigner(urlSigningKey(vault.GenerateKeyFile()))
	tampered := []byte(tok)
	if tampered[30] == 'A' {
		tampered[30] = 'B'
	} else {
		tampered[30] = 'A'
	}
	u := func(id, tok, res string) string { return "/api/v1/play/" + id + "/" + tok + "/" + res }

	var bodies [][]byte
	check := func(label string, r result) {
		t.Helper()
		if r.status != http.StatusNotFound {
			t.Errorf("%s: %d %.100s", label, r.status, r.body)
			return
		}
		bodies = append(bodies, signedNotFoundBody(t, r))
	}
	check("tampered", e.do("GET", u(id, string(tampered), "file"), "", nil))
	check("expired", e.do("GET", u(id, expired, "file"), "", nil))
	check("other key", e.do("GET", u(id, wrongKey.Sign(id, time.Now().Add(time.Hour)), "file"), "", nil))
	check("other user's token", e.do("GET", u(id, otherTok, "file"), "", nil))
	check("unknown session", e.do("GET", u(missingID, signer.Sign(missingID, time.Now().Add(time.Hour)), "file"), "", nil))
	check("malformed id", e.do("GET", u("nope", tok, "file"), "", nil))
	check("short token", e.do("GET", u(id, "abc", "file"), "", nil))
	check("with a bearer", e.do("GET", u(id, string(tampered), "file"), bob.AccessToken, nil))
	check("unknown resource", e.do("GET", u(id, tok, "nope"), "", nil))
	for _, esc := range []string{"%2e%2e%2f%2e%2e%2fetc%2fpasswd", "subs/..%2f..%2fx.vtt", "..%2ffile", "file%00", "subs/%2e%2e.vtt", "hls/..%2f..%2f/media.m3u8"} {
		check("escape "+esc, e.do("GET", u(id, tok, esc), "", nil))
	}
	// A cleaned path (".." segments) is redirected or refused, never served.
	for _, esc := range []string{"../../../etc/passwd", "hls/../file/../../x"} {
		r := e.do("GET", u(id, tok, esc), "", nil)
		if r.status == 200 || strings.Contains(string(r.body), directContent) {
			t.Errorf("%s: %d %.80q", esc, r.status, r.body)
		}
	}

	// The play session ends: the once-good URL is the same 404.
	e.mustJSON(e.do("DELETE", "/api/v1/playback/sessions/"+ps.ID, alice.AccessToken, nil), 204, nil)
	check("stopped session", e.do("GET", ps.URL, "", nil))

	// Signing out ends the device's sessions; its URLs die at once.
	ps2 := e.startPlay(alice.AccessToken, map[string]any{})
	if r := e.do("GET", ps2.URL, "", nil); r.status != 200 {
		t.Fatalf("fresh session: %d", r.status)
	}
	e.mustJSON(e.do("POST", "/core/v1/auth/sign-out", alice.AccessToken, nil), 204, nil)
	check("revoked auth session", e.do("GET", ps2.URL, "", nil))

	for i := 1; i < len(bodies); i++ {
		if string(bodies[i]) != string(bodies[0]) {
			t.Errorf("404 body %d differs: %s vs %s", i, bodies[i], bodies[0])
		}
	}
	// Other methods are refused without revealing anything either.
	for _, m := range []string{"POST", "PUT", "DELETE"} {
		if r := e.do(m, ps2.URL, "", nil); r.status == 200 {
			t.Errorf("%s answered 200", m)
		}
	}
}

func TestEventStream(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	bob, alice, admin := e.personas()
	alice2 := e.signIn("sub-alice", "Alice", "")

	aliceSt := e.openEvents(alice.AccessToken)
	bobSt := e.openEvents(bob.AccessToken)
	hello, ok := aliceSt.next(t, "hello")
	if !ok || !strings.Contains(hello.data, "server_time") || hello.id == "" {
		t.Fatalf("hello %+v", hello)
	}
	if _, ok := bobSt.next(t, "hello"); !ok {
		t.Fatal("bob: no hello")
	}

	// Playback on alice's second device shows up on her first.
	ps := e.startPlay(alice2.AccessToken, map[string]any{})
	ev, ok := aliceSt.next(t, "playback.started")
	if !ok || !strings.Contains(ev.data, ps.ID) {
		t.Fatalf("playback.started: %+v", ev)
	}
	e.mustJSON(e.do("POST", "/api/v1/playback/sessions/"+ps.ID+"/progress", alice2.AccessToken, map[string]any{"position_ms": 200_000, "state": "paused"}), 204, nil)
	if ev, ok = aliceSt.next(t, "user_data.changed"); !ok || !strings.Contains(ev.data, `"position_ms":200000`) || !strings.Contains(ev.data, e.f.MatrixID) {
		t.Fatalf("user_data.changed: %+v", ev)
	}
	if ev, ok = aliceSt.next(t, "playback.progress"); !ok || !strings.Contains(ev.data, `"state":"paused"`) {
		t.Fatalf("playback.progress: %+v", ev)
	}
	e.mustJSON(e.do("PUT", "/api/v1/items/"+e.f.AlienID+"/favourite", alice2.AccessToken, nil), 200, nil)
	if ev, ok = aliceSt.next(t, "user_data.changed"); !ok || !strings.Contains(ev.data, e.f.AlienID) || !strings.Contains(ev.data, `"favourite":true`) {
		t.Fatalf("favourite user_data.changed: %+v", ev)
	}
	e.mustJSON(e.do("DELETE", "/api/v1/playback/sessions/"+ps.ID, alice2.AccessToken, nil), 204, nil)
	if _, ok = aliceSt.next(t, "playback.stopped"); !ok {
		t.Fatal("no playback.stopped")
	}

	// The access token the stream was opened with expires; the stream
	// stays open and keeps delivering.
	if _, err := e.f.DB.Exec(`UPDATE sessions SET access_expires_at = 1 WHERE device_id = ?`, alice.Device.ID); err != nil {
		t.Fatal(err)
	}
	// library.changed reaches only users who can see the library.
	ctx := context.Background()
	sc, err := e.f.Store.CreateScan(ctx, e.f.Films.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.f.Store.MarkScanFinished(ctx, sc.ID, scan.Done, scan.Counters{FilesAdded: 1}, ""); err != nil {
		t.Fatal(err)
	}
	if ev, ok = aliceSt.next(t, "library.changed"); !ok || !strings.Contains(ev.data, e.f.Films.ID) {
		t.Fatalf("library.changed: %+v", ev)
	}
	// A scan without changes says nothing; bob (no access) heard nothing
	// of alice's activity or the library.
	sc, _ = e.f.Store.CreateScan(ctx, e.f.Films.ID)
	_ = e.f.Store.MarkScanFinished(ctx, sc.ID, scan.Done, scan.Counters{FilesSeen: 10}, "")
	e.mustJSON(e.do("PUT", "/api/v1/items/"+e.f.AlienID+"/played", alice2.AccessToken, nil), 200, nil)
	if ev, ok = aliceSt.next(t, "user_data.changed"); !ok || strings.Contains(ev.data, "library") {
		t.Fatalf("expected the played event next, got %+v", ev)
	}
	bobSt.close()
	for ev := range bobSt.events {
		if ev.typ != "hello" {
			t.Errorf("bob received %s: %s", ev.typ, ev.data)
		}
	}

	// A second stream of the same device replaces the first.
	alice2St := e.openEvents(alice2.AccessToken)
	if _, ok := alice2St.next(t, "hello"); !ok {
		t.Fatal("alice2: no hello")
	}
	replacement := e.openEvents(alice2.AccessToken)
	if _, ok := replacement.next(t, "hello"); !ok {
		t.Fatal("replacement: no hello")
	}
	if !alice2St.ended() {
		t.Fatal("the device's older stream stayed open")
	}

	// Revoking the device (from alice's other device) ends its stream
	// with session.revoked.
	e.mustJSON(e.do("DELETE", "/core/v1/me/devices/"+alice.Device.ID, alice2.AccessToken, nil), 204, nil)
	if _, ok := aliceSt.next(t, "session.revoked"); !ok {
		t.Fatal("no session.revoked after the device was revoked")
	}
	if !aliceSt.ended() {
		t.Fatal("stream stayed open after session.revoked")
	}
	// Disabling the user ends their other streams too.
	r := e.do("PATCH", "/api/v1/admin/users/"+alice.User.ID, admin.AccessToken, map[string]any{"disabled": true})
	if r.status != 200 {
		t.Fatalf("disable: %d %s", r.status, r.body)
	}
	if _, ok := replacement.next(t, "session.revoked"); !ok {
		t.Fatal("no session.revoked after the user was disabled")
	}
	// A revoked session cannot open a new stream.
	if r := e.do("GET", "/api/v1/events", alice2.AccessToken, nil); r.status != 401 {
		t.Fatalf("stream for a disabled user: %d", r.status)
	}
}

// TestEventStreamClosesOnSignOut checks sign-out ends the device's stream
// with session.revoked and leaves the user's other streams alone.
func TestEventStreamClosesOnSignOut(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	_, alice, _ := e.personas()
	alice2 := e.signIn("sub-alice", "Alice", "")
	st := e.openEvents(alice.AccessToken)
	other := e.openEvents(alice2.AccessToken)
	for _, s := range []*sseStream{st, other} {
		if _, ok := s.next(t, "hello"); !ok {
			t.Fatal("no hello")
		}
	}
	e.mustJSON(e.do("POST", "/core/v1/auth/sign-out", alice.AccessToken, nil), 204, nil)
	if _, ok := st.next(t, "session.revoked"); !ok {
		t.Fatal("no session.revoked after sign-out")
	}
	if !st.ended() {
		t.Fatal("stream stayed open after sign-out")
	}
	// The other device's stream still delivers.
	e.mustJSON(e.do("PUT", "/api/v1/items/"+e.f.MatrixID+"/favourite", alice2.AccessToken, nil), 200, nil)
	if _, ok := other.next(t, "user_data.changed"); !ok {
		t.Fatal("other device's stream stopped delivering")
	}
}
