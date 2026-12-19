package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
)

// x2Norm is a problem response without its per-request id.
func x2Norm(t *testing.T, r result) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("not json: %s", r.body)
	}
	delete(m, "request_id")
	b, _ := json.Marshal(m)
	return fmt.Sprintf("%d %s %s", r.status, r.header.Get("Content-Type"), b)
}

type x2Page struct {
	Items      []playSession `json:"items"`
	NextCursor *string       `json:"next_cursor"`
}

func x2List(e *env, tok, query string) (result, x2Page) {
	e.t.Helper()
	r := e.do("GET", "/api/v1/playback/sessions"+query, tok, nil)
	var pg x2Page
	if r.status == 200 {
		if err := json.Unmarshal(r.body, &pg); err != nil {
			e.t.Fatal(err)
		}
	}
	return r, pg
}

// TestX2ListAccessMatrixAndPaging: GET /playback/sessions needs a token,
// shows a caller only their own live sessions (never another user's, not
// even an admin's view of a user), pages with a keyset cursor, and refuses
// bad limits and forged cursors.
func TestX2ListAccessMatrixAndPaging(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	bob, alice, admin := e.personas()
	if err := e.auth.SetLibraryAccess(context.Background(), admin.User.ID, true, nil); err != nil {
		t.Fatal(err)
	}
	if r := e.do("GET", "/api/v1/playback/sessions", "", nil); r.status != 401 {
		t.Fatalf("anonymous list: %d", r.status)
	}
	if r := e.do("GET", "/api/v1/playback/sessions", "garbage", nil); r.status != 401 {
		t.Fatalf("bad token list: %d", r.status)
	}
	// Alice on three devices, admin on one.
	var aliceIDs = map[string]bool{}
	a2 := e.signIn("sub-alice", "Alice", "")
	a3 := e.signIn("sub-alice", "Alice", "")
	for _, tk := range []tokens{alice, a2, a3} {
		aliceIDs[e.startPlay(tk.AccessToken, map[string]any{}).ID] = true
	}
	adminPS := e.startPlay(admin.AccessToken, map[string]any{})

	_, pg := x2List(e, bob.AccessToken, "")
	if len(pg.Items) != 0 {
		t.Fatalf("bob sees %d sessions", len(pg.Items))
	}
	_, pg = x2List(e, admin.AccessToken, "")
	if len(pg.Items) != 1 || pg.Items[0].ID != adminPS.ID {
		t.Fatalf("admin sees %+v", pg.Items)
	}
	// Paging by one: every session once, none of the others'.
	seen := map[string]bool{}
	cursor := ""
	for i := 0; i < 5; i++ {
		q := "?limit=1"
		if cursor != "" {
			q += "&cursor=" + cursor
		}
		r, pg := x2List(e, alice.AccessToken, q)
		if r.status != 200 {
			t.Fatalf("page %d: %d %s", i, r.status, r.body)
		}
		for _, it := range pg.Items {
			if !aliceIDs[it.ID] || seen[it.ID] {
				t.Fatalf("page %d: unexpected or repeated session %s", i, it.ID)
			}
			seen[it.ID] = true
			if it.URL == "" || it.ExpiresAt == 0 || it.State == "" {
				t.Fatalf("live session in list without url/expires_at/state: %+v", it)
			}
		}
		if pg.NextCursor == nil {
			break
		}
		cursor = *pg.NextCursor
	}
	if len(seen) != 3 {
		t.Fatalf("paging saw %d of 3 sessions", len(seen))
	}
	// Limit bounds.
	for q, want := range map[string]int{"?limit=0": 400, "?limit=-1": 400, "?limit=201": 400, "?limit=abc": 400,
		"?limit=99999999999": 400, "?limit=200": 200, "?limit=1": 200, "?cursor=": 400} {
		if r, _ := x2List(e, alice.AccessToken, q); r.status != want {
			t.Errorf("list%s: %d, want %d: %s", q, r.status, want, r.body)
		}
	}
	// Cursor tampering.
	enc := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	bad := []string{
		"!!!", "e30", enc(map[string]any{}), enc(map[string]any{"c": 1, "i": "not-an-id"}), enc(map[string]any{"c": "x", "i": adminPS.ID}),
		base64.RawURLEncoding.EncodeToString([]byte("[1,2]")), strings.Repeat("A", 2000),
		enc(map[string]any{"l": "libraries", "a": adminPS.ID}),
	}
	for _, c := range bad {
		r, _ := x2List(e, alice.AccessToken, "?cursor="+c)
		if r.status != 400 {
			t.Errorf("tampered cursor %.40q: %d %.200s, want 400", c, r.status, r.body)
		}
	}
	// A well-formed cursor naming another user's session (or none at all)
	// must not reveal or include that user's sessions.
	forged := []string{
		enc(map[string]any{"c": adminPS.CreatedAt + 1, "i": adminPS.ID}),
		enc(map[string]any{"c": -5, "i": adminPS.ID}),
		enc(map[string]any{"c": int64(1) << 62, "i": adminPS.ID}),
		enc(map[string]any{"c": 9223372036854775807, "i": adminPS.ID}),
		enc(map[string]any{"c": 0, "i": "00000000-0000-4000-8000-000000000000"}),
	}
	for _, c := range forged {
		r, pg := x2List(e, alice.AccessToken, "?cursor="+c)
		if r.status != 200 && r.status != 400 {
			t.Errorf("forged cursor: %d %s", r.status, r.body)
		}
		for _, it := range pg.Items {
			if !aliceIDs[it.ID] {
				t.Errorf("forged cursor leaked session %s", it.ID)
			}
		}
	}
	// A cursor issued to alice, used by admin: harmless, never alice's data.
	_, pg1 := x2List(e, alice.AccessToken, "?limit=1")
	if pg1.NextCursor == nil {
		t.Fatal("no next cursor")
	}
	_, pgA := x2List(e, admin.AccessToken, "?cursor="+*pg1.NextCursor)
	for _, it := range pgA.Items {
		if aliceIDs[it.ID] {
			t.Fatalf("admin saw alice's session %s through her cursor", it.ID)
		}
	}
	// A stopped session leaves the list; the item hidden from the caller
	// leaves it too.
	var first string
	for id := range aliceIDs {
		first = id
		break
	}
	e.mustJSON(e.do("DELETE", "/api/v1/playback/sessions/"+first, ownerToken(e, first, alice, a2, a3), nil), 204, nil)
	_, pg = x2List(e, alice.AccessToken, "")
	if len(pg.Items) != 2 {
		t.Fatalf("after one stop, alice lists %d sessions, want 2", len(pg.Items))
	}
	if err := e.auth.SetLibraryAccess(context.Background(), alice.User.ID, false, nil); err != nil {
		t.Fatal(err)
	}
	r, pg := x2List(e, alice.AccessToken, "")
	if r.status != 200 || len(pg.Items) != 0 {
		t.Fatalf("with the library hidden alice lists %d sessions (status %d)", len(pg.Items), r.status)
	}
}

