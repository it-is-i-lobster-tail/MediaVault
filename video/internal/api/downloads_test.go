package api_test

import (
	"bufio"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// createDownload creates a grant on The Matrix's "4K" file at level
// highest and wants status want.
func (e *env) createDownload(tok string, want int, extra map[string]any) apigen.Download {
	e.t.Helper()
	body := map[string]any{"item_id": e.f.MatrixID, "media_file_id": e.f.MatrixFileIDs[1], "level": "highest", "capabilities": capsJSON()}
	for k, v := range extra {
		body[k] = v
	}
	var d apigen.Download
	e.mustJSON(e.do("POST", "/api/v1/downloads", tok, body), want, &d)
	return d
}

// hlsURIs returns the URIs a playlist names, resolved against its URL:
// variant and rendition playlists, the init section and every segment.
func hlsURIs(t *testing.T, playlistURL string, body []byte) []string {
	t.Helper()
	base, err := url.Parse(playlistURL)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	add := func(ref string) {
		u, err := url.Parse(ref)
		if err != nil {
			t.Fatalf("uri %q: %v", ref, err)
		}
		out = append(out, base.ResolveReference(u).Path)
	}
	sc := bufio.NewScanner(strings.NewReader(string(body)))
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "#") {
			add(line)
			continue
		}
		if i := strings.Index(line, `URI="`); i >= 0 {
			rest := line[i+5:]
			add(rest[:strings.IndexByte(rest, '"')])
		}
	}
	return out
}

// fetchAll walks a download's HLS tree from its multivariant playlist and
// fetches every resource once, as a downloader does; it returns how many
// it fetched.
func (e *env) fetchAll(master string) int {
	e.t.Helper()
	seen := map[string]bool{}
	queue := []string{master}
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		if seen[u] {
			continue
		}
		seen[u] = true
		r := e.do("GET", u, "", nil)
		if r.status != http.StatusOK {
			e.t.Fatalf("GET %s: %d %.200s", u, r.status, r.body)
		}
		if strings.HasSuffix(u, ".m3u8") {
			queue = append(queue, hlsURIs(e.t, u, r.body)...)
		}
	}
	return len(seen)
}

func TestDownloadRouteServesWholeGrant(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	d := e.createDownload(alice.AccessToken, http.StatusCreated, nil)
	if d.State != apigen.DownloadStateReady || d.URL == nil || d.Level != apigen.DownloadLevelHighest {
		t.Fatalf("grant %+v", d)
	}
	if !strings.HasPrefix(*d.URL, "/api/v1/dl/"+d.ID+"/") || !strings.HasSuffix(*d.URL, "/hls/master.m3u8") {
		t.Fatalf("url %s", *d.URL)
	}
	if d.TotalSegments == nil || d.EncodedSegments == nil || *d.EncodedSegments != *d.TotalSegments || *d.TotalSegments == 0 {
		t.Fatalf("segments %v of %v", d.EncodedSegments, d.TotalSegments)
	}
	n := e.fetchAll(*d.URL)
	// The master, the video, audio and subtitle playlists, two init
	// sections, every segment of video and audio, one WebVTT file.
	if want := 4 + 2 + 2*int(*d.TotalSegments) + 1; n != want {
		t.Errorf("fetched %d resources, want %d", n, want)
	}
	// The image subtitle track is offered under the grant's path too.
	base := strings.TrimSuffix(*d.URL, "hls/master.m3u8")
	var image bool
	for _, st := range d.SubtitleTracks {
		if st.ImageURL != nil {
			image = true
			if *st.ImageURL != base+"subs/"+st.Key+".sup" {
				t.Errorf("image url %s", *st.ImageURL)
			}
			if r := e.do("GET", *st.ImageURL, "", nil); r.status != 200 {
				t.Errorf("image subtitles: %d", r.status)
			}
		}
	}
	if !image {
		t.Error("no image subtitle track")
	}
	// A grant has no file resource, and the play route's names it does
	// not serve are the uniform 404.
	for _, bad := range []string{"file", "hls/v/100000.m4s", "subs/e9.vtt", "hls", ""} {
		signedNotFoundBody(t, e.do("GET", base+bad, "", nil))
	}
	// The URL is the same on every read: a client can store it.
	var got apigen.Download
	e.mustJSON(e.do("GET", "/api/v1/downloads/"+d.ID, alice.AccessToken, nil), 200, &got)
	if got.URL == nil || *got.URL != *d.URL {
		t.Errorf("url changed: %v vs %s", got.URL, *d.URL)
	}
}

