package api_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback"
)

// xFingerprint is everything about a response that could tell one cause of a
// failure from another: status, every header except the per-request ones,
// and the body.
func xFingerprint(r result) string {
	var keys []string
	for k := range r.header {
		switch http.CanonicalHeaderKey(k) {
		case "X-Request-Id", "Date":
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	fmt.Fprintf(&b, "%d\n", r.status)
	for _, k := range keys {
		fmt.Fprintf(&b, "%s: %s\n", k, strings.Join(r.header[k], "|"))
	}
	b.Write(r.body)
	return b.String()
}

type xSigned struct {
	e         *env
	alice     tokens
	adminTok  tokens
	bob       tokens
	direct    playSession
	hls       playSession
	directURL string // base without the resource
	hlsBase   string
}

func xBase(url string) string {
	i := strings.Index(url, "/api/v1/play/")
	parts := strings.SplitN(url[i+len("/api/v1/play/"):], "/", 3)
	return "/api/v1/play/" + parts[0] + "/" + parts[1] + "/"
}

func xSetup(t *testing.T) *xSigned {
	t.Helper()
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	bob, alice, admin := e.personas()
	if err := e.setLibraries(context.Background(), admin.User.ID, true, nil); err != nil {
		t.Fatal(err)
	}
	return &xSigned{e: e, alice: alice, adminTok: admin, bob: bob}
}

// startDirectAndHLS starts a direct session (alice) and an HLS session
// (admin, another device).
func (s *xSigned) startBoth() {
	s.direct = s.e.startPlay(s.alice.AccessToken, map[string]any{})
	s.hls = s.e.startPlay(s.adminTok.AccessToken, map[string]any{"media_file_id": s.e.f.MatrixFileIDs[1]})
	s.directURL, s.hlsBase = xBase(s.direct.URL), xBase(s.hls.URL)
}

// TestXSignedNoOracle: every way a signed URL can be wrong produces a
// response that is identical in status, headers and body, for GET and HEAD.
func TestXSignedNoOracle(t *testing.T) {
	s := xSetup(t)
	e := s.e
	s.startBoth()
	signer, _ := playback.NewSigner(testSigningKey)
	id := strings.Split(strings.TrimPrefix(s.directURL, "/api/v1/play/"), "/")[0]
	tok := strings.Split(strings.TrimPrefix(s.directURL, "/api/v1/play/"), "/")[1]
	otherTok := strings.Split(strings.TrimPrefix(s.hlsBase, "/api/v1/play/"), "/")[1]
	u := func(id, tok, res string) string { return "/api/v1/play/" + id + "/" + tok + "/" + res }

	flip := func(tk string, i int) string {
		b := []byte(tk)
		if b[i] == 'A' {
			b[i] = 'B'
		} else {
			b[i] = 'A'
		}
		return string(b)
	}
	ghost := "00000000-0000-4000-8000-000000000001"
	cases := map[string]string{
		"tampered first byte":       u(id, flip(tok, 0), "file"),
		"tampered mac":              u(id, flip(tok, 30), "file"),
		"tampered last char":        u(id, flip(tok, 53), "file"),
		"expired":                   u(id, signer.Sign(id, time.Now().Add(-time.Second)), "file"),
		"expiry now":                u(id, signer.Sign(id, time.Now()), "file"),
		"far future (unsigned)":     u(id, strings.Repeat("A", 54), "file"),
		"other session's token":     u(id, otherTok, "file"),
		"unknown session":           u(ghost, signer.Sign(ghost, time.Now().Add(time.Hour)), "file"),
		"short token":               u(id, tok[:53], "file"),
		"extended token":            u(id, tok+"A", "file"),
		"long token":                u(id, tok+tok, "file"),
		"padded token":              u(id, tok+"==", "file"),
		"empty-ish token":           u(id, "-", "file"),
		"std alphabet":              u(id, stdAlphabet(tok)+"+", "file"),
		"upper-cased id":            u(strings.ToUpper(id), tok, "file"),
		"id with suffix":            u(id+"0", tok, "file"),
		"id with dots":              u(strings.Replace(id, "-", ".", 1), tok, "file"),
		"wrong mode: hls on direct": u(id, tok, "hls/master.m3u8"),
		"wrong mode: file on hls":   u(xID(s.hlsBase), xTok(s.hlsBase), "file"),
		"unknown resource":          u(id, tok, "nope"),
		"resource trailing slash":   u(id, tok, "file/"),
		"resource upper":            u(id, tok, "FILE"),
		"resource encoded":          u(id, tok, "fil%65%00"),
		"resource subs traversal":   u(id, tok, "subs/..%2ffile"),
		"resource subs key":         u(id, tok, "subs/e9.vtt"),
		"resource hls in direct":    u(id, tok, "hls/v/media.m3u8"),
	}
	// Plus the session-state causes, applied one at a time to fresh sessions.
	type state struct {
		name string
		mut  func(t *testing.T) string // returns the URL to test
	}
	fresh := func(t *testing.T, who tokens) playSession {
		return e.startPlay(who.AccessToken, map[string]any{})
	}
	states := []state{
		{"stopped", func(t *testing.T) string {
			ps := fresh(t, s.alice)
			e.mustJSON(e.do("DELETE", "/api/v1/playback/sessions/"+ps.ID, s.alice.AccessToken, nil), 204, nil)
			return ps.URL
		}},
		{"idle past 30 min", func(t *testing.T) string {
			ps := fresh(t, s.alice)
			mustExec(t, e, `UPDATE play_sessions SET last_seen_at = ? WHERE id = ?`, time.Now().Add(-31*time.Minute).UnixMilli(), ps.ID)
			return ps.URL
		}},
		{"older than 24 h", func(t *testing.T) string {
			ps := fresh(t, s.alice)
			mustExec(t, e, `UPDATE play_sessions SET created_at = ?, last_seen_at = ? WHERE id = ?`, time.Now().Add(-25*time.Hour).UnixMilli(), time.Now().UnixMilli(), ps.ID)
			return ps.URL
		}},
		{"auth session expired", func(t *testing.T) string {
			ps := fresh(t, s.alice)
			mustExec(t, e, `UPDATE sessions SET refresh_expires_at = 1 WHERE id = (SELECT session_id FROM play_sessions WHERE id = ?)`, ps.ID)
			return ps.URL
		}},
		{"auth session revoked (sign-out)", func(t *testing.T) string {
			ps := fresh(t, s.alice)
			e.mustJSON(e.do("POST", "/core/v1/auth/sign-out", s.alice.AccessToken, nil), 204, nil)
			return ps.URL
		}},
		{"device revoked by admin", func(t *testing.T) string {
			ps := fresh(t, s.alice)
			var dev string
			_ = e.f.DB.QueryRow(`SELECT device_id FROM play_sessions WHERE id = ?`, ps.ID).Scan(&dev)
			e.mustJSON(e.do("DELETE", "/api/v1/admin/devices/"+dev, s.adminTok.AccessToken, nil), 204, nil)
			return ps.URL
		}},
		{"user disabled", func(t *testing.T) string {
			ps := fresh(t, s.alice)
			e.mustJSON(e.do("PATCH", "/api/v1/admin/users/"+s.alice.User.ID, s.adminTok.AccessToken, map[string]any{"disabled": true}), 200, nil)
			return ps.URL
		}},
		{"user deleted", func(t *testing.T) string {
			ps := fresh(t, s.alice)
			e.mustJSON(e.do("DELETE", "/api/v1/admin/users/"+s.alice.User.ID, s.adminTok.AccessToken, nil), 204, nil)
			return ps.URL
		}},
		{"library access revoked", func(t *testing.T) string {
			ps := fresh(t, s.alice)
			if err := e.setLibraries(context.Background(), s.alice.User.ID, false, nil); err != nil {
				t.Fatal(err)
			}
			return ps.URL
		}},
		{"item deleted", func(t *testing.T) string {
			ps := fresh(t, s.alice)
			mustExec(t, e, `DELETE FROM items WHERE id = ?`, e.f.MatrixID)
			return ps.URL
		}},
	}

	var want, wantLabel string
	check := func(label, path string) {
		t.Helper()
		for _, m := range []string{"GET", "HEAD"} {
			r := e.do(m, path, "", nil)
			if r.status != http.StatusNotFound {
				t.Errorf("%s %s: status %d, want 404 (%.80s)", m, label, r.status, r.body)
				continue
			}
			fp := xFingerprint(r)
			if m == "HEAD" {
				// A HEAD response has the headers (Content-Length of the
				// problem body included) and no body.
				if len(r.body) != 0 {
					t.Errorf("HEAD %s has a body", label)
				}
				continue
			}
			if want == "" {
				want, wantLabel = fp, label
				continue
			}
			if fp != want {
				t.Errorf("%q differs from %q:\n--- %s\n%s\n--- %s\n%s", label, wantLabel, label, fp, wantLabel, want)
			}
		}
	}
	names := make([]string, 0, len(cases))
	for n := range cases {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		check(n, cases[n])
	}
	for _, st := range states {
		// Each state gets its own world: sessions for alice are created
		// after earlier states may have disabled her, so make a new env.
		t.Run(st.name, func(t *testing.T) {
			s2 := xSetup(t)
			e.t = t
			saved := *e
			*e = *s2.e
			s.alice, s.adminTok = s2.alice, s2.adminTok
			defer func() { *e = saved }()
			e.t = t
			path := st.mut(t)
			check("state "+st.name, path+"")
		})
	}
	// The valid URL itself still works (the cases above did not break it).
	if r := e.do("GET", s.direct.URL, "", nil); r.status != 200 {
		t.Fatalf("valid url: %d", r.status)
	}
}

func xID(base string) string { return strings.Split(strings.TrimPrefix(base, "/api/v1/play/"), "/")[0] }
func xTok(base string) string {
	return strings.Split(strings.TrimPrefix(base, "/api/v1/play/"), "/")[1]
}

func mustExec(t *testing.T, e *env, q string, args ...any) {
	t.Helper()
	if _, err := e.f.DB.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

// TestXSignedHeadersEverywhere: nosniff, no-referrer, no CORS, the right
// Cache-Control on every kind of signed response, success or not.
func TestXSignedHeadersEverywhere(t *testing.T) {
	s := xSetup(t)
	e := s.e
	s.startBoth()
	check := func(label string, r result) {
		t.Helper()
		h := r.header
		if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%s (%d): nosniff %q referrer %q", label, r.status, h.Get("X-Content-Type-Options"), h.Get("Referrer-Policy"))
		}
		for k := range h {
			if strings.HasPrefix(strings.ToLower(k), "access-control-") {
				t.Errorf("%s: CORS header %s", label, k)
			}
		}
		cc := h.Get("Cache-Control")
		if (cc == "" && r.status != 416) || (r.status >= 400 && strings.Contains(cc, "max-age")) {
			t.Errorf("%s (%d): Cache-Control %q", label, r.status, cc)
		}
		if h.Get("Set-Cookie") != "" {
			t.Errorf("%s: sets a cookie", label)
		}
	}
	lm := e.do("HEAD", s.direct.URL, "", nil).header.Get("Last-Modified")
	reqs := []struct {
		label, method, path string
		hdr                 map[string]string
	}{
		{"direct 200", "GET", s.direct.URL, nil},
		{"direct HEAD", "HEAD", s.direct.URL, nil},
		{"direct 206", "GET", s.direct.URL, map[string]string{"Range": "bytes=0-3"}},
		{"direct 416", "GET", s.direct.URL, map[string]string{"Range": "bytes=999-"}},
		{"direct 304", "GET", s.direct.URL, map[string]string{"If-Modified-Since": lm}},
		{"direct multi", "GET", s.direct.URL, map[string]string{"Range": "bytes=0-1,5-6"}},
		{"hls master", "GET", s.hls.URL, nil},
		{"hls media", "GET", s.hlsBase + "hls/v/media.m3u8", nil},
		{"hls init", "GET", s.hlsBase + "hls/v/init.mp4", nil},
		{"hls segment", "GET", s.hlsBase + "hls/v/3.m4s", nil},
		{"hls segment HEAD", "HEAD", s.hlsBase + "hls/v/3.m4s", nil},
		{"hls 404", "GET", s.hlsBase + "hls/v/3000.m4s", nil},
		{"hls audio", "GET", s.hlsBase + "hls/a1/media.m3u8", nil},
		{"vtt", "GET", xBase(s.direct.URL) + "subs/e2.vtt", nil},
		{"bad token 404", "GET", "/api/v1/play/" + xID(s.directURL) + "/" + strings.Repeat("A", 54) + "/file", nil},
		{"bad method", "POST", s.direct.URL, nil},
		{"options", "OPTIONS", s.direct.URL, nil},
	}
	for _, r := range reqs {
		check(r.label, e.doHeaders(r.method, r.path, "", nil, r.hdr))
	}
	// Preflight-style request with an Origin: no CORS answer.
	r := e.doHeaders("GET", s.direct.URL, "", nil, map[string]string{"Origin": "https://evil.example"})
	if r.header.Get("Access-Control-Allow-Origin") != "" {
		t.Error("Origin got a CORS allow")
	}
	// Cache classes.
	for path, want := range map[string]string{
		s.hls.URL: "private, no-store", s.hlsBase + "hls/v/media.m3u8": "private, no-store", s.hlsBase + "hls/v/init.mp4": "private, max-age=3600",
		s.hlsBase + "hls/v/0.m4s": "private, max-age=3600", s.direct.URL: "private, max-age=3600",
	} {
		if got := e.do("GET", path, "", nil).header.Get("Cache-Control"); got != want {
			t.Errorf("%s: Cache-Control %q, want %q", path, got, want)
		}
	}
}

// TestXSignedAuthorizationIgnored: a bad, expired, revoked or someone
// else's bearer never changes the answer of a signed route.
func TestXSignedAuthorizationIgnored(t *testing.T) {
	s := xSetup(t)
	e := s.e
	s.startBoth()
	good := e.do("GET", s.direct.URL, "", nil)
	e.mustJSON(e.do("POST", "/core/v1/auth/sign-out", s.bob.AccessToken, nil), 204, nil) // a now-dead bearer
	for _, h := range []map[string]string{
		{"Authorization": "Bearer " + s.bob.AccessToken},
		{"Authorization": "Bearer " + s.alice.AccessToken},
		{"Authorization": "Bearer " + strings.Repeat("A", 43)},
		{"Authorization": "Bearer"},
		{"Authorization": "Negotiate abc"},
		{"Authorization": strings.Repeat("x", 8000)},
		{"Proxy-Authorization": "Basic Zm9vOmJhcg=="},
		{"Cookie": "access_token=" + s.alice.AccessToken},
	} {
		r := e.doHeaders("GET", s.direct.URL, "", nil, h)
		if r.status != 200 || string(r.body) != string(good.body) {
			t.Errorf("%v: %d", keysOf(h), r.status)
		}
		if r.header.Get("WWW-Authenticate") != "" {
			t.Errorf("%v: asks for credentials", keysOf(h))
		}
	}
	// Two Authorization headers, as the strict bearer parser would refuse.
	raw := rawRequest(t, e, rawLine(e, "GET", s.direct.URL, "Authorization", "Bearer a", "Authorization", "Bearer b"), "GET")
	if raw.status != 200 {
		t.Errorf("two Authorization headers: %d", raw.status)
	}
	// A valid bearer does not rescue a bad signature.
	bad := "/api/v1/play/" + xID(s.directURL) + "/" + strings.Repeat("A", 54) + "/file"
	signedNotFoundBody(t, e.do("GET", bad, s.alice.AccessToken, nil))
}

func keysOf(m map[string]string) []string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	return k
}

// TestXDirectRange: the Range edge cases of direct play.
func TestXDirectRange(t *testing.T) {
	s := xSetup(t)
	e := s.e
	s.startBoth()
	body := directContent // 36 bytes
	get := func(rng string, extra ...string) result {
		h := map[string]string{"Range": rng}
		for i := 0; i+1 < len(extra); i += 2 {
			h[extra[i]] = extra[i+1]
		}
		return e.doHeaders("GET", s.direct.URL, "", nil, h)
	}
	cases := []struct {
		rng    string
		status int
		body   string
		cr     string
	}{
		{"bytes=0-0", 206, body[:1], "bytes 0-0/36"},
		{"bytes=35-35", 206, body[35:], "bytes 35-35/36"},
		{"bytes=35-", 206, body[35:], "bytes 35-35/36"},
		{"bytes=-1", 206, body[35:], "bytes 35-35/36"},
		{"bytes=-10", 206, body[26:], "bytes 26-35/36"},
		{"bytes=-36", 206, body, "bytes 0-35/36"},
		{"bytes=-1000", 206, body, "bytes 0-35/36"},
		{"bytes=30-1000", 206, body[30:], "bytes 30-35/36"},
		{"bytes=0-", 206, body, "bytes 0-35/36"},
		{"bytes=36-", 416, "", "bytes */36"},
		{"bytes=36-40", 416, "", "bytes */36"},
		{"bytes=5-2", -1, "", ""},
		{"bytes=a-b", -1, "", ""},
		{"bytes=0-9223372036854775807", 206, body, "bytes 0-35/36"},
		{"bytes=9223372036854775807-", 416, "", "bytes */36"},
		{"bytes=99999999999999999999-", -1, "", ""},
		{"items=0-1", -1, "", ""},
		{"bytes=", -1, "", ""},
		{"bytes=0-1,", -1, "", ""},
	}
	for _, c := range cases {
		r := get(c.rng)
		if c.status == -1 {
			// Malformed: the standard library answers 416 (RFC 9110 would
			// ignore the header); either is acceptable, never an error
			// that leaks or a wrong body.
			if r.status != 200 && r.status != 416 && r.status != 206 || strings.Contains(string(r.body), "/") {
				t.Errorf("Range %q: %d %q", c.rng, r.status, r.body)
			}
			continue
		}
		if r.status != c.status || (c.status != 200 || true) && c.body != "" && string(r.body) != c.body {
			t.Errorf("Range %q: %d %q, want %d %q", c.rng, r.status, r.body, c.status, c.body)
			continue
		}
		if c.cr != "" && r.header.Get("Content-Range") != c.cr {
			t.Errorf("Range %q: Content-Range %q, want %q", c.rng, r.header.Get("Content-Range"), c.cr)
		}
		if r.status == 206 && r.header.Get("Content-Length") != fmt.Sprint(len(r.body)) {
			t.Errorf("Range %q: Content-Length %q for %d bytes", c.rng, r.header.Get("Content-Length"), len(r.body))
		}
	}
	// Several ranges: multipart/byteranges, each part right.
	r := get("bytes=0-1,10-11,-2")
	mt, params, err := mime.ParseMediaType(r.header.Get("Content-Type"))
	if r.status != 206 || err != nil || mt != "multipart/byteranges" {
		t.Fatalf("multi-range: %d %s", r.status, r.header.Get("Content-Type"))
	}
	mr := multipart.NewReader(bytes.NewReader(r.body), params["boundary"])
	var got []string
	for {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		b, _ := io.ReadAll(p)
		got = append(got, string(b))
		if p.Header.Get("Content-Type") != "video/mp4" {
			t.Errorf("part type %q", p.Header.Get("Content-Type"))
		}
	}
	if strings.Join(got, "|") != body[:2]+"|"+body[10:12]+"|"+body[34:] {
		t.Errorf("multi-range parts %q", got)
	}
	// A flood of ranges is not answered with an amplified body.
	flood := "bytes=" + strings.Repeat("0-35,", 500) + "0-1"
	if r := get(flood); len(r.body) > 4*len(body) {
		t.Errorf("%d overlapping ranges answered with %d bytes for a %d byte file", 501, len(r.body), len(body))
	}
	// HEAD with Range: headers of the partial answer, no body.
	hr := e.doHeaders("HEAD", s.direct.URL, "", nil, map[string]string{"Range": "bytes=2-5"})
	if hr.status != 206 || len(hr.body) != 0 || hr.header.Get("Content-Length") != "4" || hr.header.Get("Content-Range") != "bytes 2-5/36" {
		t.Errorf("HEAD range: %d %v", hr.status, hr.header)
	}
	// If-Range: date match, date mismatch, quoted junk, the weak etag form.
	lm := e.do("HEAD", s.direct.URL, "", nil).header.Get("Last-Modified")
	if lm == "" {
		t.Fatal("no Last-Modified")
	}
	if r := get("bytes=0-3", "If-Range", lm); r.status != 206 {
		t.Errorf("If-Range match: %d", r.status)
	}
	later := time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)
	for _, ir := range []string{later, `"abc"`, `W/"abc"`, "junk", ""} {
		if r := get("bytes=0-3", "If-Range", ir); r.status != 200 && ir != "" {
			t.Errorf("If-Range %q: %d (want the whole file)", ir, r.status)
		}
	}
	// Conditional GET: If-Modified-Since = Last-Modified is a 304 with no body.
	if r := e.doHeaders("GET", s.direct.URL, "", nil, map[string]string{"If-Modified-Since": lm}); r.status != 304 || len(r.body) != 0 {
		t.Errorf("If-Modified-Since: %d", r.status)
	}
	// Methods other than GET and HEAD.
	for _, m := range []string{"POST", "PUT", "DELETE", "PATCH", "OPTIONS", "TRACE"} {
		r := e.do(m, s.direct.URL, "", nil)
		if r.status == 200 || r.status >= 500 {
			t.Errorf("%s: %d", m, r.status)
		}
	}
}

