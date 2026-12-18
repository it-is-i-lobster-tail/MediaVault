package edgecore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgedb"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// videoLibrary is the one library knownLibraries knows.
const videoLibrary = "00000000-0000-4000-8000-0000000000f1"

type knownLibraries struct{}

func (knownLibraries) CheckPlacement(_ context.Context, p edge.Placement) (string, error) {
	if p.Scope != edge.ScopeLibrary || p.RefID != videoLibrary || p.Service != edge.Video {
		return "no such library", nil
	}
	return "", nil
}

type auditLog struct {
	mu      sync.Mutex
	entries []string
}

func (a *auditLog) record(_ context.Context, action, edgeID, previousID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e := action + " " + edgeID
	if previousID != "" {
		e += " from " + previousID
	}
	a.entries = append(a.entries, e)
}

func (a *auditLog) all() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.entries)
}

// wantProblem checks err is the problem status/code.
func wantProblem(t *testing.T, err error, status int, code string) *httpapi.Error {
	t.Helper()
	var ae *httpapi.Error
	if !errors.As(err, &ae) || ae.Status != status || ae.Code != code {
		t.Fatalf("want %d %s, got %v", status, code, err)
	}
	return ae
}

// recorded writes a response object as the generated wrapper would.
func recorded(t *testing.T, visit func(http.ResponseWriter) error) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	if err := visit(w); err != nil {
		t.Fatal(err)
	}
	return w
}

// createEdge makes the edge through the admin API and returns it and its
// code.
func (e *linkEnv) createEdge() (coregen.Edge, string) {
	e.t.Helper()
	ctx := context.Background()
	r, err := e.svc.CreateEdge(ctx, coregen.CreateEdgeRequestObject{Body: &coregen.EdgeCreate{Name: "Edge", ObjectURL: "https://objects.example/"}})
	if err != nil {
		e.t.Fatal(err)
	}
	w := recorded(e.t, r.(createdAnswer).VisitCreateEdgeResponse)
	if w.Code != http.StatusCreated || w.Header().Get("Cache-Control") != "no-store" {
		e.t.Fatalf("create: %d %v", w.Code, w.Header())
	}
	var out coregen.EdgeCreated
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out.Code) != 43 {
		e.t.Fatalf("create: %s %v", w.Body, err)
	}
	if out.ExpiresAt != e.now.Add(CodeTTL).UnixMilli() || out.Edge.State != coregen.EdgeStatePending || out.Edge.ObjectURL != "https://objects.example" {
		e.t.Fatalf("created: %+v", out)
	}
	return out.Edge, out.Code
}

// TestCreateOneEdge: create answers the edge and its code, the policy is
// every service off with no placements, and a second edge is 409 while
// the first is not revoked.
func TestCreateOneEdge(t *testing.T) {
	e := newLinkEnv(t)
	ctx := context.Background()
	ed, code := e.createEdge()
	r, err := e.svc.GetEdgePolicyAdmin(ctx, coregen.GetEdgePolicyAdminRequestObject{EdgeID: ed.ID})
	if err != nil {
		t.Fatal(err)
	}
	pol := r.(coregen.GetEdgePolicyAdmin200JSONResponse)
	b, _ := json.Marshal(pol.Body)
	p, err := edge.DecodePolicy(b)
	if err != nil || *pol.Headers.ETag != `"0"` || len(p.Placements) != 0 {
		t.Fatalf("new policy: %s %v", b, err)
	}
	for _, sv := range edge.Services {
		if p.Available(sv) {
			t.Errorf("a new edge has %s on", sv)
		}
	}
	_, err = e.svc.CreateEdge(ctx, coregen.CreateEdgeRequestObject{Body: &coregen.EdgeCreate{Name: "Two", ObjectURL: "https://b.example"}})
	wantProblem(t, err, 409, "edge_limit")
	for _, bad := range []coregen.EdgeCreate{
		{Name: "", ObjectURL: "http://a.example"},
		{Name: "a\u202eb", ObjectURL: "https://a.example/path"},
		{Name: "ok", ObjectURL: "https://user@a.example"},
		{Name: "ok", ObjectURL: "https://a.example?x=1"},
	} {
		_, err := e.svc.CreateEdge(ctx, coregen.CreateEdgeRequestObject{Body: &bad})
		wantProblem(t, err, 400, "invalid_request")
	}
	e.enrol(code)
	list, err := e.svc.ListEdges(ctx, coregen.ListEdgesRequestObject{})
	if err != nil {
		t.Fatal(err)
	}
	if page := list.(coregen.ListEdges200JSONResponse); len(page.Items) != 1 || page.Items[0].State != coregen.EdgeStateActive || page.NextCursor != nil {
		t.Fatalf("list: %+v", page)
	}
	if got := e.audit.all(); !slices.Equal(got, []string{AuditCreate + " " + ed.ID}) {
		t.Errorf("audit: %v", got)
	}
	e.noSecretLogged(code)
}

