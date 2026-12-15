//go:build postgres18 && pg_integration && cgo

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/pgstore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport/tlstest"
)

// The isolated PostgreSQL image supplies the production (non-diagnostic)
// executable. Neither replica shares a state lock or probe marker with the
// other. The database coordinates their access to shared state.
const postgresBinary = "/usr/local/bin/neptone-api"

type postgresReplica struct {
	config        string
	public, admin *apiProc
	done          chan struct{}
	exit          error
}

func pgConfigFile(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func pgCommand(ctx context.Context, cfg string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, postgresBinary, args...)
	cmd.Env = append(os.Environ(), "NEPTONE_CONFIG="+cfg)
	return cmd
}

func startPGReplica(t *testing.T, lab *tlstest.Lab, c core.Config) *postgresReplica {
	t.Helper()
	config := pgConfigFile(t, c)
	// Use an explicit shutdown below so cleanup can always reap the process.
	cmd := pgCommand(context.Background(), config, "serve")
	p := &postgresReplica{config: config, public: &apiProc{cmd: cmd, main: c.Listen, lab: lab, log: &syncBuffer{}}, admin: &apiProc{main: string(c.AdminListen), lab: lab}, done: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = p.public.log, p.public.log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		p.exit = cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-p.done:
			case <-time.After(25 * time.Second):
				_ = cmd.Process.Kill()
				<-p.done
				t.Error("replica did not shut down")
			}
		}
		if t.Failed() {
			t.Log(p.public.log.String())
		}
	})
	return p
}

func (p *postgresReplica) probe(t *testing.T, name string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	out, err := pgCommand(ctx, p.config, "probe", name).CombinedOutput()
	if err == nil {
		return true
	}
	if !strings.Contains(string(out), "probe marker unavailable or stale") {
		t.Fatalf("%s probe: %v %s", name, err, out)
	}
	return false
}

func (p *postgresReplica) waitForProbe(t *testing.T, name string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-p.done:
			t.Fatalf("replica exited while waiting for %s: %v", name, p.exit)
		default:
		}
		if p.probe(t, name) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", name)
}

func (p *postgresReplica) assertClosed(t *testing.T) {
	t.Helper()
	if p.probe(t, "readiness") {
		t.Fatal("inactive replica reported ready")
	}
	for _, addr := range []string{p.public.main, p.admin.main} {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			conn.Close()
			t.Fatalf("inactive replica accepted a connection at %s", addr)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("unexpected dial result for %s: %v", addr, err)
		}
	}
}

