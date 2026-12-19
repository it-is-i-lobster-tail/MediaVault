package edgecore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgedb"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// testTicketKey is a fixed ticket key per edge id, so a new id has a new
// key as with the real keyring.
func testTicketKey(edgeID string) []byte {
	h := sha256.Sum256([]byte("test ticket key " + edgeID))
	return h[:]
}

type fixedKeys struct{}

func (fixedKeys) EdgeTicketKey(id string) (vault.Key, error) {
	return vault.KeyFromBytes(testTicketKey(id))
}

func (fixedKeys) CoreTicketKey() (vault.Key, error) {
	return vault.KeyFromBytes(testTicketKey("core"))
}

func (fixedKeys) CoreAudienceTicketKey() (vault.Key, error) {
	return vault.KeyFromBytes(testTicketKey("core audience"))
}

type fixedRevision int64

func (r fixedRevision) Revision(context.Context) (int64, error) { return int64(r), nil }

// userToken is the one sign-in token the test host knows.
var userToken = strings.Repeat("U", 43)

type oneUser struct{}

func (oneUser) Authenticate(_ context.Context, tok string) (auth.Principal, error) {
	if tok == userToken {
		return auth.Principal{UserID: "user-1", IsAdmin: true}, nil
	}
	return auth.Principal{}, auth.ErrUnauthenticated
}

// syncBuffer collects log output from handlers running on other
// goroutines.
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

type linkEnv struct {
	t     *testing.T
	d     *sql.DB
	svc   *Service
	ts    *httptest.Server
	now   time.Time
	logs  *syncBuffer
	audit auditLog
}

