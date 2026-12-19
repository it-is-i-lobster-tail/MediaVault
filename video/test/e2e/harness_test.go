package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth/oidctest"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/mail/mailtest"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// lockedBuf is a bytes.Buffer safe for a child's stdout/stderr copier and a
// reader at the same time.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// proc is a long-running child process with captured output.
type proc struct {
	name  string
	cmd   *exec.Cmd
	log   lockedBuf
	done  chan struct{}
	state *os.ProcessState
	start time.Time
}

func startProc(name, bin string, env []string, args ...string) (*proc, error) {
	p := &proc{name: name, done: make(chan struct{}), start: time.Now()}
	p.cmd = exec.Command(bin, args...)
	p.cmd.Env = env
	p.cmd.Stdout, p.cmd.Stderr = &p.log, &p.log
	if err := p.cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		_ = p.cmd.Wait()
		p.state = p.cmd.ProcessState
		close(p.done)
	}()
	return p, nil
}

func (p *proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// wait returns the exit code, or ok=false on timeout.
func (p *proc) wait(d time.Duration) (code int, ok bool) {
	select {
	case <-p.done:
		return p.state.ExitCode(), true
	case <-time.After(d):
		return 0, false
	}
}

func (p *proc) kill() {
	if !p.exited() {
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

func (p *proc) term() { _ = p.cmd.Process.Signal(syscall.SIGTERM) }

// baseEnv is what an operator's shell would hold.
func baseEnv(home string) []string {
	env := append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}, dbEnv(home)...)
	// E2E_LOG_LEVEL=debug makes the log checks (step 18) see everything
	// the binaries can say.
	if lv := os.Getenv("E2E_LOG_LEVEL"); lv != "" {
		env = append(env, "MEDIAVAULT_LOG_LEVEL="+lv)
	}
	return env
}

// Postgres runs (db.TestPostgresEnv set): every home directory, which is
// one installation in these tests, gets a schema of its own, and every
// binary started with that home is pointed at it. The schemas are dropped
// when the suite ends (dropSchemas).
var (
	pgMu      sync.Mutex
	pgDSNs    = map[string]string{} // home -> dsn
	pgFiles   = map[string]string{} // home -> MEDIAVAULT_POSTGRES_URL_FILE
	pgDrops   []func()
	pgFileDir string
)

func onPostgres() bool { return db.TestPostgresURL() != "" }

// dbEnv is the database part of a binary's environment for home: nothing
// on SQLite (the file in the data directory), else Postgres and its URL.
func dbEnv(home string) []string {
	if !onPostgres() {
		return nil
	}
	pgMu.Lock()
	defer pgMu.Unlock()
	f, ok := pgFiles[home]
	if !ok {
		dsn, drop, err := db.NewTestPostgresSchema(context.Background())
		if err != nil {
			panic(err)
		}
		pgDrops = append(pgDrops, drop)
		if pgFileDir == "" {
			if pgFileDir, err = os.MkdirTemp("", "mediavault-e2e-pg-"); err != nil {
				panic(err)
			}
		}
		f = filepath.Join(pgFileDir, fmt.Sprintf("url-%d", len(pgFiles)))
		if err := os.WriteFile(f, []byte(dsn), 0o600); err != nil {
			panic(err)
		}
		pgFiles[home], pgDSNs[home] = f, dsn
	}
	return []string{"MEDIAVAULT_DATABASE=postgres", "MEDIAVAULT_POSTGRES_URL_FILE=" + f}
}

// dropSchemas drops the Postgres schemas dbEnv made.
func dropSchemas() {
	pgMu.Lock()
	defer pgMu.Unlock()
	for _, drop := range pgDrops {
		drop()
	}
	if pgFileDir != "" {
		os.RemoveAll(pgFileDir)
	}
}

// openDB opens the database of the installation at home, data directory
// dataDir, without migrating it.
func openDB(ctx context.Context, home, dataDir string) (*sql.DB, error) {
	if onPostgres() {
		dbEnv(home)
		pgMu.Lock()
		dsn := pgDSNs[home]
		pgMu.Unlock()
		return db.OpenPostgresExisting(ctx, dsn)
	}
	// The server holds the file: wait for its writer, never migrate.
	q := url.Values{"mode": {"rw"}, "_pragma": {"busy_timeout(5000)"}}
	return sql.Open("sqlite", "file:"+(&url.URL{Path: filepath.Join(dataDir, "mediavault.db")}).EscapedPath()+"?"+q.Encode())
}

func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// stack is the whole system under test.
type stack struct {
	t      *testing.T
	issuer *oidctest.Issuer
	isMu   sync.Mutex // serialises SetIdentity+Authorize

	dir        string // temp root
	dataDir    string
	cfgDir     string // XDG_CONFIG_HOME of every mediavaultctl
	secretFile string
	keyFile    string // MEDIAVAULT_KEY_FILE, outside every data directory
	bulkDir    string
	serverPort int
	workerPort int
	// workerExtra is added to the worker's environment at its next start.
	workerExtra []string
	base        string
	// pub is the server's public URL, http://localhost:PORT: passkeys need
	// a host name as the relying party id, never an IP address. Profiles
	// that use passkeys talk to the server through it (servers).
	pub string

	// mail is the fake SMTP relay; smtpPassFile and smtpCAFile configure
	// MediaVault for it.
	mail                     *mailtest.Server
	smtpPassFile, smtpCAFile string
	// extraEnv is added to the server's environment (the watcher step).
	extraEnv []string

	server, worker *proc
	// logs of earlier incarnations, for the hygiene sweep.
	oldServerLogs, oldWorkerLogs []string

	mu       sync.Mutex
	secrets  map[string]string // value -> label
	ctlTrace []string          // every mediavaultctl stdout+stderr
	profiles map[string]bool
	servers  map[string]string // profile -> server URL, when not base

	setupCode string
	ids       map[string]string // labels -> ids learned along the way
	world     *world
	noRetry   bool     // rawAPI returns 429s instead of waiting them out
	playSigs  []string // signatures of signed media URLs handed out
}

func newStack(t *testing.T) *stack {
	t.Helper()
	st := &stack{t: t, secrets: map[string]string{}, profiles: map[string]bool{}, servers: map[string]string{}, ids: map[string]string{}}
	st.dir = t.TempDir()
	st.dataDir = filepath.Join(st.dir, "data")
	st.cfgDir = filepath.Join(st.dir, "cfg")
	st.bulkDir = filepath.Join(st.dir, "bulk")
	for _, d := range []string{st.cfgDir, st.bulkDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	st.issuer = oidctest.New()
	st.issuer.ClientSecret = "client-secret-" + randHex(12)
	st.addSecret("oidc client secret", st.issuer.ClientSecret)
	t.Cleanup(st.issuer.Close)
	st.secretFile = filepath.Join(st.dir, "oidc-secret")
	if err := os.WriteFile(st.secretFile, []byte(st.issuer.ClientSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st.keyFile = filepath.Join(st.dir, "keys")
	if err := os.WriteFile(st.keyFile, vault.GenerateKeyFile(), 0o600); err != nil {
		t.Fatal(err)
	}
	st.serverPort, st.workerPort = freePort(), freePort()
	st.base = fmt.Sprintf("http://127.0.0.1:%d", st.serverPort)
	st.pub = fmt.Sprintf("http://localhost:%d", st.serverPort)

	smtpPass := "smtp-password-" + randHex(12)
	st.addSecret("smtp password", smtpPass)
	m, err := mailtest.New(mailtest.Options{Username: "mediavault", Password: smtpPass})
	if err != nil {
		t.Fatal(err)
	}
	st.mail = m
	t.Cleanup(m.Close)
	st.smtpPassFile = filepath.Join(st.dir, "smtp-password")
	st.smtpCAFile = filepath.Join(st.dir, "smtp-ca.pem")
	if err := os.WriteFile(st.smtpPassFile, []byte(smtpPass+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.smtpCAFile, m.CAPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			st.dumpLogs()
		}
		st.stopAll()
	})
	return st
}

func (st *stack) addSecret(label, v string) {
	if v == "" {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, ok := st.secrets[v]; !ok {
		st.secrets[v] = label
	}
}

func (st *stack) dumpLogs() {
	if st.server != nil {
		st.t.Logf("---- server log ----\n%s", tail(st.server.log.String(), 6000))
	}
	if st.worker != nil {
		st.t.Logf("---- worker log ----\n%s", tail(st.worker.log.String(), 3000))
	}
}

func tail(s string, n int) string {
	if len(s) > n {
		return "...\n" + s[len(s)-n:]
	}
	return s
}

func (st *stack) stopAll() {
	if st.server != nil {
		st.server.kill()
	}
	if st.worker != nil {
		st.worker.kill()
	}
}

func (st *stack) serverEnv() []string {
	env := append(baseEnv(st.dir),
		"MEDIAVAULT_DATA_DIR="+st.dataDir,
		"MEDIAVAULT_KEY_FILE="+st.keyFile,
		"MEDIAVAULT_STORE=fs",
		"MEDIAVAULT_STORE_DIR="+filepath.Join(st.dir, "store"),
		fmt.Sprintf("MEDIAVAULT_LISTEN=127.0.0.1:%d", st.serverPort),
		"MEDIAVAULT_PUBLIC_URL="+st.pub,
		"MEDIAVAULT_MEDIA_ROOTS=fx="+fxDir+",bulk="+st.bulkDir,
		fmt.Sprintf("MEDIAVAULT_MEDIA_URL=http://127.0.0.1:%d", st.workerPort),
		"MEDIAVAULT_OIDC_ISSUER="+st.issuer.URL,
		"MEDIAVAULT_OIDC_CLIENT_ID="+st.issuer.ClientID,
		"MEDIAVAULT_OIDC_CLIENT_SECRET_FILE="+st.secretFile,
		"MEDIAVAULT_APPLE_APP_IDS="+aasaApp,
		// The story's scans are started by hand and their results checked;
		// no other scan may start in between. The watcher step turns the
		// watcher on.
		"MEDIAVAULT_VIDEO_WATCH=off",
		"MEDIAVAULT_VIDEO_SCAN_INTERVAL=0",
	)
	env = append(env, st.smtpEnv()...)
	return append(env, st.extraEnv...)
}

// aasaApp is the app the main server lists in its
// apple-app-site-association file.
const aasaApp = "ABCDE12345.app.mediavault.test"

// smtpEnv points a server at the fake relay.
func (st *stack) smtpEnv() []string {
	return []string{
		"MEDIAVAULT_SMTP_ADDR=" + st.mail.Addr,
		"MEDIAVAULT_SMTP_FROM=MediaVault <mediavault@example.com>",
		"MEDIAVAULT_SMTP_USERNAME=mediavault",
		"MEDIAVAULT_SMTP_PASSWORD_FILE=" + st.smtpPassFile,
		"MEDIAVAULT_SMTP_CA_FILE=" + st.smtpCAFile,
	}
}

func (st *stack) workerEnv() []string {
	// The suite proves the software path wherever it runs; a GPU only when
	// MEDIAVAULT_TEST_GPU names one, and then that one or no start.
	hw, _ := testGPU()
	if hw == "" {
		hw = "none"
	}
	return append(append(baseEnv(st.dir),
		fmt.Sprintf("MEDIAVAULT_MEDIA_LISTEN=127.0.0.1:%d", st.workerPort),
		"MEDIAVAULT_MEDIA_ROOTS=fx="+fxDir+",bulk="+st.bulkDir,
		"MEDIAVAULT_MEDIA_SCRATCH="+filepath.Join(st.dir, "scratch"),
		// t.TempDir is rarely a tmpfs.
		"MEDIAVAULT_MEDIA_SCRATCH_ON_DISK=allow",
		"MEDIAVAULT_MEDIA_HWACCEL="+hw,
	), st.workerExtra...)
}

func (st *stack) startWorker() {
	st.t.Helper()
	_ = os.MkdirAll(filepath.Join(st.dir, "scratch"), 0o755)
	p, err := startProc("worker", filepath.Join(binDir, "mediavault-media"), st.workerEnv())
	if err != nil {
		st.t.Fatal(err)
	}
	st.worker = p
	st.waitHTTP(fmt.Sprintf("http://127.0.0.1:%d/healthz", st.workerPort), p, false)
}

func (st *stack) stopWorker(kill bool) {
	if st.worker == nil {
		return
	}
	if kill {
		st.worker.kill()
	} else {
		st.worker.term()
		if _, ok := st.worker.wait(50 * time.Second); !ok {
			st.worker.kill()
		}
	}
	st.oldWorkerLogs = append(st.oldWorkerLogs, st.worker.log.String())
	st.worker = nil
}

func (st *stack) startServer() {
	st.t.Helper()
	p, err := startProc("server", filepath.Join(binDir, "mediavault"), st.serverEnv(), "serve")
	if err != nil {
		st.t.Fatal(err)
	}
	st.server = p
	st.waitHTTP(st.base+"/api/v1/healthz", p, true)
}

// stopServer sends SIGTERM and returns how long the process took to exit.
func (st *stack) stopServer() (time.Duration, int) {
	st.t.Helper()
	p := st.server
	t0 := time.Now()
	p.term()
	code, ok := p.wait(40 * time.Second)
	d := time.Since(t0)
	if !ok {
		p.kill()
		code = -1
	}
	st.oldServerLogs = append(st.oldServerLogs, p.log.String())
	st.server = nil
	return d, code
}

func (st *stack) waitHTTP(u string, p *proc, require200 bool) {
	st.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if p.exited() {
			st.t.Fatalf("%s exited early (%d):\n%s", p.name, p.state.ExitCode(), p.log.String())
		}
		resp, err := http.Get(u)
		if err == nil {
			resp.Body.Close()
			if !require200 || resp.StatusCode == 200 {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	st.t.Fatalf("%s: %s not answering:\n%s", p.name, u, p.log.String())
}

var setupCodeRE = regexp.MustCompile(`"setup_code":"([^"]+)"`)

// allServerLogs is every server incarnation's output so far.
func (st *stack) allServerLogs() string {
	s := strings.Join(st.oldServerLogs, "\n")
	if st.server != nil {
		s += "\n" + st.server.log.String()
	}
	return s
}

func (st *stack) allWorkerLogs() string {
	s := strings.Join(st.oldWorkerLogs, "\n")
	if st.worker != nil {
		s += "\n" + st.worker.log.String()
	}
	return s
}

// ---- mediavaultctl as a child process ----

type ctlRes struct {
	code     int
	out, err string
}

func (r ctlRes) String() string {
	return fmt.Sprintf("exit %d\nstdout: %s\nstderr: %s", r.code, r.out, r.err)
}

func (st *stack) ctlEnv() []string {
	return st.ctlEnvFor("")
}

// ctlEnvFor is the environment of a mediavaultctl run for profile: the
// server is base unless the profile was given another (servers).
func (st *stack) ctlEnvFor(profile string) []string {
	server := st.base
	st.mu.Lock()
	if s := st.servers[profile]; s != "" {
		server = s
	}
	st.mu.Unlock()
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + st.dir, "XDG_CONFIG_HOME=" + st.cfgDir, "MEDIAVAULT_CTL_SERVER=" + server}
}

// ctl runs `mediavaultctl --profile P args...`.
func (st *stack) ctl(profile string, args ...string) ctlRes {
	st.t.Helper()
	return st.ctlTimeout(60*time.Second, profile, args...)
}

func (st *stack) ctlTimeout(d time.Duration, profile string, args ...string) ctlRes {
	st.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(binDir, "mediavaultctl"), append([]string{"--profile", profile}, args...)...)
	cmd.Env = st.ctlEnvFor(profile)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	code := 0
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee):
		code = ee.ExitCode()
	case err != nil:
		st.t.Fatalf("run mediavaultctl %v: %v", args, err)
	}
	r := ctlRes{code, o.String(), e.String()}
	st.mu.Lock()
	st.ctlTrace = append(st.ctlTrace, r.out, r.err)
	st.profiles[profile] = true
	st.mu.Unlock()
	st.harvest(profile)
	return r
}

// mustCtl fails the test unless the command exits 0.
func (st *stack) mustCtl(profile string, args ...string) ctlRes {
	st.t.Helper()
	r := st.ctl(profile, args...)
	if r.code != 0 {
		st.t.Fatalf("mediavaultctl %s: %s", strings.Join(args, " "), r)
	}
	return r
}

// ctlJSON runs a command with --json and decodes its stdout into v.
func (st *stack) ctlJSON(profile string, v any, args ...string) {
	st.t.Helper()
	r := st.mustCtl(profile, append([]string{"--json"}, args...)...)
	if err := json.Unmarshal([]byte(r.out), v); err != nil {
		st.t.Fatalf("mediavaultctl %v: decode %v\n%s", args, err, tail(r.out, 400))
	}
}

type profileFile struct {
	Server      string `json:"server"`
	AccessToken string `json:"access_token"`
	// AccessExpiresAt is unix ms, as mediavaultctl stores it.
	AccessExpiresAt int64  `json:"access_expires_at"`
	RefreshToken    string `json:"refresh_token"`
	UserID          string `json:"user_id"`
	DeviceID        string `json:"device_id"`
}

func (st *stack) profilePath(profile string) string {
	return filepath.Join(st.cfgDir, "mediavaultctl", profile+".json")
}

func (st *stack) readProfile(profile string) (profileFile, error) {
	var p profileFile
	b, err := os.ReadFile(st.profilePath(profile))
	if err != nil {
		return p, err
	}
	return p, json.Unmarshal(b, &p)
}

// harvest records the tokens a profile holds, so the log sweep can look for
// them.
func (st *stack) harvest(profile string) {
	if p, err := st.readProfile(profile); err == nil {
		st.addSecret("access token ("+profile+")", p.AccessToken)
		st.addSecret("refresh token ("+profile+")", p.RefreshToken)
	}
}

var urlRE = regexp.MustCompile(`https?://\S+`)

// login signs in through the real mediavaultctl and the fake issuer: the test
// plays the browser.
func (st *stack) login(profile, subject, name, deviceName string) ctlRes {
	st.t.Helper()
	cmd := exec.Command(filepath.Join(binDir, "mediavaultctl"), "--profile", profile, "login", "--no-browser", "--device-name", deviceName, "--timeout", "40s")
	cmd.Env = st.ctlEnv()
	var o bytes.Buffer
	cmd.Stdout = &o
	stderr, err := cmd.StderrPipe()
	if err != nil {
		st.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		st.t.Fatal(err)
	}
	var eb lockedBuf
	urlc := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(io.TeeReader(stderr, &eb))
		sent := false
		for sc.Scan() {
			if u := urlRE.FindString(sc.Text()); u != "" && !sent {
				sent = true
				urlc <- u
			}
		}
	}()
	var authURL string
	select {
	case authURL = <-urlc:
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		st.t.Fatalf("login: no sign-in URL on stderr:\n%s", eb.String())
	}
	if err := st.browser(authURL, subject, name); err != nil {
		_ = cmd.Process.Kill()
		st.t.Fatalf("login browser step: %v", err)
	}
	err = cmd.Wait()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	}
	r := ctlRes{code, o.String(), eb.String()}
	st.mu.Lock()
	st.ctlTrace = append(st.ctlTrace, r.out, r.err)
	st.profiles[profile] = true
	st.mu.Unlock()
	st.harvest(profile)
	return r
}

