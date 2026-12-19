package edgecore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgedb"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// maxReportBytes caps a stored report. The largest the spec allows (1000
// placements, 16 tiers, 4 indexes, 20 errors, the largest numbers) is
// about 150 KB written compactly; the cap is the next power of two.
const maxReportBytes = 256 << 10

var errReportTooLarge = &httpapi.Error{Status: http.StatusRequestEntityTooLarge, Code: httpapi.CodeBodyTooLarge, Detail: "a report is at most 256 KiB"}

// PostEdgeReport stores the report as the edge's last one, with its
// applied revision and version on the row (shown in the admin API's
// EdgeStatus, clock offset included), and answers the access revision.
func (l link) PostEdgeReport(ctx context.Context, r edgegen.PostEdgeReportRequestObject) (edgegen.PostEdgeReportResponseObject, error) {
	s := l.s
	c, ok := callerOf(ctx)
	if !ok {
		return nil, auth.ErrUnauthenticated
	}
	if r.Body == nil {
		return nil, httpapi.BadRequest("a body is required")
	}
	// The cap is on the report as stored, compact; the host has capped
	// the request itself at 1 MiB.
	b, err := json.Marshal(r.Body)
	if err != nil {
		return nil, fmt.Errorf("edgecore: report: %w", err)
	}
	if len(b) > maxReportBytes {
		return nil, errReportTooLarge
	}
	if p := reportProblems(*r.Body); len(p) > 0 {
		return nil, httpapi.BadRequest(strings.Join(p, "\n"))
	}
	var n int64
	err = db.Tx(ctx, s.db, func(tx *sql.Tx) (err error) {
		n, err = s.q.WithTx(tx).StoreEdgeReport(ctx, edgedb.StoreEdgeReportParams{
			Report: sql.NullString{String: string(b), Valid: true}, Now: sql.NullInt64{Int64: s.now().UnixMilli(), Valid: true},
			AppliedRevision: sql.NullInt64{Int64: r.Body.AppliedRevision, Valid: true},
			Version:         sql.NullString{String: r.Body.Version, Valid: true}, ID: c.id,
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("edgecore: store report: %w", err)
	}
	if n != 1 {
		return nil, errEdgeRevoked // revoked or re-enrolled since the gate
	}
	rev, err := s.access.Revision(ctx)
	if err != nil {
		return nil, fmt.Errorf("edgecore: access revision: %w", err)
	}
	return edgegen.PostEdgeReport200JSONResponse{AccessRevision: rev}, nil
}

// reportProblems checks what the console shows of a report: known
// services and tiers, ids that are ids, and error codes that are codes,
// so nothing the edge sends can carry text into an admin's page.
func reportProblems(r edgegen.EdgeReport) []string {
	var ps []string
	bad := func(format string, args ...any) { ps = append(ps, fmt.Sprintf(format, args...)) }
	if r.AppliedRevision < 0 {
		bad("applied_revision: must not be negative")
	}
	if !validVersion(r.Version) {
		bad("version: at most 64 printable ASCII characters")
	}
	if len(r.Tiers) > 16 || len(r.Placements) > edge.MaxPlacements || len(r.Indexes) > 4 || len(r.Errors) > 20 {
		bad("tiers, placements, indexes, errors: at most 16, 1000, 4 and 20 entries")
	}
	for i, t := range r.Tiers {
		if !heldService(t.Service) || (t.Tier != edgegen.EdgeTierCold && t.Tier != edgegen.EdgeTierHot) {
			bad("tiers[%d]: an unknown service or tier", i)
		}
		if t.Bytes < 0 || t.Objects < 0 || t.Hits < 0 || t.Misses < 0 || t.Evictions < 0 {
			bad("tiers[%d]: counts must not be negative", i)
		}
	}
	for i, p := range r.Placements {
		if !edge.ValidUUID(p.ID) || p.Desired < 0 || p.Held < 0 || p.Failed < 0 || p.DesiredBytes < 0 || p.HeldBytes < 0 {
			bad("placements[%d]: an id and counts that are not negative", i)
		}
	}
	for i, ix := range r.Indexes {
		if !heldService(ix.Index) || ix.Documents < 0 || ix.AppliedSeq < 0 || ix.Lag < 0 || ix.Queries < 0 {
			bad("indexes[%d]: a known index and counts that are not negative", i)
		}
		switch ix.State {
		case edgegen.EdgeIndexStateBuilding, edgegen.EdgeIndexStateReady, edgegen.EdgeIndexStateFailed:
		default:
			bad("indexes[%d].state: building, ready or failed", i)
		}
		if ix.BuiltAt != nil && *ix.BuiltAt < 0 {
			bad("indexes[%d].built_at: must not be negative", i)
		}
	}
	for i, e := range r.Errors {
		if !errorCode(e.Code) {
			bad("errors[%d].code: 1 to 64 of a-z, 0-9 and _", i)
		}
	}
	return ps
}

// heldService is a service with objects and a search index (not web).
func heldService(s edgegen.EdgeService) bool {
	return edge.Service(s) != edge.Web && slices.Contains(edge.Services, edge.Service(s))
}

func errorCode(c string) bool {
	if c == "" || len(c) > 64 {
		return false
	}
	for i := 0; i < len(c); i++ {
		if !('a' <= c[i] && c[i] <= 'z' || '0' <= c[i] && c[i] <= '9' || c[i] == '_') {
			return false
		}
	}
	return true
}
