package edgetest

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// dial opens a TLS connection to addr with the given server name and
// client settings and reports the handshake's outcome.
func dial(t *testing.T, h *Harness, addr, sni string, mod func(*tls.Config)) (*tls.ConnectionState, error) {
	t.Helper()
	cfg := &tls.Config{RootCAs: h.pki.pool, ServerName: sni}
	mod(cfg)
	d := &net.Dialer{Timeout: 5 * time.Second}
	c, err := tls.DialWithDialer(d, "tcp", addr, cfg)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	st := c.ConnectionState()
	return &st, nil
}

// Every listener of the front doors is TLS 1.3 with the hybrid group
// only: a client that offers anything else is refused.
func TestHarnessListenersAreHybridOnly(t *testing.T) {
	h := New(t)
	targets := []struct{ name, addr, sni string }{
		{"main bind", h.fronts.mainBind.Addr().String(), coreName},
		{"edge bind (core name via the edge machine)", h.fronts.edgeMachine.Addr().String(), coreName},
		{"objects name", h.fronts.edgeMachine.Addr().String(), objectsName},
	}
	for _, tc := range targets {
		t.Run(tc.name, func(t *testing.T) {
			st, err := dial(t, h, tc.addr, tc.sni, func(c *tls.Config) {
				c.MinVersion, c.CurvePreferences = tls.VersionTLS13, []tls.CurveID{tls.X25519MLKEM768}
			})
			if err != nil {
				t.Fatalf("hybrid client: %v", err)
			}
			if st.Version != tls.VersionTLS13 || st.CurveID != tls.X25519MLKEM768 {
				t.Errorf("agreed version %#x group %v", st.Version, st.CurveID)
			}
			for _, g := range []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384} {
				if _, err := dial(t, h, tc.addr, tc.sni, func(c *tls.Config) {
					c.MinVersion, c.CurvePreferences = tls.VersionTLS13, []tls.CurveID{g}
				}); err == nil {
					t.Errorf("a classical-only client (%v) was accepted", g)
				}
			}
			if _, err := dial(t, h, tc.addr, tc.sni, func(c *tls.Config) {
				c.MinVersion, c.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
			}); err == nil {
				t.Error("a TLS 1.2 client was accepted")
			}
		})
	}
}

// The edge process gets only its own settings and no core secret.
func TestHarnessEdgeEnvironmentHoldsNoCoreSecret(t *testing.T) {
	h := New(t)
	h.Enrol()
	read := func(p *Proc) []string {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", p.cmd.Process.Pid))
		if err != nil {
			t.Skipf("no /proc: %v", err)
		}
		return strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
	}
	h.mu.Lock()
	edge, core := h.edge, h.core
	h.mu.Unlock()
	coreEnv := strings.Join(read(core), "\n")
	for _, kv := range read(edge) {
		k, v, _ := strings.Cut(kv, "=")
		switch {
		case k == "PATH" || k == "HOME":
		case strings.HasPrefix(k, "MEDIAVAULT_EDGE_"):
		case k == "MEDIAVAULT_DATA_DIR" || k == "MEDIAVAULT_LISTEN" || k == "MEDIAVAULT_TRUSTED_PROXIES" ||
			k == "MEDIAVAULT_STORE" || k == "MEDIAVAULT_STORE_DIR":
		default:
			t.Errorf("unexpected variable in the edge's environment: %s", k)
		}
		for _, secret := range []string{"KEY_FILE", "POSTGRES", "SMTP", "SECRET", "TOKEN"} {
			if strings.Contains(k, secret) {
				t.Errorf("the edge's environment holds %s", k)
			}
		}
		if v != "" && k != "HOME" && k != "PATH" && strings.Contains(coreEnv, "SMTP_PASSWORD_FILE="+v) {
			t.Errorf("%s shares a core secret path", k)
		}
	}
	if h.EdgeDir == h.CoreDir || h.ColdDir == h.OriginDir {
		t.Error("the edge shares a directory with the core")
	}
}

// via_edge is a boolean that only the edge bind's mark can make true;
// forged, duplicated or odd copies of the header never do, and no header
// value reaches the log.
func TestHarnessViaEdgeIsABooleanOfTheBind(t *testing.T) {
	h := New(t)
	h.Enrol()
	// Account routes pass through the edge only while a service is on
	// there.
	h.SetPolicy(func(p map[string]any) { p["services"] = map[string]any{"video": map[string]any{"mode": "serve"}} })
	cases := []struct {
		name   string
		c      *Client
		hdr    []string
		wantTr bool
	}{
		{"direct, none", h.Direct(), nil, false},
		{"direct, forged edge", h.Direct(), []string{"X-MediaVault-Via", "edge"}, false},
		{"direct, forged twice", h.Direct(), []string{"X-MediaVault-Via", "edge", "X-MediaVault-Via", "edge"}, false},
		{"direct, forged other", h.Direct(), []string{"X-MediaVault-Via", "SECRET-VALUE-1"}, false},
		{"direct, forged with XFF", h.Direct(), []string{"X-MediaVault-Via", "edge", "X-Forwarded-For", "203.0.113.5"}, false},
		{"through the edge, none", h.ThroughEdge(), nil, true},
		{"through the edge, client says other", h.ThroughEdge(), []string{"X-MediaVault-Via", "SECRET-VALUE-2"}, true},
		{"through the edge, client sends two", h.ThroughEdge(), []string{"X-MediaVault-Via", "edge", "X-MediaVault-Via", "x"}, true},
	}
	for _, tc := range cases {
		r := tc.c.Call("GET", "/core/v1/me", h.Admin.Token, nil, tc.hdr...)
		r.Want(t, 200, nil)
		l := h.RequestLog(r)
		got, ok := l["via_edge"].(bool)
		if !ok || got != tc.wantTr {
			t.Errorf("%s: via_edge = %#v, want %v", tc.name, l["via_edge"], tc.wantTr)
		}
	}
	if log := h.CoreLog(); strings.Contains(log, "SECRET-VALUE") {
		t.Error("a forged header value reached the core's log")
	}
}

