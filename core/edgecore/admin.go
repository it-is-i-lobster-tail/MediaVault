package edgecore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgedb"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// The admin routes of core.yaml (/core/v1/admin/edges). The host has
// checked that the caller is an admin before any of these runs.

// Audit actions.
const (
	AuditCreate        = "edge.create"
	AuditUpdate        = "edge.update"
	AuditPolicy        = "edge.policy"
	AuditPurge         = "edge.purge"
	AuditEnrolCode     = "edge.enrolment_code"
	AuditDelete        = "edge.delete"
	AuditRotate        = "edge.credential_rotate"
	AuditPromote       = "edge.credential_promote"
	AuditRevoke        = "edge.revoke"
	AuditSearchRebuild = "edge.search_rebuild"
	AuditSearchDrop    = "edge.search_drop"
)

var (
	errEdgeLimit        = &httpapi.Error{Status: http.StatusConflict, Code: "edge_limit", Detail: "an edge that is not revoked exists; this version has one edge"}
	errRevoked          = &httpapi.Error{Status: http.StatusConflict, Code: httpapi.CodeConflict, Detail: "the edge is revoked: delete it and create a new one"}
	errRevisionMismatch = &httpapi.Error{Status: http.StatusPreconditionFailed, Code: "revision_mismatch", Detail: "the policy changed since that revision"}
	errNoEdgeSearch     = &httpapi.Error{Status: http.StatusConflict, Code: httpapi.CodeConflict, Detail: "the service's search is not at the edge: there is no index to rebuild"}
	errRevisionRequired = &httpapi.Error{Status: http.StatusPreconditionRequired, Code: "revision_required", Detail: `If-Match must name the current revision, as "7"`}
)

func (s *Service) record(ctx context.Context, action, edgeID string) {
	s.recordMove(ctx, action, edgeID, "")
}

func (s *Service) recordMove(ctx context.Context, action, edgeID, previousID string) {
	if s.audit != nil {
		s.audit(ctx, action, edgeID, previousID)
	}
}

// ListEdges answers the edges, ordered by id.
func (s *Service) ListEdges(ctx context.Context, r coregen.ListEdgesRequestObject) (coregen.ListEdgesResponseObject, error) {
	p, err := httpapi.ParsePage(r.Params.Cursor, r.Params.Limit)
	if err != nil {
		return nil, err
	}
	var after string
	if p.Cursor != "" {
		if auth.DecodeCursor(p.Cursor, &after) != nil || after == "" {
			return nil, httpapi.ErrBadCursor
		}
	}
	rows, err := s.q.ListEdges(ctx, edgedb.ListEdgesParams{After: after, Lim: int64(p.Limit) + 1})
	if err != nil {
		return nil, fmt.Errorf("edgecore: list edges: %w", err)
	}
	page := coregen.EdgePage{Items: []coregen.Edge{}}
	for i, e := range rows {
		if i == p.Limit {
			next := auth.EncodeCursor(rows[i-1].ID)
			page.NextCursor = &next
			break
		}
		page.Items = append(page.Items, s.edgeOf(ctx, e))
	}
	return coregen.ListEdges200JSONResponse(page), nil
}

// createdAnswer is the 201 of createEdge: it carries the one-time code.
type createdAnswer struct{ body secret }

func (a createdAnswer) VisitCreateEdgeResponse(w http.ResponseWriter) error {
	return writeSecretJSON(w, http.StatusCreated, a.body)
}

// CreateEdge makes the one edge, pending, with every service off and no
// placements (enabling an edge copies nothing), and its first code.
func (s *Service) CreateEdge(ctx context.Context, r coregen.CreateEdgeRequestObject) (coregen.CreateEdgeResponseObject, error) {
	if r.Body == nil {
		return nil, httpapi.BadRequest("a body is required")
	}
	var problems []string
	if p := nameProblem(r.Body.Name); p != "" {
		problems = append(problems, p)
	}
	objectURL, p := objectURLOf(r.Body.ObjectURL)
	if p != "" {
		problems = append(problems, p)
	}
	if len(problems) > 0 {
		return nil, httpapi.BadRequest(strings.Join(problems, "\n"))
	}
	policy, err := json.Marshal(edge.Default())
	if err != nil {
		return nil, fmt.Errorf("edgecore: default policy: %w", err)
	}
	code, codeHash := newToken()
	defer code.zero()
	now := s.now().UnixMilli()
	expires := now + CodeTTL.Milliseconds()
	id := db.NewID()
	if err := s.create(ctx, edgedb.CreateEdgeParams{
		ID: id, Name: r.Body.Name, ObjectUrl: objectURL, CodeHash: codeHash,
		CodeExpiresAt: sql.NullInt64{Int64: expires, Valid: true}, Policy: string(policy), PolicyRevision: 0, CreatedAt: now,
	}); err != nil {
		return nil, err
	}
	s.record(ctx, AuditCreate, id)
	e, err := s.q.GetEdge(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("edgecore: read new edge: %w", err)
	}
	return createdAnswer{secretJSON(struct {
		Edge      coregen.Edge `json:"edge"`
		ExpiresAt int64        `json:"expires_at"`
	}{s.edgeOf(ctx, e), expires}, code)}, nil
}