// TestDownloadRouteUniform404 wants every bad download URL answered with
// the play route's 404, byte for byte.
func TestDownloadRouteUniform404(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	d := e.createDownload(alice.AccessToken, http.StatusCreated, nil)
	ps := e.startPlay(alice.AccessToken, map[string]any{"media_file_id": e.f.MatrixFileIDs[1]})
	dlParts := strings.Split(strings.TrimPrefix(*d.URL, "/api/v1/dl/"), "/")
	playParts := strings.Split(strings.TrimPrefix(ps.URL, "/api/v1/play/"), "/")
	dlTok, playTok := dlParts[1], playParts[1]
	tampered := []byte(dlTok)
	if tampered[20] == 'A' {
		tampered[20] = 'B'
	} else {
		tampered[20] = 'A'
	}
	dl := func(id, tok string) string { return "/api/v1/dl/" + id + "/" + tok + "/hls/master.m3u8" }
	play := func(id, tok string) string { return "/api/v1/play/" + id + "/" + tok + "/hls/master.m3u8" }

	ref := signedNotFoundBody(t, e.do("GET", play(missingID, playTok), "", nil))
	check := func(label, u string) {
		t.Helper()
		r := e.do("GET", u, "", nil)
		if r.status != http.StatusNotFound || string(r.body) != string(ref) {
			t.Errorf("%s: %d %s", label, r.status, r.body)
		}
	}
	check("tampered", dl(d.ID, string(tampered)))
	check("short token", dl(d.ID, dlTok[:20]))
	check("play token on the download route", dl(ps.ID, playTok))
	check("play session id with the grant's token", dl(ps.ID, dlTok))
	check("download token on the play route", play(d.ID, dlTok))
	check("grant id on the play route", play(d.ID, playTok))
	check("unknown grant", dl(missingID, dlTok))
	check("malformed id", dl("nope", dlTok))
	for _, esc := range []string{"..%2f..%2fx", "hls/..%2fmaster.m3u8", "subs/%2e%2e.vtt"} {
		check("escape "+esc, "/api/v1/dl/"+d.ID+"/"+dlTok+"/"+esc)
	}

	// Deleted: the same 404.
	if r := e.do("GET", *d.URL, "", nil); r.status != 200 {
		t.Fatalf("live grant: %d", r.status)
	}
	e.mustJSON(e.do("DELETE", "/api/v1/downloads/"+d.ID, alice.AccessToken, nil), 204, nil)
	check("deleted", *d.URL)

	// Revoked by signing out: the same 404, and the grant reads revoked.
	d2 := e.createDownload(alice.AccessToken, http.StatusCreated, nil)
	if r := e.do("GET", *d2.URL, "", nil); r.status != 200 {
		t.Fatalf("second grant: %d", r.status)
	}
	e.mustJSON(e.do("POST", "/core/v1/auth/sign-out", alice.AccessToken, nil), 204, nil)
	check("signed out", *d2.URL)
}

