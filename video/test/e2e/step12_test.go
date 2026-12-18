package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/mail/mailtest"
)

// Phase 6: sign-in without a browser (email codes, passkeys, pairing), the
// file watcher, and a server with no OIDC at all.

// bgCtl is a mediavaultctl run in the background: a command that waits (a
// login asking for a code, a TV polling, an event stream).
type bgCtl struct {
	st      *stack
	profile string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	out     lockedBuf
	errb    lockedBuf
	done    chan struct{}
	code    int
}

func (st *stack) startCtl(profile string, args ...string) *bgCtl {
	st.t.Helper()
	b := &bgCtl{st: st, profile: profile, done: make(chan struct{})}
	b.cmd = exec.Command(filepath.Join(binDir, "mediavaultctl"), append([]string{"--profile", profile}, args...)...)
	b.cmd.Env = st.ctlEnvFor(profile)
	b.cmd.Stdout, b.cmd.Stderr = &b.out, &b.errb
	in, err := b.cmd.StdinPipe()
	if err != nil {
		st.t.Fatal(err)
	}
	b.stdin = in
	if err := b.cmd.Start(); err != nil {
		st.t.Fatal(err)
	}
	go func() {
		err := b.cmd.Wait()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			b.code = ee.ExitCode()
		} else if err != nil {
			b.code = -1
		}
		close(b.done)
	}()
	return b
}

// waitOutput waits until stdout or stderr matches re and returns the
// first submatch (or the whole match).
func (b *bgCtl) waitOutput(re *regexp.Regexp, d time.Duration) (string, bool) {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		for _, s := range []string{b.out.String(), b.errb.String()} {
			if m := re.FindStringSubmatch(s); m != nil {
				return m[len(m)-1], true
			}
		}
		select {
		case <-b.done:
			for _, s := range []string{b.out.String(), b.errb.String()} {
				if m := re.FindStringSubmatch(s); m != nil {
					return m[len(m)-1], true
				}
			}
			return "", false
		case <-time.After(50 * time.Millisecond):
		}
	}
	return "", false
}

// finish waits for the command to end (killing it after d) and records its
// output like any mediavaultctl run.
func (b *bgCtl) finish(d time.Duration) ctlRes {
	select {
	case <-b.done:
	case <-time.After(d):
		_ = b.cmd.Process.Kill()
		<-b.done
		b.code = -1
	}
	r := ctlRes{b.code, b.out.String(), b.errb.String()}
	b.st.mu.Lock()
	b.st.ctlTrace = append(b.st.ctlTrace, r.out, r.err)
	b.st.profiles[b.profile] = true
	b.st.mu.Unlock()
	b.st.harvest(b.profile)
	return r
}

// waitMail returns the next message to addr, dropping others.
func (st *stack) waitMail(addr string, d time.Duration) (mailtest.Message, bool) {
	deadline := time.Now().Add(d)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return mailtest.Message{}, false
		}
		m, ok := st.mail.Wait(left)
		if !ok {
			return m, false
		}
		for _, to := range m.To {
			if strings.EqualFold(to, addr) {
				return m, true
			}
		}
	}
}

// mailCode reads the code of the next message to addr.
func (st *stack) mailCode(t *testing.T, addr string) string {
	t.Helper()
	m, ok := st.waitMail(addr, 20*time.Second)
	if !ok {
		t.Fatalf("no message to %s", addr)
	}
	if !m.TLS || m.Auth != "mediavault" {
		t.Errorf("message to %s: TLS %t, authenticated as %q", addr, m.TLS, m.Auth)
	}
	code := m.Code()
	if code == "" {
		t.Fatalf("no code in the message to %s:\n%s", addr, m.Data)
	}
	st.addSecret("email code", code)
	return code
}

var (
	codePrompt = regexp.MustCompile(`Code: `)
	requestIDs = regexp.MustCompile(`Request id: ([A-Za-z0-9_-]{43}) `)
)