// TestXDirectRangeLargeSparseFile: offsets past 4 GiB work and cost nothing.
func TestXDirectRangeLargeSparseFile(t *testing.T) {
	s := xSetup(t)
	e := s.e
	const size = int64(6) << 30
	p := filepath.Join(e.films, "The Matrix (1999)", "The Matrix (1999).mkv")
	f, err := os.OpenFile(p, os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Skip("sparse files unavailable:", err)
	}
	if _, err := f.WriteAt([]byte("TAIL-MARK"), size-9); err != nil {
		t.Fatal(err)
	}
	f.Close()
	ps := e.startPlay(s.alice.AccessToken, map[string]any{})
	start := time.Now()
	r := e.doHeaders("GET", ps.URL, "", nil, map[string]string{"Range": fmt.Sprintf("bytes=%d-", size-9)})
	if r.status != 206 || string(r.body) != "TAIL-MARK" || r.header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", size-9, size-1, size) {
		t.Fatalf("tail range: %d %q %q", r.status, r.body, r.header.Get("Content-Range"))
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("a 9 byte range of a 6 GiB file took %v", time.Since(start))
	}
	h := e.do("HEAD", ps.URL, "", nil)
	if h.header.Get("Content-Length") != fmt.Sprint(size) {
		t.Errorf("HEAD Content-Length %q", h.header.Get("Content-Length"))
	}
	r = e.doHeaders("GET", ps.URL, "", nil, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", size, size+10)})
	if r.status != 416 {
		t.Errorf("range past a 6 GiB EOF: %d", r.status)
	}
}