// TestDownloadIndependentOfPlaySessions creates and stops play sessions on
// the grant's device and wants the grant untouched, and the grant kept out
// of everything that describes playback.
func TestDownloadIndependentOfPlaySessions(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	ev := e.openEvents(alice.AccessToken)
	if _, ok := ev.next(t, "hello"); !ok {
		t.Fatal("no hello")
	}
	d := e.createDownload(alice.AccessToken, http.StatusCreated, nil)
	got, ok := ev.next(t, "download.changed")
	if !ok || !strings.Contains(got.data, d.ID) || !strings.Contains(got.data, `"ready"`) {
		t.Fatalf("download event %+v %v", got, ok)
	}
	master := e.do("GET", *d.URL, "", nil)
	if master.status != 200 {
		t.Fatalf("master %d", master.status)
	}

	// Play the same file on the same device, report progress, stop.
	ps := e.startPlay(alice.AccessToken, map[string]any{"media_file_id": e.f.MatrixFileIDs[1]})
	e.mustJSON(e.do("POST", "/api/v1/playback/sessions/"+ps.ID+"/progress", alice.AccessToken,
		map[string]any{"position_ms": 120_000, "state": "playing"}), 204, nil)
	if r := e.do("GET", *d.URL, "", nil); r.status != 200 || string(r.body) != string(master.body) {
		t.Fatalf("grant during play: %d", r.status)
	}
	e.mustJSON(e.do("DELETE", "/api/v1/playback/sessions/"+ps.ID, alice.AccessToken, nil), 204, nil)
	// A second session started and stopped at once, as a client that
	// probes playback might.
	ps2 := e.startPlay(alice.AccessToken, map[string]any{})
	e.mustJSON(e.do("DELETE", "/api/v1/playback/sessions/"+ps2.ID, alice.AccessToken, nil), 204, nil)

	if n := e.fetchAll(*d.URL); n < 10 {
		t.Fatalf("fetched %d", n)
	}
	var cur apigen.Download
	e.mustJSON(e.do("GET", "/api/v1/downloads/"+d.ID, alice.AccessToken, nil), 200, &cur)
	if cur.State != apigen.DownloadStateReady || cur.URL == nil || *cur.URL != *d.URL {
		t.Fatalf("grant after play %+v", cur)
	}
	// The grant is not a play session.
	list := e.do("GET", "/api/v1/playback/sessions", alice.AccessToken, nil)
	if list.status != 200 || strings.Contains(string(list.body), d.ID) {
		t.Fatalf("play sessions list: %d %s", list.status, list.body)
	}
	e.problem(e.do("GET", "/api/v1/playback/sessions/"+d.ID, alice.AccessToken, nil), http.StatusNotFound, "not_found")
	// Continue watching still reflects the play session, not the grant.
	item := e.do("GET", "/api/v1/items/"+e.f.MatrixID, alice.AccessToken, nil)
	if !strings.Contains(string(item.body), `"position_ms":120000`) {
		t.Errorf("item user data: %s", item.body)
	}
	// The stream carried the play sessions' events and none for the grant.
	e.mustJSON(e.do("DELETE", "/api/v1/downloads/"+d.ID, alice.AccessToken, nil), 204, nil)
	e.mustJSON(e.do("PUT", "/api/v1/items/"+e.f.MatrixID+"/favourite", alice.AccessToken, nil), 200, nil) // a marker
	for {
		x, ok := <-ev.events
		if !ok {
			t.Fatal("stream ended")
		}
		if strings.HasPrefix(x.typ, "playback.") && strings.Contains(x.data, d.ID) {
			t.Errorf("playback event for the grant: %+v", x)
		}
		if x.typ == "user_data.changed" && strings.Contains(x.data, `"favourite":true`) {
			break
		}
	}
}

