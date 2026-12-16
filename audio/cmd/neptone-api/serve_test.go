package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/enroll"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport/tlstest"
)

func freePort(t *testing.T) string {
	t.Helper()
	l, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	return l.Addr().String()
}

// syncBuffer is a log sink the test can read while the child writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type apiProc struct {
	cmd      *exec.Cmd
	log      *syncBuffer
	main     string
	enroll   string
	lab      *tlstest.Lab
	operator tlstest.Credential
}

// startAPI builds the real binary, initializes a state tree for lab and
// serves it with both listeners.
func startAPI(t *testing.T, lab *tlstest.Lab, operatorURI string) *apiProc {
	t.Helper()
	return startWithAdmin(t, lab, operatorURI, "")
}

func startWithAdmin(t *testing.T, lab *tlstest.Lab, operatorURI, admin string) *apiProc {
	t.Helper()
	if testing.Short() {
		t.Skip("builds and runs the API binary")
	}
	d := t.TempDir()
	bin := filepath.Join(d, "neptone-api")
	if out, e := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); e != nil {
		t.Fatalf("build: %v %s", e, out)
	}
	for _, sub := range []string{"state", "backup", "exchange", "scratch", "media"} {
		if e := os.Mkdir(filepath.Join(d, sub), 0700); e != nil {
			t.Fatal(e)
		}
	}
	if e := os.WriteFile(filepath.Join(d, "media", ".neptone-library"), []byte("demo\n"), 0600); e != nil {
		t.Fatal(e)
	}
	var op tlstest.Credential
	if transport.IsDevice(operatorURI) {
		op = lab.Listener(t, operatorURI) // legacy layout: one shared client root
	} else {
		op = lab.Operator(t, operatorURI)
	}
	boot, _ := json.Marshal(core.Enrollment{URI: op.URI, Fingerprint: op.Fingerprint, AccountID: "operator", Role: "operator"})
	if e := os.WriteFile(filepath.Join(d, "bootstrap.json"), boot, 0600); e != nil {
		t.Fatal(e)
	}
	p := &apiProc{log: &syncBuffer{}, main: freePort(t), enroll: freePort(t), lab: lab, operator: op}
	cfg := core.Config{Listen: p.main, AdminListen: core.AdminAddress(admin), ServerName: lab.Name, StateDir: d + "/state", BackupDir: d + "/backup", ExchangeDir: d + "/exchange", TLSDir: lab.Dir, ScratchDir: d + "/scratch",
		Libraries: map[string]string{"demo": d + "/media"}, BackupIntervalSeconds: 3600,
		Enrollment: &core.EnrollmentConfig{Listen: p.enroll, EnrollAddress: p.enroll, APIAddress: p.main}}
	write := func(name string, c core.Config) string {
		b, _ := json.Marshal(c)
		path := filepath.Join(d, name)
		if e := os.WriteFile(path, b, 0600); e != nil {
			t.Fatal(e)
		}
		return path
	}
	initCfg := cfg
	initCfg.BootstrapFile = filepath.Join(d, "bootstrap.json")
	ic := exec.Command(bin, "init")
	ic.Env = append(os.Environ(), "NEPTONE_CONFIG="+write("init.json", initCfg))
	if out, e := ic.CombinedOutput(); e != nil {
		t.Fatalf("init: %v %s", e, out)
	}
	p.cmd = exec.Command(bin, "serve")
	p.cmd.Env = append(os.Environ(), "NEPTONE_CONFIG="+write("config.json", cfg))
	p.cmd.Stdout, p.cmd.Stderr = p.log, p.log
	if e := p.cmd.Start(); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		done := make(chan error, 1)
		go func() { done <- p.cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			_ = p.cmd.Process.Kill()
		}
		if t.Failed() {
			t.Log(p.log.String())
		}
	})
	for i := 0; i < 100; i++ {
		c1, e1 := net.Dial("tcp", p.main)
		c2, e2 := net.Dial("tcp", p.enroll)
		if e1 == nil {
			c1.Close()
		}
		if e2 == nil {
			c2.Close()
		}
		if e1 == nil && e2 == nil {
			return p
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("API did not start: %s", p.log)
	return nil
}

func (p *apiProc) call(t *testing.T, cert *tls.Certificate, method, path string, body any) (int, map[string]any) {
	t.Helper()
	tr := &http.Transport{TLSClientConfig: transport.StrictClientConfig(cert, p.lab.ServerPool(), p.lab.Name), DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, "https://"+p.main+path, rd)
	res, e := (&http.Client{Transport: tr, Timeout: 10 * time.Second}).Do(req)
	if e != nil {
		t.Fatalf("%s %s: %v", method, path, e)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func TestAdminAddress(t *testing.T) {
	for _, value := range []string{"null", `""`, `":8446"`, `"0.0.0.0:8446"`, `"[::]:8446"`, `"203.0.113.10:8446"`, `"localhost:8446"`, `"127.0.0.1:0"`} {
		var c core.Config
		if json.Unmarshal([]byte(`{"admin_listen":`+value+`}`), &c) == nil {
			t.Errorf("accepted admin_listen %s", value)
		}
	}
	for _, addr := range []string{"127.0.0.1:8446", "[::1]:8446", "10.1.1.3:8446", "[fd00::1]:8446"} {
		var value core.AdminAddress
		if err := json.Unmarshal([]byte(`"`+addr+`"`), &value); err != nil || string(value) != addr {
			t.Errorf("admin address %s: %v", addr, err)
		}
	}
}

func TestServeSplitAdministration(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%v", legacy), func(t *testing.T) {
			uri := "urn:neptone:operator:ops"
			if legacy {
				uri = "urn:neptone:device:operator"
			}
			lab := tlstest.NewLab(t, tlstest.Options{Legacy: legacy})
			addr := freePort(t)
			public := startWithAdmin(t, lab, uri, addr)
			admin := &apiProc{main: addr, lab: lab}
			op := &public.operator.TLS
			for _, path := range []string{"/v1/me", "/v1/admin/status"} {
				if status, _ := public.call(t, op, "GET", path, nil); status != 403 {
					t.Fatalf("public accepted operator on %s: %d", path, status)
				}
				if status, _ := admin.call(t, op, "GET", path, nil); status != 200 {
					t.Fatalf("admin refused operator on %s: %d", path, status)
				}
			}
			if legacy {
				return
			}
			body := map[string]string{"display_name": "Split test"}
			if status, _ := public.call(t, op, "POST", "/v1/admin/accounts", body); status != 403 {
				t.Fatalf("public account write: %d", status)
			}
			status, out := admin.call(t, op, "POST", "/v1/admin/accounts", body)
			if status != 201 {
				t.Fatalf("admin account write: %d", status)
			}
			acct := out["account"].(map[string]any)["id"].(string)
			status, out = admin.call(t, op, "POST", "/v1/admin/enrollments", map[string]string{"account_id": acct, "device_label": "phone"})
			if status != 201 {
				t.Fatalf("admin enrollment: %d", status)
			}
			q, err := enroll.ParseQR(out["qr_payload"].(string))
			if err != nil {
				t.Fatal(err)
			}
			k, _ := mldsa.GenerateKey(mldsa.MLDSA65())
			device, err := enroll.Redeem(context.Background(), q, k, enroll.ClientOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if status, _ := public.call(t, &device.ClientCert, "GET", "/v1/me", nil); status != 200 {
				t.Fatalf("public listener: %d", status)
			}
			for _, path := range []string{"/v1/me", "/v1/admin/status"} {
				if status, _ := admin.call(t, &device.ClientCert, "GET", path, nil); status != 403 {
					t.Fatalf("admin accepted listener on %s: %d", path, status)
				}
			}
		})
	}
}

func TestServeEnrollmentEndToEnd(t *testing.T) {
	lab := tlstest.NewLab(t, tlstest.Options{})
	p := startAPI(t, lab, "urn:neptone:operator:ops")
	st, out := p.call(t, &p.operator.TLS, "POST", "/v1/admin/accounts", map[string]string{"display_name": "Pilot"})
	if st != 201 {
		t.Fatalf("account %d %v", st, out)
	}
	acct := out["account"].(map[string]any)["id"].(string)
	st, out = p.call(t, &p.operator.TLS, "POST", "/v1/admin/enrollments", map[string]string{"account_id": acct, "device_label": "pilot-phone"})
	if st != 201 {
		t.Fatalf("enrollment %d %v", st, out)
	}
	q, e := enroll.ParseQR(out["qr_payload"].(string))
	if e != nil {
		t.Fatal(e)
	}
	k, _ := mldsa.GenerateKey(mldsa.MLDSA65())
	res, e := enroll.Redeem(context.Background(), q, k, enroll.ClientOptions{})
	if e != nil {
		t.Fatalf("redeem: %v\n%s", e, p.log)
	}
	if st, out = p.call(t, &res.ClientCert, "GET", "/v1/me", nil); st != 200 || out["role"] != "listener" {
		t.Fatalf("me %d %v", st, out)
	}
	if st, _ = p.call(t, &res.ClientCert, "GET", "/v1/admin/status", nil); st != 403 {
		t.Fatalf("issued credential on admin route: %d", st)
	}
	tlstest.RunRefusalSuite(t, tlstest.Target{Name: "binary_main", Pace: 50 * time.Millisecond, Addr: p.main, ServerName: lab.Name, Roots: lab.ServerPool(), ClientCert: &res.ClientCert, ClientAuth: true})
	tlstest.RunRefusalSuite(t, tlstest.Target{Name: "binary_enroll", Pace: 300 * time.Millisecond, Addr: p.enroll, ServerName: lab.Name, Roots: lab.ServerPool()})
	for _, want := range []string{`"msg":"serve_started"`, `"msg":"enrollment_listener_started"`, `"issuer":true`, `"msg":"issuing_intermediate_loaded"`} {
		if !strings.Contains(p.log.String(), want) {
			t.Fatalf("log lacks %s", want)
		}
	}
	// The enrollment listener drops a connection that never completes a
	// handshake, and caps new connections per second.
	idle, e := net.Dial("tcp", p.enroll)
	if e != nil {
		t.Fatal(e)
	}
	start := time.Now()
	_ = idle.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, e = idle.Read(make([]byte, 1)); e == nil || time.Since(start) > 6*time.Second {
		t.Fatalf("idle connection kept %v: %v", time.Since(start), e)
	}
	idle.Close()
	time.Sleep(1100 * time.Millisecond)
	refused := 0
	for i := 0; i < 20; i++ {
		if _, e := tlstest.Attempt(p.enroll, transport.PinnedEnrollClientConfig(lab.Name, lab.ServerRootSHA256(), nil)); e != nil {
			refused++
		}
	}
	if refused == 0 {
		t.Fatal("enrollment listener accepted a burst of 20 connections in about a second")
	}
	// The tooling CLI enrolls and renews a simulated device from a payload.
	pki := filepath.Join(t.TempDir(), "neptone-pki")
	if out, e := exec.Command("go", "build", "-o", pki, "../neptone-pki").CombinedOutput(); e != nil {
		t.Fatalf("build pki: %v %s", e, out)
	}
	time.Sleep(1100 * time.Millisecond)
	st, out = p.call(t, &p.operator.TLS, "POST", "/v1/admin/enrollments", map[string]string{"account_id": acct, "device_label": "cli-phone"})
	if st != 201 {
		t.Fatalf("enrollment %d %v", st, out)
	}
	cli := filepath.Join(t.TempDir(), "cli")
	if o, e := exec.Command(pki, "redeem", "-qr", out["qr_payload"].(string), "-dir", cli, "-client-ca", filepath.Join(lab.Dir, transport.ListenerCAFile)).CombinedOutput(); e != nil {
		t.Fatalf("pki redeem: %v %s", e, o)
	}
	loaded, e := transport.Load(filepath.Join(cli, "cert.pem"), filepath.Join(cli, "key.pem"), filepath.Join(cli, "client-ca.pem"), filepath.Join(cli, "server-ca.pem"), lab.Name, false)
	if e != nil {
		t.Fatalf("player cannot load the redeemed credential: %v", e)
	}
	if st, _ = p.call(t, &loaded.Certificates[0], "GET", "/v1/me", nil); st != 200 {
		t.Fatalf("redeemed CLI credential %d", st)
	}
	renewed := filepath.Join(t.TempDir(), "renewed")
	if o, e := exec.Command(pki, "renew", "-tls", cli, "-dir", renewed, "-name", lab.Name, "-connect", p.main).CombinedOutput(); e != nil {
		t.Fatalf("pki renew: %v %s", e, o)
	}
	again, e := transport.Load(filepath.Join(renewed, "cert.pem"), filepath.Join(renewed, "key.pem"), filepath.Join(renewed, "client-ca.pem"), filepath.Join(renewed, "server-ca.pem"), lab.Name, false)
	if e != nil {
		t.Fatal(e)
	}
	if st, _ = p.call(t, &again.Certificates[0], "GET", "/v1/me", nil); st != 200 {
		t.Fatalf("renewed CLI credential %d", st)
	}
	if st, _ = p.call(t, &loaded.Certificates[0], "GET", "/v1/me", nil); st != 403 {
		t.Fatalf("old CLI credential after activation %d", st)
	}
	if strings.Contains(p.log.String(), q.Code) || strings.Contains(p.log.String(), enroll.Selector(q.Code)) {
		t.Fatal("enrollment code logged")
	}
}

func TestServeLegacyClientRoot(t *testing.T) {
	lab := tlstest.NewLab(t, tlstest.Options{Legacy: true})
	p := startAPI(t, lab, "urn:neptone:device:operator")
	st, out := p.call(t, &p.operator.TLS, "GET", "/v1/admin/status", nil)
	if st != 200 {
		t.Fatalf("legacy operator %d %v", st, out)
	}
	if st, out = p.call(t, &p.operator.TLS, "POST", "/v1/admin/accounts", map[string]string{"display_name": "Legacy", "id": "legacy"}); st != 201 {
		t.Fatalf("account %d %v", st, out)
	}
	if st, out = p.call(t, &p.operator.TLS, "POST", "/v1/admin/enrollments", map[string]string{"account_id": "legacy", "device_label": "x"}); st != 503 {
		t.Fatalf("legacy layout must not issue: %d %v", st, out)
	}
	if !strings.Contains(p.log.String(), "tls_trust_migration") || !strings.Contains(p.log.String(), "issuing_intermediate_absent") {
		t.Fatalf("legacy warning missing: %s", p.log)
	}
}

// TestServeRotatesIssuerWithoutRestart replaces the issuing files under a
// running server: it reloads them within one poll, devices issued under the
// old intermediate keep working, and new devices get the new one.
func TestServeRotatesIssuerWithoutRestart(t *testing.T) {
	lab := tlstest.NewLab(t, tlstest.Options{})
	p := startAPI(t, lab, "urn:neptone:operator:ops")
	enrollOne := func(label string) *enroll.RedeemResult {
		t.Helper()
		st, out := p.call(t, &p.operator.TLS, "POST", "/v1/admin/enrollments", map[string]string{"account_id": "rot", "device_label": label})
		if st != 201 {
			t.Fatalf("enrollment %d %v", st, out)
		}
		q, e := enroll.ParseQR(out["qr_payload"].(string))
		if e != nil {
			t.Fatal(e)
		}
		k, _ := mldsa.GenerateKey(mldsa.MLDSA65())
		res, e := enroll.Redeem(context.Background(), q, k, enroll.ClientOptions{})
		if e != nil {
			t.Fatal(e)
		}
		return res
	}
	if st, out := p.call(t, &p.operator.TLS, "POST", "/v1/admin/accounts", map[string]string{"display_name": "Rotation", "id": "rot"}); st != 201 {
		t.Fatalf("account %d %v", st, out)
	}
	old := enrollOne("rot-one")
	// A keep-alive connection open across an issuer-only rotation survives.
	kc, e := tls.Dial("tcp", p.main, transport.StrictClientConfig(&p.operator.TLS, lab.ServerPool(), lab.Name))
	if e != nil {
		t.Fatal(e)
	}
	defer kc.Close()
	kr := bufio.NewReader(kc)
	keepAlive := func() error {
		if _, e := io.WriteString(kc, "GET /v1/admin/status HTTP/1.1\r\nHost: x\r\n\r\n"); e != nil {
			return e
		}
		res, e := http.ReadResponse(kr, nil)
		if e != nil {
			return e
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode != 200 {
			return fmt.Errorf("status %d", res.StatusCode)
		}
		return nil
	}
	if e := keepAlive(); e != nil {
		t.Fatal(e)
	}
	second, key, e := transport.NewIssuingIntermediate(lab.ListenerRoot, lab.ListenerRootKey, 46*time.Hour)
	if e != nil {
		t.Fatal(e)
	}
	// Write the key first and the certificate last; a poll that sees a
	// mismatched pair keeps the previous bundle.
	lab.Write(t, transport.IssuingKeyFile, tlstest.KeyPEM(t, key))
	lab.Write(t, transport.IssuingCAFile, tlstest.PEM(second))
	deadline := time.Now().Add(25 * time.Second)
	for {
		_, status := p.call(t, &p.operator.TLS, "GET", "/v1/admin/status", nil)
		if int64(status["issuing_ca_expiry_unix"].(float64)) == second.NotAfter.Unix() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("intermediate not reloaded: %v", status)
		}
		time.Sleep(500 * time.Millisecond)
	}
	if st, _ := p.call(t, &old.ClientCert, "GET", "/v1/me", nil); st != 200 {
		t.Fatalf("device under the previous intermediate after rotation: %d", st)
	}
	if e := keepAlive(); e != nil {
		t.Fatalf("connection dropped by an issuer-only rotation: %v", e)
	}
	if next := enrollOne("rot-two"); !next.Chain[1].Equal(second) {
		t.Fatal("new device not under the new intermediate")
	}
	for _, want := range []string{`"msg":"tls_bundle_rotated","connections_closed":false`, `"msg":"issuing_intermediate_short_lifetime"`} {
		if !strings.Contains(p.log.String(), want) {
			t.Fatalf("log lacks %s", want)
		}
	}
	// A broken reload is rejected, logged and counted with its reason; the
	// loaded bundle stays in force.
	if e := os.Remove(filepath.Join(lab.Dir, transport.IssuingKeyFile)); e != nil {
		t.Fatal(e)
	}
	deadline = time.Now().Add(25 * time.Second)
	for !strings.Contains(p.log.String(), `"msg":"tls_bundle_rejected","reason":"issuer_incomplete"`) {
		if time.Now().After(deadline) {
			t.Fatalf("rejected reload not logged: %s", p.log)
		}
		time.Sleep(500 * time.Millisecond)
	}
	_, m := p.call(t, &p.operator.TLS, "GET", "/v1/admin/metrics", nil)
	counters := m["counters"].(map[string]any)
	if counters["tls_bundle_reload_rejected_issuer_incomplete"].(float64) != 1 || counters["tls_bundle_reload_rejected"].(float64) < 1 {
		t.Fatalf("rejection counters %v", counters)
	}
	time.Sleep(11 * time.Second) // another poll of the same broken directory
	if strings.Count(p.log.String(), `"reason":"issuer_incomplete"`) != 1 {
		t.Fatal("the same rejection was logged twice")
	}
	if _, status := p.call(t, &p.operator.TLS, "GET", "/v1/admin/status", nil); int64(status["issuing_ca_expiry_unix"].(float64)) != second.NotAfter.Unix() {
		t.Fatal("rejected reload replaced the bundle")
	}
}

// TestServeEnrollmentListenerSurface: OPTIONS * gets the same 404 as any
// other request, and one source cannot hold more than its connection budget.
func TestServeEnrollmentListenerSurface(t *testing.T) {
	lab := tlstest.NewLab(t, tlstest.Options{})
	p := startAPI(t, lab, "urn:neptone:operator:ops")
	raw := func(line string) (int, string, map[string]any) {
		t.Helper()
		time.Sleep(300 * time.Millisecond) // per-source start budget
		c, e := tls.Dial("tcp", p.enroll, transport.PinnedEnrollClientConfig(lab.Name, lab.ServerRootSHA256(), nil))
		if e != nil {
			t.Fatal(e)
		}
		defer c.Close()
		if _, e = io.WriteString(c, line+"\r\nHost: x\r\n\r\n"); e != nil {
			t.Fatal(e)
		}
		res, e := http.ReadResponse(bufio.NewReader(c), nil)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, res.Header.Get("Content-Type"), out
	}
	st1, ct1, b1 := raw("OPTIONS * HTTP/1.1")
	st2, ct2, b2 := raw("GET /v1/nothing HTTP/1.1")
	if st1 != 404 || st2 != 404 || ct1 != ct2 || b1["code"] != "not_found" || len(b1) != len(b2) {
		t.Fatalf("OPTIONS * %d %s %v; GET %d %s %v", st1, ct1, b1, st2, ct2, b2)
	}
	// Four connections from one address may wait in the handshake; a fifth
	// is closed at once. The budget frees when they go.
	time.Sleep(1100 * time.Millisecond)
	var held []net.Conn
	for range 4 {
		c, e := net.Dial("tcp", p.enroll)
		if e != nil {
			t.Fatal(e)
		}
		held = append(held, c)
		time.Sleep(300 * time.Millisecond)
	}
	time.Sleep(1100 * time.Millisecond)
	fifth, e := net.Dial("tcp", p.enroll)
	if e != nil {
		t.Fatal(e)
	}
	_ = fifth.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, e = fifth.Read(make([]byte, 1)); e == nil || errors.Is(e, os.ErrDeadlineExceeded) {
		t.Fatalf("fifth connection from one source admitted: %v", e)
	}
	fifth.Close()
	_ = held[0].SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, e = held[0].Read(make([]byte, 1)); !errors.Is(e, os.ErrDeadlineExceeded) {
		t.Fatalf("held connection closed early: %v", e)
	}
	for _, c := range held {
		c.Close()
	}
	time.Sleep(1100 * time.Millisecond)
	if st, _, _ := raw("GET /v1/nothing HTTP/1.1"); st != 404 {
		t.Fatal("source budget not released")
	}
}