// ownerToken picks, among toks, the one whose device owns the play session
// (it is found by trying GET).
func ownerToken(e *env, id string, toks ...tokens) string {
	for _, tk := range toks {
		if e.do("GET", "/api/v1/playback/sessions/"+id, tk.AccessToken, nil).status == 200 {
			return tk.AccessToken
		}
	}
	e.t.Fatalf("no token owns %s", id)
	return ""
}

// TestX2EndedBodiesIndistinguishable: play_session_ended appears only for
// the caller's own ended session. Another user's ended session, another
// user's live session, an unknown id and a malformed id are all the same
// 404 not_found, byte for byte (request id aside), on get, progress and
// stop.
func TestX2EndedBodiesIndistinguishable(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, admin := e.personas()
	if err := e.auth.SetLibraryAccess(context.Background(), admin.User.ID, true, nil); err != nil {
		t.Fatal(err)
	}
	ended := e.startPlay(alice.AccessToken, map[string]any{})
	e.mustJSON(e.do("DELETE", "/api/v1/playback/sessions/"+ended.ID, alice.AccessToken, nil), 204, nil)
	live := e.startPlay(alice.AccessToken, map[string]any{})
	adminLive := e.startPlay(admin.AccessToken, map[string]any{})
	_ = adminLive
	unknown := "11111111-1111-4111-8111-111111111111"
	ops := map[string]func(id, tok string) result{
		"get": func(id, tok string) result { return e.do("GET", "/api/v1/playback/sessions/"+id, tok, nil) },
		"progress": func(id, tok string) result {
			return e.do("POST", "/api/v1/playback/sessions/"+id+"/progress", tok, map[string]any{"position_ms": 1, "state": "playing"})
		},
		"stop": func(id, tok string) result { return e.do("DELETE", "/api/v1/playback/sessions/"+id, tok, nil) },
	}
	for name, op := range ops {
		own := op(ended.ID, alice.AccessToken)
		e.problem(own, 404, "play_session_ended")
		ref := x2Norm(t, op(unknown, admin.AccessToken))
		for what, r := range map[string]result{
			"other user's ended session": op(ended.ID, admin.AccessToken),
			"other user's live session":  op(live.ID, admin.AccessToken),
			"unknown id":                 op(unknown, admin.AccessToken),
			"unknown id (alice)":         op(unknown, alice.AccessToken),
			"malformed id":               op("not-a-uuid", admin.AccessToken),
		} {
			e.problem(r, 404, "not_found")
			if got := x2Norm(t, r); got != ref {
				t.Errorf("%s %s differs from unknown id:\n got  %s\n want %s", name, what, got, ref)
			}
		}
	}
	// The anonymous caller learns nothing either.
	for _, id := range []string{ended.ID, live.ID, unknown} {
		if r := e.do("GET", "/api/v1/playback/sessions/"+id, "", nil); r.status != 401 {
			t.Errorf("anonymous get %s: %d", id, r.status)
		}
	}
}