// The objects name passes only /o/v1/ and /s/v1/ to the edge process:
// with the edge down those answer 502 (the proxy found no backend), the
// rest 404 without a backend.
func TestHarnessObjectsNameSplit(t *testing.T) {
	h := New(t)
	h.Enrol()
	h.StopEdge()
	c := h.ThroughEdge()
	for p, want := range map[string]int{
		"/o/v1/x": 502, "/s/v1/x": 502, "/healthz": 404, "/core/v1/me": 404, "/o/v2/x": 404, "/s/v1": 404, "/": 404,
	} {
		if r := c.Call("GET", "https://"+objectsName+p, "", nil); r.Status != want {
			t.Errorf("%s on the objects name: %d, want %d", p, r.Status, want)
		}
	}
	// The edge name never reaches the core.
	if r := c.Call("GET", "https://"+objectsName+"/core/v1/server", "", nil); r.Status == 200 {
		t.Error("the objects name served a core path")
	}
}

// Two harnesses at once share nothing.
func TestHarnessParallelA(t *testing.T) { t.Parallel(); parallelBody(t) }
func TestHarnessParallelB(t *testing.T) { t.Parallel(); parallelBody(t) }
func TestHarnessParallelC(t *testing.T) { t.Parallel(); parallelBody(t) }

func parallelBody(t *testing.T) {
	h := New(t)
	h.Enrol()
	// Account routes pass through the edge only while a service is on
	// there.
	h.SetPolicy(func(p map[string]any) { p["services"] = map[string]any{"video": map[string]any{"mode": "serve"}} })
	h.Direct().Call("GET", "/core/v1/admin/edges/"+h.EdgeID, h.Admin.Token, nil).Want(t, 200, nil)
	if h.ThroughEdge().Call("GET", "/core/v1/me", h.Admin.Token, nil).Status != 200 {
		t.Error("through the edge")
	}
	if h.coreAt.get() == h.edgeAt.get() {
		t.Error("same address twice")
	}
}

// A port taken between finding it free and the child's bind costs a retry
// on a fresh port, not the test: here a stranger that answers every path
// holds the core's port, so it must not pass for the core either.
func TestHarnessPortTakenBeforeBind(t *testing.T) {
	h := New(t)
	h.StopCore()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stranger := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})}
	go stranger.Serve(ln)
	defer stranger.Close()
	taken := ln.Addr().String()
	h.coreAt.set(taken)
	h.StartCore()
	if h.coreAt.get() == taken {
		t.Fatal("the core claims the taken port")
	}
	if !strings.Contains(h.CoreLog(), `"addr":"`+h.coreAt.get()+`"`) {
		t.Error("the core does not listen where the front door forwards")
	}
	h.Direct().Call("GET", "/core/v1/me", h.Admin.Token, nil).Want(t, 200, nil)
}

// The core restarts while the edge keeps running; the edge survives and
// the core's state stays.
func TestHarnessCoreRestartWithEdgeRunning(t *testing.T) {
	h := New(t)
	h.Enrol()
	h.SetPolicy(func(p map[string]any) {
		p["services"] = map[string]any{"video": map[string]any{"mode": "pass"}}
	})
	for i := 0; i < 2; i++ {
		h.StopCore()
		time.Sleep(1500 * time.Millisecond) // the edge polls a dead core
		h.mu.Lock()
		dead := h.edge.exited()
		h.mu.Unlock()
		if dead {
			t.Fatalf("the edge exited while the core was down:\n%s", h.EdgeLog())
		}
		h.StartCore()
	}
	if h.Admin = h.SignIn("admin@example.test"); h.Admin.Token == "" {
		t.Fatal("no sign-in after restarts")
	}
	var e struct {
		State string `json:"state"`
	}
	h.Direct().Call("GET", "/core/v1/admin/edges/"+h.EdgeID, h.Admin.Token, nil).Want(t, 200, &e)
	if e.State != "active" {
		t.Errorf("edge state %q after core restarts", e.State)
	}
	if log := h.EdgeLog(); strings.Contains(log, "panic") {
		t.Errorf("the edge panicked:\n%s", log)
	}
}
