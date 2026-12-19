package audiocore_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
)

// fake is a minimal module: a listener route, an admin route, a
// ranged audio route over a file in the demo library, and a bookmark provider.
type fake struct {
	app      *audiocore.App
	name     string
	selector []string
	mu       sync.Mutex
	got      []string
}

func (f *fake) Name() string                { return f.name }
func (f *fake) Open(a *audiocore.App) error { f.app = a; return nil }
func (f *fake) Register(r *audiocore.Router) {
	if f.name != "fake" {
		return
	}
	r.Handle("GET", "/fake", audiocore.Listener, func(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
		audiocore.JSON(w, 200, map[string]any{"account": p.AccountID, "admin": p.Admin})
		return nil
	})
	r.Handle("GET", "/fake/panic", audiocore.Listener, func(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
		panic("boom")
	})
	r.Handle("GET", "/admin/fake", audiocore.AdminOnly, func(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
		w.WriteHeader(204)
		return nil
	})
	r.Handle("GET", "/fake/audio", audiocore.Listener, func(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
		return f.app.ServeAudio(w, r, p, func(ctx context.Context, p audiocore.Principal) (audiocore.Stream, error) {
			root := f.app.C.MediaRoots["demo"]
			st, e := os.Stat(filepath.Join(root, "a.mp3"))
			if e != nil {
				return audiocore.Stream{}, e
			}
			sum := sha256.Sum256([]byte("0123456789"))
			return audiocore.Stream{Root: root, Path: "a.mp3", Digest: hex.EncodeToString(sum[:]), Codec: "mp3", Size: st.Size(), MTimeNS: st.ModTime().UnixNano(),
				Header: map[string]string{"X-Extra": "1"}, RootFailed: audiocore.Problem{Status: 409, Code: "root"}, OpenFailed: audiocore.Problem{Status: 409, Code: "changed"}}, nil
		})
	})
}
func (f *fake) BookmarkSelectors() []string { return f.selector }
func (f *fake) ListBookmarks(ctx context.Context, p audiocore.Principal) (string, any, error) {
	return f.name + "_marks", []string{}, nil
}
func (f *fake) AddBookmark(w http.ResponseWriter, r *http.Request, p audiocore.Principal, body []byte) error {
	f.mu.Lock()
	f.got = append(f.got, string(body))
	f.mu.Unlock()
	w.WriteHeader(201)
	return nil
}
func (f *fake) DeleteBookmark(ctx context.Context, tx *sql.Tx, p audiocore.Principal, id string) (bool, error) {
	return id == f.name, nil
}
func (f *fake) CountBookmarks(ctx context.Context, q audiocore.RowQuery, account string) (int, error) {
	return 1, nil
}

type harness struct {
	*audiocoretest.Fixture
	h        http.Handler
	base     *fake
	selected *fake
}

func newHarness(t *testing.T) harness {
	t.Helper()
	var x harness
	var made [][2]*fake
	mods := func() []audiocore.Module {
		b := &fake{name: "fake"}
		s := &fake{name: "other", selector: []string{"other_id"}}
		made = append(made, [2]*fake{b, s})
		return []audiocore.Module{b, s}
	}
	x.Fixture = audiocoretest.New(t, mods)
	for _, m := range made {
		if m[0].app == x.App {
			x.base, x.selected = m[0], m[1]
		}
	}
	if e := os.WriteFile(filepath.Join(x.Config.MediaRoots["demo"], "a.mp3"), []byte("0123456789"), 0600); e != nil {
		t.Fatal(e)
	}
	x.h = x.Handler()
	return x
}

