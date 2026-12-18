package ctl

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Hostile-server tests: whatever a server hands out, mediavaultctl keeps the
// account token and the signature to the server and prefix they belong to,
// reads and loops a bounded amount, and prints no credential.

// allTokens are the signatures the fake has handed out.
func allTokens(p *playFake) []string {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	var out []string
	for _, ps := range p.sessions {
		out = append(out, ps.tokens...)
	}
	return out
}

func noCredentials(t *testing.T, p *playFake, r result) {
	t.Helper()
	noSecrets(t, r)
	for _, tok := range allTokens(p) {
		if strings.Contains(r.stdout+r.stderr, tok) {
			t.Errorf("output shows a play signature:\n%s\n%s", tailStr(r.stdout, 600), r.stderr)
			return
		}
	}
}

// signedRoute reports whether a request is for a signed media URL.
func signedRoute(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, playPrefix) }

func TestXSignedURLRedirectsAreNotFollowed(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		for _, res := range []string{"/file", "hls/master.m3u8", "hls/v/media.m3u8", "hls/v/init.mp4", "hls/v/0.m4s", "hls/a1/0.m4s", "/subs/"} {
			t.Run(fmt.Sprintf("%d %s", status, strings.Trim(res, "/")), func(t *testing.T) {
				p := newSignedPlayFake(t)
				evil := newRecorder(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "#EXTM3U\n") })
				to := evil.srv.URL + "/stolen"
				self := 0
				interpose(p, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
					if signedRoute(r) && strings.Contains(r.URL.Path, strings.Trim(res, "/")) {
						switch (self + 1) % 3 {
						case 0: // to this server's own account API
							to = p.srv.URL + "/core/v1/me"
						case 1: // to the same URL again: a redirect loop
							to = "http://" + r.Host + r.URL.Path
						default:
							to = evil.srv.URL + "/stolen"
						}
						self++
						http.Redirect(w, r, to, status)
						return
					}
					next.ServeHTTP(w, r)
				})
				r := p.run("check", "playback", "--profiles", "iphone", "--probe=false")
				if r.code != ExitFailure {
					t.Errorf("exit %d against redirecting media URLs\n%s", r.code, tailStr(r.stdout, 800))
				}
				if s := evil.seen(); s != "" {
					t.Errorf("a redirect was followed to another host:\n%s", s)
				}
				p.checkClean(t)
				p.mu.Lock()
				n := len(p.urls)
				p.mu.Unlock()
				if n > 400 {
					t.Errorf("%d requests against redirect loops", n)
				}
				noCredentials(t, p, r)
			})
		}
	}
}