// TestXDirectFileChangesAfterSessionStart over HTTP.
func TestXDirectFileChangesAfterSessionStart(t *testing.T) {
	s := xSetup(t)
	e := s.e
	ps := e.startPlay(s.alice.AccessToken, map[string]any{})
	p := filepath.Join(e.films, "The Matrix (1999)", "The Matrix (1999).mkv")
	if r := e.do("GET", ps.URL, "", nil); r.status != 200 {
		t.Fatal(r.status)
	}
	// Replaced by different content: the new bytes are served with a
	// consistent length (never a torn mix).
	if err := os.WriteFile(p+".new", []byte("replacement"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(p+".new", p); err != nil {
		t.Fatal(err)
	}
	r := e.do("GET", ps.URL, "", nil)
	if r.status != 200 || string(r.body) != "replacement" || r.header.Get("Content-Length") != "11" {
		t.Errorf("replaced file: %d %q", r.status, r.body)
	}
	// Removed: the uniform 404 (not a 500, not a path in the body).
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	signedNotFoundBody(t, e.do("GET", ps.URL, "", nil))
	// A symlink out of the media root.
	secret := filepath.Join(t.TempDir(), "secret.mp4")
	if err := os.WriteFile(secret, []byte("outside the root"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, p); err != nil {
		t.Skip(err)
	}
	r = e.do("GET", ps.URL, "", nil)
	if r.status == 200 || strings.Contains(string(r.body), "outside") {
		t.Errorf("symlink out of the root served: %d %q", r.status, r.body)
	}
	signedNotFoundBody(t, r)
}

// TestXSignedSegmentNames: the grammar of segment and rendition names.
func TestXSignedSegmentNames(t *testing.T) {
	s := xSetup(t)
	e := s.e
	s.startBoth()
	base := s.hlsBase
	ok := []string{"hls/v/0.m4s", "hls/v/99.m4s", "hls/a1/5.m4s", "hls/v/init.mp4", "hls/a1/init.mp4", "hls/se3/media.m3u8"}
	for _, p := range ok {
		if r := e.do("GET", base+p, "", nil); r.status != 200 {
			t.Errorf("%s: %d", p, r.status)
		}
	}
	bad := []string{
		"hls/v/00.m4s", "hls/v/+1.m4s", "hls/v/ 1.m4s", "hls/v/1 .m4s", "hls/v/0x1.m4s", "hls/v/1e1.m4s", "hls/v/1_0.m4s", "hls/v/%EF%BC%91.m4s",
		"hls/v/\u0661.m4s", "hls/v/1.M4S", "hls/v/1.m4s.", "hls/v/1.m4s/", "hls/v/.m4s", "hls/v/100.m4s", "hls/v/4294967297.m4s", "hls/v/18446744073709551616.m4s",
		"hls/a1/init.MP4", "hls/a1/Init.mp4", "hls/a/init.mp4", "hls/a-1/init.mp4", "hls/a1x/init.mp4", "hls/a%31/init.mp4x", "hls/se3/init.mp4", "hls/se3/0.m4s",
		"hls/s/media.m3u8", "hls/sE3/media.m3u8", "hls/v/media.m3u8x", "hls/v/Media.m3u8", "hls/master.m3u8x", "hls/Master.m3u8", "hls/v/init.mp4/x",
		"subs/e3.vtt/", "subs/e3.VTT", "subs/e3", "subs/e3.vtt.vtt", "subs/e03.vtt", "subs/e%33.vtt/x", "subs/x.vtt", "subs/xe3.vtt",
	}
	for _, p := range bad {
		r := e.do("GET", base+p, "", nil)
		if r.status == 200 {
			t.Errorf("%q served", p)
			continue
		}
		if r.status != 404 && r.status != 301 && r.status != 308 && r.status != 400 {
			t.Errorf("%q: status %d", p, r.status)
		}
	}
	// A query string on a signed URL changes nothing and does not break it.
	if r := e.do("GET", base+"hls/v/0.m4s?x=1&y=2", "", nil); r.status != 200 {
		t.Errorf("query string: %d", r.status)
	}
	// ... and cannot smuggle a second token or resource.
	if r := e.do("GET", "/api/v1/play/"+xID(base)+"/"+strings.Repeat("A", 54)+"/hls/v/0.m4s?token="+xTok(base), "", nil); r.status != 404 {
		t.Errorf("token in the query was honoured: %d", r.status)
	}
}

// TestXSignedAfterStopMidFlight: requests after the stop all die; concurrent
// readers while another request stops the session never see a 5xx.
func TestXSignedAfterStopMidFlight(t *testing.T) {
	s := xSetup(t)
	e := s.e
	ps := e.startPlay(s.alice.AccessToken, map[string]any{"media_file_id": e.f.MatrixFileIDs[1]})
	base := xBase(ps.URL)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var mu sync.Mutex
	statuses := map[int]int{}
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				r := e.do("GET", fmt.Sprintf("%shls/v/%d.m4s", base, n%50), "", nil)
				mu.Lock()
				statuses[r.status]++
				mu.Unlock()
			}
		}()
	}
	time.Sleep(100 * time.Millisecond)
	e.mustJSON(e.do("DELETE", "/api/v1/playback/sessions/"+ps.ID, s.alice.AccessToken, nil), 204, nil)
	time.Sleep(150 * time.Millisecond)
	close(stop)
	wg.Wait()
	for st := range statuses {
		if st != 200 && st != 404 {
			t.Errorf("status %d during the stop (%v)", st, statuses)
		}
	}
	signedNotFoundBody(t, e.do("GET", base+"hls/v/0.m4s", "", nil))
	// Worker jobs are gone for good: nothing recreated them after the end.
	time.Sleep(50 * time.Millisecond)
	var jobs []string
	for _, id := range jobIDsOf(t, e, ps.ID) {
		if _, ok := e.pw.Job(id); ok {
			jobs = append(jobs, id)
		}
	}
	if len(jobs) > 0 {
		t.Errorf("worker jobs %v survive the stop (re-created by an in-flight request)", jobs)
	}
}

