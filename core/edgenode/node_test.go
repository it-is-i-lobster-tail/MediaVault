package edgenode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// The in-process core: the real edgecore service on the test database,
// behind TLS 1.3 with the groups a test chooses.

type coreKeys struct{}

func (coreKeys) EdgeTicketKey(id string) (vault.Key, error) {
	h := sha256.Sum256([]byte("edge node test ticket key " + id))
	return vault.KeyFromBytes(h[:])
}

func (k coreKeys) CoreTicketKey() (vault.Key, error) { return k.EdgeTicketKey("core") }

func (k coreKeys) CoreAudienceTicketKey() (vault.Key, error) { return k.EdgeTicketKey("core audience") }

type coreRevision struct{}

func (coreRevision) Revision(context.Context) (int64, error) { return 1, nil }

type noUsers struct{}

func (noUsers) Authenticate(context.Context, string) (auth.Principal, error) {
	return auth.Principal{}, auth.ErrUnauthenticated
}

type testCore struct {
	svc    *edgecore.Service
	ts     *httptest.Server
	caFile string
	group  atomic.Uint32 // the key exchange of the last request
	// hook, when set, sees every request first and answers it by
	// returning true.
	hook atomic.Pointer[func(http.ResponseWriter, *http.Request) bool]
}

func newTestCore(t *testing.T, groups ...tls.CurveID) *testCore {
	t.Helper()
	d, err := db.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	c := &testCore{}
	if c.svc, err = edgecore.New(edgecore.Deps{DB: d, Keys: coreKeys{}, Access: coreRevision{}}); err != nil {
		t.Fatal(err)
	}
	h, err := httpapi.New(httpapi.Options{Auth: noUsers{}, EdgeAuth: c.svc})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.svc.Mount(h); err != nil {
		t.Fatal(err)
	}
	inner := h.Handler()
	c.ts = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.group.Store(uint32(r.TLS.CurveID))
		if h := c.hook.Load(); h != nil && (*h)(w, r) {
			return
		}
		inner.ServeHTTP(w, r)
	}))
	c.ts.TLS = &tls.Config{MinVersion: tls.VersionTLS13, CurvePreferences: groups}
	c.ts.StartTLS()
	t.Cleanup(c.ts.Close)
	c.caFile = filepath.Join(t.TempDir(), "core-ca.pem")
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.ts.Certificate().Raw})
	if err := os.WriteFile(c.caFile, ca, 0o600); err != nil {
		t.Fatal(err)
	}
	return c
}