// TestNewCodeMovesTheEdge: a new code gives the edge a new id and so a
// new ticket key, in one transaction that keeps its policy bytes and
// revision; the old credential and the old id are gone everywhere, and a
// ticket made for the old id does not verify for the new one.
func TestNewCodeMovesTheEdge(t *testing.T) {
	e := newLinkEnv(t)
	ctx := context.Background()
	kr, err := vault.ParseKeyFile(vault.GenerateKeyFile())
	if err != nil {
		t.Fatal(err)
	}
	e.svc.keys = kr
	ed, code := e.createEdge()
	p := edge.Default()
	p.Services.Video = &edge.ServicePolicy{Mode: edge.ModeServe}
	p.Placements = []edge.Placement{{ID: edgeB, Service: edge.Video, Scope: edge.ScopeLibrary, RefID: videoLibrary, Tier: edge.TierHot, Objects: "originals"}}
	if _, err := putPolicy(e, ed.ID, quoted(`"0"`), p); err != nil {
		t.Fatal(err)
	}
	first := e.enrol(code)
	before, err := e.svc.q.GetEdge(ctx, ed.ID)
	if err != nil {
		t.Fatal(err)
	}

	r, err := e.svc.CreateEdgeEnrolmentCode(ctx, coregen.CreateEdgeEnrolmentCodeRequestObject{EdgeID: ed.ID})
	if err != nil {
		t.Fatal(err)
	}
	w := recorded(t, r.(codeAnswer).VisitCreateEdgeEnrolmentCodeResponse)
	var nc coregen.EnrolmentCode
	if w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &nc) != nil || len(nc.Code) != 43 || nc.EdgeID == ed.ID || nc.EdgeID == "" {
		t.Fatalf("new code: %v %s", w.Header(), w.Body)
	}
	after, err := e.svc.q.GetEdge(ctx, nc.EdgeID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Policy != before.Policy || after.PolicyRevision != before.PolicyRevision || after.Name != before.Name || after.ObjectUrl != before.ObjectUrl {
		t.Fatalf("the move changed the edge: %+v -> %+v", before, after)
	}

	// The old credential gets the same refusal as one never issued.
	unknown, _ := newToken()
	want := e.problem(e.do("GET", "/edge/v1/policy", string(unknown.bytes()), nil), 401, "unauthenticated")
	if got := e.problem(e.do("GET", "/edge/v1/policy", first.Credential, nil), 401, "unauthenticated"); got != want {
		t.Errorf("old credential: %s, unknown: %s", got, want)
	}
	second := e.enrol(nc.Code)
	if second.EdgeID != nc.EdgeID || second.TicketKey == first.TicketKey || second.Credential == first.Credential {
		t.Fatal("re-enrolment: want the new id, a new ticket key and a new credential")
	}
	if got := e.problem(e.do("GET", "/edge/v1/policy", first.Credential, nil), 401, "unauthenticated"); got != want {
		t.Errorf("old credential after re-enrolment: %s", got)
	}

	// Every admin route answers 404 for the old id.
	old := ed.ID
	name := "x"
	for label, call := range map[string]func() error{
		"get": func() error { _, err := e.svc.GetEdge(ctx, coregen.GetEdgeRequestObject{EdgeID: old}); return err },
		"update": func() error {
			_, err := e.svc.UpdateEdge(ctx, coregen.UpdateEdgeRequestObject{EdgeID: old, Body: &coregen.EdgeUpdate{Name: &name}})
			return err
		},
		"code": func() error {
			_, err := e.svc.CreateEdgeEnrolmentCode(ctx, coregen.CreateEdgeEnrolmentCodeRequestObject{EdgeID: old})
			return err
		},
		"policy": func() error {
			_, err := e.svc.GetEdgePolicyAdmin(ctx, coregen.GetEdgePolicyAdminRequestObject{EdgeID: old})
			return err
		},
		"put policy": func() error {
			pp := p
			pp.Revision = before.PolicyRevision
			_, err := putPolicy(e, old, quoted(etag(before.PolicyRevision)), pp)
			return err
		},
		"purge": func() error { _, err := e.svc.PurgeEdge(ctx, coregen.PurgeEdgeRequestObject{EdgeID: old}); return err },
		"delete": func() error {
			_, err := e.svc.DeleteEdge(ctx, coregen.DeleteEdgeRequestObject{EdgeID: old})
			return err
		},
	} {
		var ae *httpapi.Error
		if err := call(); !errors.As(err, &ae) || ae.Status != 404 {
			t.Errorf("%s on the old id: %v", label, err)
		}
	}

	// A ticket made for the old id does not verify for the new one.
	now := e.now
	oldKey, _ := kr.EdgeTicketKey(old)
	newKey, _ := kr.EdgeTicketKey(nc.EdgeID)
	coreKey, _ := kr.CoreTicketKey()
	tk, err := edge.EncodeTicket(edge.Ticket{Service: edge.Video, Blob: edgeA, Session: edgeB, Edge: old, Expires: now.Add(time.Hour).UnixMilli(), AccessRevision: 7}, oldKey, coreKey, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := edge.VerifyEdge(tk, oldKey, old, 7, now); err != nil {
		t.Fatalf("the ticket does not verify even for its own edge: %v", err)
	}
	if _, err := edge.VerifyEdge(tk, newKey, nc.EdgeID, 7, now); err == nil {
		t.Error("an old id's ticket verifies with the new key")
	}
	if _, err := edge.VerifyEdge(tk, newKey, old, 7, now); err == nil {
		t.Error("an old id's ticket verifies with the new key under the old id")
	}
	if _, err := edge.VerifyCore(tk, newKey, coreKey, nc.EdgeID, 7, now); err == nil {
		t.Error("the core accepts an old id's ticket for the new edge")
	}
	var nb bytes.Buffer
	if err := newKey.WriteBase64URL(&nb); err != nil || nb.String() != second.TicketKey {
		t.Error("the enrolment's ticket key is not the new id's key")
	}

	if got := e.audit.all(); !slices.Contains(got, AuditEnrolCode+" "+nc.EdgeID+" from "+old) {
		t.Errorf("audit: %v", got)
	}
	e.noSecretLogged(code, nc.Code, first.Credential, second.Credential, first.TicketKey, second.TicketKey)
}

// TestCollectionAndItemPlacementsRefused: the policy can name them, but
// this version stores only whole-library placements.
func TestCollectionAndItemPlacementsRefused(t *testing.T) {
	e := newLinkEnv(t)
	ed, _ := e.createEdge()
	for _, scope := range []string{edge.ScopeCollection, edge.ScopeItem} {
		p := edge.Default()
		p.Placements = []edge.Placement{{ID: edgeB, Service: edge.Video, Scope: scope, RefID: videoLibrary, Tier: edge.TierHot, Objects: "originals"}}
		_, err := putPolicy(e, ed.ID, quoted(`"0"`), p)
		ae := wantProblem(t, err, 422, "placement_scope_unsupported")
		if !strings.Contains(ae.Detail, "placements[0].scope") {
			t.Errorf("%s: %q", scope, ae.Detail)
		}
	}
}

func putPolicy(e *linkEnv, id string, ifMatch *string, p edge.Policy) (coregen.PutEdgePolicyResponseObject, error) {
	b, _ := json.Marshal(p)
	var body coregen.EdgePolicy
	if err := json.Unmarshal(b, &body); err != nil {
		e.t.Fatal(err)
	}
	return e.svc.PutEdgePolicy(context.Background(), coregen.PutEdgePolicyRequestObject{EdgeID: id, Params: coregen.PutEdgePolicyParams{IfMatch: ifMatch}, Body: &body})
}

func quoted(s string) *string { return &s }

// TestPolicyRevisions: PUT needs If-Match, refuses a stale revision with
// 412, lists every problem at once, checks placements and bumps the
// revision; purge bumps it again.
func TestPolicyRevisions(t *testing.T) {
	e := newLinkEnv(t)
	ctx := context.Background()
	ed, _ := e.createEdge()
	p := edge.Default()
	p.Services.Video = &edge.ServicePolicy{Mode: edge.ModeServe}
	p.Placements = []edge.Placement{{ID: edgeB, Service: edge.Video, Scope: edge.ScopeLibrary, RefID: videoLibrary, Tier: edge.TierHot, Objects: "originals"}}

	_, err := putPolicy(e, ed.ID, nil, p)
	wantProblem(t, err, 428, "revision_required")
	_, err = putPolicy(e, ed.ID, quoted(`"1"`), p)
	wantProblem(t, err, 412, "revision_mismatch")
	_, err = putPolicy(e, ed.ID, quoted(`W/"0"`), p)
	wantProblem(t, err, 412, "revision_mismatch")

	bad := p
	bad.Hot.MaxBytes = -1
	bad.Services.Music = &edge.ServicePolicy{Mode: "sometimes"}
	ae := wantProblem(t, func() error { _, err := putPolicy(e, ed.ID, quoted(`"0"`), bad); return err }(), 400, "invalid_request")
	if lines := strings.Split(ae.Detail, "\n"); len(lines) < 2 || !strings.Contains(ae.Detail, "hot.max_bytes") || !strings.Contains(ae.Detail, "services.music.mode") {
		t.Errorf("not every problem listed: %q", ae.Detail)
	}
	unknown := p
	unknown.Placements = append(slices.Clone(p.Placements), edge.Placement{ID: edgeA, Service: edge.Video, Scope: edge.ScopeLibrary, RefID: edgeA, Tier: edge.TierCold, Objects: "all"})
	ae = wantProblem(t, func() error { _, err := putPolicy(e, ed.ID, quoted(`"0"`), unknown); return err }(), 400, "invalid_request")
	if ae.Detail != "placements[1].ref_id: no such library" {
		t.Errorf("placement problem: %q", ae.Detail)
	}

	r, err := putPolicy(e, ed.ID, quoted(`"0"`), p)
	if err != nil {
		t.Fatal(err)
	}
	ok := r.(coregen.PutEdgePolicy200JSONResponse)
	if *ok.Headers.ETag != `"1"` || ok.Body.Revision != 1 {
		t.Fatalf("stored: %+v", ok)
	}
	_, err = putPolicy(e, ed.ID, quoted(`"0"`), p)
	wantProblem(t, err, 412, "revision_mismatch")

	if _, err := e.svc.PurgeEdge(ctx, coregen.PurgeEdgeRequestObject{EdgeID: ed.ID}); err != nil {
		t.Fatal(err)
	}
	g, err := e.svc.GetEdgePolicyAdmin(ctx, coregen.GetEdgePolicyAdminRequestObject{EdgeID: ed.ID})
	if err != nil {
		t.Fatal(err)
	}
	if got := g.(coregen.GetEdgePolicyAdmin200JSONResponse); got.Body.Revision != 2 || got.Body.PurgeSeq != 1 || *got.Headers.ETag != `"2"` || len(got.Body.Placements) != 1 {
		t.Fatalf("after purge: %+v", got)
	}
	_, err = e.svc.PurgeEdge(ctx, coregen.PurgeEdgeRequestObject{EdgeID: edgeB})
	wantProblem(t, err, 404, "not_found")
	want := []string{AuditCreate + " " + ed.ID, AuditPolicy + " " + ed.ID, AuditPurge + " " + ed.ID}
	if got := e.audit.all(); !slices.Equal(got, want) {
		t.Errorf("audit: %v, want %v", got, want)
	}
}

// TestPlacementsNeedAChecker: without a checker no placement is accepted.
func TestPlacementsNeedAChecker(t *testing.T) {
	e := newLinkEnv(t)
	ed, _ := e.createEdge()
	e.svc.places = nil
	p := edge.Default()
	p.Placements = []edge.Placement{{ID: edgeB, Service: edge.Video, Scope: edge.ScopeLibrary, RefID: videoLibrary, Tier: edge.TierHot, Objects: "originals"}}
	_, err := putPolicy(e, ed.ID, quoted(`"0"`), p)
	wantProblem(t, err, 400, "invalid_request")
}

// TestGetEdgeStatus: the last report is the status, clock offset included.
func TestGetEdgeStatus(t *testing.T) {
	e := newLinkEnv(t)
	ctx := context.Background()
	ed, code := e.createEdge()
	e.enrol(code)
	report := `{"applied_revision":0,"clock_offset_ms":-1234,"version":"1.0","tiers":[{"service":"video","tier":"hot","bytes":5,"objects":1,"hits":2,"misses":3,"evictions":4}],"placements":[],"indexes":[],"errors":[{"at":9,"code":"fetch_failed"}]}`
	if n := rows(t, e.d, func(q *edgedb.Queries) (int64, error) {
		return q.StoreEdgeReport(ctx, edgedb.StoreEdgeReportParams{
			Report: sql.NullString{String: report, Valid: true}, Now: sql.NullInt64{Int64: 4242, Valid: true},
			AppliedRevision: sql.NullInt64{Int64: 0, Valid: true}, Version: sql.NullString{String: "1.0", Valid: true}, ID: ed.ID,
		})
	}); n != 1 {
		t.Fatal("report not stored")
	}
	r, err := e.svc.GetEdge(ctx, coregen.GetEdgeRequestObject{EdgeID: ed.ID})
	if err != nil {
		t.Fatal(err)
	}
	st := coregen.Edge(r.(coregen.GetEdge200JSONResponse)).Status
	if st == nil || st.ReportedAt != 4242 || st.ClockOffsetMs == nil || *st.ClockOffsetMs != -1234 ||
		len(st.Services) != 1 || st.Services[0].Evictions != 4 || len(st.Errors) != 1 || st.Errors[0].Code != "fetch_failed" {
		t.Fatalf("status: %+v", st)
	}
}

// TestDeleteRevokes: delete ends the credential at once and removes the
// row; a new edge can then be created.
func TestDeleteRevokes(t *testing.T) {
	e := newLinkEnv(t)
	ctx := context.Background()
	ed, code := e.createEdge()
	r := e.enrol(code)
	if _, err := e.svc.DeleteEdge(ctx, coregen.DeleteEdgeRequestObject{EdgeID: ed.ID}); err != nil {
		t.Fatal(err)
	}
	e.problem(e.do("GET", "/edge/v1/policy", r.Credential, nil), 401, "unauthenticated")
	_, err := e.svc.GetEdge(ctx, coregen.GetEdgeRequestObject{EdgeID: ed.ID})
	wantProblem(t, err, 404, "not_found")
	_, err = e.svc.DeleteEdge(ctx, coregen.DeleteEdgeRequestObject{EdgeID: ed.ID})
	wantProblem(t, err, 404, "not_found")
	if got := e.audit.all(); !slices.Contains(got, AuditDelete+" "+ed.ID) {
		t.Errorf("audit: %v", got)
	}
	e.createEdge()
}

// TestAdminAnswersNeverPrinted: the answers that carry a code print none
// of it.
func TestAdminAnswersNeverPrinted(t *testing.T) {
	code, _ := newToken()
	needle := append([]byte(nil), code.bytes()...)
	body := secretJSON(struct {
		ExpiresAt int64 `json:"expires_at"`
	}{1}, code)
	secrettest.NeverPrinted(t, "createdAnswer", createdAnswer{body}, needle)
	secrettest.NeverPrinted(t, "codeAnswer", codeAnswer{body}, needle)
}

// TestCreateRefusedByTheSchema: a live edge another process inserted is
// found by the schema's one-live index, and create answers 409 edge_limit
// as for one it made itself.
func TestCreateRefusedByTheSchema(t *testing.T) {
	e := newLinkEnv(t)
	ctx := context.Background()
	err := write(t, e.d, func(q *edgedb.Queries) error { return q.CreateEdge(ctx, newEdge(edgeA, 1)) })
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.CreateEdge(ctx, coregen.CreateEdgeRequestObject{Body: &coregen.EdgeCreate{Name: "Two", ObjectURL: "https://b.example"}})
	wantProblem(t, err, 409, "edge_limit")
	if n := rows(t, e.d, func(q *edgedb.Queries) (int64, error) { return q.RevokeEdge(ctx, edgeA) }); n != 1 {
		t.Fatal("revoke")
	}
	e.createEdge()
}