// TestX2RefreshRouteGone: the URL refresh operation is removed from the
// server, the spec and the generated client.
func TestX2RefreshRouteGone(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	ps := e.startPlay(alice.AccessToken, map[string]any{})
	for _, m := range []string{"POST", "GET", "PUT"} {
		for _, suf := range []string{"/refresh", "/urls", "/refresh/"} {
			r := e.do(m, "/api/v1/playback/sessions/"+ps.ID+suf, alice.AccessToken, nil)
			if r.status != 404 && r.status != 405 {
				t.Errorf("%s %s: %d", m, suf, r.status)
			}
		}
	}
	for _, f := range []string{"../../api/video.yaml", "apigen/apigen.gen.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(bytes.ToLower(b), []byte("refreshplaysession")) || bytes.Contains(b, []byte("/refresh")) && bytes.Contains(b, []byte("playback")) && bytes.Contains(b, []byte("sessions/{play_session_id}/refresh")) {
			t.Errorf("%s still mentions the refresh operation", f)
		}
	}
	// And the signed token of a created session carries expiry
	// created_at + 24 h exactly.
	if want := (ps.CreatedAt + 24*3600*1000) / 1000 * 1000; ps.ExpiresAt != want {
		t.Errorf("expires_at %d, want created_at+24h = %d", ps.ExpiresAt, want)
	}
	parts := strings.Split(strings.TrimPrefix(ps.URL, "/api/v1/play/"), "/")
	if len(parts) < 3 || !strings.HasPrefix(ps.URL, "/api/v1/play/") {
		t.Fatalf("url %q", ps.URL)
	}
	// A GET of the session returns the same URL (never refreshed).
	var again playSession
	e.mustJSON(e.do("GET", "/api/v1/playback/sessions/"+ps.ID, alice.AccessToken, nil), 200, &again)
	if again.URL != ps.URL || again.ExpiresAt != ps.ExpiresAt {
		t.Errorf("URL changed between create and get: %q vs %q", ps.URL, again.URL)
	}
}

// x2DirectFile writes size random bytes as the direct-play file and
// returns them.
func x2DirectFile(t *testing.T, e *env, size int) []byte {
	t.Helper()
	b := make([]byte, size)
	rand.New(rand.NewSource(7)).Read(b)
	p := filepath.Join(e.films, "The Matrix (1999)", "The Matrix (1999).mkv")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return b
}