// requestID is the request id `login --email` printed.
func requestID(t *testing.T, r ctlRes) string {
	t.Helper()
	m := requestIDs.FindStringSubmatch(r.err)
	if m == nil {
		t.Fatalf("login --email printed no request id: %s", r)
	}
	return m[1]
}

// loginEmail runs `login --email` as a person would: it waits for the
// prompt, gets the code (code may wait for the message) and types it.
func (st *stack) loginEmail(t *testing.T, profile, addr, device string, code func() string) ctlRes {
	t.Helper()
	b := st.startCtl(profile, "login", "--email", addr, "--device-name", device)
	if _, ok := b.waitOutput(codePrompt, 30*time.Second); !ok {
		r := b.finish(time.Second)
		t.Fatalf("login --email %s: no prompt: %s", addr, r)
	}
	fmt.Fprintln(b.stdin, code())
	b.stdin.Close()
	return b.finish(60 * time.Second)
}

func stepEmailCodes(t *testing.T, st *stack) {
	st.t = t
	const addr = "erin@example.com"
	var u struct {
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
		Email       string `json:"email"`
	}
	st.ctlJSON("a", &u, "admin", "user", "create", "--email", "Erin@Example.com ")
	if u.Email != addr || u.DisplayName == "" {
		t.Fatalf("admin user create --email: %+v", u)
	}
	st.ids["E"] = u.ID
	st.servers["e"] = st.pub

	var first string
	r := st.loginEmail(t, "e", addr, "erin laptop", func() string {
		first = st.mailCode(t, addr)
		return first
	})
	if r.code != 0 || !strings.Contains(r.out, "Signed in") {
		t.Fatalf("login --email: %s", r)
	}
	if strings.Contains(r.out+r.err, first) {
		t.Errorf("mediavaultctl printed the code back")
	}
	var me user
	st.ctlJSON("e", &me, "whoami")
	if me.ID != u.ID {
		t.Fatalf("signed in as %s, want %s", me.ID, u.ID)
	}

	firstID := requestID(t, r)
	t.Run("a code works once", func(t *testing.T) {
		r := st.ctl("e", "login", "--email", addr, "--request-id", firstID, "--code", first)
		if r.code != 3 || !strings.Contains(r.err, "invalid_email_code") {
			t.Errorf("the same code again: %s", r)
		}
	})

	t.Run("five wrong tries kill the code", func(t *testing.T) {
		var second string
		wrong := func(c string) string { // a wrong code that differs from c
			if c == "00000000" {
				return "11111111"
			}
			return "00000000"
		}
		r := st.loginEmail(t, "e", addr, "erin laptop", func() string {
			second = st.mailCode(t, addr)
			return wrong(second)
		})
		if r.code != 3 || !strings.Contains(r.err, "invalid_email_code") {
			t.Fatalf("wrong code 1: %s", r)
		}
		id := requestID(t, r)
		for i := 2; i <= 5; i++ {
			if r := st.ctl("e", "login", "--email", addr, "--request-id", id, "--code", wrong(second)); r.code != 3 {
				t.Fatalf("wrong code %d: %s", i, r)
			}
		}
		r = st.ctl("e", "login", "--email", addr, "--request-id", id, "--code", second)
		if r.code != 3 || !strings.Contains(r.err, "invalid_email_code") {
			t.Errorf("the right code after five wrong ones: %s", r)
		}
		// The failures left the profile's session alone.
		if r := st.ctl("e", "whoami"); r.code != 0 {
			t.Errorf("whoami after failed sign-ins: %s", r)
		}
	})

	t.Run("an unknown address gets the same answers and no mail", func(t *testing.T) {
		const nobody = "nobody@example.com"
		r := st.loginEmail(t, "nobody", nobody, "x", func() string { return "12345678" })
		if r.code != 3 || !strings.Contains(r.err, "invalid_email_code") || !strings.Contains(r.err, "is on its way") {
			t.Errorf("unknown address: %s", r)
		}
		if m, ok := st.waitMail(nobody, 3*time.Second); ok {
			t.Errorf("a message went to an address without an account: %q", m.Data)
		}
		// The same start answer but for the request id, which is as long
		// (a third code for erin).
		known := st.rawAPI("", "POST", "/core/v1/auth/email/start", map[string]string{"email": addr})
		unknown := st.rawAPI("", "POST", "/core/v1/auth/email/start", map[string]string{"email": nobody})
		var ks, us struct {
			RequestID string `json:"request_id"`
		}
		if known.status != 202 || unknown.status != known.status || json.Unmarshal(known.body, &ks) != nil || json.Unmarshal(unknown.body, &us) != nil ||
			len(ks.RequestID) != 43 || len(us.RequestID) != 43 ||
			strings.Replace(string(known.body), ks.RequestID, "", 1) != strings.Replace(string(unknown.body), us.RequestID, "", 1) {
			t.Errorf("start answers differ: %d %s / %d %s", known.status, known.body, unknown.status, unknown.body)
		}
		st.addSecret("request id", ks.RequestID)
		st.mailCode(t, addr) // drain it; record the code for the sweep
	})
}

