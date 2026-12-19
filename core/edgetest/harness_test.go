package edgetest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/mail/mailtest"
)

// Harness is one core and at most one edge, each a mediavault process
// with its own data directory and store.
type Harness struct {
	t   *testing.T
	dir string
	pki *pki

	// CoreDir is the core's data directory; OriginDir its origin store
	// and MediaDir its import root (fixtures). EdgeDir, HotDir and ColdDir
	// are the edge's data directory, hot cache and cold store.
	CoreDir, OriginDir, MediaDir string
	EdgeDir, HotDir, ColdDir     string
	edgeHome                     string

	coreAt, edgeAt *backend // the processes' plain listeners
	fronts         *fronts
	mail           *mailtest.Server
	coreEnv        []string
	codeFile       string
	coreDSN        string // the core's Postgres schema, "" on SQLite

	mu   sync.Mutex
	core *Proc
	edge *Proc
	logs []string // earlier incarnations, "name: log"

	// Admin is the signed-in admin; EdgeID the enrolled edge.
	Admin  *Session
	EdgeID string
}

// Session is a signed-in device's access token.
type Session struct {
	UserID, Email string
	Token         string
}

// New starts a core (SQLite, or Postgres when MEDIAVAULT_TEST_POSTGRES_URL
// is set) behind the harness's front doors and signs an admin in. The
// edge is not created: Enrol does that.
func New(t *testing.T) *Harness {
	t.Helper()
	if testing.Short() {
		t.Skip("-short: the edge harness starts real processes")
	}
	// Under runDir rather than t.TempDir, so a run killed by -timeout
	// leaves it where the next run's stale-run sweep finds it.
	dir, err := os.MkdirTemp(runDir, "harness-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	h := &Harness{t: t, dir: dir}
	sub := func(p ...string) string {
		d := filepath.Join(append([]string{h.dir}, p...)...)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		return d
	}
	h.CoreDir, h.OriginDir, h.MediaDir = sub("core", "data"), sub("core", "origin"), sub("core", "media")
	h.EdgeDir, h.ColdDir = sub("edge", "data"), sub("edge", "cold")
	// The edge's HOME is its own empty directory, apart from the core's
	// keys and secrets, so the edge machine's disk is only what it wrote.
	h.edgeHome = sub("edge", "home")
	// The hot cache refuses a directory holding anything not its own.
	h.HotDir = filepath.Join(h.dir, "edge", "hot")
	keys, secrets := sub("keys"), sub("secrets")
	h.coreAt, h.edgeAt = &backend{addr: freeAddr(t)}, &backend{addr: freeAddr(t)}
	h.pki = newPKI(t)
	h.fronts = startFronts(t, h.pki, h.coreAt, h.edgeAt)

	smtpPass := "smtp-" + randHex(12)
	m, err := mailtest.New(mailtest.Options{Username: "mediavault", Password: smtpPass})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	h.mail = m
	write := func(name string, b []byte) string {
		p := filepath.Join(secrets, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	h.coreEnv = append(baseEnv(h.dir),
		"MEDIAVAULT_DATA_DIR="+h.CoreDir,
		"MEDIAVAULT_PUBLIC_URL=https://"+coreName,
		// The front doors forward from loopback.
		"MEDIAVAULT_TRUSTED_PROXIES=127.0.0.1/32",
		"MEDIAVAULT_MEDIA_ROOTS=fx="+h.MediaDir,
		// No worker: nothing here probes or transcodes.
		"MEDIAVAULT_MEDIA_URL=http://127.0.0.1:1",
		"MEDIAVAULT_VIDEO_WATCH=off",
		"MEDIAVAULT_VIDEO_SCAN_INTERVAL=0",
		"MEDIAVAULT_KEY_FILE="+filepath.Join(keys, "mediavault.key"),
		// The origin store: its own directory beside the data directory.
		"MEDIAVAULT_STORE=fs",
		"MEDIAVAULT_STORE_DIR="+h.OriginDir,
		"MEDIAVAULT_SMTP_ADDR="+m.Addr,
		"MEDIAVAULT_SMTP_FROM=MediaVault <mediavault@example.test>",
		"MEDIAVAULT_SMTP_USERNAME=mediavault",
		"MEDIAVAULT_SMTP_PASSWORD_FILE="+write("smtp-password", []byte(smtpPass)),
		"MEDIAVAULT_SMTP_CA_FILE="+write("smtp-ca.pem", m.CAPEM),
	)
	if db.TestPostgresURL() != "" {
		dsn, drop, err := db.NewTestPostgresSchema(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(drop)
		h.coreDSN = dsn
		h.coreEnv = append(h.coreEnv, "MEDIAVAULT_DATABASE=postgres",
			"MEDIAVAULT_POSTGRES_URL_FILE="+write("postgres-url", []byte(dsn)))
	}
	h.codeFile = filepath.Join(secrets, "enrolment-code")

	t.Cleanup(func() {
		if t.Failed() {
			h.dumpLogs()
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, p := range []*Proc{h.edge, h.core} {
			if p != nil {
				p.kill()
			}
		}
	})

	runOnce(t, h.coreEnv, "keys", "init", "--out", filepath.Join(keys, "mediavault.key"))
	const admin = "admin@example.test"
	h.CreateUser(admin, "--admin")
	h.StartCore()
	h.Admin = h.SignIn(admin)
	return h
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// dumpLogs writes every incarnation of both processes to the test log.
func (h *Harness) dumpLogs() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, l := range h.logs {
		h.t.Logf("---- %s", l)
	}
	if h.core != nil {
		h.t.Logf("---- core (running):\n%s", h.core.Log())
	}
	if h.edge != nil {
		h.t.Logf("---- edge (running):\n%s", h.edge.Log())
	}
}

// CoreLog and EdgeLog are the running process's output so far.
func (h *Harness) CoreLog() string { h.mu.Lock(); defer h.mu.Unlock(); return h.core.Log() }
func (h *Harness) EdgeLog() string { h.mu.Lock(); defer h.mu.Unlock(); return h.edge.Log() }

// StartCore starts the core and waits until it answers.
func (h *Harness) StartCore() {
	h.t.Helper()
	h.startListening(&h.core, h.coreAt, h.coreEnv, "/core/v1/server", "serve")
}

// StopCore stops the core with SIGTERM.
func (h *Harness) StopCore() { h.stop(&h.core) }

// StartEdge starts `mediavault edge` (enrolling with the code Enrol
// wrote, on its first start) and waits until it answers.
func (h *Harness) StartEdge() {
	h.t.Helper()
	ca := filepath.Join(h.dir, "secrets", "core-ca.pem")
	if err := os.WriteFile(ca, h.pki.caPEM, 0o600); err != nil {
		h.t.Fatal(err)
	}
	// Only the edge's own settings: it refuses any other.
	env := append(baseEnv(h.edgeHome),
		"MEDIAVAULT_EDGE_CORE_URL=https://"+coreName,
		// The core's real address: its front door's main bind.
		"MEDIAVAULT_EDGE_CORE_ADDR="+h.fronts.mainBind.Addr().String(),
		"MEDIAVAULT_EDGE_CORE_CA_FILE="+ca,
		"MEDIAVAULT_EDGE_ENROLMENT_CODE_FILE="+h.codeFile,
		"MEDIAVAULT_DATA_DIR="+h.EdgeDir,
		"MEDIAVAULT_EDGE_HOT_DIR="+h.HotDir,
		"MEDIAVAULT_EDGE_HOT_MAX_BYTES=67108864",
		"MEDIAVAULT_STORE=fs",
		"MEDIAVAULT_STORE_DIR="+h.ColdDir,
		"MEDIAVAULT_TRUSTED_PROXIES=127.0.0.1/32",
	)
	h.startListening(&h.edge, h.edgeAt, env, "/healthz", "edge")
}

// bindAttempts bounds the starts of one process that lose their port.
const bindAttempts = 5

// startListening starts the binary with args on at's address and waits
// until it answers path. The binaries take only an address to listen on,
// not a listener, so a port is found free and then handed over, and
// another process (a parallel harness's child) can bind it in between.
// That start exits on the bind; it is retried on a fresh port, which the
// front doors follow, at most bindAttempts times. Any other failure ends
// the test.
func (h *Harness) startListening(pp **Proc, at *backend, env []string, path string, args ...string) {
	h.t.Helper()
	name := args[0]
	for attempt := 1; ; attempt++ {
		addr := at.get()
		p, err := startProc(name, append(slices.Clip(env), "MEDIAVAULT_LISTEN="+addr), args...)
		if err != nil {
			h.t.Fatal(err)
		}
		h.mu.Lock()
		*pp = p
		h.mu.Unlock()
		if waitReady(h.t, p, addr, path) {
			return
		}
		if attempt == bindAttempts {
			h.t.Fatalf("%s lost its port %d times:\n%s", name, attempt, p.Log())
		}
		h.mu.Lock()
		h.logs = append(h.logs, fmt.Sprintf("%s (lost its port %s):\n%s", name, addr, p.Log()))
		*pp = nil
		h.mu.Unlock()
		at.set(freeAddr(h.t))
	}
}

// backend is the address a front door forwards to; it moves when a
// process is started again on a fresh port.
type backend struct {
	mu   sync.Mutex
	addr string
}

func (b *backend) get() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.addr
}

func (b *backend) set(addr string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.addr = addr
}

// StopEdge stops the edge with SIGTERM.
func (h *Harness) StopEdge() { h.stop(&h.edge) }

func (h *Harness) stop(pp **Proc) {
	h.t.Helper()
	h.mu.Lock()
	p := *pp
	h.mu.Unlock()
	if p == nil {
		return
	}
	code := p.stop(30 * time.Second)
	h.mu.Lock()
	h.logs = append(h.logs, fmt.Sprintf("%s (exit %d):\n%s", p.name, code, p.Log()))
	*pp = nil
	h.mu.Unlock()
	if code != 0 {
		h.t.Errorf("%s exited %d on SIGTERM", p.name, code)
	}
}

// CreateUser runs `mediavault user create --email addr [flags]` on the
// core's database.
func (h *Harness) CreateUser(addr string, flags ...string) {
	h.t.Helper()
	runOnce(h.t, h.coreEnv, append([]string{"user", "create", "--email", addr}, flags...)...)
}

// SignIn signs a new device in by email code through the core's main
// bind; the user must exist (CreateUser).
func (h *Harness) SignIn(addr string) *Session {
	h.t.Helper()
	var start struct {
		RequestID string `json:"request_id"`
	}
	h.Direct().Call("POST", "/core/v1/auth/email/start", "", map[string]any{"email": addr}).Want(h.t, 202, &start)
	var code string
	for deadline := time.Now().Add(20 * time.Second); code == ""; {
		m, ok := h.mail.Wait(time.Until(deadline))
		if !ok {
			h.t.Fatalf("no sign-in code mailed to %s", addr)
		}
		if len(m.To) == 1 && strings.EqualFold(m.To[0], addr) {
			code = m.Code()
		}
	}
	var ts struct {
		AccessToken string `json:"access_token"`
		User        struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	h.Direct().Call("POST", "/core/v1/auth/email/verify", "", map[string]any{
		"request_id": start.RequestID, "email": addr, "code": code,
		"device_name": "edgetest", "device_platform": "ios",
	}).Want(h.t, 200, &ts)
	return &Session{UserID: ts.User.ID, Email: addr, Token: ts.AccessToken}
}

// Enrol creates the edge through the admin API, writes its code file and
// starts it; the edge enrols on that first start.
func (h *Harness) Enrol() {
	h.t.Helper()
	var created struct {
		Edge struct {
			ID string `json:"id"`
		} `json:"edge"`
		Code string `json:"code"`
	}
	h.Direct().Call("POST", "/core/v1/admin/edges", h.Admin.Token, map[string]any{
		"name": "edgetest", "object_url": "https://" + objectsName,
	}).Want(h.t, 201, &created)
	if err := os.WriteFile(h.codeFile, []byte(created.Code+"\n"), 0o600); err != nil {
		h.t.Fatal(err)
	}
	h.EdgeID = created.Edge.ID
	h.StartEdge()
}

// SetPolicy reads the edge's policy, lets change edit it and stores it
// under If-Match; it returns the stored revision.
func (h *Harness) SetPolicy(change func(p map[string]any)) int64 {
	h.t.Helper()
	path := "/core/v1/admin/edges/" + h.EdgeID + "/policy"
	r := h.Direct().Call("GET", path, h.Admin.Token, nil)
	var p map[string]any
	r.Want(h.t, 200, &p)
	change(p)
	var stored struct {
		Revision int64 `json:"revision"`
	}
	h.Direct().Call("PUT", path, h.Admin.Token, p, "If-Match", r.Header.Get("ETag")).Want(h.t, 200, &stored)
	return stored.Revision
}

// Client is an HTTP client placed somewhere on the network.
type Client struct {
	t  *testing.T
	hc *http.Client
}

// Direct is a client whose DNS sends the core's name to the core's front
// door (main bind).
func (h *Harness) Direct() *Client { return h.client(h.fronts.mainBind.Addr().String()) }

// ThroughEdge is a client whose DNS sends both names to the edge machine,
// as for a phone near the edge.
func (h *Harness) ThroughEdge() *Client { return h.client(h.fronts.edgeMachine.Addr().String()) }

func (h *Harness) client(coreAt string) *Client {
	d := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			switch host {
			case coreName:
				return d.DialContext(ctx, network, coreAt)
			case objectsName:
				return d.DialContext(ctx, network, h.fronts.edgeMachine.Addr().String())
			}
			return nil, fmt.Errorf("edgetest: no route to %s", addr)
		},
		TLSClientConfig:   &tls.Config{RootCAs: h.pki.pool, MinVersion: tls.VersionTLS13},
		ForceAttemptHTTP2: true,
	}
	h.t.Cleanup(tr.CloseIdleConnections)
	return &Client{t: h.t, hc: &http.Client{
		Transport: tr, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Resp is an answer read whole.
type Resp struct {
	Status int
	Header http.Header
	Body   []byte
}

// Want fails the test unless the status is want, then decodes the body
// into v (when not nil).
func (r Resp) Want(t *testing.T, want int, v any) {
	t.Helper()
	if r.Status != want {
		t.Fatalf("status %d, want %d: %s", r.Status, want, r.Body)
	}
	if v != nil {
		if err := json.Unmarshal(r.Body, v); err != nil {
			t.Fatalf("decode %s: %v", r.Body, err)
		}
	}
}

// Call sends a request to https://<core's name>path, or to the objects
// name when path is a full https URL; body is JSON when not nil; hdr is
// name, value pairs.
func (c *Client) Call(method, path, token string, body any, hdr ...string) Resp {
	c.t.Helper()
	u := path
	if !strings.HasPrefix(u, "https://") {
		u = "https://" + coreName + path
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			c.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, u, rd)
	if err != nil {
		c.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Add(hdr[i], hdr[i+1])
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	return Resp{resp.StatusCode, resp.Header, b}
}

// RequestLog is the core's access log line for the request that answered
// r (by its X-Request-Id), decoded.
func (h *Harness) RequestLog(r Resp) map[string]any {
	h.t.Helper()
	id := r.Header.Get("X-Request-Id")
	if id == "" {
		h.t.Fatal("the answer has no X-Request-Id")
	}
	// The line is written after the answer: wait for it.
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		for l := range strings.Lines(h.CoreLog()) {
			var m map[string]any
			if json.Unmarshal([]byte(l), &m) == nil && m["msg"] == "http request" && m["request_id"] == id {
				return m
			}
		}
	}
	h.t.Fatalf("no access log line for request %s", id)
	return nil
}