func TestAuthMiddleware(t *testing.T) {
	x := newHarness(t)
	listener, _ := x.Enroll(t, x.h, "listener", "listener")
	stranger := &audiocoretest.Caller{Token: "token-nobody-holds"}
	for _, tc := range []struct {
		name       string
		req        *http.Request
		code       int
		body       string
		deniedStep uint64
	}{
		{"no token", audiocoretest.Request(nil, "GET", "/v1/fake", "", nil), 401, "unauthenticated", 1},
		{"not a bearer token", audiocoretest.Request(nil, "GET", "/v1/fake", "", map[string]string{"Authorization": "Basic " + listener.Token}), 401, "unauthenticated", 1},
		{"unknown token", audiocoretest.Request(stranger, "GET", "/v1/fake", "", nil), 401, "unauthenticated", 1},
		{"listener on admin route", audiocoretest.Request(listener, "GET", "/v1/admin/fake", "", nil), 403, "forbidden", 1},
		{"listener on core admin route", audiocoretest.Request(listener, "GET", "/v1/admin/metrics", "", nil), 403, "forbidden", 1},
		{"listener ok", audiocoretest.Request(listener, "GET", "/v1/fake", "", nil), 200, `"admin":false`, 0},
		{"admin on a listener route", audiocoretest.Request(x.Admin, "GET", "/v1/fake", "", nil), 200, `"admin":true`, 0},
		{"admin on admin", audiocoretest.Request(x.Admin, "GET", "/v1/admin/fake", "", nil), 204, "", 0},
		{"unknown route", audiocoretest.Request(x.Admin, "GET", "/v1/nothing", "", nil), 404, "not_found", 0},
		{"oversized query", audiocoretest.Request(x.Admin, "GET", "/v1/fake?"+strings.Repeat("a", 2049), "", nil), 400, "invalid_request", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := x.App.Metrics.Denied.Load()
			w := audiocoretest.Serve(x.h, tc.req)
			if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.body) {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			if w.Header().Get("X-Request-ID") == "" || w.Header().Get("Cache-Control") != "private, no-cache" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("headers %v", w.Header())
			}
			if got := x.App.Metrics.Denied.Load() - before; got != tc.deniedStep {
				t.Fatalf("denied +%d", got)
			}
		})
	}
}

func TestRateLimitPerDevice(t *testing.T) {
	x := newHarness(t)
	listener, _ := x.Enroll(t, x.h, "listener", "listener")
	for i := 0; i < 600; i++ {
		if w := x.Req(x.h, "GET", "/v1/fake", "", nil); w.Code != 200 {
			t.Fatalf("request %d: %d", i, w.Code)
		}
	}
	if w := x.Req(x.h, "GET", "/v1/fake", "", nil); w.Code != 429 || !strings.Contains(w.Body.String(), "request_limit") || w.Header().Get("Retry-After") != "60" {
		t.Fatalf("over limit: %d", w.Code)
	}
	if w := audiocoretest.Serve(x.h, audiocoretest.Request(listener, "GET", "/v1/fake", "", nil)); w.Code != 200 {
		t.Fatalf("limit leaked across devices: %d", w.Code)
	}
}