var plain = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 30 * time.Second}

// browser plays the user's browser: issuer authorize, then MediaVault's callback,
// then the CLI's loopback page. Every code and state it sees is recorded.
func (st *stack) browser(authURL, subject, name string) error {
	st.isMu.Lock()
	st.issuer.SetIdentity(map[string]any{"sub": subject, "name": name})
	cb, err := st.issuer.Authorize(authURL)
	st.isMu.Unlock()
	if err != nil {
		return err
	}
	st.addSecret("issuer authorization code", cb.Query().Get("code"))
	st.addSecret("issuer state", cb.Query().Get("state"))
	resp, err := plain.Get(cb.String())
	if err != nil {
		return err
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		return fmt.Errorf("MediaVault callback: %s", resp.Status)
	}
	loc := resp.Header.Get("Location")
	u, err := url.Parse(loc)
	if err != nil {
		return err
	}
	st.addSecret("mediavault login code", u.Query().Get("code"))
	st.addSecret("client state", u.Query().Get("state"))
	r2, err := plain.Get(loc)
	if err != nil {
		return err
	}
	io.Copy(io.Discard, r2.Body)
	r2.Body.Close()
	return nil
}

// ---- raw API access with a profile's token ----

type apiResp struct {
	status int
	hdr    http.Header
	body   []byte
}

func (r apiResp) json(v any) error { return json.Unmarshal(r.body, v) }

func (st *stack) apiAs(profile, method, path string, body any, hdr ...string) apiResp {
	st.t.Helper()
	tok := ""
	if profile != "" {
		p, err := st.readProfile(profile)
		if err != nil {
			st.t.Fatalf("profile %s: %v", profile, err)
		}
		tok = p.AccessToken
	}
	return st.rawAPI(tok, method, path, body, hdr...)
}

func (st *stack) rawAPI(tok, method, path string, body any, hdr ...string) apiResp {
	st.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, st.base+path, rd)
	if err != nil {
		st.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	for try := 0; ; try++ {
		if rd != nil {
			rd.(*bytes.Reader).Seek(0, io.SeekStart)
		}
		resp, err := plain.Do(req)
		if err != nil {
			st.t.Fatalf("%s %s: %v", method, path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests && !st.noRetry && try < 20 {
			// The per-IP limiter is working; wait as told and go on.
			wait, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
			time.Sleep(time.Duration(max(wait, 1)) * time.Second)
			if rd != nil {
				req.Body = io.NopCloser(rd)
			}
			continue
		}
		return apiResp{resp.StatusCode, resp.Header, b}
	}
}