func stepPasskeys(t *testing.T, st *stack) {
	st.t = t
	if st.ids["E"] == "" {
		t.Skip("no email user from the previous step")
	}
	r := st.mustCtl("e", "passkey", "register", "--name", "erin laptop key")
	if !strings.Contains(r.err, "software test authenticator") {
		t.Errorf("register does not say what kind of authenticator it is: %s", r)
	}
	keyFile := filepath.Join(st.cfgDir, "mediavaultctl", "e.passkey.json")
	if fi, err := os.Stat(keyFile); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("key file %v %v, want 0600", fi, err)
	}
	type passkeyJSON struct {
		ID         string `json:"id"`
		Name       string `json:"name"`
		LastUsedAt *int64 `json:"last_used_at"`
	}
	var list pageOf[passkeyJSON]
	st.ctlJSON("e", &list, "passkey", "list")
	if len(list.Items) != 1 || list.Items[0].Name != "erin laptop key" || list.Items[0].LastUsedAt != nil {
		t.Fatalf("passkey list: %+v", list.Items)
	}
	id := list.Items[0].ID

	// Registering from an origin that is not the public URL is refused.
	if r := st.ctl("a", "passkey", "register"); r.code == 0 || !strings.Contains(r.err, "passkey_failed") {
		t.Errorf("register through %s (not the public URL): %s", st.base, r)
	}

	st.mustCtl("e", "logout")
	if r := st.ctl("e", "whoami"); r.code != 3 {
		t.Fatalf("whoami after logout: %s", r)
	}
	r = st.ctl("e", "login", "--passkey", "--device-name", "erin laptop")
	if r.code != 0 || !strings.Contains(r.out, "Signed in") {
		t.Fatalf("login --passkey: %s", r)
	}
	var me user
	st.ctlJSON("e", &me, "whoami")
	if me.ID != st.ids["E"] {
		t.Fatalf("passkey signed in %s, want %s", me.ID, st.ids["E"])
	}
	st.ctlJSON("e", &list, "passkey", "list")
	if len(list.Items) != 1 || list.Items[0].LastUsedAt == nil {
		t.Errorf("after a sign-in: %+v", list.Items)
	}
	st.mustCtl("e", "passkey", "rename", id, "renamed")
	st.ctlJSON("e", &list, "passkey", "list")
	if len(list.Items) != 1 || list.Items[0].Name != "renamed" {
		t.Errorf("after rename: %+v", list.Items)
	}

	st.mustCtl("e", "passkey", "remove", id)
	st.ctlJSON("e", &list, "passkey", "list")
	if len(list.Items) != 0 {
		t.Errorf("after remove: %+v", list.Items)
	}
	r = st.ctl("e", "login", "--passkey")
	if r.code != 3 || !strings.Contains(r.err, "passkey_failed") {
		t.Errorf("login with the removed passkey: %s", r)
	}
	// The session the passkey signed in stays (spec: removing a passkey
	// does not end its sessions).
	if r := st.ctl("e", "whoami"); r.code != 0 {
		t.Errorf("whoami after removing the passkey: %s", r)
	}
}