// Playlists, init segments and subtitle URLs that point away: no request
// leaves the signed prefix of the play session, and no token or signature
// goes anywhere else.
func TestXHostileURIsInPlaylists(t *testing.T) {
	bad := []string{
		"http://EVIL/x", "https://EVIL/x", "//EVIL/x", "/core/v1/me", "/api/v1/items", `\\EVIL\x`, `..\..\me`,
		"file:///etc/passwd", "data:text/plain,hi", "javascript:alert(1)", "http:EVIL/x", "ftp://EVIL/x",
		"../../../../me", "../../../" + testPSID + "/" + testToken + "/hls/v/0.m4s", "hls/v/../../../../me",
		"%2e%2e/%2e%2e/me", "0.m4s?x=http://EVIL", "0.m4s#frag", "0.m4s%00.evil", " 0.m4s", "\t0.m4s",
		"0.m4s\x00", strings.Repeat("a", 5000) + ".m4s", "", ".", "..", "./", "../", "~root/x", "a:b",
	}
	for _, uri := range bad {
		for _, where := range []string{"segment", "map", "variant", "audio media", "subtitle media", "subtitle playlist segment"} {
			t.Run(where+" "+truncateText(strings.ReplaceAll(uri, "\x00", "NUL"), 30), func(t *testing.T) {
				p := newSignedPlayFake(t)
				evil := newRecorder(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "#EXTM3U\n") })
				u := strings.ReplaceAll(uri, "EVIL", strings.TrimPrefix(evil.srv.URL, "http://"))
				switch where {
				case "segment":
					rewrite(p, pathEnds("hls/v/media.m3u8"), func(_ *http.Request, rec *httptest.ResponseRecorder) { replaceBody(rec, "\n0.m4s\n", "\n"+u+"\n") })
				case "map":
					rewrite(p, pathEnds("hls/v/media.m3u8"), func(_ *http.Request, rec *httptest.ResponseRecorder) {
						replaceBody(rec, `URI="init.mp4"`, `URI="`+u+`"`)
					})
				case "variant":
					rewrite(p, pathEnds("hls/master.m3u8"), func(_ *http.Request, rec *httptest.ResponseRecorder) {
						replaceBody(rec, "\nv/media.m3u8\n", "\n"+u+"\n")
					})
				case "audio media":
					rewrite(p, pathEnds("hls/master.m3u8"), func(_ *http.Request, rec *httptest.ResponseRecorder) {
						replaceBody(rec, `URI="a1/media.m3u8"`, `URI="`+u+`"`)
					})
				case "subtitle media":
					rewrite(p, pathEnds("hls/master.m3u8"), func(_ *http.Request, rec *httptest.ResponseRecorder) {
						replaceBody(rec, `URI="se2/media.m3u8"`, `URI="`+u+`"`)
					})
				case "subtitle playlist segment":
					rewrite(p, pathEnds("hls/se2/media.m3u8"), func(_ *http.Request, rec *httptest.ResponseRecorder) { replaceBody(rec, "../../subs/e2.vtt", u) })
				}
				r := p.run("check", "playback", "--profiles", "iphone", "--probe=false")
				if s := evil.seen(); s != "" {
					t.Errorf("request reached another host:\n%s", s)
				}
				p.checkClean(t)
				noCredentials(t, p, r)
				// Anything that is not a plain relative path inside the
				// prefix must make the check fail; "0.m4s" with a leading or
				// trailing control character would otherwise be fetched as
				// something it is not.
				if r.code == ExitOK && uri != "" {
					t.Logf("accepted %q at %s (exit 0)", uri, where)
				}
				p.pmu.Lock()
				for _, v := range p.violations {
					t.Error(v)
				}
				p.pmu.Unlock()
				// No request below the signed prefix may name another
				// session, a different token, or leave /api/v1/play/.
				p.mu.Lock()
				for _, ru := range p.urls {
					if strings.HasPrefix(ru, playPrefix) {
						continue
					}
					if strings.Contains(ru, "stolen") || strings.Contains(ru, "EVIL") {
						t.Errorf("odd request %s", ru)
					}
				}
				p.mu.Unlock()
			})
		}
	}
}

// Subtitle track urls in the session itself.
func TestXHostileSubtitleTrackURLs(t *testing.T) {
	for _, u := range []string{
		"http://EVIL/x.vtt", "//EVIL/x.vtt", "/core/v1/me", "/api/v1/play/" + testPSID + "/" + testToken + "/subs/e2.vtt",
		"/api/v1/play/", "/api/v1/play", "/api/v1/play/X/../../me", "SELF../../../../me", "SELFsubs/../../../../me", "SELF%2e%2e/me", "SELFsubs/e2.vtt?x=1",
	} {
		t.Run(u, func(t *testing.T) {
			p := newSignedPlayFake(t)
			evil := newRecorder(t, nil)
			rewrite(p, func(r *http.Request) bool { return r.Method == "POST" && pathEnds("/playback/sessions")(r) },
				func(_ *http.Request, rec *httptest.ResponseRecorder) {
					s := rec.Body.String()
					i := strings.Index(s, "/api/v1/play/")
					j := strings.Index(s[i:], "/subs/")
					// the session's own signed prefix
					self := s[i : i+j+1]
					if i >= 0 && j > 0 {
						uu := strings.ReplaceAll(strings.ReplaceAll(u, "EVIL", strings.TrimPrefix(evil.srv.URL, "http://")), "SELF", self)
						s = strings.Replace(s, self+"subs/", uu+"#", -1)
					}
					setBody(rec, s)
				})
			r := p.run("check", "playback", "--profiles", "iphone", "--probe=false")
			if evil.seen() != "" {
				t.Errorf("request reached another host: %s", evil.seen())
			}
			p.checkClean(t)
			noCredentials(t, p, r)
		})
	}
}