// TestDownloadRouteHolds wants a request for a preparing grant held until
// the grant is ready, never answered 503 preparing, and a worker that
// stays down answered 503 worker_unavailable within the hold.
func TestDownloadRouteHolds(t *testing.T) {
	gate := make(chan struct{})
	e := newEnv(t, envOpts{
		limits: noLimits(), keyframesGate: gate, prepareWait: 20 * time.Millisecond,
		downloadHold: api.DownloadHoldOptions{Poll: 10 * time.Millisecond, WorkerHold: 200 * time.Millisecond, WorkerDown: time.Hour},
	})
	e.makePlayable()
	_, alice, _ := e.personas()
	d := e.createDownload(alice.AccessToken, http.StatusCreated, nil)
	if d.State != apigen.DownloadStatePreparing || d.URL == nil {
		t.Fatalf("grant %+v", d)
	}
	done := make(chan result, 1)
	go func() { done <- e.do("GET", *d.URL, "", nil) }()
	select {
	case r := <-done:
		t.Fatalf("answered while preparing: %d %s", r.status, r.body)
	case <-time.After(300 * time.Millisecond):
	}
	close(gate)
	select {
	case r := <-done:
		if r.status != 200 || !strings.HasPrefix(string(r.body), "#EXTM3U") {
			t.Fatalf("after preparing: %d %s", r.status, r.body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("held request never answered")
	}
	var cur apigen.Download
	e.mustJSON(e.do("GET", "/api/v1/downloads/"+d.ID, alice.AccessToken, nil), 200, &cur)
	if cur.State != apigen.DownloadStateReady {
		t.Fatalf("state %s", cur.State)
	}

	// The worker stops answering: a request holds for WorkerHold, then is
	// a retryable 503.
	base := strings.TrimSuffix(*d.URL, "hls/master.m3u8")
	e.pw.SetErr(errWorkerDown)
	start := time.Now()
	r := e.do("GET", base+"hls/v/3.m4s", "", nil)
	e.problem(r, http.StatusServiceUnavailable, "worker_unavailable")
	if el := time.Since(start); el < 200*time.Millisecond {
		t.Errorf("answered after %v, before the hold", el)
	}
	// It comes back while a request is held: the request succeeds.
	go func() { done <- e.do("GET", base+"hls/v/4.m4s", "", nil) }()
	time.Sleep(50 * time.Millisecond)
	e.pw.SetErr(nil)
	if r := <-done; r.status != 200 {
		t.Fatalf("after the worker returned: %d %s", r.status, r.body)
	}
	// A grant deleted while its request is held answers the uniform 404.
	e.pw.SetErr(errWorkerDown)
	go func() { done <- e.do("GET", base+"hls/v/5.m4s", "", nil) }()
	time.Sleep(50 * time.Millisecond)
	e.mustJSON(e.do("DELETE", "/api/v1/downloads/"+d.ID, alice.AccessToken, nil), 204, nil)
	signedNotFoundBody(t, <-done)
	e.pw.SetErr(nil)
}

// TestDownloadRouteWorkerDown wants requests answered 503 at once once
// the worker has been unreachable for WorkerDown.
func TestDownloadRouteWorkerDown(t *testing.T) {
	e := newEnv(t, envOpts{
		limits:       noLimits(),
		downloadHold: api.DownloadHoldOptions{Poll: 10 * time.Millisecond, WorkerHold: 2 * time.Second, WorkerDown: 100 * time.Millisecond},
	})
	e.makePlayable()
	_, alice, _ := e.personas()
	d := e.createDownload(alice.AccessToken, http.StatusCreated, nil)
	base := strings.TrimSuffix(*d.URL, "hls/master.m3u8")
	e.pw.SetErr(errWorkerDown)
	defer e.pw.SetErr(nil)
	// The first request finds the worker down and holds until it has been
	// down for WorkerDown, well short of WorkerHold.
	start := time.Now()
	e.problem(e.do("GET", base+"hls/v/1.m4s", "", nil), http.StatusServiceUnavailable, "worker_unavailable")
	if el := time.Since(start); el >= 2*time.Second {
		t.Errorf("first request held %v", el)
	}
	start = time.Now()
	e.problem(e.do("GET", base+"hls/v/2.m4s", "", nil), http.StatusServiceUnavailable, "worker_unavailable")
	if el := time.Since(start); el >= time.Second {
		t.Errorf("request after the outage held %v", el)
	}
}

func TestDownloadProblems(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits(), maxDownloads: 1})
	e.makePlayable()
	bob, alice, admin := e.personas()

	// Settings and status describe downloads.
	var info apigen.ServerInfo
	e.mustJSON(e.do("GET", "/api/v1/server", "", nil), 200, &info)
	if !info.Downloads.Enabled || !info.Downloads.Hdr || info.Downloads.MaxPerDevice != 1 || len(info.Downloads.Levels) != 4 {
		t.Errorf("server info downloads %+v", info.Downloads)
	}

	// Users provisioned at sign-in may download; an admin can create one
	// who may not.
	var me coregen.User
	e.mustJSON(e.do("GET", "/core/v1/me", alice.AccessToken, nil), 200, &me)
	if !me.MayDownload {
		t.Error("a user provisioned at sign-in may not download")
	}
	var zed apigen.AdminUser
	e.mustJSON(e.do("POST", "/api/v1/admin/users", admin.AccessToken, map[string]any{"display_name": "Zed", "oidc_subject": "sub-zed", "may_download": false}), 201, &zed)
	if zed.MayDownload {
		t.Error("created with may_download false, reads true")
	}
	e.mustJSON(e.do("POST", "/api/v1/admin/users", admin.AccessToken, map[string]any{"display_name": "Yan", "oidc_subject": "sub-yan"}), 201, &zed)
	if !zed.MayDownload {
		t.Error("created without may_download, reads false")
	}

	// Arrays follow the spec: audio.streams has minItems 1 (absent means
	// every stream), subtitles may be empty (none).
	e.problem(e.do("POST", "/api/v1/downloads", alice.AccessToken, map[string]any{
		"item_id": e.f.MatrixID, "level": "highest", "capabilities": capsJSON(), "audio": map[string]any{"streams": []int{}},
	}), http.StatusBadRequest, "invalid_request")
	e.problem(e.do("POST", "/api/v1/downloads", alice.AccessToken, map[string]any{
		"item_id": e.f.MatrixID, "level": "highest", "capabilities": capsJSON(), "subtitles": []string{}, "audio": map[string]any{"streams": make([]int, 65)},
	}), http.StatusBadRequest, "invalid_request")
	d := e.createDownload(alice.AccessToken, http.StatusCreated, map[string]any{"subtitles": []string{}})
	if len(d.SubtitleTracks) != 0 || len(d.AudioTracks) == 0 {
		t.Errorf("subtitles [] grant: %d subtitle tracks, %d audio tracks", len(d.SubtitleTracks), len(d.AudioTracks))
	}
	e.problem(e.do("POST", "/api/v1/downloads", alice.AccessToken, map[string]any{
		"item_id": e.f.MatrixID, "level": "highest", "capabilities": capsJSON(),
	}), http.StatusConflict, "download_limit")
	// Another device of the same user has its own allowance.
	other := e.signIn("sub-alice", "Alice", "alice-second-device")
	d2 := e.createDownload(other.AccessToken, http.StatusCreated, nil)
	// A device sees only its own grants.
	e.problem(e.do("GET", "/api/v1/downloads/"+d.ID, other.AccessToken, nil), http.StatusNotFound, "not_found")
	e.problem(e.do("GET", "/api/v1/downloads/"+d2.ID, bob.AccessToken, nil), http.StatusNotFound, "not_found")

	var st apigen.ServerStatus
	e.mustJSON(e.do("GET", "/api/v1/admin/status", admin.AccessToken, nil), 200, &st)
	if !st.Downloads.Enabled || st.Downloads.LiveGrants != 2 || st.Downloads.PreparingGrants != 0 {
		t.Errorf("status downloads %+v", st.Downloads)
	}

	// The admin takes downloads away from alice: her grants end, her
	// requests are 403, her URLs the uniform 404.
	var u apigen.AdminUser
	e.mustJSON(e.do("PATCH", "/api/v1/admin/users/"+alice.User.ID, admin.AccessToken, map[string]any{"may_download": false}), 200, &u)
	if u.MayDownload {
		t.Fatal("may_download still true")
	}
	signedNotFoundBody(t, e.do("GET", *d.URL, "", nil))
	var cur apigen.Download
	e.mustJSON(e.do("GET", "/api/v1/downloads/"+d.ID, alice.AccessToken, nil), 200, &cur)
	if cur.State != apigen.DownloadStateRevoked || cur.RevokedReason == nil || *cur.RevokedReason != apigen.DownloadsDisabled || cur.URL != nil {
		t.Errorf("after may_download false: %+v", cur)
	}
	e.problem(e.do("POST", "/api/v1/downloads", alice.AccessToken, map[string]any{
		"item_id": e.f.MatrixID, "level": "highest", "capabilities": capsJSON(),
	}), http.StatusForbidden, "downloads_not_permitted")
	e.problem(e.do("POST", "/api/v1/downloads/options", alice.AccessToken, map[string]any{
		"item_id": e.f.MatrixID, "capabilities": capsJSON(),
	}), http.StatusForbidden, "downloads_not_permitted")
	e.problem(e.do("POST", "/api/v1/downloads/"+d.ID+"/renew", alice.AccessToken, nil), http.StatusForbidden, "downloads_not_permitted")
	e.mustJSON(e.do("GET", "/core/v1/me", alice.AccessToken, nil), 200, &me)
	if me.MayDownload {
		t.Error("me: may_download true")
	}
	// Given back, an ended grant cannot be renewed; a new one can be made.
	e.mustJSON(e.do("PATCH", "/api/v1/admin/users/"+alice.User.ID, admin.AccessToken, map[string]any{"may_download": true}), 200, &u)
	e.problem(e.do("POST", "/api/v1/downloads/"+d.ID+"/renew", alice.AccessToken, nil), http.StatusConflict, "download_ended")
	e.createDownload(alice.AccessToken, http.StatusCreated, nil)
}

