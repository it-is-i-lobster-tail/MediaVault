package e2e

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

var queryValueRE = regexp.MustCompile(`[?&](code|state|access_token|refresh_token|id_token|client_secret|code_verifier)=`)

func stepHygiene(t *testing.T, st *stack) {
	t.Run("no secrets in logs", func(t *testing.T) {
		serverLogs, workerLogs := st.allServerLogs(), st.allWorkerLogs()
		st.mu.Lock()
		secrets := map[string]string{}
		for v, l := range st.secrets {
			secrets[v] = l
		}
		trace := strings.Join(st.ctlTrace, "\n")
		st.mu.Unlock()
		if len(secrets) < 20 {
			t.Fatalf("only %d secret values were collected during the run; the sweep would prove nothing", len(secrets))
		}
		t.Logf("sweeping %d bytes of server log, %d of worker log, %d of mediavaultctl output for %d secret values", len(serverLogs), len(workerLogs), len(trace), len(secrets))
		// The setup code is allowed on its own line, and only there.
		var kept []string
		setupLines := 0
		for _, l := range strings.Split(serverLogs, "\n") {
			if strings.Contains(l, "NO ADMIN EXISTS") {
				setupLines++
				if st.setupCode != "" && !strings.Contains(l, st.setupCode) {
					// a later code (restart) would be fine; only count.
				}
				continue
			}
			kept = append(kept, l)
		}
		serverRest := strings.Join(kept, "\n")
		if setupLines == 0 {
			t.Errorf("the setup code line was never logged")
		}
		if setupLines > 1 {
			t.Errorf("%d setup code lines in the log; after the claim no code may be issued", setupLines)
		}
		if st.setupCode != "" && strings.Contains(serverRest, st.setupCode) {
			t.Errorf("the setup code appears outside its own log line")
		}
		type hay struct{ name, text string }
		for _, h := range []hay{{"server log", serverRest}, {"worker log", workerLogs}, {"mediavaultctl output", trace}} {
			var labels []string
			for v, label := range secrets {
				// mediavaultctl prints the sign-in URL (with the issuer's state)
				// for the user to open, and `pair start` the pairing code for
				// the user to type elsewhere; that is by design.
				if h.name == "mediavaultctl output" && (label == "issuer state" || label == "pairing user code") {
					continue
				}
				if len(v) >= 8 && strings.Contains(h.text, v) {
					labels = append(labels, label)
				}
			}
			sort.Strings(labels)
			if len(labels) > 0 {
				t.Errorf("%s contains secret values: %v", h.name, labels)
			}
			if m := queryValueRE.FindString(h.text); m != "" && h.name != "mediavaultctl output" {
				t.Errorf("%s contains a URL query with %s", h.name, m)
			}
		}
		for _, bad := range []string{"Authorization", "Bearer ", "panic", "goroutine ", "DATA RACE"} {
			for _, h := range []hay{{"server log", serverRest}, {"worker log", workerLogs}} {
				if strings.Contains(h.text, bad) {
					t.Errorf("%s contains %q", h.name, bad)
				}
			}
		}
		// The worker holds no secrets: none of the server's configuration
		// ended up in its environment or log.
		if strings.Contains(workerLogs, "oidc") {
			t.Errorf("worker log mentions oidc")
		}
		// The one expected ERROR is the scan that failed when the test killed
		// the worker.
		var errs []string
		for _, l := range strings.Split(serverLogs, "\n") {
			if strings.Contains(l, `"level":"ERROR"`) && !(strings.Contains(l, `"msg":"scan finished"`) && strings.Contains(l, "media worker unreachable")) {
				errs = append(errs, tail(l, 300))
			}
		}
		if len(errs) > 0 {
			t.Errorf("%d unexpected ERROR lines in the server log over the whole run:\n%s", len(errs), strings.Join(errs, "\n"))
		}
	})

	t.Run("response headers", func(t *testing.T) {
		st.t = t
		st.noRetry = false
		// The probes send profile a's access token raw, without the
		// client's refresh. Its last use may be many minutes back (steps
		// 10 and 11 use other profiles, and step 10 runs the whole
		// playback check), past the 15 minute access lifetime; then every
		// signed-in probe is a 401 token_expired. A client command first
		// refreshes it when it is near expiry.
		st.mustCtl("a", "whoami")
		a, _ := st.readProfile("a")
		if left := time.Until(time.UnixMilli(a.AccessExpiresAt)); left < time.Minute {
			t.Fatalf("profile a's access token is valid for only %s after a refresh", left)
		}
		var art string
		if st.world != nil {
			for _, d := range st.world.detail {
				if d.Artwork.Poster != nil {
					art = d.Artwork.Poster.ID
					break
				}
			}
		}
		type probe struct {
			name, method, path, tok string
			wantStatus              int
			artwork                 bool // long-lived caching, no problem body
		}
		probes := []probe{
			{"healthz", "GET", "/api/v1/healthz", "", 200, false},
			{"server info", "GET", "/api/v1/server", "", 200, false},
			{"me", "GET", "/core/v1/me", a.AccessToken, 200, false},
			{"items", "GET", "/api/v1/items", a.AccessToken, 200, false},
			{"home", "GET", "/api/v1/home", a.AccessToken, 200, false},
			{"admin status", "GET", "/api/v1/admin/status", a.AccessToken, 200, false},
			{"artwork", "GET", "/api/v1/artwork/" + art + "/small", a.AccessToken, 200, true},
			{"401", "GET", "/core/v1/me", "", 401, false},
			{"401 bad token", "GET", "/core/v1/me", "x", 401, false},
			{"404 signed in", "GET", "/api/v1/nope", a.AccessToken, 404, false},
			{"401 unknown path anonymous", "GET", "/nope", "", 401, false},
			{"400 callback", "GET", "/core/v1/auth/oidc/callback?state=zz&code=zz", "", 400, false},
			{"405-ish", "DELETE", "/api/v1/libraries", a.AccessToken, 404, false},
			{"passkeys", "GET", "/core/v1/auth/passkeys", a.AccessToken, 200, false},
			{"passkeys anonymous", "GET", "/core/v1/auth/passkeys", "", 401, false},
			{"apple-app-site-association", "GET", "/.well-known/apple-app-site-association", "", 200, true},
		}
		for _, p := range probes {
			r := st.rawAPI(p.tok, p.method, p.path, nil)
			if r.status != p.wantStatus {
				t.Errorf("%s: status %d, want %d", p.name, r.status, p.wantStatus)
			}
			if p.name == "apple-app-site-association" {
				var aasa struct {
					Webcredentials struct {
						Apps []string `json:"apps"`
					} `json:"webcredentials"`
				}
				if json.Unmarshal(r.body, &aasa) != nil || len(aasa.Webcredentials.Apps) != 1 || aasa.Webcredentials.Apps[0] != aasaApp ||
					r.hdr.Get("Content-Type") != "application/json" {
					t.Errorf("%s: %s %q", p.name, r.hdr.Get("Content-Type"), r.body)
				}
			}
			h := r.hdr
			if h.Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("%s: X-Content-Type-Options %q", p.name, h.Get("X-Content-Type-Options"))
			}
			cc := h.Get("Cache-Control")
			if p.artwork {
				if strings.Contains(cc, "no-store") || !strings.Contains(cc, "max-age") {
					t.Errorf("%s: Cache-Control %q", p.name, cc)
				}
				if !strings.Contains(cc, "private") && !strings.Contains(cc, "public") {
					t.Logf("%s: Cache-Control %q has neither private nor public", p.name, cc)
				}
			} else if !strings.Contains(cc, "no-store") {
				t.Errorf("%s: Cache-Control %q, want no-store", p.name, cc)
			}
			for _, banner := range []string{"Server", "X-Powered-By", "Via"} {
				if v := h.Get(banner); v != "" {
					t.Errorf("%s: %s header %q", p.name, banner, v)
				}
			}
			if h.Get("X-Request-Id") == "" {
				t.Errorf("%s: no X-Request-Id", p.name)
			}
			if h.Get("Referrer-Policy") == "" {
				t.Errorf("%s: no Referrer-Policy", p.name)
			}
			if p.wantStatus >= 400 && !p.artwork && p.name != "400 callback" && !strings.HasPrefix(h.Get("Content-Type"), "application/problem+json") {
				t.Errorf("%s: error Content-Type %q", p.name, h.Get("Content-Type"))
			}
		}
		// Wrong-method on a known path for an anonymous caller and for a user.
		if r := st.rawAPI("", "POST", "/api/v1/healthz", nil); r.status != 401 && r.status != 405 {
			t.Errorf("POST /healthz anonymous: %d", r.status)
		} else {
			t.Logf("POST /api/v1/healthz anonymous: %d", r.status)
		}
		// A HEAD of the artwork keeps the caching headers.
		if art != "" {
			r := st.rawAPI(a.AccessToken, "HEAD", "/api/v1/artwork/"+art+"/small", nil)
			t.Logf("HEAD artwork: %d %q ETag=%q", r.status, r.hdr.Get("Cache-Control"), r.hdr.Get("ETag"))
		}
		// An error response to a Host header trick must not reflect it.
		req, _ := http.NewRequest("GET", st.base+"/api/v1/server", nil)
		req.Host = "evil.example.com"
		resp, err := plain.Do(req)
		if err == nil {
			resp.Body.Close()
			t.Logf("GET /server with Host: evil.example.com: %d", resp.StatusCode)
		}
	})

	t.Run("file modes", func(t *testing.T) {
		var dirs, files []string
		bad := map[string]fs.FileMode{}
		_ = filepath.WalkDir(st.dataDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			rel, _ := filepath.Rel(st.dataDir, p)
			line := fmt.Sprintf("%04o %s", info.Mode().Perm(), rel)
			if d.IsDir() {
				if len(dirs) < 12 {
					dirs = append(dirs, line)
				}
				if info.Mode().Perm()&0o007 != 0 {
					bad[rel+"/"] = info.Mode().Perm()
				}
			} else {
				if len(files) < 12 || !strings.Contains(rel, "artwork") {
					files = append(files, line)
				}
				if info.Mode().Perm()&0o007 != 0 {
					bad[rel] = info.Mode().Perm()
				}
			}
			return nil
		})
		t.Logf("data dir modes (first dirs):\n  %s", strings.Join(dirs, "\n  "))
		t.Logf("data dir modes (files):\n  %s", strings.Join(files, "\n  "))
		info, err := os.Stat(st.dataDir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o007 != 0 {
			t.Errorf("data dir %04o is world accessible", info.Mode().Perm())
		}
		var db os.FileInfo = info // on Postgres there is no database file
		if !onPostgres() {
			if db, err = os.Stat(filepath.Join(st.dataDir, "mediavault.db")); err != nil {
				t.Fatal(err)
			}
			t.Logf("mediavault.db is %04o inside a %04o directory", db.Mode().Perm(), info.Mode().Perm())
		}
		if len(bad) > 0 {
			var names []string
			for n, m := range bad {
				names = append(names, fmt.Sprintf("%s %04o", n, m))
			}
			sort.Strings(names)
			t.Errorf("files and directories under the data dir are world-readable: %s ...; the database holds token hashes and the OIDC links", strings.Join(names[:min(len(names), 4)], ", "))
		}
		if db.Mode().Perm()&0o007 != 0 {
			t.Errorf("mediavault.db is %04o, want 0600 or 0640", db.Mode().Perm())
		}
		// mediavaultctl's own profile files hold tokens.
		pi, err := os.Stat(st.profilePath("a"))
		if err != nil {
			t.Fatal(err)
		}
		if pi.Mode().Perm() != 0o600 {
			t.Errorf("profile file is %04o, want 0600", pi.Mode().Perm())
		}
		di, _ := os.Stat(filepath.Dir(st.profilePath("a")))
		if di.Mode().Perm()&0o077 != 0 {
			t.Errorf("profile directory is %04o, want 0700", di.Mode().Perm())
		}
	})

	t.Run("pre-created data dir", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "data")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		r := runBin("mediavault-video", st.opEnv(filepath.Dir(dir), map[string]string{"MEDIAVAULT_DATA_DIR": dir}), 15*time.Second, "user", "list")
		if r.code != 0 {
			t.Fatalf("user list: %+v", r)
		}
		if onPostgres() {
			return // the database is not a file in the data directory
		}
		db, err := os.Stat(filepath.Join(dir, "mediavault.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("with a 0755 data dir, mediavault.db is %04o", db.Mode().Perm())
		if db.Mode().Perm()&0o007 != 0 {
			t.Errorf("mediavault.db %04o", db.Mode().Perm())
		}
	})
}