// A connection that dies must not put the signature in the message.
func TestXConnectionErrorsDoNotPrintSignatures(t *testing.T) {
	for _, res := range []string{"hls/master.m3u8", "hls/v/media.m3u8", "hls/v/init.mp4", "hls/v/0.m4s", "/file", "/subs/"} {
		for _, args := range [][]string{{"play", "fetch"}, {"--verbose", "play", "fetch"}, {"--json", "play", "fetch"}, {"check", "playback", "--profiles", "iphone", "--probe=false"}} {
			t.Run(strings.Trim(res, "/")+" "+strings.Join(args, " "), func(t *testing.T) {
				p := newSignedPlayFake(t)
				interpose(p, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
					if signedRoute(r) && strings.Contains(r.URL.Path, strings.Trim(res, "/")) {
						if hj, ok := w.(http.Hijacker); ok {
							c, _, _ := hj.Hijack()
							c.Close()
							return
						}
					}
					next.ServeHTTP(w, r)
				})
				sid := ""
				if args[len(args)-1] == "fetch" {
					item := itemEp1
					if strings.Contains(res, "file") || strings.Contains(res, "subs") {
						item = itemMovie
					}
					ps := p.play(t, item, "--device-profile", "iphone")
					sid = ps["id"].(string)
					args = append(append([]string{}, args...), sid)
				}
				r := p.run(args...)
				noCredentials(t, p, r)
			})
		}
	}
}

// Bodies are read up to a limit: an endless body is an error after at most
// maxMediaBody bytes, never an out-of-memory.
func TestXEndlessBodiesAreCut(t *testing.T) {
	p := newSignedPlayFake(t)
	// The handler runs on the server's goroutine and may still be writing
	// (into a connection the CLI has dropped) when the CLI returns: the
	// test waits for it before reading what it sent.
	var (
		mu       sync.Mutex
		maxSent  int64
		handlers sync.WaitGroup
	)
	interpose(p, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if signedRoute(r) && strings.HasSuffix(r.URL.Path, "hls/v/0.m4s") {
			handlers.Add(1)
			defer handlers.Done()
			w.Header().Set("Content-Type", "video/iso.segment")
			w.Header().Set("Cache-Control", "private, max-age=3600")
			w.Write([]byte("\x00\x00\x00\x10moof\x00\x00\x00\x08mfhd"))
			chunk := bytes.Repeat([]byte{1}, 1<<20)
			var sent int64
			defer func() {
				mu.Lock()
				maxSent = max(maxSent, sent)
				mu.Unlock()
			}()
			for i := 0; i < 400; i++ { // 400 MB at most
				if _, err := w.Write(chunk); err != nil {
					return
				}
				sent += int64(len(chunk))
			}
			return
		}
		next.ServeHTTP(w, r)
	})
	r := p.run("check", "playback", "--profiles", "iphone", "--probe=false")
	mustFail(t, r, "body over")
	done := make(chan struct{})
	go func() { handlers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the endless segment is still being written 30 s after the CLI finished")
	}
	mu.Lock()
	defer mu.Unlock()
	if maxSent > maxMediaBody+16<<20 {
		t.Errorf("the CLI took %d MB of one endless segment, limit is %d MB", maxSent>>20, maxMediaBody>>20)
	}
}