// x2LogServer is a second server over e's state whose log is captured.
func x2LogServer(t *testing.T, e *env, o api.DirectPlayOptions) (*httptest.Server, *xSyncBuf) {
	buf := &xSyncBuf{}
	roots := []config.Root{{Name: "films", Path: e.films}, {Name: "more", Path: e.media}}
	srv, err := api.New(api.Deps{
		Auth: e.auth, Access: access.New(e.f.DB, testKeys{}, nil), Library: e.f.Store, Scans: e.scans, Worker: fakeWorker{}, Playback: e.pb, Events: e.hub,
		Roots: roots, DataDir: e.dataDir, Version: "test", Services: videoOnly, OIDCEnabled: true, SchemaVersion: 1, Limits: noLimits(),
		DirectPlay: o, Logger: slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, buf
}

func x2LoggedBytes(t *testing.T, buf *xSyncBuf, method string, status int) []int64 {
	var out []int64
	for _, line := range strings.Split(buf.String(), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil || m["msg"] != "http request" {
			continue
		}
		if m["method"] == method && int(m["status"].(float64)) == status && strings.Contains(fmt.Sprint(m["route"]), "/play/") {
			out = append(out, int64(m["bytes"].(float64)))
		}
	}
	return out
}

// TestX2DirectRandomRangesExact: a multi-MiB file read through many random
// ranges over a real connection (sendfile) returns exactly the bytes of
// the file, with Content-Range and Content-Length right, and the access
// log's byte count equals what the client received. HEAD and multi-range
// requests stay correct.
func TestX2DirectRandomRangesExact(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	size := 9<<20 + 12345 // spans many directChunk pieces
	content := x2DirectFile(t, e, size)
	ts, buf := x2LogServer(t, e, api.DirectPlayOptions{})
	ps := e.startPlay(alice.AccessToken, map[string]any{})
	rng := rand.New(rand.NewSource(1))
	var wantLogged, gotLogged int64
	n := 80
	if testing.Short() {
		n = 20
	}
	for i := 0; i < n; i++ {
		start := rng.Intn(size)
		var end int
		switch rng.Intn(4) {
		case 0:
			end = start
		case 1:
			end = size - 1
		case 2:
			end = min(size-1, start+rng.Intn(5<<20))
		default:
			end = min(size-1, start+rng.Intn(100))
		}
		req, _ := http.NewRequest("GET", ts.URL+ps.URL, nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("range %d-%d: %v", start, end, err)
		}
		if resp.StatusCode != 206 {
			t.Fatalf("range %d-%d: %d", start, end, resp.StatusCode)
		}
		want := content[start : end+1]
		if sha256.Sum256(got) != sha256.Sum256(want) {
			t.Fatalf("range %d-%d: body differs (%d vs %d bytes)", start, end, len(got), len(want))
		}
		if cr := resp.Header.Get("Content-Range"); cr != fmt.Sprintf("bytes %d-%d/%d", start, end, size) {
			t.Fatalf("Content-Range %q", cr)
		}
		wantLogged += int64(len(want))
	}
	// Whole file.
	resp, err := http.Get(ts.URL + ps.URL)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if sha256.Sum256(got) != sha256.Sum256(content) {
		t.Fatalf("whole file differs: %d bytes", len(got))
	}
	wantLogged += int64(size)
	// HEAD: headers only.
	hr, err := http.Head(ts.URL + ps.URL)
	if err != nil {
		t.Fatal(err)
	}
	hr.Body.Close()
	if hr.StatusCode != 200 || hr.ContentLength != int64(size) || hr.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("HEAD: %d len %d ranges %q", hr.StatusCode, hr.ContentLength, hr.Header.Get("Accept-Ranges"))
	}
	// Multi-range (multipart) is exact too.
	req, _ := http.NewRequest("GET", ts.URL+ps.URL, nil)
	req.Header.Set("Range", "bytes=0-9,5000000-5000009,"+fmt.Sprintf("%d-", size-5))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	mb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 206 || !bytes.Contains(mb, content[5000000:5000010]) || !bytes.Contains(mb, content[size-5:]) {
		t.Fatalf("multi-range: %d, %d bytes", resp.StatusCode, len(mb))
	}
	time.Sleep(200 * time.Millisecond)
	for _, b := range x2LoggedBytes(t, buf, "GET", 206) {
		gotLogged += b
	}
	for _, b := range x2LoggedBytes(t, buf, "GET", 200) {
		gotLogged += b
	}
	// The multipart response's size is not known to the test exactly; the
	// logged total for single-range and whole responses must be at least
	// what the client received and not wildly more.
	if gotLogged < wantLogged {
		t.Errorf("access log counted %d bytes, client received at least %d", gotLogged, wantLogged)
	}
	if over := gotLogged - wantLogged - int64(len(mb)); over != 0 {
		t.Errorf("access log counted %d bytes more than the client received", over)
	}
	if h := x2LoggedBytes(t, buf, "HEAD", 200); len(h) != 1 || h[0] != 0 {
		t.Errorf("HEAD logged bytes %v, want [0]", h)
	}
}

// x2Goroutines waits for the goroutine count to fall back near base.
func x2Goroutines(t *testing.T, base int, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		n := runtime.NumGoroutine()
		if n <= base+2 {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			buf = buf[:runtime.Stack(buf, true)]
			t.Fatalf("%s: %d goroutines, was %d:\n%s", what, n, base, buf)
		}
		http.DefaultClient.CloseIdleConnections()
		time.Sleep(50 * time.Millisecond)
	}
}