func TestServeAudioRanges(t *testing.T) {
	x := newHarness(t)
	full := x.Req(x.h, "GET", "/v1/fake/audio", "", nil)
	tag := full.Header().Get("ETag")
	if full.Code != 200 || full.Body.String() != "0123456789" || !strings.HasPrefix(tag, `"`) || full.Header().Get("Content-Type") != "audio/mpeg" || full.Header().Get("X-Extra") != "1" {
		t.Fatalf("full %d %v", full.Code, full.Header())
	}
	for _, tc := range []struct {
		name, verb string
		hdr        map[string]string
		code       int
		body       string
	}{
		{"head", "HEAD", nil, 200, ""},
		{"range", "GET", map[string]string{"Range": "bytes=2-4"}, 206, "234"},
		{"suffix", "GET", map[string]string{"Range": "bytes=-2"}, 206, "89"},
		{"open ended", "GET", map[string]string{"Range": "bytes=8-"}, 206, "89"},
		{"unsatisfiable", "GET", map[string]string{"Range": "bytes=30-40"}, 416, "range_not_satisfiable"},
		{"malformed range", "GET", map[string]string{"Range": "bytes=4-2"}, 416, "range_not_satisfiable"},
		{"zero suffix", "GET", map[string]string{"Range": "bytes=-0"}, 416, "range_not_satisfiable"},
		{"unsatisfiable ignored by stale if-range", "GET", map[string]string{"Range": "bytes=30-", "If-Range": `"stale"`}, 200, "0123456789"},
		{"if-match", "GET", map[string]string{"If-Match": `"stale", ` + tag}, 200, "0123456789"},
		{"if-match stale", "GET", map[string]string{"If-Match": `"stale"`, "Range": "bytes=30-"}, 412, "media_revision_changed"},
		{"multi range", "GET", map[string]string{"Range": "bytes=0-1,3-4"}, 416, "single_range_only"},
		{"if-range match", "GET", map[string]string{"Range": "bytes=2-4", "If-Range": tag}, 206, "234"},
		{"if-range stale", "GET", map[string]string{"Range": "bytes=2-4", "If-Range": `"stale"`}, 200, "0123456789"},
		{"not modified", "GET", map[string]string{"If-None-Match": tag}, 304, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := x.Req(x.h, tc.verb, "/v1/fake/audio", "", tc.hdr)
			if w.Code != tc.code {
				t.Fatalf("got %d %q", w.Code, w.Body.String())
			}
			if w.Code >= 400 {
				// Every failure is a JSON problem; 416 carries the size.
				if !strings.Contains(w.Body.String(), `"code":"`+tc.body+`"`) || w.Header().Get("Content-Type") != "application/json" {
					t.Fatalf("problem %q %v", w.Body, w.Header())
				}
				if cr := w.Header().Get("Content-Range"); tc.body == "range_not_satisfiable" && cr != "bytes */10" {
					t.Fatalf("Content-Range %q", cr)
				}
			} else if w.Body.String() != tc.body {
				t.Fatalf("got %d %q", w.Code, w.Body.String())
			}
		})
	}
	// A same-size rewrite with mtime restored must be detected. The fixture
	// was written moments ago, inside mediaRacyWindow, so its verification was
	// never cached and every open re-hashes it whatever the filesystem's ctime
	// granularity; this no longer depends on ctime advancing between writes.
	// The residual window (filesystems that never update ctime, or a clock
	// skewed past the window) is described at mediaRacyWindow.
	path := filepath.Join(x.Config.MediaRoots["demo"], "a.mp3")
	st, _ := os.Stat(path)
	if e := os.WriteFile(path, []byte("abcdefghij"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.Chtimes(path, st.ModTime(), st.ModTime()); e != nil {
		t.Fatal(e)
	}
	if w := x.Req(x.h, "GET", "/v1/fake/audio", "", nil); w.Code != 409 || !strings.Contains(w.Body.String(), `"changed"`) {
		t.Fatalf("changed media served: %d %s", w.Code, w.Body)
	}
}

func TestBookmarkDispatch(t *testing.T) {
	x := newHarness(t)
	for _, tc := range []struct {
		body string
		code int
		to   string // provider expected to receive, "" for none
		got  string
	}{
		// Providers receive the original bytes; dispatch looks only at selectors.
		{`{"label":"a","item_id":"1"}`, 201, "fake", `{"label":"a","item_id":"1"}`},
		{`{"label":"a","other_id":"x"}`, 201, "other", `{"label":"a","other_id":"x"}`},
		{`{"label":"a","other_id":"","item_id":"1"}`, 201, "fake", `{"label":"a","other_id":"","item_id":"1"}`},
		{`{"label":"a","other_id":null}`, 201, "fake", `{"label":"a","other_id":null}`},
		// A non-string selector selects, so the strict decode refuses it (no longer treated as absent).
		{`{"label":"a","other_id":0}`, 201, "other", `{"label":"a","other_id":0}`},
		{`{"label":"a","other_id":false}`, 201, "other", `{"label":"a","other_id":false}`},
		{`{"Label":"a","Other_ID":"x"}`, 201, "other", `{"Label":"a","Other_ID":"x"}`},
		{`{"label":"a","label":"b"}`, 400, "", ""},
		{`{"label":"a","LABEL":"b"}`, 400, "", ""},
		{`{"other_id":"x","Other_id":""}`, 400, "", ""},
		{`[]`, 400, "", ""},
		{`null`, 400, "", ""},
		{`{"label":"a"} {}`, 400, "", ""},
		{`{"label":`, 400, "", ""},
	} {
		x.base.got, x.selected.got = nil, nil
		w := x.Req(x.h, "POST", "/v1/me/bookmarks", tc.body, nil)
		if w.Code != tc.code {
			t.Fatalf("%s: %d %s", tc.body, w.Code, w.Body)
		}
		for _, f := range []*fake{x.base, x.selected} {
			want := []string(nil)
			if f.name == tc.to {
				want = []string{tc.got}
			}
			if strings.Join(f.got, "|") != strings.Join(want, "|") {
				t.Fatalf("%s: %s got %v", tc.body, f.name, f.got)
			}
		}
	}
	var list map[string]any
	if w := x.Req(x.h, "GET", "/v1/me/bookmarks", "", nil); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list) != 2 {
		t.Fatalf("list %s", w.Body)
	}
	for id, code := range map[string]int{"other": 204, "fake": 204, "none": 404} {
		if w := x.Req(x.h, "DELETE", "/v1/me/bookmarks/"+id, "", nil); w.Code != code {
			t.Fatalf("delete %s: %d", id, w.Code)
		}
	}
	if n, e := x.App.CountBookmarks(t.Context(), x.App.Read(), "operator"); e != nil || n != 2 {
		t.Fatalf("count %d %v", n, e)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	x := newHarness(t)
	x.Req(x.h, "GET", "/v1/fake", "", nil)
	x.Req(x.h, "GET", "/v1/nothing", "", nil)
	audiocoretest.Serve(x.h, audiocoretest.Request(nil, "GET", "/v1/fake", "", nil))
	w := x.Req(x.h, "GET", "/v1/admin/metrics", "", nil)
	var m struct {
		Routes map[string]struct {
			Count  uint64
			Status map[string]uint64
		} `json:"routes"`
		Counters map[string]uint64 `json:"counters"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &m) != nil {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if r := m.Routes["GET /v1/fake"]; r.Count != 2 || r.Status["2xx"] != 1 || r.Status["4xx"] != 1 {
		t.Fatalf("fake route %+v", r)
	}
	if m.Routes["/"].Count != 1 || m.Counters["denied_requests"] != 1 {
		t.Fatalf("metrics %s", w.Body)
	}
	for k := range m.Routes {
		if strings.Contains(k, "nothing") {
			t.Fatal("raw path used as a metric label")
		}
	}
}

func TestHandlerPanicIsRecovered(t *testing.T) {
	x := newHarness(t)
	var logs bytes.Buffer
	x.App.Log = slog.New(slog.NewJSONHandler(&logs, nil))
	w := x.Req(x.h, "GET", "/v1/fake/panic?secret=1", "", nil)
	if w.Code != 500 || !strings.Contains(w.Body.String(), `"code":"internal_error"`) || strings.Contains(w.Body.String(), "boom") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	rid := w.Header().Get("X-Request-ID")
	if l := logs.String(); !strings.Contains(l, `"msg":"handler panic"`) || !strings.Contains(l, `"request_id":"`+rid+`"`) || !strings.Contains(l, `"route":"GET /v1/fake/panic"`) || strings.Contains(l, "secret") {
		t.Fatalf("panic log: %s", l)
	}
	if x.App.Metrics.Panics.Load() != 1 {
		t.Fatal("panic not counted")
	}
	if w := x.Req(x.h, "GET", "/v1/fake", "", nil); w.Code != 200 {
		t.Fatalf("server unusable after a panic: %d", w.Code)
	}
}

func TestSignedOutDeviceIsRefused(t *testing.T) {
	x := newHarness(t)
	listener, did := x.Enroll(t, x.h, "listener", "listener")
	p := audiocore.Principal{DeviceID: did, AccountID: "listener", Expiry: time.Now().Add(time.Hour)}
	if e := audiocore.Alive(t.Context(), x.App.Read(), p); e != nil {
		t.Fatalf("Alive refused a signed-in device: %v", e)
	}
	x.SignOut(t, listener)
	if w := audiocoretest.Serve(x.h, audiocoretest.Request(listener, "GET", "/v1/fake", "", nil)); w.Code != 401 {
		t.Fatalf("signed-out device allowed: %d", w.Code)
	}
	if e := audiocore.Alive(t.Context(), x.App.Read(), p); e == nil {
		t.Fatal("Alive accepted a signed-out device")
	}
	if _, e := x.DB.ExecContext(t.Context(), `UPDATE users SET disabled=1 WHERE id='admin'`); e != nil {
		t.Fatal(e)
	}
	if e := audiocore.Alive(t.Context(), x.App.Read(), audiocore.Principal{DeviceID: x.Admin.DeviceID, AccountID: "admin", Expiry: time.Now().Add(time.Hour)}); e == nil {
		t.Fatal("Alive accepted a disabled user")
	}
}