// code makes the edge on the core and returns its enrolment code.
func (c *testCore) code(t *testing.T) string {
	t.Helper()
	ans, err := c.svc.CreateEdge(context.Background(), coregen.CreateEdgeRequestObject{
		Body: &coregen.CreateEdgeJSONRequestBody{Name: "edge", ObjectURL: "https://objects.example"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	if err := ans.VisitCreateEdgeResponse(rec); err != nil {
		t.Fatal(err)
	}
	var b struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil || b.Code == "" {
		t.Fatalf("create edge: %d %s", rec.Code, rec.Body)
	}
	return b.Code
}

// edgeDirs is one edge's disk: kept across restarts.
type edgeDirs struct {
	base, codeFile string
}

func newEdgeDirs(t *testing.T, code string) edgeDirs {
	t.Helper()
	d := edgeDirs{base: t.TempDir()}
	if code != "" {
		d.codeFile = filepath.Join(d.base, "code")
		if err := os.WriteFile(d.codeFile, []byte(code+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func (d edgeDirs) environ(c *testCore, extra ...string) []string {
	env := []string{
		"MEDIAVAULT_EDGE_CORE_URL=https://example.com", // the name on httptest's certificate
		"MEDIAVAULT_EDGE_CORE_ADDR=" + c.ts.Listener.Addr().String(),
		"MEDIAVAULT_EDGE_CORE_CA_FILE=" + c.caFile,
		"MEDIAVAULT_DATA_DIR=" + filepath.Join(d.base, "data"),
		"MEDIAVAULT_EDGE_HOT_DIR=" + filepath.Join(d.base, "hot"),
		"MEDIAVAULT_EDGE_HOT_MAX_BYTES=1048576",
		"MEDIAVAULT_STORE=fs",
		"MEDIAVAULT_STORE_DIR=" + filepath.Join(d.base, "cold"),
		"MEDIAVAULT_LISTEN=127.0.0.1:0",
	}
	if d.codeFile != "" {
		env = append(env, "MEDIAVAULT_EDGE_ENROLMENT_CODE_FILE="+d.codeFile)
	}
	return append(env, extra...)
}

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func startEdge(t *testing.T, environ []string, logs *logBuffer) (*node, error) {
	t.Helper()
	s, err := LoadSettings(environ)
	if err != nil {
		t.Fatal(err)
	}
	n, err := start(context.Background(), s, "test", slog.New(slog.NewTextHandler(logs, nil)), time.Now)
	if err == nil {
		t.Cleanup(n.close)
	}
	return n, err
}

func mustStart(t *testing.T, environ []string, logs *logBuffer) *node {
	t.Helper()
	n, err := startEdge(t, environ, logs)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// onDisk is edge.json's credential and ticket key as stored.
type onDisk struct {
	Credential    string `json:"credential"`
	TicketKey     string `json:"ticket_key"`
	EdgeID        string `json:"edge_id"`
	RotatingSince int64  `json:"rotating_since"`
	Pending       string `json:"pending_credential"`
}

func readDisk(t *testing.T, d edgeDirs) onDisk {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(d.base, "data", stateFile))
	if err != nil {
		t.Fatal(err)
	}
	var o onDisk
	if err := json.Unmarshal(b, &o); err != nil {
		t.Fatal(err)
	}
	return o
}

// TestFirstStartEnrolsThenReuses: the first start enrols over a
// post-quantum TLS 1.3 link and writes a 0600 edge.json in a 0700 data
// directory; the second start needs no code and signs in with what it
// saved. Nothing secret reaches the log.
func TestFirstStartEnrolsThenReuses(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	logs := &logBuffer{}
	n := mustStart(t, d.environ(core), logs)
	if tls.CurveID(core.group.Load()) != tls.X25519MLKEM768 {
		t.Fatalf("the link agreed %v", tls.CurveID(core.group.Load()))
	}
	for p, want := range map[string]os.FileMode{filepath.Join(d.base, "data"): 0o700, filepath.Join(d.base, "data", stateFile): 0o600} {
		st, err := os.Stat(p)
		if err != nil || st.Mode().Perm() != want {
			t.Fatalf("%s: %v %v, want %04o", p, st, err, want)
		}
	}
	first := readDisk(t, d)
	if first.EdgeID != n.st.edgeID || !uuidShaped(first.EdgeID) {
		t.Fatalf("edge id %q", first.EdgeID)
	}
	key, _ := coreKeys{}.EdgeTicketKey(first.EdgeID)
	var want bytes.Buffer
	_ = key.WriteBase64URL(&want)
	if first.TicketKey != want.String() {
		t.Fatal("the stored ticket key is not the core's for this edge id")
	}
	n.close()

	// The code is gone: a second start must not need it.
	if err := os.Remove(d.codeFile); err != nil {
		t.Fatal(err)
	}
	for _, env := range [][]string{d.environ(core), (edgeDirs{base: d.base}).environ(core)} {
		n2 := mustStart(t, env, logs)
		if n2.st.edgeID != first.EdgeID {
			t.Fatal("a second start enrolled again")
		}
		if err := n2.rotate(context.Background()); err != nil {
			t.Fatalf("the saved credential does not sign in: %v", err)
		}
		n2.close()
	}
	last := readDisk(t, d)
	for _, s := range []string{first.Credential, first.TicketKey, last.Credential} {
		if strings.Contains(logs.String(), s) {
			t.Fatal("a secret of edge.json is in the log")
		}
	}
}

// checkingTransport asserts, on every request the edge sends, that the
// credential it presents is saved in edge.json (current or pending), and
// that no credential is presented again after a newer one was. drop names
// requests that fail: "before" (a rotation that never reaches the core),
// "after" (a rotation whose answer is lost after the core made it),
// "promote" (the call that would use the pending credential).
type checkingTransport struct {
	t    *testing.T
	d    edgeDirs
	next http.RoundTripper
	drop string

	mu        sync.Mutex
	presented []string
}

func (c *checkingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if a, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		o := readDisk(c.t, c.d)
		if a != o.Credential && a != o.Pending {
			c.t.Error("a credential was presented that is not saved in edge.json")
		}
		c.mu.Lock()
		if i := slices.Index(c.presented, a); i >= 0 && i != len(c.presented)-1 {
			c.t.Error("an older credential was presented again")
		}
		if len(c.presented) == 0 || c.presented[len(c.presented)-1] != a {
			c.presented = append(c.presented, a)
		}
		c.mu.Unlock()
	}
	rotating := strings.HasSuffix(r.URL.Path, "/credential")
	switch {
	case c.drop == "before" && rotating, c.drop == "promote" && strings.HasSuffix(r.URL.Path, "/policy"):
		return nil, errors.New("connection reset")
	case c.drop == "after" && rotating:
		resp, err := c.next.RoundTrip(r)
		if err == nil {
			resp.Body.Close()
		}
		return nil, errors.New("connection reset")
	}
	return c.next.RoundTrip(r)
}

func watch(t *testing.T, n *node, d edgeDirs) *checkingTransport {
	hc := n.link.Client.(*http.Client)
	ct := &checkingTransport{t: t, d: d, next: hc.Transport}
	hc.Transport = ct
	return ct
}

// rotateOK rotates and checks that a new credential is current on disk
// with nothing pending.
func rotateOK(t *testing.T, n *node, d edgeDirs) string {
	t.Helper()
	before := readDisk(t, d).Credential
	if err := n.rotateIfDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := n.rotate(context.Background()); err != nil {
		t.Fatal(err)
	}
	o := readDisk(t, d)
	if o.Credential == before || o.Pending != "" || o.RotatingSince != 0 {
		t.Fatal("the rotation did not end with a new current credential and nothing pending")
	}
	return o.Credential
}

// TestRotationSavedBeforeUse: each new credential is in edge.json before
// any request presents it, it is promoted with one call, and the old one
// is never presented again.
func TestRotationSavedBeforeUse(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	n := mustStart(t, d.environ(core), &logBuffer{})
	ct := watch(t, n, d)
	seen := map[string]bool{readDisk(t, d).Credential: true}
	for range 3 {
		if err := n.rotate(context.Background()); err != nil {
			t.Fatal(err)
		}
		o := readDisk(t, d)
		if seen[o.Credential] || o.Pending != "" || o.RotatingSince != 0 {
			t.Fatal("rotation did not save a new current credential and end the rotation")
		}
		seen[o.Credential] = true
	}
	// Per rotation: the rotate call with the current credential, one call
	// with the new one.
	if len(ct.presented) != 4 {
		t.Fatalf("%d credentials presented in turn, want 4", len(ct.presented))
	}
}

// TestRotationCutShortBeforeTheCore: a rotation that never reached the
// core keeps the current credential with the rotation marked; a restarted
// edge completes the rotation with it.
func TestRotationCutShortBeforeTheCore(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	n := mustStart(t, d.environ(core), &logBuffer{})
	before := readDisk(t, d)
	watch(t, n, d).drop = "before"
	if err := n.rotate(context.Background()); err == nil {
		t.Fatal("a failed rotation reported success")
	}
	o := readDisk(t, d)
	if o.Credential != before.Credential || o.RotatingSince == 0 {
		t.Fatal("the current credential was not kept with the rotation marked")
	}
	n.close() // the crash

	logs := &logBuffer{}
	n2 := mustStart(t, d.environ(core), logs)
	if !strings.Contains(logs.String(), "rotation was cut short") {
		t.Fatal("the restart does not say a rotation was cut short")
	}
	watch(t, n2, d)
	if err := n2.rotateIfDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if o := readDisk(t, d); o.Credential == before.Credential || o.RotatingSince != 0 {
		t.Fatal("the restarted edge did not finish the rotation")
	}
}

// TestRotationAnswerLost: the core made a new credential but the answer
// never arrived. The current one still works, so the restarted edge asks
// again, and stays enrolled.
func TestRotationAnswerLost(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	n := mustStart(t, d.environ(core), &logBuffer{})
	before := readDisk(t, d).Credential
	watch(t, n, d).drop = "after"
	if err := n.rotate(context.Background()); err == nil {
		t.Fatal("a lost answer reported success")
	}
	if o := readDisk(t, d); o.Credential != before || o.Pending != "" {
		t.Fatal("a lost answer changed the saved credentials")
	}
	n.close()
	n2 := mustStart(t, d.environ(core), &logBuffer{})
	watch(t, n2, d)
	rotateOK(t, n2, d)
}

// TestRotationCrashBeforePromotion: the new credential was saved as
// pending but no call used it. A restarted edge promotes it first; if the
// core replaced it meanwhile, the edge falls back to the current one and
// rotates again. Both stay enrolled.
func TestRotationCrashBeforePromotion(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	n := mustStart(t, d.environ(core), &logBuffer{})
	before := readDisk(t, d).Credential
	watch(t, n, d).drop = "promote"
	if err := n.rotate(context.Background()); err == nil {
		t.Fatal("a rotation without promotion reported success")
	}
	o := readDisk(t, d)
	if o.Credential != before || o.Pending == "" {
		t.Fatal("the new credential was not saved as pending beside the current one")
	}
	pending := o.Pending
	n.close()

	// Restart: the pending credential is promoted, with no new rotation.
	n2 := mustStart(t, d.environ(core), &logBuffer{})
	watch(t, n2, d)
	if err := n2.rotateIfDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if o := readDisk(t, d); o.Credential != pending || o.Pending != "" || o.RotatingSince != 0 {
		t.Fatal("the restarted edge did not promote the pending credential")
	}
	rotateOK(t, n2, d)

	// Again, but the core replaces the pending one before the restart.
	watch(t, n2, d).drop = "promote"
	if err := n2.rotate(context.Background()); err == nil {
		t.Fatal("a rotation without promotion reported success")
	}
	cur := readDisk(t, d).Credential
	n2.close()
	req, _ := http.NewRequest(http.MethodPost, core.ts.URL+"/edge/v1/credential", nil)
	req.Header.Set("Authorization", "Bearer "+cur)
	resp, err := core.ts.Client().Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("rotating behind the edge's back: %v %v", resp, err)
	}
	resp.Body.Close()
	n3 := mustStart(t, d.environ(core), &logBuffer{})
	watch(t, n3, d)
	if err := n3.rotateIfDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if o := readDisk(t, d); o.Credential == cur || o.Pending != "" {
		t.Fatal("the edge did not fall back to the current credential and rotate")
	}
	rotateOK(t, n3, d)
}

// TestLinkRefusesWeakOrWrongCore: a core that cannot agree the hybrid
// group, or whose certificate is not for the configured name, is never
// talked to.
func TestLinkRefusesWeakOrWrongCore(t *testing.T) {
	classical := newTestCore(t, tls.X25519, tls.CurveP256)
	d := newEdgeDirs(t, classical.code(t))
	if _, err := startEdge(t, d.environ(classical), &logBuffer{}); err == nil || !strings.Contains(err.Error(), "tls:") {
		t.Fatalf("want a TLS refusal of a classical key exchange, got %v", err)
	}
	core := newTestCore(t, tls.X25519MLKEM768)
	d = newEdgeDirs(t, core.code(t))
	if _, err := startEdge(t, d.environ(core, "MEDIAVAULT_EDGE_CORE_URL=https://other.example"), &logBuffer{}); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("want a certificate refusal for another name, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(d.base, "data", stateFile)); !os.IsNotExist(err) {
		t.Fatal("a refused link left a state file")
	}
}

// TestHotDirOfItsOwn: a hot directory holding anything else (a fresh
// volume's lost+found) stops the start, naming the setting.
func TestHotDirOfItsOwn(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	if err := os.MkdirAll(filepath.Join(d.base, "hot", "lost+found"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := startEdge(t, d.environ(core), &logBuffer{})
	if err == nil || !strings.Contains(err.Error(), "MEDIAVAULT_EDGE_HOT_DIR") {
		t.Fatalf("want a refusal naming the hot directory, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(d.base, "hot", "lost+found")); err != nil {
		t.Fatal("the hot cache touched what was not its own")
	}
}

// TestStateNeverPrinted: the state and the running node print neither
// the credential nor the ticket key, in any verb or shape.
func TestStateNeverPrinted(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	n := mustStart(t, d.environ(core), &logBuffer{})
	o := readDisk(t, d)
	cred, _ := base64.RawURLEncoding.DecodeString(o.Credential)
	key, _ := base64.RawURLEncoding.DecodeString(o.TicketKey)
	secrettest.NeverPrinted(t, "state", n.st, cred, key, []byte(o.Credential), []byte(o.TicketKey))
	secrettest.NeverPrinted(t, "keyField", keyField{k: n.st.credential, ok: true}, cred, []byte(o.Credential))
}