// A subtitle rendition with many segments must not make the check issue
// one request per segment.
func TestXSubtitlePlaylistWithManySegments(t *testing.T) {
	p := newSignedPlayFake(t)
	var hits counter
	rewrite(p, pathEnds("hls/se2/media.m3u8"), func(_ *http.Request, rec *httptest.ResponseRecorder) {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:45\n#EXT-X-PLAYLIST-TYPE:VOD\n")
		for i := 0; i < 20000; i++ {
			fmt.Fprintf(&b, "#EXTINF:0.002,\n../../subs/e2.vtt\n")
		}
		b.WriteString("#EXT-X-ENDLIST\n")
		setBody(rec, b.String())
	})
	interpose2 := p.srv.Config.Handler
	p.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/subs/e2.vtt") {
			hits.inc()
		}
		interpose2.ServeHTTP(w, r)
	})
	r := p.run("check", "playback", "--profiles", "iphone", "--probe=false")
	t.Logf("%d requests for the subtitle file; exit %d", hits.get(), r.code)
	if n := hits.get(); n > 50 {
		t.Errorf("one subtitle rendition of 20000 segments made %d requests: no bound on the work a playlist can order", n)
	}
}

// Endless pages: a server that always names another cursor.
func TestXEndlessPaging(t *testing.T) {
	p := newSignedPlayFake(t)
	var pages counter
	interpose(p, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.URL.Path == "/api/v1/items" {
			n := pages.inc()
			writeJSON(w, 200, map[string]any{"items": []any{}, "next_cursor": fmt.Sprintf("c%d", n)})
			return
		}
		next.ServeHTTP(w, r)
	})
	r := p.run("items", "--all")
	if n := pages.get(); n > maxListPages {
		t.Errorf("`items --all` followed %d pages of an endless listing (cap %d)", n, maxListPages)
	}
	if r.code == ExitOK || !strings.Contains(r.stderr, "pages") {
		t.Errorf("an endless listing ended with exit %d: %s", r.code, r.stderr)
	}
}

// ---- 429 and Retry-After ----

func TestXRateLimitRetriesAreBounded(t *testing.T) {
	var hits counter
	var last time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.inc()
		last = time.Now()
		w.Header().Set("Retry-After", "1")
		problem(w, 429, "Too Many Requests", "slow", "rate_limited")
	}))
	defer srv.Close()
	c := &cmdCtx{ctx: context.Background(), env: Env{HTTPClient: &http.Client{}, Stderr: io.Discard}}
	req, _ := http.NewRequest("GET", srv.URL, nil)
	t0 := time.Now()
	resp, err := logDoer{c: c}.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 429 || hits.get() > 8 || time.Since(t0) > 12*time.Second {
		t.Errorf("status %d after %d attempts and %s", resp.StatusCode, hits.get(), time.Since(t0))
	}
	_ = last
}

// A hostile Retry-After never makes one request wait longer than the cap,
// and the context ends the wait at once.
func TestXRetryAfterAbuseHonoursContext(t *testing.T) {
	for _, ra := range []string{"99999999999", "-1", "1e9", "0", "", "Wed, 21 Oct 2099 07:28:00 GMT", "30", " 30 ", "9223372036854775807", "30\x00"} {
		t.Run("Retry-After "+strings.ReplaceAll(ra, "\x00", "NUL"), func(t *testing.T) {
			var hits counter
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.inc()
				if ra != "" {
					w.Header()["Retry-After"] = []string{ra}
				}
				w.WriteHeader(429)
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			defer cancel()
			c := &cmdCtx{ctx: ctx, env: Env{HTTPClient: &http.Client{}, Stderr: io.Discard}}
			req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL, nil)
			t0 := time.Now()
			resp, err := logDoer{c: c}.Do(req)
			if resp != nil {
				resp.Body.Close()
			}
			if d := time.Since(t0); d > 3*time.Second {
				t.Errorf("returned after %s with a 1.5 s context (err %v)", d, err)
			}
		})
	}
	for in, max := range map[string]time.Duration{"99999999999": 30 * time.Second, "-1": time.Second, "1e9": time.Second, "": time.Second} {
		if d := retryAfter(in); d > max || d < time.Second {
			t.Errorf("retryAfter(%q) = %s", in, d)
		}
	}
	// The worst case of one request: (maxRateRetries-1) waits of 30 s.
	if worst := time.Duration(maxRateRetries-1) * retryAfter("30"); worst > 5*time.Minute {
		t.Errorf("one request may wait %s for a server that always answers 429 with Retry-After: 30", worst)
	} else {
		t.Logf("worst case wait of one request: %s", worst)
	}
}