func TestDownloadsDisabled(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits(), noDownloads: true})
	e.makePlayable()
	_, alice, _ := e.personas()
	var info apigen.ServerInfo
	e.mustJSON(e.do("GET", "/api/v1/server", "", nil), 200, &info)
	if info.Downloads.Enabled || len(info.Downloads.Levels) != 0 {
		t.Errorf("server info downloads %+v", info.Downloads)
	}
	e.problem(e.do("POST", "/api/v1/downloads", alice.AccessToken, map[string]any{
		"item_id": e.f.MatrixID, "level": "highest", "capabilities": capsJSON(),
	}), http.StatusNotFound, "downloads_disabled")
	e.problem(e.do("POST", "/api/v1/downloads/options", alice.AccessToken, map[string]any{
		"item_id": e.f.MatrixID, "capabilities": capsJSON(),
	}), http.StatusNotFound, "downloads_disabled")
	// Listing still works, so a client can see its old grants ended.
	e.mustJSON(e.do("GET", "/api/v1/downloads", alice.AccessToken, nil), 200, nil)
}

// TestProgressAtAPI wants an offline progress report older than the
// stored one ignored, without an event.
func TestProgressAtAPI(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	ev := e.openEvents(alice.AccessToken)
	if _, ok := ev.next(t, "hello"); !ok {
		t.Fatal("no hello")
	}
	// The fixture's clock, which the store dates changes by.
	now := e.f.Clock.Now().UnixMilli()
	put := func(pos, at int64) apigen.UserData {
		var ud apigen.UserData
		e.mustJSON(e.do("PUT", "/api/v1/items/"+e.f.MatrixID+"/progress", alice.AccessToken, map[string]any{"position_ms": pos, "at": at}), 200, &ud)
		return ud
	}
	if ud := put(2_000_000, now-10_000); ud.PositionMs != 2_000_000 {
		t.Fatalf("first report %+v", ud)
	}
	if _, ok := ev.next(t, "user_data.changed"); !ok {
		t.Fatal("no event for the first report")
	}
	if ud := put(1_000_000, now-20_000); ud.PositionMs != 2_000_000 {
		t.Fatalf("older report applied: %+v", ud)
	}
	// A later report from another source applies.
	if ud := put(3_000_000, now-5_000); ud.PositionMs != 3_000_000 {
		t.Fatalf("newer report %+v", ud)
	}
	x, ok := ev.next(t, "user_data.changed")
	if !ok || !strings.Contains(x.data, "3000000") {
		t.Fatalf("event after the skipped report: %+v (the skipped one was announced?)", x)
	}
	e.problem(e.do("PUT", "/api/v1/items/"+e.f.MatrixID+"/progress", alice.AccessToken, map[string]any{"position_ms": 1, "at": -1}), 400, "invalid_request")
	// played with at: an older unplayed is ignored.
	var ud apigen.UserData
	e.mustJSON(e.do("PUT", "/api/v1/items/"+e.f.MatrixID+"/played", alice.AccessToken, map[string]any{"at": now}), 200, &ud)
	e.mustJSON(e.do("DELETE", "/api/v1/items/"+e.f.MatrixID+"/played", alice.AccessToken, map[string]any{"at": now - 60_000}), 200, &ud)
	if !ud.Played {
		t.Errorf("older unplayed applied: %+v", ud)
	}
}