func jobIDsOf(t *testing.T, e *env, playSessionID string) []string {
	t.Helper()
	var plan string
	if err := e.f.DB.QueryRow(`SELECT plan FROM play_sessions WHERE id = ?`, playSessionID).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	var p struct {
		Jobs map[string]string `json:"jobs"`
	}
	if err := jsonUnmarshal([]byte(plan), &p); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, j := range p.Jobs {
		out = append(out, j)
	}
	return out
}

var _ = auth.ErrNotFound

// stdAlphabet rewrites a base64url token in the standard alphabet. Two
// slashes in a row are written "/+": ServeMux answers a path holding "//"
// with a redirect to the cleaned path before any route runs, the same for
// every such path whatever its token, so that says nothing about the token.
func stdAlphabet(tok string) string {
	s := strings.NewReplacer("-", "+", "_", "/").Replace(tok)
	for strings.Contains(s, "//") {
		s = strings.ReplaceAll(s, "//", "/+")
	}
	return s
}

func TestRevokeDuringPlaybackAndDownload(t *testing.T) {
	s := xSetup(t)
	e := s.e
	ctx := context.Background()
	other := e.signIn("sub-alice", "Alice", "second-player")
	stream := e.openEvents(s.alice.AccessToken)
	defer stream.close()
	if _, ok := stream.next(t, "hello"); !ok {
		t.Fatal("no hello")
	}
	direct := e.startPlay(s.alice.AccessToken, map[string]any{})
	hls := e.startPlay(other.AccessToken, map[string]any{"media_file_id": e.f.MatrixFileIDs[1]})
	grant := e.createDownload(s.alice.AccessToken, 201, nil)
	paths := []string{direct.URL, hls.URL, xBase(hls.URL) + "hls/v/media.m3u8", xBase(hls.URL) + "hls/v/3.m4s", *grant.URL}
	for i, path := range paths {
		if r := e.do("GET", path, "", nil); r.status != 200 {
			t.Fatalf("before revoke, resource %d: %d", i, r.status)
		}
	}
	owner := access.Actor{UserID: e.f.AdminID}
	list, err := e.acc.ListShares(ctx, owner, access.ShareFilter{LibraryID: e.f.Films.ID, GranteeID: s.alice.User.ID})
	if err != nil || len(list) != 1 {
		t.Fatalf("share: %v", err)
	}
	if err := e.acc.Revoke(ctx, owner, list[0].ID); err != nil {
		t.Fatal(err)
	}
	ev, ok := stream.next(t, "access.changed")
	revision, err := e.acc.Revision(ctx)
	if !ok || err != nil || ev.data != fmt.Sprintf(`{"revision":%d}`, revision) {
		t.Fatal("missing or incorrect access revision")
	}
	for _, path := range paths {
		signedNotFoundBody(t, e.do("GET", path, "", nil))
	}
	var ended int
	if err := e.f.DB.QueryRow("SELECT COUNT(*) FROM play_sessions WHERE user_id=? AND state='ended' AND ended_at IS NOT NULL", s.alice.User.ID).Scan(&ended); err != nil || ended != 2 {
		t.Fatalf("ended sessions: %d, %v", ended, err)
	}
	var reason string
	if err := e.f.DB.QueryRow("SELECT revoked_reason FROM downloads WHERE id=?", grant.ID).Scan(&reason); err != nil || reason != "access_removed" {
		t.Fatalf("revocation: %s, %v", reason, err)
	}
	e.problem(e.do("POST", "/api/v1/downloads/"+grant.ID+"/renew", s.alice.AccessToken, nil), 404, "not_found")
}

