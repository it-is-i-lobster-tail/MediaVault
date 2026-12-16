//go:build neptone_system

package harness

import (
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

// Suite is shared by every scenario of one run.
type Suite struct {
	Env      *Env
	Contract *Contract

	serverPool *x509.CertPool
	serverRoot *x509.Certificate

	ScanMu    sync.Mutex // one indexer run at a time
	PodcastMu sync.Mutex // one podcast pipeline (publish/collect/inspect) at a time
	enrollMu  sync.Mutex
	enrollLog []time.Time

	knownMu sync.Mutex
	known   []KnownRecord

	secretMu sync.Mutex
	secrets  map[string]string // secret value -> what it is
}

// RecordSecret remembers a value that must never appear in service logs
// (enrollment codes, the console secret); S23 greps the logs for them.
func (s *Suite) RecordSecret(value, what string) {
	if len(value) < 8 {
		return
	}
	s.secretMu.Lock()
	defer s.secretMu.Unlock()
	if s.secrets == nil {
		s.secrets = map[string]string{}
	}
	s.secrets[value] = what
}

// Secrets returns the recorded secrets (value -> description).
func (s *Suite) Secrets() map[string]string {
	s.secretMu.Lock()
	defer s.secretMu.Unlock()
	out := make(map[string]string, len(s.secrets))
	for k, v := range s.secrets {
		out[k] = v
	}
	return out
}

var (
	suiteOnce sync.Once
	suite     *Suite
	suiteErr  error
)

// Shared returns the run's suite, loading the stack description and the
// contract on first use.
func Shared() (*Suite, error) {
	suiteOnce.Do(func() {
		env, e := LoadEnv()
		if e != nil {
			suiteErr = e
			return
		}
		c, e := LoadContract(filepath.Join(env.Root, "audio", "api", "neptone.yaml"))
		if e != nil {
			suiteErr = e
			return
		}
		pemBytes, e := os.ReadFile(filepath.Join(env.Out, "server-ca.pem"))
		if e != nil {
			suiteErr = e
			return
		}
		b, _ := pem.Decode(pemBytes)
		if b == nil {
			suiteErr = fmt.Errorf("server-ca.pem: no certificate")
			return
		}
		root, e := x509.ParseCertificate(b.Bytes)
		if e != nil {
			suiteErr = e
			return
		}
		pool := x509.NewCertPool()
		pool.AddCert(root)
		suite = &Suite{Env: env, Contract: c, serverPool: pool, serverRoot: root}
	})
	return suite, suiteErr
}

// ServerPool trusts the API's server root only.
func (s *Suite) ServerPool() *x509.CertPool { return s.serverPool }

// ServerRoot is the API's server root.
func (s *Suite) ServerRoot() *x509.Certificate { return s.serverRoot }

// H is the harness handle of one scenario.
type H struct {
	*Suite
	T    *testing.T
	ID   string // scenario id, e.g. "S07"
	Dir  string // artifact directory of the scenario
	Op   *Client
	tmu  sync.Mutex
	tw   *os.File
	devs []*Device
}

// New prepares a scenario handle: artifact directory, transcript and an
// operator client.
func New(t *testing.T, id string) *H {
	t.Helper()
	s, e := Shared()
	if e != nil {
		t.Fatalf("system-test stack: %v", e)
	}
	h := &H{Suite: s, T: t, ID: id, Dir: filepath.Join(s.Env.Artifacts, id)}
	if e := os.MkdirAll(h.Dir, 0o755); e != nil {
		t.Fatal(e)
	}
	f, e := os.OpenFile(filepath.Join(h.Dir, "transcript.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if e != nil {
		t.Fatal(e)
	}
	h.tw = f
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("transcript: %s", filepath.Join(h.Dir, "transcript.log"))
		}
		for _, d := range h.devs {
			d.Close()
		}
		if h.Op != nil {
			h.Op.Close()
		}
		h.tmu.Lock()
		f.Close()
		h.tw = nil
		h.tmu.Unlock()
	})
	h.Op = h.operatorClient("operator", filepath.Join(s.Env.Out, "devices", "operator"))
	return h
}

func (h *H) operatorClient(name, dir string) *Client {
	cfg, e := transport.Load(filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"), filepath.Join(dir, "client-ca.pem"), filepath.Join(dir, "server-ca.pem"), h.Env.ServerName, false)
	if e != nil {
		h.T.Fatalf("%s credential %s: %v", name, dir, e)
	}
	return newClient(h, name, h.APIAddr(), h.APIHost(), cfg)
}

// APIAddr is the dialed address of the main listener.
func (h *H) APIAddr() string { return fmt.Sprintf("127.0.0.1:%d", h.Env.APIPort) }

// APIHost is the URL host (server name and published port).
func (h *H) APIHost() string { return fmt.Sprintf("%s:%d", h.Env.ServerName, h.Env.APIPort) }

// EnrollAddr is the dialed address of the enrollment listener.
func (h *H) EnrollAddr() string { return fmt.Sprintf("127.0.0.1:%d", h.Env.EnrollPort) }

// ConsoleAddr is the dialed address of the console.
func (h *H) ConsoleAddr() string { return fmt.Sprintf("127.0.0.1:%d", h.Env.ConsolePort) }

func (h *H) transcript(who, method, path string, status int, rid string, d time.Duration, note string) {
	h.tmu.Lock()
	defer h.tmu.Unlock()
	if h.tw == nil {
		return
	}
	fmt.Fprintf(h.tw, "%s %-10s %-6s %-70s %3d %6.0fms %s %s\n", time.Now().UTC().Format("15:04:05.000"), who, method, path, status, float64(d.Microseconds())/1000, rid, note)
}

// Logf writes a step to the transcript and the test log.
func (h *H) Logf(format string, a ...any) {
	h.T.Helper()
	msg := fmt.Sprintf(format, a...)
	h.tmu.Lock()
	if h.tw != nil {
		fmt.Fprintf(h.tw, "%s ---- %s\n", time.Now().UTC().Format("15:04:05.000"), msg)
	}
	h.tmu.Unlock()
	h.T.Log(msg)
}

// Step logs a named step (readable failure context).
func (h *H) Step(name string) { h.T.Helper(); h.Logf("step: %s", name) }

// Unique returns a label prefix-xxxxxx valid as an account id or device label.
func Unique(prefix string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return strings.ToLower(prefix) + "-" + hex.EncodeToString(b)
}

// UUID returns a lowercase random UUID v4 (idempotency keys).
func UUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	x := hex.EncodeToString(b)
	return x[:8] + "-" + x[8:12] + "-" + x[12:16] + "-" + x[16:20] + "-" + x[20:]
}

// WriteArtifact stores a file in the scenario's artifact directory.
func (h *H) WriteArtifact(name string, b []byte) string {
	p := filepath.Join(h.Dir, name)
	_ = os.WriteFile(p, b, 0o644)
	return p
}