// TestDownloadRouteHoldsOnBusyWorker: a worker answering busy (its
// download job cap full of grants being fetched) is up: a request is held
// past WorkerHold, as for a preparing grant, and answered once a job is
// free, and the busy answers never make later requests fail at once.
func TestDownloadRouteHoldsOnBusyWorker(t *testing.T) {
	e := newEnv(t, envOpts{
		limits: noLimits(),
		downloadHold: api.DownloadHoldOptions{
			Poll: 10 * time.Millisecond, WorkerHold: 50 * time.Millisecond,
			WorkerDown: 50 * time.Millisecond, PrepareHold: time.Minute,
		},
	})
	e.makePlayable()
	_, alice, _ := e.personas()
	d := e.createDownload(alice.AccessToken, http.StatusCreated, nil)
	base := strings.TrimSuffix(*d.URL, "hls/master.m3u8")
	e.pw.SetErr(&worker.Error{Status: 503, Code: worker.CodeBusy, Message: "worker at its HLS job limit"})
	done := make(chan result, 1)
	start := time.Now()
	go func() { done <- e.do("GET", base+"hls/v/1.m4s", "", nil) }()
	select {
	case r := <-done:
		t.Fatalf("answered while the worker was busy: %d %s", r.status, r.body)
	case <-time.After(400 * time.Millisecond):
	}
	e.pw.SetErr(nil)
	r := <-done
	if r.status != 200 {
		t.Fatalf("after a job came free: %d %s", r.status, r.body)
	}
	if el := time.Since(start); el < 400*time.Millisecond {
		t.Errorf("answered after %v", el)
	}
}