var userCodeRE = regexp.MustCompile(`\b([A-Z0-9]{4}-[A-Z0-9]{4})\b`)

// startTV runs `pair start` for profile and returns it with the code it
// shows.
func (st *stack) startTV(t *testing.T, profile, name string) (*bgCtl, string) {
	t.Helper()
	tv := st.startCtl(profile, "pair", "start", "--device-name", name)
	code, ok := tv.waitOutput(userCodeRE, 20*time.Second)
	if !ok {
		r := tv.finish(time.Second)
		t.Fatalf("pair start shows no code: %s", r)
	}
	st.addSecret("pairing user code", code)
	return tv, code
}

// expirePairings moves every pending pairing's expiry into the past, as
// ten minutes passing would.
func (st *stack) expirePairings(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	d, err := openDB(ctx, st.dir, st.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	res, err := d.ExecContext(ctx, `UPDATE pairings SET expires_at = ? WHERE state = 'pending'`, time.Now().Add(-time.Second).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("%d pending pairings, want 1", n)
	}
}

func stepPairing(t *testing.T, st *stack) {
	st.t = t
	tv, code := st.startTV(t, "tv", "Living room TV")
	r := st.mustCtl("a", "pair", "lookup", strings.ToLower(code))
	if !strings.Contains(r.out, "Living room TV") || !strings.Contains(r.out, "tvos") {
		t.Errorf("pair lookup: %s", r)
	}
	st.mustCtl("a", "pair", "approve", code, "--yes")
	r = tv.finish(30 * time.Second)
	if r.code != 0 || !strings.Contains(r.out, "Alice Admin") {
		t.Fatalf("the TV after approval: %s", r)
	}
	var me user
	st.ctlJSON("tv", &me, "whoami")
	if me.ID != st.ids["A"] {
		t.Errorf("the TV is signed in as %s, want A", me.ID)
	}
	if out := st.mustCtl("tv", "libraries").out; !strings.Contains(out, "Movies") {
		t.Errorf("the TV cannot browse: %s", out)
	}
	if out := st.mustCtl("a", "devices").out; !strings.Contains(out, "Living room TV") || !strings.Contains(out, "tvos") {
		t.Errorf("A's devices lack the TV: %s", out)
	}
	if r := st.ctl("a", "pair", "approve", code, "--yes"); r.code == 0 || !strings.Contains(r.err, "invalid_pairing_code") {
		t.Errorf("approving a used code: %s", r)
	}
	if r := st.ctl("a", "pair", "lookup", "ZZZZ-ZZZZ"); r.code == 0 || !strings.Contains(r.err, "invalid_pairing_code") {
		t.Errorf("lookup of an unknown code: %s", r)
	}

	t.Run("denied", func(t *testing.T) {
		tv, code := st.startTV(t, "tv-denied", "Bedroom TV")
		st.mustCtl("a", "pair", "deny", code)
		r := tv.finish(30 * time.Second)
		if r.code != 3 || !strings.Contains(r.err, "denied") {
			t.Errorf("the TV after a denial: %s", r)
		}
		if r := st.ctl("a", "pair", "approve", code); r.code == 0 {
			t.Errorf("a denied code was approved: %s", r)
		}
		if _, err := st.readProfile("tv-denied"); err == nil {
			t.Errorf("a denied TV has a profile")
		}
	})

	t.Run("expired", func(t *testing.T) {
		tv, code := st.startTV(t, "tv-expired", "Kitchen TV")
		st.expirePairings(t)
		r := tv.finish(30 * time.Second)
		if r.code != 3 || !strings.Contains(r.err, "expired") {
			t.Errorf("the TV after expiry: %s", r)
		}
		if r := st.ctl("a", "pair", "approve", code, "--yes"); r.code == 0 || !strings.Contains(r.err, "invalid_pairing_code") {
			t.Errorf("an expired code was approved: %s", r)
		}
	})
}

func stepWatcher(t *testing.T, st *stack) {
	st.t = t
	lib := st.ids["lib:Movies"]
	if lib == "" {
		t.Skip("no Movies library")
	}
	st.stopServer()
	st.extraEnv = []string{"MEDIAVAULT_VIDEO_WATCH=poll", "MEDIAVAULT_VIDEO_WATCH_POLL_INTERVAL=1s", "MEDIAVAULT_VIDEO_WATCH_QUIET=500ms", "MEDIAVAULT_VIDEO_SCAN_INTERVAL=0"}
	st.startServer()
	defer func() {
		st.stopServer()
		st.extraEnv = nil
		st.startServer()
	}()

	var manual scanJSON
	st.ctlJSON("a", &manual, "admin", "scan", "start", "--wait", "--interval", "200ms", "Movies")
	if manual.State != "done" || manual.Trigger != "manual" {
		t.Fatalf("manual scan: %+v", manual)
	}

	ev := st.startCtl("a", "events", "--timeout", "120s")
	defer ev.finish(time.Second)
	if _, ok := ev.waitOutput(regexp.MustCompile(` hello `), 20*time.Second); !ok {
		t.Fatalf("no hello on the event stream: %s", ev.errb.String())
	}

	// The film appears at once, by a rename, as a finished copy would.
	staging := filepath.Join(filepath.Dir(fxDir), "staging", "Watched Film (2024)")
	if err := os.MkdirAll(staging, 0o755); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join(fxDir, "codecs", "h264_main.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, "Watched Film (2024).mp4"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	added := time.Now()
	if err := os.Rename(staging, filepath.Join(fxDir, "movies", "Watched Film (2024)")); err != nil {
		t.Fatal(err)
	}

	changed := regexp.MustCompile(`library\.changed \{[^\n]*"library_id":"` + lib + `"`)
	if _, ok := ev.waitOutput(changed, 60*time.Second); !ok {
		t.Fatalf("no library.changed for Movies within 60 s of the new file:\n%s", ev.out.String())
	}
	t.Logf("library.changed %s after the new file", time.Since(added).Round(10*time.Millisecond))

	var scans pageOf[scanJSON]
	st.ctlJSON("a", &scans, "admin", "scan", "list", "--library", "Movies")
	var watch *scanJSON
	for i, s := range scans.Items {
		if s.ID != manual.ID && s.Trigger == "watch" {
			watch = &scans.Items[i]
			break
		}
	}
	if watch == nil {
		t.Fatalf("no scan with trigger watch: %+v", scans.Items)
	}
	if watch.State != "done" || watch.FilesAdded < 1 {
		t.Errorf("the watch scan: %+v", *watch)
	}
	for _, s := range scans.Items {
		if s.ID != manual.ID && s.Trigger == "manual" && s.CreatedAt > manual.CreatedAt {
			t.Errorf("a manual scan was started: %+v", s)
		}
	}
	if out := st.mustCtl("a", "admin", "scan", "list", "--library", "Movies").out; !strings.Contains(out, "TRIGGER") || !strings.Contains(out, "watch") {
		t.Errorf("scan list does not show the trigger:\n%s", out)
	}
	r := st.apiAs("a", "GET", "/api/v1/search?q=Watched", nil)
	for deadline := time.Now().Add(10 * time.Second); (r.status != 200 || !strings.Contains(string(r.body), "Watched Film")) && time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond) // the search index follows a commit within moments
		r = st.apiAs("a", "GET", "/api/v1/search?q=Watched", nil)
	}
	if r.status != 200 || !strings.Contains(string(r.body), "Watched Film") {
		t.Errorf("search for the new film: %d %.300s", r.status, r.body)
	}
}