// TestX2DirectSlowSteadyClientNotCutOff: a client that reads slowly but
// steadily (every few milliseconds, never idle for Idle) must not be
// dropped. The watcher re-arms the write deadline only when a whole
// directChunk has gone out, so the client must take one chunk per Idle.
// Here Idle is 400 ms and the client reads 2.5 MB/s, below 4 MiB / 400 ms
// (the old chunk size) but well above 256 KiB / 400 ms.
func TestX2DirectSlowSteadyClientNotCutOff(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits(), directPlay: api.DirectPlayOptions{Idle: 400 * time.Millisecond, LiveCheck: 50 * time.Millisecond}})
	e.makePlayable()
	_, alice, _ := e.personas()
	const size = 12 << 20
	content := x2DirectFile(t, e, size)
	ps := e.startPlay(alice.AccessToken, map[string]any{})
	resp, err := http.Get(e.ts.URL + ps.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got []byte
	buf := make([]byte, 64<<10)
	start := time.Now()
	for len(got) < 9<<20 {
		n, err := resp.Body.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			t.Fatalf("a steady slow client was cut off after %d bytes in %v: %v", len(got), time.Since(start), err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	rest, err := io.ReadAll(resp.Body)
	got = append(got, rest...)
	if err != nil || len(got) != size || sha256.Sum256(got) != sha256.Sum256(content) {
		t.Fatalf("slow client: %d of %d bytes, err %v", len(got), size, err)
	}
}

// TestX2DirectNoGoroutineLeak: clients that abandon a response mid-way or
// stall past Idle leave no goroutine behind.
func TestX2DirectNoGoroutineLeak(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits(), directPlay: api.DirectPlayOptions{Idle: 400 * time.Millisecond, LiveCheck: 50 * time.Millisecond}})
	e.makePlayable()
	_, alice, _ := e.personas()
	x2DirectFile(t, e, 24<<20)
	ps := e.startPlay(alice.AccessToken, map[string]any{})
	http.DefaultClient.CloseIdleConnections()
	time.Sleep(100 * time.Millisecond)
	base := runtime.NumGoroutine()
	for i := 0; i < 5; i++ {
		resp, err := http.Get(e.ts.URL + ps.URL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadFull(resp.Body, make([]byte, 1000))
		resp.Body.Close()
	}
	resp, err := http.Get(e.ts.URL + ps.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadFull(resp.Body, make([]byte, 1))
	time.Sleep(1500 * time.Millisecond)
	resp.Body.Close()
	x2Goroutines(t, base, "after abandoned and stalled direct-play clients")
}

// TestX2DirectSessionEndsMidResponseDefaultInterval: with the default 60 s
// live check, a response whose session was stopped ends within about 60 s
// (plus slack) and does not deliver the rest of a huge file. Real time.
func TestX2DirectSessionEndsMidResponseDefaultInterval(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about a minute")
	}
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	e.bigDirectFile(512 << 20)
	ps := e.startPlay(alice.AccessToken, map[string]any{})
	resp := e.openDirect(ps.URL)
	e.mustJSON(e.do("DELETE", "/api/v1/playback/sessions/"+ps.ID, alice.AccessToken, nil), 204, nil)
	start := time.Now()
	// Read slowly so the 512 MiB cannot finish first.
	buf := make([]byte, 32<<10)
	var total int64
	for time.Since(start) < 75*time.Second {
		n, err := resp.Body.Read(buf)
		total += int64(n)
		if err != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if d := time.Since(start); d > 70*time.Second {
		t.Fatalf("response still running %v after the session was stopped (read %d bytes)", d, total)
	}
}