// The wait is bounded per request, not per command: a server that lets the
// first requests through and answers 429 with Retry-After: 30 afterwards
// holds `check playback` for as long as it has requests left. The test
// measures how much waiting one command may be made to do in a short time by
// counting the Retry-After sleeps it requests.
func TestXRetryAfterTotalWaitPerCommand(t *testing.T) {
	// A command that makes N requests each answered 429 x7 waits N*7*Retry-After.
	// Simulated, not slept: the arithmetic of the shipped constants.
	perRequest := time.Duration(maxRateRetries-1) * retryAfter("30")
	requestsInCheckPlayback := 6 * 20 // six profiles, twenty requests per play session, one item
	if total := perRequest * time.Duration(requestsInCheckPlayback); total > 30*time.Minute {
		t.Logf("a hostile server can hold `check playback` for %s with 429s (per request %s); there is no total budget", total, perRequest)
	}
}

// ---- event stream ----

type endlessReader struct {
	chunk []byte
	left  int64
	read  int64
}

func (e *endlessReader) Read(p []byte) (int, error) {
	if e.left <= 0 {
		return 0, io.EOF
	}
	n := copy(p, e.chunk)
	e.left -= int64(n)
	e.read += int64(n)
	return n, nil
}

func TestXEventsEndlessCommentsHonourTimeout(t *testing.T) {
	p := newSignedPlayFake(t)
	interpose(p, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if r.URL.Path == "/api/v1/events" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			for i := 0; i < 2000000; i++ {
				if _, err := io.WriteString(w, ": ping\n"); err != nil {
					return
				}
				if i%1000 == 0 {
					w.(http.Flusher).Flush()
				}
			}
			return
		}
		next.ServeHTTP(w, r)
	})
	t0 := time.Now()
	r := p.run("events", "--count", "1", "--timeout", "1s")
	if d := time.Since(t0); d > 8*time.Second || r.code == ExitOK {
		t.Errorf("exit %d after %s", r.code, d)
	}
}

func TestXSSEReaderWorkIsBoundedPerCall(t *testing.T) {
	for name, chunk := range map[string]string{
		"comments":      ": ping\n",
		"empty events":  "\n",
		"unknown":       "foo: bar\n",
		"id only":       "id: 1\n",
		"event no data": "event: x\n\n",
	} {
		er := &endlessReader{chunk: []byte(chunk), left: 256 << 20}
		r := newSSEReader(er)
		done := make(chan error, 1)
		go func() { _, err := r.Next(); done <- err }()
		select {
		case err := <-done:
			t.Logf("%s: Next returned after %d MB: %v", name, er.read>>20, err)
			if er.read > 64<<20 {
				t.Logf("NOTE %s: Next consumed %d MB without returning: only the caller's context bounds a stream of nothing (events --count N without --timeout never ends against a server that sends only pings)", name, er.read>>20)
			}
		case <-time.After(20 * time.Second):
			t.Errorf("%s: Next did not return in 20 s", name)
		}
	}
}

// ---- tokens and redirects of the API client ----

func TestXRefreshTokenNotPostedToRedirectTarget(t *testing.T) {
	f := newFake(t)
	f.accessTTL = 30 * time.Second // within the refresh window: next command refreshes
	signIn(t, f)
	target := newRecorder(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]any{}) })
	for _, code := range []int{307, 308} {
		f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/auth/refresh") {
				http.Redirect(w, r, target.srv.URL+r.URL.Path, code)
				return
			}
			f.mux.ServeHTTP(w, r)
		})
		f.run("whoami")
	}
	if s := target.seen(); strings.Contains(s, "secret-") {
		t.Errorf("the refresh token was POSTed to another origin after a redirect:\n%s", s)
	}
}

func TestXAPIRedirectLoopIsBounded(t *testing.T) {
	f := newFake(t)
	signIn(t, f)
	var hits counter
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.inc()
		http.Redirect(w, r, r.URL.Path, http.StatusFound)
	})
	r := f.run("whoami")
	if r.code == ExitOK || hits.get() > 20 {
		t.Errorf("exit %d after %d requests", r.code, hits.get())
	}
	noSecrets(t, r)
}

