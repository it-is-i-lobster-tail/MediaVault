package e2e

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

type cmdOut struct {
	code     int
	out, err string
	timedOut bool
}

// runBin runs one of the binaries with exactly the given environment.
func runBin(name string, env []string, d time.Duration, args ...string) cmdOut {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(binDir, name), args...)
	cmd.Env = env
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	res := cmdOut{out: o.String(), err: e.String()}
	if ctx.Err() != nil {
		res.timedOut = true
	}
	if ee, ok := err.(*exec.ExitError); ok {
		res.code = ee.ExitCode()
	} else if err != nil {
		res.code = -1
	}
	return res
}

var stackTraceRE = regexp.MustCompile(`goroutine \d+|panic:|\.go:\d+|runtime\.|0x[0-9a-f]{6,}`)

func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

// opEnv is a working server environment (without the OIDC issuer, which the
// start-up checks do not need) with overrides.
func (st *stack) opEnv(tmp string, over map[string]string) []string {
	m := map[string]string{
		"MEDIAVAULT_DATA_DIR":    filepath.Join(tmp, "data"),
		"MEDIAVAULT_KEY_FILE":    st.keyFile,
		"MEDIAVAULT_STORE":       "fs",
		"MEDIAVAULT_STORE_DIR":   filepath.Join(tmp, "store"),
		"MEDIAVAULT_LISTEN":      "127.0.0.1:0",
		"MEDIAVAULT_MEDIA_ROOTS": "fx=" + fxDir,
	}
	for k, v := range over {
		if v == "-" {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	env := baseEnv(tmp)
	for k, v := range m {
		env = append(env, k+"="+v)
	}
	return env
}

func stepOperatorErrors(t *testing.T, st *stack) {
	tmp := t.TempDir()
	secretLiteral := "literal-secret-" + randHex(8)
	fileSecret := "file-secret-" + randHex(8)
	goodSecret := filepath.Join(tmp, "secret-ok")
	_ = os.WriteFile(goodSecret, []byte(fileSecret+"\n"), 0o600)
	emptySecret := filepath.Join(tmp, "secret-empty")
	_ = os.WriteFile(emptySecret, []byte("\n"), 0o600)
	noRead := filepath.Join(tmp, "secret-noread")
	_ = os.WriteFile(noRead, []byte(fileSecret), 0o000)
	wideStore := filepath.Join(tmp, "store-wide")
	_ = os.Mkdir(wideStore, 0o700)
	_ = os.Chmod(wideStore, 0o770)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	oidc := map[string]string{"MEDIAVAULT_OIDC_ISSUER": st.issuer.URL, "MEDIAVAULT_OIDC_CLIENT_ID": "mediavault", "MEDIAVAULT_PUBLIC_URL": "http://127.0.0.1:1"}
	smtp := func(extra map[string]string) map[string]string {
		m := map[string]string{"MEDIAVAULT_SMTP_ADDR": "127.0.0.1:1", "MEDIAVAULT_SMTP_FROM": "mediavault@example.com"}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	with := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range oidc {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	cases := []struct {
		name  string
		over  map[string]string
		want  string // variable that must be named
		skip  bool
		noSec []string // strings that must not be echoed
	}{
		{name: "missing data dir", over: map[string]string{"MEDIAVAULT_DATA_DIR": "-"}, want: "MEDIAVAULT_DATA_DIR"},
		{name: "relative data dir", over: map[string]string{"MEDIAVAULT_DATA_DIR": "data"}, want: "MEDIAVAULT_DATA_DIR"},
		{name: "roots without =", over: map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "films"}, want: "MEDIAVAULT_MEDIA_ROOTS"},
		{name: "roots relative path", over: map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "films=media/films"}, want: "MEDIAVAULT_MEDIA_ROOTS"},
		{name: "roots bad name", over: map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "Films=/tmp"}, want: "MEDIAVAULT_MEDIA_ROOTS"},
		{name: "roots duplicate", over: map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/tmp,a=/var"}, want: "MEDIAVAULT_MEDIA_ROOTS"},
		{name: "roots not clean", over: map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/tmp/../etc"}, want: "MEDIAVAULT_MEDIA_ROOTS"},
		{name: "root directory missing", over: map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "gone=/no/such/dir"}, want: "MEDIAVAULT_MEDIA_ROOTS"},
		{name: "secret file missing", over: with(map[string]string{"MEDIAVAULT_OIDC_CLIENT_SECRET_FILE": filepath.Join(tmp, "nope")}), want: "MEDIAVAULT_OIDC_CLIENT_SECRET_FILE"},
		{name: "secret file is a directory", over: with(map[string]string{"MEDIAVAULT_OIDC_CLIENT_SECRET_FILE": tmp}), want: "MEDIAVAULT_OIDC_CLIENT_SECRET_FILE"},
		{name: "secret file empty", over: with(map[string]string{"MEDIAVAULT_OIDC_CLIENT_SECRET_FILE": emptySecret}), want: "MEDIAVAULT_OIDC_CLIENT_SECRET_FILE"},
		{name: "secret file unreadable", over: with(map[string]string{"MEDIAVAULT_OIDC_CLIENT_SECRET_FILE": noRead}), want: "MEDIAVAULT_OIDC_CLIENT_SECRET_FILE", skip: os.Geteuid() == 0, noSec: []string{fileSecret}},
		{name: "secret in the variable itself", over: with(map[string]string{"MEDIAVAULT_OIDC_CLIENT_SECRET": secretLiteral, "MEDIAVAULT_OIDC_CLIENT_SECRET_FILE": goodSecret}), want: "MEDIAVAULT_OIDC_CLIENT_SECRET", noSec: []string{secretLiteral, fileSecret}},
		{name: "public url plain http", over: with(map[string]string{"MEDIAVAULT_PUBLIC_URL": "http://media.example.com"}), want: "MEDIAVAULT_PUBLIC_URL", noSec: []string{fileSecret}},
		{name: "public url not a url", over: with(map[string]string{"MEDIAVAULT_PUBLIC_URL": "not a url"}), want: "MEDIAVAULT_PUBLIC_URL"},
		{name: "public url with query", over: with(map[string]string{"MEDIAVAULT_PUBLIC_URL": "https://x.example/?a=b"}), want: "MEDIAVAULT_PUBLIC_URL"},
		{name: "public url missing with issuer", over: with(map[string]string{"MEDIAVAULT_PUBLIC_URL": "-"}), want: "MEDIAVAULT_PUBLIC_URL"},
		{name: "issuer without client id", over: with(map[string]string{"MEDIAVAULT_OIDC_CLIENT_ID": "-"}), want: "MEDIAVAULT_OIDC_CLIENT_ID"},
		{name: "issuer plain http remote", over: with(map[string]string{"MEDIAVAULT_OIDC_ISSUER": "http://id.example.com"}), want: "MEDIAVAULT_OIDC_ISSUER"},
		{name: "bad log level", over: map[string]string{"MEDIAVAULT_LOG_LEVEL": "loud"}, want: "MEDIAVAULT_LOG_LEVEL"},
		{name: "bad trusted proxies", over: map[string]string{"MEDIAVAULT_TRUSTED_PROXIES": "10.0.0.0/33"}, want: "MEDIAVAULT_TRUSTED_PROXIES"},
		{name: "bad worker url", over: map[string]string{"MEDIAVAULT_MEDIA_URL": "ftp://worker"}, want: "MEDIAVAULT_MEDIA_URL"},
		{name: "bad redirect", over: map[string]string{"MEDIAVAULT_OIDC_REDIRECTS": "http://evil.example.com/cb"}, want: "MEDIAVAULT_OIDC_REDIRECTS"},
		{name: "port in use", over: map[string]string{"MEDIAVAULT_LISTEN": busy.Addr().String()}, want: "MEDIAVAULT_LISTEN"},
		{name: "listen address malformed", over: map[string]string{"MEDIAVAULT_LISTEN": "not-an-address"}, want: "MEDIAVAULT_LISTEN"},
		{name: "smtp address malformed", over: smtp(map[string]string{"MEDIAVAULT_SMTP_ADDR": "mail.example.com"}), want: "MEDIAVAULT_SMTP_ADDR"},
		{name: "smtp plain text", over: smtp(map[string]string{"MEDIAVAULT_SMTP_TLS": "none"}), want: "MEDIAVAULT_SMTP_TLS"},
		{name: "smtp without from", over: smtp(map[string]string{"MEDIAVAULT_SMTP_FROM": "-"}), want: "MEDIAVAULT_SMTP_FROM"},
		{name: "smtp from with a line break", over: smtp(map[string]string{"MEDIAVAULT_SMTP_FROM": "a@example.com\r\nBcc: x@example.com"}), want: "MEDIAVAULT_SMTP_FROM"},
		{name: "smtp from without address", over: map[string]string{"MEDIAVAULT_SMTP_FROM": "a@example.com"}, want: "MEDIAVAULT_SMTP_FROM"},
		{name: "smtp password in the variable itself", over: smtp(map[string]string{"MEDIAVAULT_SMTP_PASSWORD": secretLiteral}), want: "MEDIAVAULT_SMTP_PASSWORD", noSec: []string{secretLiteral}},
		{name: "smtp username without password", over: smtp(map[string]string{"MEDIAVAULT_SMTP_USERNAME": "u"}), want: "MEDIAVAULT_SMTP_USERNAME"},
		{name: "smtp ca file relative", over: smtp(map[string]string{"MEDIAVAULT_SMTP_CA_FILE": "ca.pem"}), want: "MEDIAVAULT_SMTP_CA_FILE"},
		{name: "no key file", over: map[string]string{"MEDIAVAULT_KEY_FILE": "-"}, want: "MEDIAVAULT_KEY_FILE: required"},
		{name: "no store", over: map[string]string{"MEDIAVAULT_STORE": "-"}, want: "MEDIAVAULT_STORE: required"},
		{name: "store dir group-writable", over: map[string]string{"MEDIAVAULT_STORE_DIR": wideStore}, want: "MEDIAVAULT_STORE_DIR"},
		{name: "s3 without its settings", over: map[string]string{"MEDIAVAULT_STORE": "s3", "MEDIAVAULT_STORE_DIR": "-"}, want: "MEDIAVAULT_S3_SECRET_KEY_FILE"},
		{name: "apple app id malformed", over: map[string]string{"MEDIAVAULT_APPLE_APP_IDS": "app.mediavault.test"}, want: "MEDIAVAULT_APPLE_APP_IDS"},
		{name: "watch mode unknown", over: map[string]string{"MEDIAVAULT_VIDEO_WATCH": "inotify"}, want: "MEDIAVAULT_VIDEO_WATCH"},
		{name: "watch poll interval too short", over: map[string]string{"MEDIAVAULT_VIDEO_WATCH_POLL_INTERVAL": "10ms"}, want: "MEDIAVAULT_VIDEO_WATCH_POLL_INTERVAL"},
		{name: "watch quiet too long", over: map[string]string{"MEDIAVAULT_VIDEO_WATCH_QUIET": "2h"}, want: "MEDIAVAULT_VIDEO_WATCH_QUIET"},
		{name: "watch max dirs negative", over: map[string]string{"MEDIAVAULT_VIDEO_WATCH_MAX_DIRS": "-1"}, want: "MEDIAVAULT_VIDEO_WATCH_MAX_DIRS"},
		{name: "scan interval too short", over: map[string]string{"MEDIAVAULT_VIDEO_SCAN_INTERVAL": "5s"}, want: "MEDIAVAULT_VIDEO_SCAN_INTERVAL"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.skip {
				t.Skip("running as root: file modes do not apply")
			}
			dir := t.TempDir()
			r := runBin("mediavault-video", st.opEnv(dir, c.over), 4*time.Second, "serve")
			if r.timedOut {
				t.Fatalf("mediavault-video serve kept running with a bad configuration:\nstderr: %s", tail(r.err, 600))
			}
			if r.code == 0 {
				t.Fatalf("mediavault-video serve exited 0 with a bad configuration")
			}
			all := r.out + r.err
			t.Logf("exit %d, %d line(s): %s", r.code, len(lines(r.err)), strings.ReplaceAll(strings.TrimSpace(r.err), "\n", " | "))
			if !strings.Contains(all, c.want) {
				t.Errorf("the message does not name %s", c.want)
			}
			if stackTraceRE.MatchString(all) {
				t.Errorf("stack trace or panic in the output:\n%s", all)
			}
			for _, s := range c.noSec {
				if strings.Contains(all, s) {
					t.Errorf("the output echoes a secret")
				}
			}
		})
	}

	t.Run("configuration error is one line", func(t *testing.T) {
		r := runBin("mediavault-video", st.opEnv(t.TempDir(), map[string]string{"MEDIAVAULT_DATA_DIR": "-"}), 8*time.Second, "serve")
		if len(lines(r.err)) != 1 {
			t.Errorf("want one line, got %q", r.err)
		}
	})

	t.Run("one bad public URL gives one error", func(t *testing.T) {
		r := runBin("mediavault-video", st.opEnv(t.TempDir(), with(map[string]string{"MEDIAVAULT_PUBLIC_URL": "http://media.example.com"})), 8*time.Second, "serve")
		if n := strings.Count(r.err, "MEDIAVAULT_PUBLIC_URL"); n != 1 {
			t.Errorf("%d reports for one bad variable: %q", n, r.err)
		}
	})

	t.Run("worker configuration errors", func(t *testing.T) {
		// The scratch is a directory of the test's, which is rarely a
		// tmpfs: every case but the one about that rule carries the
		// override the harness's worker has, so it reaches its own error.
		scratch := filepath.Join(tmp, "worker-scratch")
		if err := os.MkdirAll(scratch, 0o700); err != nil {
			t.Fatal(err)
		}
		fx := "fx=" + fxDir
		for _, c := range []struct {
			name   string
			env    map[string]string
			want   []string
			onDisk bool // started without MEDIAVAULT_MEDIA_SCRATCH_ON_DISK
		}{
			{name: "no roots", env: map[string]string{}, want: []string{"MEDIAVAULT_MEDIA_ROOTS"}},
			{name: "bad roots", env: map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "x"}, want: []string{"MEDIAVAULT_MEDIA_ROOTS"}},
			{name: "bad concurrency", env: map[string]string{"MEDIAVAULT_MEDIA_ROOTS": fx, "MEDIAVAULT_MEDIA_MAX_CONCURRENT": "zero"}, want: []string{"MEDIAVAULT_MEDIA_MAX_CONCURRENT"}},
			{name: "port in use", env: map[string]string{"MEDIAVAULT_MEDIA_ROOTS": fx, "MEDIAVAULT_MEDIA_LISTEN": busy.Addr().String()}, want: []string{"MEDIAVAULT_MEDIA_LISTEN"}},
			{name: "ffmpeg missing", env: map[string]string{"MEDIAVAULT_MEDIA_ROOTS": fx, "MEDIAVAULT_MEDIA_FFMPEG": "/no/such/ffmpeg"}, want: []string{"MEDIAVAULT_MEDIA_FFMPEG"}},
			{name: "ffprobe missing", env: map[string]string{"MEDIAVAULT_MEDIA_ROOTS": fx, "MEDIAVAULT_MEDIA_FFPROBE": "/no/such/ffprobe"}, want: []string{"MEDIAVAULT_MEDIA_FFPROBE"}},
			{name: "scratch on disk", env: map[string]string{"MEDIAVAULT_MEDIA_ROOTS": fx}, want: []string{"MEDIAVAULT_MEDIA_SCRATCH:", "MEDIAVAULT_MEDIA_SCRATCH_ON_DISK"}, onDisk: true},
		} {
			t.Run(c.name, func(t *testing.T) {
				if c.onDisk && onTmpfs(scratch) {
					t.Skip("environment: the test's temporary directory is a tmpfs, so the scratch rule cannot refuse it")
				}
				env := append(baseEnv(tmp), "MEDIAVAULT_MEDIA_SCRATCH="+scratch)
				if !c.onDisk {
					env = append(env, "MEDIAVAULT_MEDIA_SCRATCH_ON_DISK=allow")
				}
				for k, v := range c.env {
					env = append(env, k+"="+v)
				}
				r := runBin("mediavault-media", env, 8*time.Second)
				t.Logf("exit %d: %s", r.code, strings.ReplaceAll(strings.TrimSpace(r.err), "\n", " | "))
				if r.timedOut || r.code == 0 {
					t.Fatalf("exit %d timedOut=%t", r.code, r.timedOut)
				}
				for _, w := range c.want {
					if !strings.Contains(r.err, w) {
						t.Errorf("message does not name %s", w)
					}
				}
				if stackTraceRE.MatchString(r.err) {
					t.Error("stack trace in the output")
				}
			})
		}
	})

	t.Run("version and usage", func(t *testing.T) {
		r := runBin("mediavault-video", baseEnv(tmp), 5*time.Second, "version")
		if r.code != 0 || strings.TrimSpace(r.out) == "" {
			t.Errorf("version: %+v", r)
		}
		t.Logf("version: %s", strings.TrimSpace(r.out))
		if r := runBin("mediavault-video", baseEnv(tmp), 5*time.Second, "bogus"); r.code != 2 {
			t.Errorf("unknown command: exit %d", r.code)
		}
		if r := runBin("mediavault-video", st.opEnv(tmp, nil), 5*time.Second, "user", "create"); r.code != 2 {
			t.Errorf("user create without a name: exit %d: %s", r.code, r.err)
		}
		for _, args := range [][]string{{"user"}, {"user", "set-admin"}, {"user", "set-admin", "x", "maybe"}, {"user", "set-downloads", "x"}, {"user", "set-downloads", "x", "maybe"}, {"user", "bogus"}, {"serve", "extra"}} {
			if r := runBin("mediavault-video", st.opEnv(tmp, nil), 5*time.Second, args...); r.code == 0 || stackTraceRE.MatchString(r.err) {
				t.Errorf("%v: exit %d %s", args, r.code, r.err)
			}
		}
	})

	t.Run("healthcheck", func(t *testing.T) {
		env := append(baseEnv(tmp), "MEDIAVAULT_LISTEN="+strings.TrimPrefix(st.base, "http://"))
		if r := runBin("mediavault-video", env, 6*time.Second, "healthcheck"); r.code != 0 {
			t.Errorf("healthcheck against the running server: %+v", r)
		}
		// Through a proxy variable: a local probe must not use it.
		env2 := append(env, "HTTP_PROXY=http://127.0.0.1:1", "http_proxy=http://127.0.0.1:1")
		if r := runBin("mediavault-video", env2, 6*time.Second, "healthcheck"); r.code != 0 {
			t.Errorf("healthcheck with HTTP_PROXY set: %+v", r)
		}
		env3 := append(baseEnv(tmp), "MEDIAVAULT_LISTEN="+busy.Addr().String())
		r := runBin("mediavault-video", env3, 6*time.Second, "healthcheck")
		if r.code == 0 {
			t.Errorf("healthcheck succeeded against something that is not MediaVault")
		}
		t.Logf("healthcheck against a non-MediaVault listener: exit %d %s", r.code, strings.TrimSpace(r.err))
		env4 := append(baseEnv(tmp), "MEDIAVAULT_LISTEN=127.0.0.1:"+itoa(freePort()))
		if r := runBin("mediavault-video", env4, 6*time.Second, "healthcheck"); r.code == 0 || stackTraceRE.MatchString(r.err) {
			t.Errorf("healthcheck with nothing listening: %+v", r)
		}
	})

	t.Run("local user commands", func(t *testing.T) {
		env := st.serverEnv() // the real data dir
		// While the server is RUNNING.
		r := runBin("mediavault-video", env, 15*time.Second, "user", "create", "--display-name", "Yan Running")
		t.Logf("user create while the server runs: exit %d out=%q err=%q", r.code, strings.TrimSpace(r.out), strings.TrimSpace(r.err))
		if r.code != 0 {
			t.Errorf("user create while the server is running: %+v", r)
		}
		yan := strings.TrimSpace(r.out)
		var list pageOf[struct {
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
			IsAdmin     bool   `json:"is_admin"`
		}]
		st.ctlJSON("a", &list, "admin", "users", "list", "--all")
		found := false
		for _, u := range list.Items {
			found = found || u.ID == yan
		}
		if !found {
			t.Errorf("the running server does not see the user created by `mediavault-video user create`")
		}
		r = runBin("mediavault-video", env, 15*time.Second, "user", "list")
		if r.code != 0 || !strings.Contains(r.out, "Yan Running") || !strings.Contains(r.out, "Alice Admin") {
			t.Errorf("user list while running: %+v", r)
		}
		// Promote through the local command; the running server must honour it.
		r = runBin("mediavault-video", env, 15*time.Second, "user", "set-admin", yan, "true")
		if r.code != 0 || !strings.Contains(r.out, "admin=true") {
			t.Errorf("set-admin true: %+v", r)
		}
		var u struct {
			IsAdmin bool `json:"is_admin"`
		}
		st.ctlJSON("a", &u, "admin", "users", "get", yan)
		if !u.IsAdmin {
			t.Errorf("the running server does not see set-admin")
		}
		r = runBin("mediavault-video", env, 15*time.Second, "user", "set-admin", yan, "false")
		if r.code != 0 {
			t.Errorf("set-admin false: %+v", r)
		}
		// The last admin cannot be demoted locally either.
		r = runBin("mediavault-video", env, 15*time.Second, "user", "set-admin", st.ids["A"], "false")
		if r.code == 0 {
			t.Errorf("the only admin was demoted: %+v", r)
		}
		t.Logf("demoting the last admin: exit %d %s", r.code, strings.TrimSpace(r.err))
		if st.ctl("a", "admin", "status").code != 0 {
			t.Errorf("A lost admin")
		}
		r = runBin("mediavault-video", env, 15*time.Second, "user", "set-admin", "not-a-user", "true")
		if r.code == 0 || stackTraceRE.MatchString(r.err) {
			t.Errorf("set-admin of an unknown id: %+v", r)
		}
		// Downloads: a user created with --no-downloads may not download,
		// and set-downloads changes it for the running server.
		r = runBin("mediavault-video", env, 15*time.Second, "user", "create", "--display-name", "Zoe NoDl", "--no-downloads")
		if r.code != 0 {
			t.Fatalf("user create --no-downloads: %+v", r)
		}
		zoe := strings.TrimSpace(r.out)
		var dl struct {
			MayDownload bool `json:"may_download"`
		}
		st.ctlJSON("a", &dl, "admin", "users", "get", zoe)
		if dl.MayDownload {
			t.Errorf("--no-downloads: the running server sees may_download true")
		}
		if r = runBin("mediavault-video", env, 15*time.Second, "user", "list"); !strings.Contains(r.out, "MAY DOWNLOAD") {
			t.Errorf("user list has no may-download column: %s", r.out)
		}
		r = runBin("mediavault-video", env, 15*time.Second, "user", "set-downloads", zoe, "true")
		if r.code != 0 || !strings.Contains(r.out, "may_download=true") {
			t.Errorf("set-downloads true: %+v", r)
		}
		st.ctlJSON("a", &dl, "admin", "users", "get", zoe)
		if !dl.MayDownload {
			t.Errorf("the running server does not see set-downloads")
		}
		if r = runBin("mediavault-video", env, 15*time.Second, "user", "set-downloads", "not-a-user", "false"); r.code == 0 || stackTraceRE.MatchString(r.err) {
			t.Errorf("set-downloads of an unknown id: %+v", r)
		}

		// While the server is STOPPED.
		d, code := st.stopServer()
		if d > 10*time.Second || code != 0 {
			t.Errorf("shutdown: %s %d", d, code)
		}
		// A sign-in email and an OIDC subject together are refused (an
		// OIDC user signs in through the issuer), cleanly.
		r = runBin("mediavault-video", env, 15*time.Second, "user", "create", "--display-name", "Zed Both", "--email", "zed@example.com", "--oidc-subject", "sub-zed")
		if r.code == 0 || stackTraceRE.MatchString(r.err) || !strings.Contains(r.err, "OIDC identity") {
			t.Errorf("email with oidc subject: %+v", r)
		}
		r = runBin("mediavault-video", env, 15*time.Second, "user", "create", "--display-name", "Zed Mail", "--email", "zed@example.com")
		if r.code != 0 {
			t.Fatalf("email user create while stopped: %+v", r)
		}
		r = runBin("mediavault-video", env, 15*time.Second, "user", "create", "--display-name", "Zed Stopped", "--oidc-subject", "sub-zed")
		if r.code != 0 {
			t.Fatalf("user create while stopped: %+v", r)
		}
		zed := strings.TrimSpace(r.out)
		r = runBin("mediavault-video", env, 15*time.Second, "user", "list")
		if !strings.Contains(r.out, "Zed Stopped") || !strings.Contains(r.out, "Zed Mail") || !strings.Contains(r.out, "zed@example.com") {
			t.Errorf("user list while stopped: %+v", r)
		}
		// Duplicate subject / email are refused cleanly.
		r = runBin("mediavault-video", env, 15*time.Second, "user", "create", "--display-name", "Zed Two", "--email", "zed@example.com")
		if r.code == 0 || stackTraceRE.MatchString(r.err) {
			t.Errorf("duplicate email: %+v", r)
		}
		r = runBin("mediavault-video", env, 15*time.Second, "user", "create", "--display-name", "Zed Three", "--oidc-subject", "sub-zed")
		if r.code == 0 || stackTraceRE.MatchString(r.err) {
			t.Errorf("duplicate subject: %+v", r)
		}
		// A user pre-linked by subject signs in as that user.
		st.startServer()
		if r := st.login("z", "sub-zed", "Zed From Issuer", "zed box"); r.code != 0 {
			t.Fatalf("login as the pre-created user: %s", r)
		}
		var me user
		st.ctlJSON("z", &me, "whoami")
		if me.ID != zed {
			t.Errorf("sign-in with the pre-linked subject made a new user %s instead of %s", me.ID, zed)
		}
	})
}

func itoa(n int) string { return strconv.Itoa(n) }