func stepEmailOnly(t *testing.T, st *stack) {
	st.t = t
	dir := filepath.Join(st.dir, "email-only")
	port := freePort()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	env := append(baseEnv(dir),
		"MEDIAVAULT_DATA_DIR="+filepath.Join(dir, "data"),
		"MEDIAVAULT_KEY_FILE="+st.keyFile,
		"MEDIAVAULT_STORE=fs",
		"MEDIAVAULT_STORE_DIR="+filepath.Join(dir, "store"),
		fmt.Sprintf("MEDIAVAULT_LISTEN=127.0.0.1:%d", port),
		"MEDIAVAULT_MEDIA_ROOTS=fx="+fxDir,
		fmt.Sprintf("MEDIAVAULT_MEDIA_URL=http://127.0.0.1:%d", st.workerPort),
		"MEDIAVAULT_VIDEO_WATCH=off", "MEDIAVAULT_VIDEO_SCAN_INTERVAL=0",
	)
	env = append(env, st.smtpEnv()...)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const addr = "olive@example.com"
	r := runBin("mediavault-video", env, 20*time.Second, "user", "create", "--admin", "--email", addr)
	if r.code != 0 {
		t.Fatalf("mediavault-video user create --admin --email: %+v", r)
	}
	olive := strings.TrimSpace(r.out)

	p, err := startProc("server (email only)", filepath.Join(binDir, "mediavault-video"), env, "serve")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		p.term()
		if _, ok := p.wait(30 * time.Second); !ok {
			p.kill()
		}
		st.oldServerLogs = append(st.oldServerLogs, p.log.String())
	}()
	st.waitHTTP(base+"/api/v1/healthz", p, true)
	st.servers["olive"] = base

	var info struct {
		SignIn struct {
			OIDC    bool `json:"oidc"`
			Email   bool `json:"email"`
			Passkey bool `json:"passkey"`
		} `json:"sign_in"`
		SetupRequired bool `json:"setup_required"`
	}
	st.ctlJSON("olive", &info, "server", "info")
	if info.SignIn.OIDC || !info.SignIn.Email || info.SignIn.Passkey || info.SetupRequired {
		t.Errorf("server info: %+v", info)
	}
	if r := st.ctl("olive", "login", "--no-browser", "--timeout", "5s"); r.code == 0 || !strings.Contains(r.err, "oidc_disabled") {
		t.Errorf("browser sign-in on a server without OIDC: %s", r)
	}

	r2 := st.loginEmail(t, "olive", addr, "olive laptop", func() string { return st.mailCode(t, addr) })
	if r2.code != 0 || !strings.Contains(r2.out, "(admin)") {
		t.Fatalf("first admin signs in by email: %s", r2)
	}
	var me user
	st.ctlJSON("olive", &me, "whoami")
	if me.ID != olive || !me.IsAdmin {
		t.Fatalf("whoami: %+v, want admin %s", me, olive)
	}
	st.mustCtl("olive", "admin", "libraries", "create", "--name", "Films", "--kind", "movies", "--folder", "fx:movies")
	st.mustCtl("olive", "admin", "users", "set-libraries", "--all", olive)
	var s scanJSON
	st.ctlJSON("olive", &s, "admin", "scan", "start", "--wait", "--interval", "200ms", "Films")
	if s.State != "done" || s.Trigger != "manual" || s.ItemsAdded == 0 {
		t.Fatalf("scan: %+v", s)
	}
	var items pageOf[aItem]
	st.ctlJSON("olive", &items, "items", "--library", "Films", "--all")
	found := false
	for _, it := range items.Items {
		found = found || it.Title == "Big Buck Bunny"
	}
	if !found {
		t.Errorf("Films lacks Big Buck Bunny: %d items", len(items.Items))
	}
	if out := st.mustCtl("olive", "search", "Bunny").out; !strings.Contains(out, "Big Buck Bunny") {
		t.Errorf("search: %s", out)
	}
}