// create inserts the edge. The schema's one-live index (edges_one_live)
// is the check: it holds against another process creating an edge at the
// same moment, which no read first could see. Its refusal is the only
// unique violation an insert with a fresh id and code can meet.
func (s *Service) create(ctx context.Context, p edgedb.CreateEdgeParams) error {
	return db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		err := s.q.WithTx(tx).CreateEdge(ctx, p)
		if db.IsUniqueViolation(err) {
			return errEdgeLimit
		}
		if err != nil {
			return fmt.Errorf("edgecore: create edge: %w", err)
		}
		return nil
	})
}

// secretJSON is v's JSON with a "code" member holding code, as a secret.
func secretJSON(v any, code secret) secret {
	head, err := json.Marshal(v)
	if err != nil || len(head) < 2 {
		panic(fmt.Sprintf("edgecore: answer does not marshal: %v", err)) // fixed shapes: a bug
	}
	var b bytes.Buffer
	b.Grow(len(head) + 64) // one allocation: no stale copy of the code is left behind
	b.Write(head[:len(head)-1])
	b.WriteString(`,"code":"`)
	b.Write(code.bytes())
	b.WriteString(`"}`)
	return newSecret(b.Bytes())
}

// GetEdge answers one edge with its last report.
func (s *Service) GetEdge(ctx context.Context, r coregen.GetEdgeRequestObject) (coregen.GetEdgeResponseObject, error) {
	e, err := s.find(ctx, r.EdgeID)
	if err != nil {
		return nil, err
	}
	return coregen.GetEdge200JSONResponse(s.edgeOf(ctx, e)), nil
}

