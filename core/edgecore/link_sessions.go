package edgecore

import (
	"context"
	"fmt"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// maxSessionCheck is the spec's limit on ids in one check.
const maxSessionCheck = 1000

// CheckEdgeSessions answers which of the sign-in sessions named on the
// tickets the edge saw have ended. Only session ids cross the link, never
// a token; an id that never was a session reads as ended, the same as a
// signed-out one, so the answer tells nothing more about other ids.
func (l link) CheckEdgeSessions(ctx context.Context, r edgegen.CheckEdgeSessionsRequestObject) (edgegen.CheckEdgeSessionsResponseObject, error) {
	s := l.s
	if _, ok := callerOf(ctx); !ok {
		return nil, auth.ErrUnauthenticated
	}
	if r.Body == nil {
		return nil, httpapi.BadRequest("a body is required")
	}
	ids := r.Body.SessionIds
	if len(ids) > maxSessionCheck {
		return nil, httpapi.BadRequest("session_ids: at most 1000")
	}
	for _, id := range ids {
		if !edge.ValidUUID(id) {
			return nil, httpapi.BadRequest("session_ids: UUIDs only")
		}
	}
	ended := []string{}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		active := false
		if s.sess != nil {
			var err error
			if active, err = s.sess.SessionActive(ctx, id); err != nil {
				return nil, fmt.Errorf("edgecore: check session: %w", err)
			}
		}
		if !active {
			ended = append(ended, id)
		}
	}
	rev, err := s.access.Revision(ctx)
	if err != nil {
		return nil, fmt.Errorf("edgecore: access revision: %w", err)
	}
	return edgegen.CheckEdgeSessions200JSONResponse{Ended: ended, AccessRevision: rev}, nil
}