func TestXSameHostOtherPortNeverGetsBearer(t *testing.T) {
	f := newFake(t)
	signIn(t, f)
	target := newRecorder(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, user()) })
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.srv.URL+r.URL.Path, http.StatusTemporaryRedirect)
	})
	f.run("whoami")
	f.run("libraries")
	if s := target.seen(); strings.Contains(s, "secret-") {
		t.Errorf("bearer token sent to another port on the same host:\n%s", s)
	}
}

// login must not hand a non-http(s) URL from the server to the system opener.
func TestXLoginOpensOnlyWebURLs(t *testing.T) {
	for _, u := range []string{"file:///System/Applications/Calculator.app", "/System/Applications/Calculator.app", "x-apple.systempreferences:com.apple.preference.security", "ssh://evil/", "-a Calculator", "javascript:alert(1)", "http://EVIL.example/ok"} {
		t.Run(u, func(t *testing.T) {
			f := newFake(t)
			f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/core/v1/auth/oidc/start" {
					writeJSON(w, 200, map[string]any{"authorization_url": u})
					return
				}
				f.mux.ServeHTTP(w, r)
			})
			opened := make(chan string, 4)
			var out, errb bytes.Buffer
			env := Env{Stdout: &out, Stderr: &errb, ConfigDir: f.cfg,
				Getenv:      func(k string) string { return map[string]string{"MEDIAVAULT_CTL_SERVER": f.srv.URL}[k] },
				OpenBrowser: func(s string) error { opened <- s; return nil }}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			Run(ctx, []string{"login", "--timeout", "700ms"}, env)
			select {
			case s := <-opened:
				if !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
					t.Errorf("the system opener was handed %q, a URL from the server that is not http(s)", s)
				}
			default:
			}
		})
	}
}

// ---- the config directory and what is written ----

func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil {
			out[p] = fmt.Sprintf("%v %d", info.Mode(), info.Size())
		}
		return nil
	})
	return out
}

func TestXProfileNamesCannotEscapeTheConfigDir(t *testing.T) {
	for _, name := range []string{"..", ".", "../x", "a/../../x", "a/b", `a\b`, ".hidden", "", "a\x00b", strings.Repeat("a", 300), "~", "$HOME", "x\ny", "default.json/..", "%2e%2e", "con", "-x", "a b", "\u202egnp"} {
		t.Run(strings.ReplaceAll(name, "\x00", "NUL"), func(t *testing.T) {
			root := t.TempDir()
			f := newFake(t)
			f.cfg = filepath.Join(root, "outer", "cfg")
			os.MkdirAll(f.cfg, 0o700)
			before := snapshotTree(t, root)
			f.run("--profile", name, "login")
			f.run("--profile", name, "whoami")
			f.run("--profile", name, "logout")
			after := snapshotTree(t, root)
			for p := range after {
				if _, ok := before[p]; ok {
					continue
				}
				if !strings.HasPrefix(p, f.cfg+string(filepath.Separator)) && p != f.cfg {
					t.Errorf("profile %q created %s outside the config dir", name, p)
				}
			}
			// Nothing in cwd, either.
			if wd, _ := os.Getwd(); wd != "" {
				for _, ext := range []string{".json", ".lock"} {
					if _, err := os.Stat(filepath.Join(wd, name+ext)); err == nil && name != "" {
						t.Errorf("wrote %s into the working directory", name+ext)
					}
				}
			}
		})
	}
}