// UpdateEdge renames the edge or changes its objects URL.
func (s *Service) UpdateEdge(ctx context.Context, r coregen.UpdateEdgeRequestObject) (coregen.UpdateEdgeResponseObject, error) {
	if r.Body == nil {
		return nil, httpapi.BadRequest("a body is required")
	}
	e, err := s.find(ctx, r.EdgeID)
	if err != nil {
		return nil, err
	}
	name, objectURL := e.Name, e.ObjectUrl
	var problems []string
	if r.Body.Name != nil {
		name = *r.Body.Name
		if p := nameProblem(name); p != "" {
			problems = append(problems, p)
		}
	}
	if r.Body.ObjectURL != nil {
		var p string
		if objectURL, p = objectURLOf(*r.Body.ObjectURL); p != "" {
			problems = append(problems, p)
		}
	}
	if len(problems) > 0 {
		return nil, httpapi.BadRequest(strings.Join(problems, "\n"))
	}
	n, err := s.rename(ctx, edgedb.UpdateEdgeParams{Name: name, ObjectUrl: objectURL, ID: e.ID})
	if err != nil {
		return nil, fmt.Errorf("edgecore: update edge: %w", err)
	}
	if n != 1 {
		return nil, httpapi.ErrNotFound
	}
	s.entries.invalidate() // the objects URL is where search on the edge lives
	s.record(ctx, AuditUpdate, e.ID)
	e, err = s.find(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	return coregen.UpdateEdge200JSONResponse(s.edgeOf(ctx, e)), nil
}

// DeleteEdge revokes the edge and deletes its row, in one transaction:
// from the commit on, its credential is unknown and nothing is minted for
// it. Nothing on the origin is touched.
func (s *Service) DeleteEdge(ctx context.Context, r coregen.DeleteEdgeRequestObject) (coregen.DeleteEdgeResponseObject, error) {
	n, err := s.remove(ctx, r.EdgeID)
	if err != nil {
		return nil, fmt.Errorf("edgecore: delete edge: %w", err)
	}
	if n != 1 {
		return nil, httpapi.ErrNotFound
	}
	s.changed()
	s.record(ctx, AuditDelete, r.EdgeID)
	s.log.InfoContext(ctx, "edge deleted", "edge_id", r.EdgeID)
	return coregen.DeleteEdge204Response{}, nil
}

// codeAnswer is the 200 of createEdgeEnrolmentCode.
type codeAnswer struct{ body secret }

func (a codeAnswer) VisitCreateEdgeEnrolmentCodeResponse(w http.ResponseWriter) error {
	return writeSecretJSON(w, http.StatusOK, a.body)
}

// CreateEdgeEnrolmentCode makes a new code and, in the same statement,
// gives the edge a new id and ends its credential. The ticket key follows
// the id (ruling 18.11), so the key changes too and every ticket made for
// the old id stops verifying; the edge must enrol again.
func (s *Service) CreateEdgeEnrolmentCode(ctx context.Context, r coregen.CreateEdgeEnrolmentCodeRequestObject) (coregen.CreateEdgeEnrolmentCodeResponseObject, error) {
	e, err := s.find(ctx, r.EdgeID)
	if err != nil {
		return nil, err
	}
	if e.State == string(coregen.EdgeStateRevoked) {
		return nil, errRevoked
	}
	code, codeHash := newToken()
	defer code.zero()
	expires := s.now().UnixMilli() + CodeTTL.Milliseconds()
	newID := db.NewID()
	var n int64
	err = db.Tx(ctx, s.db, func(tx *sql.Tx) (err error) {
		n, err = s.q.WithTx(tx).SetEdgeEnrolmentCode(ctx, edgedb.SetEdgeEnrolmentCodeParams{
			NewID: newID, CodeHash: codeHash, CodeExpiresAt: sql.NullInt64{Int64: expires, Valid: true}, ID: e.ID,
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("edgecore: new enrolment code: %w", err)
	}
	if n != 1 {
		return nil, errRevoked // revoked between the read and the write
	}
	s.changed()
	s.recordMove(ctx, AuditEnrolCode, newID, e.ID)
	s.log.InfoContext(ctx, "new edge enrolment code: the edge has a new id and ticket key, its credential is revoked",
		"edge_id", newID, "previous_edge_id", e.ID)
	return codeAnswer{secretJSON(struct {
		EdgeID    string `json:"edge_id"`
		ExpiresAt int64  `json:"expires_at"`
	}{newID, expires}, code)}, nil
}

// GetEdgePolicyAdmin answers the stored policy; its ETag is the revision.
func (s *Service) GetEdgePolicyAdmin(ctx context.Context, r coregen.GetEdgePolicyAdminRequestObject) (coregen.GetEdgePolicyAdminResponseObject, error) {
	e, err := s.find(ctx, r.EdgeID)
	if err != nil {
		return nil, err
	}
	p, err := apiPolicy(e.Policy)
	if err != nil {
		return nil, err
	}
	tag := etag(e.PolicyRevision)
	return coregen.GetEdgePolicyAdmin200JSONResponse{Body: p, Headers: coregen.GetEdgePolicyAdmin200ResponseHeaders{ETag: &tag}}, nil
}

// PutEdgePolicy replaces the policy. If-Match and the body's revision
// must both name the current revision; the stored policy gets the next.
// Every problem, of the document and of its placements' ids, is listed
// at once.
func (s *Service) PutEdgePolicy(ctx context.Context, r coregen.PutEdgePolicyRequestObject) (coregen.PutEdgePolicyResponseObject, error) {
	if r.Body == nil {
		return nil, httpapi.BadRequest("a body is required")
	}
	if r.Params.IfMatch == nil {
		return nil, errRevisionRequired
	}
	rev, ok := parseETag(*r.Params.IfMatch)
	if !ok || r.Body.Revision != rev {
		return nil, errRevisionMismatch
	}
	b, err := json.Marshal(r.Body)
	if err != nil {
		return nil, fmt.Errorf("edgecore: policy: %w", err)
	}
	p, err := edge.DecodePolicy(b)
	var ve *edge.ValidationError
	if errors.As(err, &ve) {
		return nil, httpapi.BadRequest(problemLines(ve.Problems))
	}
	if err != nil {
		return nil, httpapi.BadRequest("the policy could not be read")
	}
	if err := placeableScopes(p.Placements); err != nil {
		return nil, err
	}
	if problems, err := s.placementProblems(ctx, p.Placements); err != nil {
		return nil, err
	} else if len(problems) > 0 {
		return nil, httpapi.BadRequest(problemLines(problems))
	}
	p.Revision = rev + 1
	stored, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("edgecore: policy: %w", err)
	}
	n, err := s.storePolicy(ctx, edgedb.UpdateEdgePolicyParams{Policy: string(stored), NextRevision: rev + 1, ID: r.EdgeID, Revision: rev})
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, s.whyNotStored(ctx, r.EdgeID)
	}
	s.changed()
	s.record(ctx, AuditPolicy, r.EdgeID)
	out, err := apiPolicy(string(stored))
	if err != nil {
		return nil, err
	}
	tag := etag(rev + 1)
	return coregen.PutEdgePolicy200JSONResponse{Body: out, Headers: coregen.PutEdgePolicy200ResponseHeaders{ETag: &tag}}, nil
}

// PurgeEdge raises the policy's purge_seq (a new revision); the edge
// drops its unpinned hot objects on its next poll.
func (s *Service) PurgeEdge(ctx context.Context, r coregen.PurgeEdgeRequestObject) (coregen.PurgeEdgeResponseObject, error) {
	_, err := s.editPolicy(ctx, r.EdgeID, func(p *edge.Policy) (bool, error) {
		p.PurgeSeq++
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	s.changed()
	s.record(ctx, AuditPurge, r.EdgeID)
	return coregen.PurgeEdge202Response{}, nil
}

// editPolicy reads the policy, lets edit change it and stores it under
// the next revision, in one transaction, so no PUT can come between: the
// writer gate orders them. edit reports whether it changed anything;
// nothing is stored when it did not. A revoked edge is errRevoked and an
// unknown one ErrNotFound.
func (s *Service) editPolicy(ctx context.Context, id string, edit func(p *edge.Policy) (bool, error)) (changed bool, err error) {
	err = db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		q := s.q.WithTx(tx)
		e, err := q.GetEdge(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return httpapi.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("edgecore: read edge: %w", err)
		}
		if e.State == string(coregen.EdgeStateRevoked) {
			return errRevoked
		}
		var p edge.Policy
		if err := json.Unmarshal([]byte(e.Policy), &p); err != nil {
			return fmt.Errorf("edgecore: stored policy: %w", err)
		}
		if changed, err = edit(&p); err != nil || !changed {
			return err
		}
		p.Revision = e.PolicyRevision + 1
		stored, err := json.Marshal(p)
		if err != nil {
			return fmt.Errorf("edgecore: policy: %w", err)
		}
		n, err := q.UpdateEdgePolicy(ctx, edgedb.UpdateEdgePolicyParams{Policy: string(stored), NextRevision: p.Revision, ID: e.ID, Revision: e.PolicyRevision})
		if err == nil && n != 1 {
			err = errors.New("edgecore: the policy changed inside its own transaction")
		}
		return err
	})
	return changed, err
}

func (s *Service) rename(ctx context.Context, p edgedb.UpdateEdgeParams) (n int64, err error) {
	err = db.Tx(ctx, s.db, func(tx *sql.Tx) (err error) {
		n, err = s.q.WithTx(tx).UpdateEdge(ctx, p)
		return err
	})
	return n, err
}

// remove revokes and deletes in one transaction.
func (s *Service) remove(ctx context.Context, id string) (n int64, err error) {
	err = db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		q := s.q.WithTx(tx)
		if _, err := q.RevokeEdge(ctx, id); err != nil {
			return err
		}
		n, err = q.DeleteEdge(ctx, id)
		return err
	})
	return n, err
}