// TestDownloadRouteMissingFile: a grant whose file a scan marked missing
// is not ended: its URLs are held for WorkerHold, then answered 503
// media_unavailable (not the 404 of an ended grant), and the grant reads
// source_missing until the file is back.
func TestDownloadRouteMissingFile(t *testing.T) {
	e := newEnv(t, envOpts{
		limits:       noLimits(),
		downloadHold: api.DownloadHoldOptions{Poll: 10 * time.Millisecond, WorkerHold: time.Second},
	})
	e.makePlayable()
	_, alice, _ := e.personas()
	d := e.createDownload(alice.AccessToken, http.StatusCreated, nil)
	if d.SourceMissing {
		t.Fatal("a new grant reads source_missing")
	}
	setMissing := func(v any) {
		t.Helper()
		if _, err := e.f.DB.Exec(`UPDATE media_files SET missing_since = ? WHERE id = ?`, v, e.f.MatrixFileIDs[1]); err != nil {
			t.Fatal(err)
		}
	}
	setMissing(1)
	start := time.Now()
	r := e.do("GET", *d.URL, "", nil)
	e.problem(r, http.StatusServiceUnavailable, "media_unavailable")
	if el := time.Since(start); el < time.Second {
		t.Errorf("answered after %v, before the hold", el)
	}
	var cur apigen.Download
	e.mustJSON(e.do("GET", "/api/v1/downloads/"+d.ID, alice.AccessToken, nil), 200, &cur)
	if cur.State != apigen.DownloadStateReady || !cur.SourceMissing || cur.URL == nil {
		t.Errorf("grant of a missing file: %+v", cur)
	}
	// The file comes back while a request is held: it is answered.
	done := make(chan result, 1)
	go func() { done <- e.do("GET", *d.URL, "", nil) }()
	time.Sleep(30 * time.Millisecond)
	setMissing(nil)
	if r := <-done; r.status != 200 {
		t.Fatalf("after the file came back: %d %s", r.status, r.body)
	}
	e.mustJSON(e.do("GET", "/api/v1/downloads/"+d.ID, alice.AccessToken, nil), 200, &cur)
	if cur.SourceMissing {
		t.Error("source_missing after the file came back")
	}
}