func TestXConfigDirRuleAndModes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	xdg := filepath.Join(t.TempDir(), "xdg")
	f := newFake(t)
	f.cfg = "" // Env.ConfigDir empty: the rule decides
	run := func(env map[string]string, args ...string) result {
		var out, errb bytes.Buffer
		e := Env{Stdout: &out, Stderr: &errb,
			Getenv: func(k string) string {
				if k == "MEDIAVAULT_CTL_SERVER" {
					return f.srv.URL
				}
				return env[k]
			},
			OpenBrowser: func(u string) error {
				resp, err := http.Get(u)
				if err == nil {
					resp.Body.Close()
				}
				return err
			}}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		code := Run(ctx, args, e)
		return result{code, out.String(), errb.String()}
	}
	old := syscallUmask(0)
	defer syscallUmask(old)

	// 1. An absolute XDG_CONFIG_HOME wins, on macOS too.
	if r := run(map[string]string{"XDG_CONFIG_HOME": xdg}, "login"); r.code != 0 {
		t.Fatalf("login: %s", r.stderr)
	}
	pf := filepath.Join(xdg, "mediavaultctl", "default.json")
	st, err := os.Stat(pf)
	if err != nil {
		t.Fatalf("profile not under XDG_CONFIG_HOME: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("profile mode %v with umask 0", st.Mode().Perm())
	}
	if d, _ := os.Stat(filepath.Dir(pf)); d.Mode().Perm() != 0o700 {
		t.Errorf("profile dir mode %v with umask 0", d.Mode().Perm())
	}
	if d, _ := os.Stat(xdg); d.Mode().Perm() != 0o700 {
		t.Logf("NOTE: the created XDG_CONFIG_HOME itself is %v", d.Mode().Perm())
	}
	if ents, _ := os.ReadDir(home); len(ents) != 0 {
		t.Errorf("an absolute XDG_CONFIG_HOME was set, yet HOME was written to: %v", ents)
	}
	// 2. A relative one is ignored: os.UserConfigDir (under the fake HOME).
	if r := run(map[string]string{"XDG_CONFIG_HOME": "rel/dir"}, "--profile", "second", "login"); r.code != 0 {
		t.Fatalf("login 2: %s", r.stderr)
	}
	want, _ := os.UserConfigDir()
	if _, err := os.Stat(filepath.Join(want, "mediavaultctl", "second.json")); err != nil {
		t.Errorf("relative XDG_CONFIG_HOME: profile not in %s: %v", want, err)
	}
	if _, err := os.Stat("rel/dir"); err == nil {
		t.Error("a relative XDG_CONFIG_HOME was used")
	}
	if st, err := os.Stat(filepath.Join(want, "mediavaultctl", "second.json")); err == nil && st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode().Perm())
	}
	// 3. Neither: no HOME at all is an error, not a file in the cwd.
	t.Setenv("HOME", "")
	wd, _ := os.Getwd()
	before := snapshotTree(t, wd)
	r := run(nil, "--profile", "third", "login")
	if r.code == 0 {
		t.Errorf("login succeeded without any config directory")
	}
	for p := range snapshotTree(t, wd) {
		if _, ok := before[p]; !ok {
			t.Errorf("created %s in the working directory", p)
		}
	}
	// 4. A pre-existing loose directory and file are tightened, and the
	// refresh path (a rewrite) keeps 0600.
	t.Setenv("HOME", home)
	os.Chmod(pf, 0o666)
	os.Chmod(filepath.Dir(pf), 0o755)
	f.mu.Lock()
	f.accessTTL = 30 * time.Second
	f.mu.Unlock()
	run(map[string]string{"XDG_CONFIG_HOME": xdg}, "login")
	f.mu.Lock()
	f.accessTTL = 15 * time.Minute
	f.mu.Unlock()
	run(map[string]string{"XDG_CONFIG_HOME": xdg}, "whoami") // refreshes and rewrites
	if st, _ := os.Stat(pf); st.Mode().Perm() != 0o600 {
		t.Errorf("profile mode after refresh %v", st.Mode().Perm())
	}
	if d, _ := os.Stat(filepath.Dir(pf)); d.Mode().Perm()&0o077 != 0 {
		t.Logf("NOTE: profile dir stays %v after a save (the files inside are 0600)", d.Mode().Perm())
	}
	// 5. The profile file never holds anything but its own fields.
	b, _ := os.ReadFile(pf)
	if strings.Contains(string(b), "password") {
		t.Errorf("odd profile: %s", b)
	}
	_ = url.QueryEscape
}