// newLinkEnv serves the link and one user route on a host, the way the
// server mounts them.
func newLinkEnv(t *testing.T, opts ...func(*Deps)) *linkEnv {
	t.Helper()
	e := &linkEnv{t: t, d: openEdges(t), now: time.UnixMilli(1_000_000), logs: &syncBuffer{}}
	log := slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	now := func() time.Time { return e.now }
	d := Deps{
		DB: e.d, Keys: fixedKeys{}, Access: fixedRevision(7), EnrolLimit: auth.NewLimiter(time.Millisecond, 1000, 0, now), Now: now, Logger: log,
		Placements: knownLibraries{}, Audit: e.audit.record,
	}
	for _, o := range opts {
		o(&d)
	}
	var err error
	e.svc, err = New(d)
	if err != nil {
		t.Fatal(err)
	}
	h, err := httpapi.New(httpapi.Options{Auth: oneUser{}, EdgeAuth: e.svc, Now: now, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Mount(h); err != nil {
		t.Fatal(err)
	}
	if err := h.Handle("GET /core/v1/me", httpapi.ClassUser, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }); err != nil {
		t.Fatal(err)
	}
	e.ts = httptest.NewServer(h.Handler())
	t.Cleanup(e.ts.Close)
	return e
}

// addEdge stores a pending edge with a fresh code valid for CodeTTL.
func (e *linkEnv) addEdge(id string) string {
	e.t.Helper()
	code, hash := newToken()
	p, _ := json.Marshal(edge.Default())
	err := write(e.t, e.d, func(q *edgedb.Queries) error {
		return q.CreateEdge(context.Background(), edgedb.CreateEdgeParams{
			ID: id, Name: "edge", ObjectUrl: "https://objects.example", CodeHash: hash,
			CodeExpiresAt: sql.NullInt64{Int64: e.now.Add(CodeTTL).UnixMilli(), Valid: true},
			Policy:        string(p), CreatedAt: e.now.UnixMilli(),
		})
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return string(code.bytes())
}

type answer struct {
	status int
	header http.Header
	body   []byte
}

func (e *linkEnv) do(method, path, bearer string, body any) answer {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.ts.URL+path, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return answer{resp.StatusCode, resp.Header, b}
}

// problem checks a problem answer and returns its body without the
// request id, so two answers can be compared.
func (e *linkEnv) problem(a answer, status int, code string) string {
	e.t.Helper()
	var p map[string]any
	if a.status != status || json.Unmarshal(a.body, &p) != nil || p["code"] != code {
		e.t.Fatalf("want %d %s, got %d %s", status, code, a.status, a.body)
	}
	delete(p, "request_id")
	b, _ := json.Marshal(p)
	return string(b)
}

type enrolled struct {
	EdgeID         string          `json:"edge_id"`
	Credential     string          `json:"credential"`
	TicketKey      string          `json:"ticket_key"`
	ObjectURL      string          `json:"object_url"`
	AccessRevision int64           `json:"access_revision"`
	Policy         json.RawMessage `json:"policy"`
}

func (e *linkEnv) enrol(code string) enrolled {
	e.t.Helper()
	a := e.do("POST", "/edge/v1/enrol", "", map[string]string{"code": code, "version": "1.0"})
	if a.status != http.StatusOK {
		e.t.Fatalf("enrol: %d %s", a.status, a.body)
	}
	if a.header.Get("Cache-Control") != "no-store" {
		e.t.Fatalf("enrol answered Cache-Control %q", a.header.Get("Cache-Control"))
	}
	var r enrolled
	if err := json.Unmarshal(a.body, &r); err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *linkEnv) rotate(cred string) string {
	e.t.Helper()
	a := e.do("POST", "/edge/v1/credential", cred, nil)
	if a.status != http.StatusOK || a.header.Get("Cache-Control") != "no-store" {
		e.t.Fatalf("rotate: %d %v %s", a.status, a.header, a.body)
	}
	var r struct{ Credential string }
	if err := json.Unmarshal(a.body, &r); err != nil || len(r.Credential) != 43 {
		e.t.Fatalf("rotate: %s", a.body)
	}
	return r.Credential
}

// TestEnrolOnce: a code enrols once; a second use, an expired code and a
// wrong one get the same 401.
func TestEnrolOnce(t *testing.T) {
	e := newLinkEnv(t)
	code := e.addEdge(edgeA)
	r := e.enrol(code)
	if r.EdgeID != edgeA || r.ObjectURL != "https://objects.example" || r.AccessRevision != 7 || len(r.Credential) != 43 {
		t.Fatalf("enrolment answer: %+v", r)
	}
	if r.TicketKey != base64.RawURLEncoding.EncodeToString(testTicketKey(edgeA)) {
		t.Fatal("the ticket key is not the edge's derived key")
	}
	p, err := edge.DecodePolicy(r.Policy)
	if err != nil || p.Available(edge.Video) || len(p.Placements) != 0 {
		t.Fatalf("a new edge's policy: %+v %v", p, err)
	}
	enrol := func(code string) answer {
		return e.do("POST", "/edge/v1/enrol", "", map[string]string{"code": code, "version": "1.0"})
	}
	used := e.problem(enrol(code), 401, "invalid_enrolment_code")

	e.svc.q.RevokeEdge(context.Background(), edgeA)
	expired := e.addEdge(edgeB)
	e.now = e.now.Add(CodeTTL)
	if got := e.problem(enrol(expired), 401, "invalid_enrolment_code"); got != used {
		t.Errorf("an expired code answers %s, a used one %s", got, used)
	}
	wrong, _ := newToken()
	for _, c := range []string{string(wrong.bytes()), "short", strings.Repeat("!", 43)} {
		if got := e.problem(enrol(c), 401, "invalid_enrolment_code"); got != used {
			t.Errorf("a wrong code answers %s, a used one %s", got, used)
		}
	}
	e.problem(e.do("POST", "/edge/v1/enrol", "", map[string]string{"code": code, "version": "1.0\n"}), 400, "invalid_request")
	e.problem(e.do("POST", "/edge/v1/enrol", "", map[string]any{"code": code, "version": "1", "extra": 1}), 400, "invalid_request")
	e.noSecretLogged(code, expired, r.Credential, r.TicketKey)
}

// TestRotationReuseRevokes: a rotated credential is current once used;
// the one before it presented after the grace period revokes the edge and
// every later call fails; an older one is just unknown.
func TestRotationReuseRevokes(t *testing.T) {
	e := newLinkEnv(t)
	r := e.enrol(e.addEdge(edgeA))
	cred2 := e.rotate(r.Credential)
	e.use(cred2)
	cred3 := e.rotate(cred2)
	e.use(cred3)
	e.now = e.now.Add(previousCredentialGrace)
	e.problem(e.do("POST", "/edge/v1/credential", r.Credential, nil), 401, "unauthenticated")
	e.problem(e.do("POST", "/edge/v1/credential", cred2, nil), 401, "edge_revoked")
	for _, c := range []string{r.Credential, cred2, cred3} {
		e.problem(e.do("POST", "/edge/v1/credential", c, nil), 401, "unauthenticated")
		e.problem(e.do("GET", "/edge/v1/policy", c, nil), 401, "unauthenticated")
	}
	got, err := e.svc.q.GetEdge(context.Background(), edgeA)
	if err != nil || got.State != "revoked" || got.PendingCredentialHash != nil || got.PromotedAt.Valid {
		t.Fatalf("after reuse: %+v %v", got, err)
	}
	if !strings.Contains(e.logs.String(), "the edge is revoked") {
		t.Error("the reuse was not logged")
	}
	e.noSecretLogged(r.Credential, cred2, cred3, r.TicketKey)
}

// use makes a link call the gate lets through.
func (e *linkEnv) use(cred string) {
	e.t.Helper()
	if a := e.do("GET", "/edge/v1/policy", cred, nil); a.status != http.StatusOK {
		e.t.Fatalf("the credential is refused: %d %s", a.status, a.body)
	}
}

// state is the edge's state.
func (e *linkEnv) state(id string) string {
	e.t.Helper()
	row, err := e.svc.q.GetEdge(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return row.State
}

// TestCredentialsStayInTheirClass: link routes refuse sign-in tokens, user
// routes refuse the edge credential, and every link route but enrolment
// needs the credential.
func TestCredentialsStayInTheirClass(t *testing.T) {
	e := newLinkEnv(t)
	r := e.enrol(e.addEdge(edgeA))
	if a := e.do("GET", "/core/v1/me", userToken, nil); a.status != 200 {
		t.Fatalf("the user route refuses its own token: %d", a.status)
	}
	e.problem(e.do("GET", "/core/v1/me", r.Credential, nil), 401, "unauthenticated")
	for pat, class := range linkRoutes(t) {
		if class != httpapi.ClassEdge {
			continue
		}
		rotates := pat == "POST /edge/v1/credential"
		method, path, _ := strings.Cut(pat, " ")
		path = regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(path, edgeB)
		for _, tok := range []string{"", userToken} {
			a := e.do(method, path, tok, nil)
			e.problem(a, 401, "unauthenticated")
			if a.header.Get("WWW-Authenticate") == "" {
				t.Errorf("%s: 401 without WWW-Authenticate", pat)
			}
		}
		if rotates {
			continue // TestRotationReuseRevokes
		}
		if a := e.do(method, path, r.Credential, nil); a.status == 401 || a.status == 403 {
			t.Errorf("%s refuses the edge credential: %d %s", pat, a.status, a.body)
		}
	}
}

// TestNoEdgeAuthRefusesEverything: a host without an edge authenticator
// lets no ClassEdge route through.
func TestNoEdgeAuthRefusesEverything(t *testing.T) {
	e := newLinkEnv(t)
	r := e.enrol(e.addEdge(edgeA))
	h, err := httpapi.New(httpapi.Options{Auth: oneUser{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Mount(h); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h.Handler())
	defer ts.Close()
	req, _ := http.NewRequest("POST", ts.URL+"/edge/v1/credential", nil)
	req.Header.Set("Authorization", "Bearer "+r.Credential)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("answered %d", resp.StatusCode)
	}
}

// TestSecretsNeverPrinted: the holder of codes, credentials and answer
// bodies, and the answers themselves, print none of their bytes.
func TestSecretsNeverPrinted(t *testing.T) {
	text, hash := newToken()
	needles := [][]byte{append([]byte(nil), text.bytes()...), hash}
	secrettest.NeverPrinted(t, "secret", text, needles...)
	secrettest.NeverPrinted(t, "enrolAnswer", enrolAnswer{text}, needles...)
	secrettest.NeverPrinted(t, "credentialAnswer", credentialAnswer{text}, needles...)
}

// noSecretLogged fails if any secret appears in the logs.
func (e *linkEnv) noSecretLogged(secrets ...string) {
	e.t.Helper()
	logs := e.logs.String()
	for _, s := range secrets {
		if s != "" && strings.Contains(logs, s) {
			e.t.Error("a code, credential or key was logged")
		}
	}
}