// TestDownloadRouteSegmentRanges: a download segment carries the worker's
// strong ETag, a hash of its bytes; a Range is honoured only with an
// If-Range naming that tag, so a downloader resuming a segment of an
// earlier encode (x265 does not repeat itself byte for byte after an
// eviction or a worker restart) gets the whole new segment with a 200,
// never bytes of two encodes stitched together.
func TestDownloadRouteSegmentRanges(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	d := e.createDownload(alice.AccessToken, http.StatusCreated, nil)
	seg := strings.TrimSuffix(*d.URL, "master.m3u8") + "v/0.m4s"
	full := e.do("GET", seg, "", nil)
	etag := full.header.Get("ETag")
	if full.status != 200 || !worker.ValidSegmentETag(etag) || full.header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("segment: %d etag %q accept-ranges %q", full.status, etag, full.header.Get("Accept-Ranges"))
	}
	size := len(full.body)
	part := e.doHeaders("GET", seg, "", nil, map[string]string{"Range": "bytes=3-", "If-Range": etag})
	if part.status != http.StatusPartialContent || string(part.body) != string(full.body[3:]) ||
		part.header.Get("Content-Range") != "bytes 3-"+itoa(size-1)+"/"+itoa(size) {
		t.Errorf("range of the same encode: %d %q %q", part.status, part.header.Get("Content-Range"), part.body)
	}
	tail := e.doHeaders("GET", seg, "", nil, map[string]string{"Range": "bytes=-4", "If-Range": etag})
	if tail.status != http.StatusPartialContent || string(tail.body) != string(full.body[size-4:]) {
		t.Errorf("suffix range: %d %q", tail.status, tail.body)
	}
	for name, hdr := range map[string]map[string]string{
		"range without If-Range": {"Range": "bytes=3-"},
		"weak If-Range":          {"Range": "bytes=3-", "If-Range": "W/" + etag},
		"several ranges":         {"Range": "bytes=0-1,3-4", "If-Range": etag},
		"a date as If-Range":     {"Range": "bytes=3-", "If-Range": "Mon, 14 Dec 2026 10:00:00 GMT"},
	} {
		r := e.doHeaders("GET", seg, "", nil, hdr)
		if r.status != 200 || string(r.body) != string(full.body) || r.header.Get("Content-Range") != "" {
			t.Errorf("%s: %d %q", name, r.status, r.body)
		}
	}
	if r := e.doHeaders("GET", seg, "", nil, map[string]string{"Range": "bytes=" + itoa(size) + "-", "If-Range": etag}); r.status != http.StatusRequestedRangeNotSatisfiable ||
		r.header.Get("Content-Range") != "bytes */"+itoa(size) {
		t.Errorf("range past the end: %d %q", r.status, r.header.Get("Content-Range"))
	}
	// The segment is encoded again: another tag, and a resume with the old
	// one gets the whole new segment.
	e.pw.SetSegmentEncode(1)
	again := e.doHeaders("GET", seg, "", nil, map[string]string{"Range": "bytes=3-", "If-Range": etag})
	if again.status != 200 || again.header.Get("ETag") == etag || string(again.body) == string(full.body) || again.header.Get("Content-Range") != "" {
		t.Errorf("resume across encodes: %d etag %q %q", again.status, again.header.Get("ETag"), again.body)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