func disconnectTestWriter(t *testing.T, c pgstore.Config) {
	t.Helper()
	if c.Database != "binary2" || c.Host != "localhost" {
		t.Fatal("requires disposable binary2 database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db, err := pgstore.Open(ctx, c, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Restrict the fault to the single lease holder of this test database.
	// A scalar subquery rejects ambiguous ownership without sending a signal.
	var stopped bool
	err = db.QueryRowContext(ctx, `SELECT pg_terminate_backend((
  SELECT a.pid FROM pg_stat_activity a JOIN pg_locks l ON l.pid=a.pid
  WHERE a.datname=current_database() AND a.usename=current_user
    AND a.application_name='neptone' AND l.locktype='advisory' AND l.granted
    AND a.pid<>pg_backend_pid()
 ),5000)`).Scan(&stopped)
	if err != nil || !stopped {
		t.Fatalf("closing test writer: %v, stopped=%v", err, stopped)
	}
}

func TestPostgresBinaryTakeover(t *testing.T) {
	t.Run("shutdown", func(t *testing.T) { testPostgresHandoff(t, "binary1", "shutdown") })
	t.Run("writer_loss", func(t *testing.T) { testPostgresHandoff(t, "binary2", "writer_loss") })
}

// TestPostgresPromotion is opt-in even in the disposable integration suite.
// /promote.sh stops the first database and waits for the physical replica.
func TestPostgresPromotion(t *testing.T) {
	if os.Getenv("NEPTONE_TEST_PROMOTION") != "1" {
		t.Skip("requires an isolated physical replication pair")
	}
	testPostgresHandoff(t, "promotion1", "promotion")
}

const promotionKey = "4278c2b3-7ce8-4ee8-95cc-1ae20297cb3f"

func promotionPlaylist(t *testing.T, p *apiProc, phone tlstest.Credential, replay bool) string {
	t.Helper()
	id, replayed := createDurablePlaylist(t, p, phone, promotionKey)
	if replayed != replay {
		t.Fatalf("replayed=%v, want %v", replayed, replay)
	}
	return id
}

func createDurablePlaylist(t *testing.T, p *apiProc, phone tlstest.Credential, key string) (string, bool) {
	t.Helper()
	return tryDurablePlaylist(t, p, phone, key, true)
}

func tryDurablePlaylist(t *testing.T, p *apiProc, phone tlstest.Credential, key string, canRetry bool) (string, bool) {
	t.Helper()
	tr := &http.Transport{TLSClientConfig: transport.StrictClientConfig(&phone.TLS, p.lab.ServerPool(), p.lab.Name), DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), "POST", "https://"+p.main+"/v1/me/durable/playlists", strings.NewReader(`{"name":"Promotion mix"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	res, err := (&http.Client{Transport: tr, Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	// A concurrent request may have reserved this key but not yet
	// committed the receipt. Only retry the documented transient conflict.
	if canRetry && res.StatusCode == http.StatusConflict && res.Header.Get("Retry-After") == "1" {
		var problem struct {
			Code string `json:"code"`
		}
		if json.NewDecoder(res.Body).Decode(&problem) != nil || problem.Code != "idempotency_in_progress" {
			t.Fatalf("unexpected conflict: %s", problem.Code)
		}
		res.Body.Close()
		time.Sleep(time.Second)
		return tryDurablePlaylist(t, p, phone, key, false)
	}
	if res.StatusCode != 201 {
		t.Fatalf("durable create status=%d replay=%q", res.StatusCode, res.Header.Get("Idempotent-Replayed"))
	}
	var playlist struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(res.Body).Decode(&playlist); err != nil || !core.ValidID(playlist.ID) || res.Header.Get("Location") != "/v1/me/playlists/"+playlist.ID {
		t.Fatal("invalid durable playlist identity")
	}
	return playlist.ID, res.Header.Get("Idempotent-Replayed") == "true"
}

func postgresCluster(t *testing.T, lab *tlstest.Lab, op tlstest.Credential, database string, activeActive bool, size int) []core.Config {
	t.Helper()
	dir := os.Getenv("NEPTONE_TEST_PG_DIR")
	if dir == "" {
		t.Fatal("requires isolated PostgreSQL harness")
	}
	media := t.TempDir()
	if err := os.WriteFile(filepath.Join(media, ".neptone-library"), []byte("demo\n"), 0600); err != nil {
		t.Fatal(err)
	}
	storage := pgstore.Config{Engine: "postgresql", Host: "localhost", Port: 5432, Database: database, User: "reviewer", RootCA: dir + "/ca.crt", Certificate: dir + "/reviewer.crt", Key: dir + "/reviewer.key", Standby: !activeActive, ActiveActive: activeActive}
	addresses := map[string]bool{}
	nextAddr := func() string {
		for {
			addr := freePort(t)
			if !addresses[addr] {
				addresses[addr] = true
				return addr
			}
		}
	}
	config := func() core.Config {
		return core.Config{
			Storage: storage, Listen: nextAddr(), AdminListen: core.AdminAddress(nextAddr()), ServerName: lab.Name, TLSDir: lab.Dir,
			Libraries: map[string]string{"demo": media}, StateDir: t.TempDir(), ScratchDir: t.TempDir(), BackupDir: t.TempDir(), ExchangeDir: t.TempDir(),
		}
	}
	configs := make([]core.Config, size)
	for i := range configs {
		configs[i] = config()
		if activeActive && i > 0 {
			configs[i].BackupDir = configs[0].BackupDir
			configs[i].ExchangeDir = configs[0].ExchangeDir
		}
	}
	initCfg := configs[0]
	initCfg.Storage.Standby = false
	initCfg.Storage.ActiveActive = false
	initCfg.BootstrapFile = pgConfigFile(t, core.Enrollment{URI: op.URI, Fingerprint: op.Fingerprint, AccountID: "operator", Role: "operator"})
	if out, err := pgCommand(t.Context(), pgConfigFile(t, initCfg), "init").CombinedOutput(); err != nil {
		t.Fatalf("init: %v %s", err, out)
	}
	return configs
}

func testPostgresHandoff(t *testing.T, database, scenario string) {
	promotion := scenario == "promotion"
	lab := tlstest.NewLab(t, tlstest.Options{})
	op := lab.Operator(t, "urn:neptone:operator:primary")
	phone := lab.Listener(t, "urn:neptone:device:phone")
	old := lab.Listener(t, "urn:neptone:device:old")
	configs := postgresCluster(t, lab, op, database, false, 2)
	first, second := configs[0], configs[1]
	active := startPGReplica(t, lab, first)
	active.waitForProbe(t, "readiness")
	var standby *postgresReplica
	if promotion {
		second.Storage.Port = 5433
		db, err := pgstore.Open(t.Context(), second.Storage, true, nil)
		if db != nil {
			db.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "writable primary") {
			t.Fatalf("replica must reject API connections before promotion: %v", err)
		}
	} else {
		standby = startPGReplica(t, lab, second)
		standby.waitForProbe(t, "liveness")
		standby.assertClosed(t)
	}
	client := postgresClient{t, op}
	request, grants, libraries := client.request, client.grants, client.libraries
	client.register(active, phone)
	revoked := client.register(active, old)
	grants(active, []string{"demo"})
	const granted = `[{"id":"demo"}]`
	libraries(active, phone, granted)
	libraries(active, old, granted)
	request(active.admin, op, "DELETE", "/v1/admin/devices/"+revoked, nil, 200)
	request(active.public, old, "GET", "/v1/libraries", nil, 403)
	if !active.probe(t, "readiness") {
		t.Fatal("primary API lost readiness before handoff")
	}
	var playlistID string
	if promotion {
		// Make this the last acknowledged transaction before forcing the cut.
		playlistID = promotionPlaylist(t, active.public, phone, false)
	} else {
		if !standby.probe(t, "liveness") {
			t.Fatal("standby not live")
		}
		standby.assertClosed(t)
	}
	start := time.Now()
	switch scenario {
	case "promotion":
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, "/bin/bash", "/promote.sh").CombinedOutput(); err != nil {
			t.Fatalf("database promotion: %v %s", err, out)
		}
		standby = startPGReplica(t, lab, second)
	case "writer_loss":
		disconnectTestWriter(t, first.Storage)
	case "shutdown":
		if err := active.public.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
	}
	standby.waitForProbe(t, "readiness")
	libraries(standby, phone, granted)
	t.Logf("first successful mTLS request after %s in %s", scenario, time.Since(start))
	request(standby.public, old, "GET", "/v1/libraries", nil, 403)
	request(standby.public, op, "GET", "/v1/admin/status", nil, 403)
	request(standby.admin, phone, "GET", "/v1/me", nil, 403)
	if promotion {
		playlist := request(standby.public, phone, "GET", "/v1/me/playlists/"+playlistID, nil, 200)
		if playlist["id"] != playlistID || playlist["name"] != "Promotion mix" {
			t.Fatal("acknowledged playlist missing after promotion")
		}
		if replayID := promotionPlaylist(t, standby.public, phone, true); replayID != playlistID {
			t.Fatalf("playlist recreated after promotion: %s vs %s", replayID, playlistID)
		}
	}
	grants(standby, []string{})
	libraries(standby, phone, "[]")
	select {
	case <-active.done:
		if scenario != "shutdown" {
			if active.exit == nil || !strings.Contains(active.public.log.String(), pgstore.ErrFenced.Error()) {
				t.Fatalf("lost writer did not exit fenced: %v", active.exit)
			}
		} else if active.exit != nil {
			t.Fatalf("shutdown: %v", active.exit)
		}
	case <-time.After(25 * time.Second):
		t.Fatal("former leader remained running")
	}
	active.assertClosed(t)
	// Restart the old leader with its previous state directory. It should
	// return as standby and must not take over the promoted writer's lease.
	first.Storage.Port = second.Storage.Port
	restarted := startPGReplica(t, lab, first)
	restarted.waitForProbe(t, "liveness")
	restarted.assertClosed(t)
	libraries(standby, phone, "[]")
}

func TestPostgresBinaryActiveActive(t *testing.T) {
	lab := tlstest.NewLab(t, tlstest.Options{})
	op := lab.Operator(t, "urn:neptone:operator:primary")
	phone := lab.Listener(t, "urn:neptone:device:phone")
	old := lab.Listener(t, "urn:neptone:device:old")
	configs := postgresCluster(t, lab, op, "binary3", true, 4)
	first, second := configs[0], configs[1]
	a, b := startPGReplica(t, lab, first), startPGReplica(t, lab, second)
	a.waitForProbe(t, "readiness")
	b.waitForProbe(t, "readiness")
	if !a.probe(t, "readiness") {
		t.Fatal("first replica lost readiness when second started")
	}

	client := postgresClient{t, op}
	request, grants, libraries := client.request, client.grants, client.libraries
	client.register(a, phone)
	revoked := client.register(b, old)
	const granted = `[{"id":"demo"}]`
	grants(b, []string{"demo"})
	libraries(a, old, granted)
	libraries(b, phone, granted)
	grants(a, []string{})
	libraries(b, phone, "[]")
	grants(b, []string{"demo"})
	libraries(a, phone, granted)
	libraries(b, old, granted)
	request(a.admin, op, "DELETE", "/v1/admin/devices/"+revoked, nil, 200)
	request(b.public, old, "GET", "/v1/libraries", nil, 403)

	// Run each pair as parallel subtests so HTTP failures are reported by
	// the requesting goroutine and both responses arrive before inspection.
	race := func(name, left, right string) ([2]string, [2]bool) {
		t.Helper()
		var ids [2]string
		var replay [2]bool
		if !t.Run(name, func(t *testing.T) {
			for i, p := range []*postgresReplica{a, b} {
				t.Run([]string{"first", "second"}[i], func(t *testing.T) {
					t.Parallel()
					ids[i], replay[i] = createDurablePlaylist(t, p.public, phone, []string{left, right}[i])
				})
			}
		}) {
			t.FailNow()
		}
		return ids, replay
	}
	ids, replay := race("distinct_keys", "8fe02ff3-ce22-49ac-8a68-05edf55d49d2", "095c53de-fc91-47f0-94f9-b95fc331052d")
	if ids[0] == ids[1] || replay[0] || replay[1] {
		t.Fatalf("distinct creates: ids=%v replay=%v", ids, replay)
	}
	for i, p := range []*postgresReplica{b, a} {
		if request(p.public, phone, "GET", "/v1/me/playlists/"+ids[i], nil, 200)["id"] != ids[i] {
			t.Fatal("peer's playlist missing")
		}
	}
	shared, replay := race("same_key", promotionKey, promotionKey)
	if shared[0] != shared[1] || replay[0] == replay[1] {
		t.Fatalf("shared create: ids=%v replay=%v", shared, replay)
	}
	for _, p := range []*postgresReplica{a, b} {
		list := request(p.public, phone, "GET", "/v1/me/playlists", nil, 200)
		if items, ok := list["playlists"].([]any); !ok || len(items) != 3 {
			t.Fatalf("want three playlists, got %v", list)
		}
	}

	t.Run("scale_2_to_4_to_2", func(t *testing.T) {
		client := postgresClient{t, op}
		peers := []*postgresReplica{a, b}
		for _, cfg := range configs[2:] {
			p := startPGReplica(t, lab, cfg)
			client.libraries(a, phone, granted)
			p.waitForProbe(t, "readiness")
			client.libraries(p, phone, granted)
			client.request(p.public, old, "GET", "/v1/libraries", nil, 403)
			peers = append(peers, p)
		}

		writes := make([]string, len(peers))
		if !t.Run("concurrent_writes", func(t *testing.T) {
			for i, p := range peers {
				t.Run(fmt.Sprint(i), func(t *testing.T) {
					t.Parallel()
					key := fmt.Sprintf("02cfb944-08ab-49a1-924a-%012d", i)
					id, replay := createDurablePlaylist(t, p.public, phone, key)
					if replay || id == "" {
						t.Fatalf("expected fresh write, id=%q replay=%v", id, replay)
					}
					writes[i] = id
				})
			}
		}) {
			t.FailNow()
		}
		verify := func(p *postgresReplica) {
			t.Helper()
			for _, id := range writes {
				if client.request(p.public, phone, "GET", "/v1/me/playlists/"+id, nil, 200)["id"] != id {
					t.Fatalf("missing write %s", id)
				}
			}
		}
		for _, p := range peers {
			verify(p)
		}
		for i := len(peers) - 1; i >= 2; i-- {
			p := peers[i]
			if err := p.public.cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			client.libraries(b, phone, granted)
			select {
			case <-p.done:
				if p.exit != nil {
					t.Fatal(p.exit)
				}
			case <-time.After(25 * time.Second):
				t.Fatal("scale-in timed out")
			}
			p.assertClosed(t)
			verify(peers[i-1])
		}
		verify(a)
	})

	if err := a.public.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-a.done:
		if a.exit != nil {
			t.Fatalf("shutdown: %v", a.exit)
		}
	case <-time.After(25 * time.Second):
		t.Fatal("first replica remained running")
	}
	a.assertClosed(t)
	if !b.probe(t, "readiness") {
		t.Fatal("survivor lost readiness")
	}
	if promotionPlaylist(t, b.public, phone, true) != shared[0] {
		t.Fatal("survivor lost durable receipt")
	}
	grants(b, []string{})
	libraries(b, phone, "[]")
	request(b.public, old, "GET", "/v1/libraries", nil, 403)

	// Rejoin after a rolling restart, then lose the other process abruptly.
	rejoined := startPGReplica(t, lab, first)
	rejoined.waitForProbe(t, "readiness")
	libraries(rejoined, phone, "[]")
	grants(b, []string{"demo"})
	libraries(rejoined, phone, granted)
	if err := b.public.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-b.done:
		if b.exit == nil {
			t.Fatal("expected abrupt process exit")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("second replica remained running")
	}
	libraries(rejoined, phone, granted)
	request(rejoined.public, old, "GET", "/v1/libraries", nil, 403)
	if id, replayed := createDurablePlaylist(t, rejoined.public, phone, "a2804c62-f5bc-4034-966d-8134db6cc6f4"); replayed || id == shared[0] {
		t.Fatal("survivor failed to create a new playlist")
	}
	if promotionPlaylist(t, rejoined.public, phone, true) != shared[0] {
		t.Fatal("rolling replacement lost receipt")
	}
}

type postgresClient struct {
	*testing.T
	op tlstest.Credential
}

func (c postgresClient) request(p *apiProc, cred tlstest.Credential, method, path string, body any, want int) map[string]any {
	c.Helper()
	got, v := p.call(c.T, &cred.TLS, method, path, body)
	if got != want {
		c.Fatalf("%s %s on %s: got %d, want %d: %v", method, path, p.main, got, want, v)
	}
	return v
}
func (c postgresClient) register(p *postgresReplica, cred tlstest.Credential) string {
	out := c.request(p.admin, c.op, "POST", "/v1/admin/devices", core.Enrollment{URI: cred.URI, Fingerprint: cred.Fingerprint, AccountID: "reader", Role: "listener"}, 201)
	id, _ := out["device_id"].(string)
	if !core.ValidID(id) {
		c.Fatal("missing device id")
	}
	return id
}
func (c postgresClient) grants(p *postgresReplica, libs []string) {
	c.request(p.admin, c.op, "PUT", "/v1/admin/accounts/reader/grants", map[string][]string{"libraries": libs}, 200)
}
func (c postgresClient) libraries(p *postgresReplica, cred tlstest.Credential, want string) {
	c.Helper()
	out := c.request(p.public, cred, "GET", "/v1/libraries", nil, 200)
	b, _ := json.Marshal(out["libraries"])
	if string(b) != want {
		c.Fatalf("libraries: got %s want %s", b, want)
	}
}