func (s *Service) storePolicy(ctx context.Context, p edgedb.UpdateEdgePolicyParams) (n int64, err error) {
	err = db.Tx(ctx, s.db, func(tx *sql.Tx) (err error) {
		n, err = s.q.WithTx(tx).UpdateEdgePolicy(ctx, p)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("edgecore: store policy: %w", err)
	}
	return n, nil
}

// whyNotStored tells apart the reasons a conditional policy update
// changed nothing.
func (s *Service) whyNotStored(ctx context.Context, id string) error {
	e, err := s.find(ctx, id)
	switch {
	case err != nil:
		return err
	case e.State == string(coregen.EdgeStateRevoked):
		return errRevoked
	}
	return errRevisionMismatch
}

// RebuildEdgeSearch raises the service's index_seq (a new revision), so
// the edge builds the index anew from a fresh snapshot. Only a service
// whose search is at the edge has an index to rebuild.
func (s *Service) RebuildEdgeSearch(ctx context.Context, r coregen.RebuildEdgeSearchRequestObject) (coregen.RebuildEdgeSearchResponseObject, error) {
	sv := edge.Service(r.Service)
	if !heldService(edgegen.EdgeService(sv)) {
		return nil, httpapi.BadRequest("service: video, music, audiobooks or podcasts")
	}
	changed, err := s.editPolicy(ctx, r.EdgeID, func(p *edge.Policy) (bool, error) {
		m := p.Services.Member(sv)
		if m == nil || p.SearchAt(sv) != edge.SearchEdge {
			return false, errNoEdgeSearch
		}
		m.IndexSeq++
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if changed {
		s.changed()
		s.record(ctx, AuditSearchRebuild, r.EdgeID)
	}
	return coregen.RebuildEdgeSearch202Response{}, nil
}

// DropEdgeSearch sets the service's search to core (a new revision): the
// edge frees its index and apps search at the core. index goes too, as
// it applies only to search at the edge. A service whose search is not
// at the edge has no index, and nothing changes.
func (s *Service) DropEdgeSearch(ctx context.Context, r coregen.DropEdgeSearchRequestObject) (coregen.DropEdgeSearchResponseObject, error) {
	sv := edge.Service(r.Service)
	if !heldService(edgegen.EdgeService(sv)) {
		return nil, httpapi.BadRequest("service: video, music, audiobooks or podcasts")
	}
	changed, err := s.editPolicy(ctx, r.EdgeID, func(p *edge.Policy) (bool, error) {
		m := p.Services.Member(sv)
		if m == nil || p.SearchAt(sv) != edge.SearchEdge {
			return false, nil
		}
		m.Search, m.Index = edge.SearchCore, ""
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if changed {
		s.changed()
		s.record(ctx, AuditSearchDrop, r.EdgeID)
	}
	return coregen.DropEdgeSearch204Response{}, nil
}

// placeableScopes refuses placements of a single collection or item: the
// policy can name them, but no product can check that one exists yet, and
// a placement the core cannot check is not stored.
func placeableScopes(ps []edge.Placement) error {
	var bad []string
	for i, p := range ps {
		if p.Scope != edge.ScopeLibrary {
			bad = append(bad, fmt.Sprintf("placements[%d].scope: only whole libraries can be placed in this version", i))
		}
	}
	if len(bad) == 0 {
		return nil
	}
	return &httpapi.Error{Status: http.StatusUnprocessableEntity, Code: "placement_scope_unsupported", Detail: strings.Join(bad, "\n")}
}

// placementProblems asks the products whether each placement names
// something of its service.
func (s *Service) placementProblems(ctx context.Context, ps []edge.Placement) ([]edge.Problem, error) {
	var out []edge.Problem
	for i, p := range ps {
		field := fmt.Sprintf("placements[%d].ref_id", i)
		if s.places == nil {
			out = append(out, edge.Problem{Field: field, Message: "placements cannot be checked on this server"})
			continue
		}
		msg, err := s.places.CheckPlacement(ctx, p)
		if err != nil {
			return nil, fmt.Errorf("edgecore: check placement: %w", err)
		}
		if msg != "" {
			out = append(out, edge.Problem{Field: field, Message: msg})
		}
	}
	return out, nil
}

func problemLines(ps []edge.Problem) string {
	lines := make([]string, len(ps))
	for i, p := range ps {
		lines[i] = p.Field + ": " + p.Message
	}
	return strings.Join(lines, "\n")
}

func (s *Service) find(ctx context.Context, id string) (edgedb.Edge, error) {
	e, err := s.q.GetEdge(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return edgedb.Edge{}, httpapi.ErrNotFound
	}
	if err != nil {
		return edgedb.Edge{}, fmt.Errorf("edgecore: read edge: %w", err)
	}
	return e, nil
}

// edgeOf is the API's view of a row. A report that does not read is left
// out (and logged) rather than failing the console's page.
func (s *Service) edgeOf(ctx context.Context, e edgedb.Edge) coregen.Edge {
	out := coregen.Edge{
		ID: e.ID, Name: e.Name, ObjectURL: e.ObjectUrl, State: coregen.EdgeState(e.State), CreatedAt: e.CreatedAt,
		EnrolledAt: ptr(e.EnrolledAt), LastSeenAt: ptr(e.LastSeenAt), AppliedRevision: ptr(e.AppliedRevision),
		PolicyRevision: e.PolicyRevision,
	}
	if e.Version.Valid {
		out.Version = &e.Version.String
	}
	if e.Report.Valid && e.ReportedAt.Valid {
		var r edgegen.EdgeReport
		if err := json.Unmarshal([]byte(e.Report.String), &r); err != nil {
			s.log.WarnContext(ctx, "an edge's stored report does not read", "edge_id", e.ID, "error", err)
		} else {
			out.Status = statusOf(r, e.ReportedAt.Int64)
		}
	}
	return out
}

func statusOf(r edgegen.EdgeReport, at int64) *coregen.EdgeStatus {
	st := &coregen.EdgeStatus{
		ReportedAt: at, ClockOffsetMs: r.ClockOffsetMs,
		Services: []coregen.EdgeServiceStatus{}, Placements: []coregen.EdgePlacementStatus{},
		Indexes: []coregen.EdgeIndexStatus{}, Errors: []coregen.EdgeErrorStatus{},
	}
	for _, t := range r.Tiers {
		st.Services = append(st.Services, coregen.EdgeServiceStatus{
			Service: coregen.EdgeService(t.Service), Tier: coregen.EdgeTier(t.Tier),
			Bytes: t.Bytes, Objects: t.Objects, Hits: t.Hits, Misses: t.Misses, Evictions: t.Evictions,
		})
	}
	for _, p := range r.Placements {
		st.Placements = append(st.Placements, coregen.EdgePlacementStatus{
			ID: p.ID, Desired: p.Desired, Held: p.Held, Failed: p.Failed, DesiredBytes: p.DesiredBytes, HeldBytes: p.HeldBytes,
		})
	}
	for _, ix := range r.Indexes {
		st.Indexes = append(st.Indexes, coregen.EdgeIndexStatus{
			Index: coregen.EdgeService(ix.Index), State: coregen.EdgeIndexState(ix.State), BuiltAt: ix.BuiltAt,
			Documents: ix.Documents, AppliedSeq: ix.AppliedSeq, Lag: ix.Lag, Queries: ix.Queries,
		})
	}
	for _, e := range r.Errors {
		st.Errors = append(st.Errors, coregen.EdgeErrorStatus{At: e.At, Code: e.Code})
	}
	return st
}

func ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	return &v.Int64
}

func apiPolicy(stored string) (coregen.EdgePolicy, error) {
	var p coregen.EdgePolicy
	if err := json.Unmarshal([]byte(stored), &p); err != nil {
		return p, fmt.Errorf("edgecore: stored policy: %w", err)
	}
	return p, nil
}

func etag(rev int64) string { return `"` + strconv.FormatInt(rev, 10) + `"` }

// parseETag reads `"7"`; a weak tag or anything else is no revision.
func parseETag(s string) (int64, bool) {
	if len(s) < 3 || s[0] != '"' || s[len(s)-1] != '"' {
		return 0, false
	}
	n, err := strconv.ParseInt(s[1:len(s)-1], 10, 64)
	if err != nil || n < 0 || strconv.FormatInt(n, 10) != s[1:len(s)-1] {
		return 0, false
	}
	return n, true
}

// nameProblem checks an edge's name: 1 to 100 characters of valid UTF-8,
// no control or format characters (it is shown in the console).
func nameProblem(name string) string {
	n := utf8.RuneCountInString(name)
	if n < 1 || n > 100 || !utf8.ValidString(name) {
		return "name: 1 to 100 characters"
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "name: no control or format characters"
		}
	}
	return ""
}

// objectURLOf checks the edge's objects base URL (https, a host, no
// path, query, fragment or user) and returns it without a trailing slash.
func objectURLOf(raw string) (string, string) {
	const problem = "object_url: an https URL with a host and nothing after it, at most 255 characters"
	if len(raw) > 255 {
		return "", problem
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return "", problem
	}
	return "https://" + u.Host, ""
}