func TestEveryoneRevocationKeepsIndependentTitleShare(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	bob, _, admin := e.personas()
	ctx := context.Background()
	owner := access.Actor{UserID: e.f.AdminID}
	sh, err := e.acc.Share(ctx, owner, access.ShareInput{Kind: access.KindLibrary, ResourceID: e.f.Films.ID, Action: access.Download})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.acc.Share(ctx, owner, access.ShareInput{Kind: access.KindTitle, ResourceID: e.f.MatrixID, GranteeID: bob.User.ID, Action: access.View}); err != nil {
		t.Fatal(err)
	}
	b := e.startPlay(bob.AccessToken, map[string]any{})
	a := e.startPlay(admin.AccessToken, map[string]any{})
	d := e.createDownload(bob.AccessToken, 201, nil)
	streams := []*sseStream{e.openEvents(bob.AccessToken), e.openEvents(admin.AccessToken)}
	for _, s := range streams {
		defer s.close()
		if _, ok := s.next(t, "hello"); !ok {
			t.Fatal("no hello")
		}
	}
	if err = e.acc.Revoke(ctx, owner, sh.ID); err != nil {
		t.Fatal(err)
	}
	for _, s := range streams {
		if _, ok := s.next(t, "access.changed"); !ok {
			t.Error("missing everyone event")
		}
	}
	signedNotFoundBody(t, e.do("GET", a.URL, "", nil))
	signedNotFoundBody(t, e.do("GET", *d.URL, "", nil))
	if r := e.do("GET", b.URL, "", nil); r.status != 200 {
		t.Errorf("remaining title access: %d", r.status)
	}
}
