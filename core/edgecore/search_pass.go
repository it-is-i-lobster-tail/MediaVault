package edgecore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgedb"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// ErrSearchUnavailableHere answers a search pass for a service that is
// off through the edge, whose search is off there, or that has no search.
var ErrSearchUnavailableHere = &httpapi.Error{Status: http.StatusNotFound, Code: CodeServiceUnavailableHere}

// ErrSearchScopeTooLarge answers a search pass for a user whose view
// scope holds more than edge.MaxPassIDs ids. The user is not sent to the
// core instead: one service's search lives in one place for everyone.
var ErrSearchScopeTooLarge = &httpapi.Error{Status: http.StatusConflict, Code: "search_scope_too_large"}

// SearchPass is where a user's search of one service lives: on the edge
// (Edge, with the pass, its expiry in unix ms and the edge's base URL)
// or, when Edge is false, at the core.
type SearchPass struct {
	Edge    bool
	Pass    string
	Expires int64
	URL     string
}

// SearchPass mints the caller's search pass for service sv (architecture
// 8; createSearchPass in core.yaml). Only a request that came through the
// edge, for a service whose search is at the edge there, gets one: it is
// for that edge and the caller's live session, carries the user's view
// scope in the service as core/access reads it now and that read's
// revision, and expires at the earlier of edge.PassLife and the set's
// ValidUntil. A direct request, or search at the core, is told the core;
// a scope too large for a pass is ErrSearchScopeTooLarge.
func (s *Service) SearchPass(ctx context.Context, p auth.Principal, sv edge.Service) (SearchPass, error) {
	if len(edge.LibraryKinds(sv)) == 0 {
		return SearchPass{}, ErrSearchUnavailableHere
	}
	entry, via := edge.EntryOf(ctx)
	if edge.Via(ctx) && !via {
		return SearchPass{}, ErrSearchUnavailableHere
	}
	if !via {
		return SearchPass{}, nil
	}
	switch entry.Policy.SearchAt(sv) {
	case edge.SearchCore:
		return SearchPass{}, nil
	case edge.SearchEdge:
	default:
		return SearchPass{}, ErrSearchUnavailableHere
	}
	if s.rights == nil || s.sess == nil {
		return SearchPass{}, errors.New("edgecore: search passes need the access rights and the sessions")
	}
	if p.UserID == "" || p.SessionID == "" {
		return SearchPass{}, auth.ErrUnauthenticated
	}
	live, err := s.sess.SessionActive(ctx, p.SessionID)
	if err != nil {
		return SearchPass{}, fmt.Errorf("edgecore: search pass: session: %w", err)
	}
	if !live {
		return SearchPass{}, auth.ErrUnauthenticated
	}
	if entry.ID == "" || entry.ObjectURL == "" {
		return SearchPass{}, errors.New("edgecore: search pass: the active edge has no id or objects URL")
	}
	// Revision 0: the set as of now, never one cached before a change
	// this request has not seen.
	set, err := s.rights.For(ctx, p.UserID, 0)
	if err != nil {
		return SearchPass{}, fmt.Errorf("edgecore: search pass: %w", err)
	}
	if set.UserID != p.UserID || set.Unrestricted() {
		return SearchPass{}, errors.New("edgecore: search pass: the access set is not the caller's")
	}
	scope := edge.Scope{Titles: set.View.Titles}
	if len(set.View.Libraries) > 0 {
		libs, err := s.q.ListLibrariesOf(ctx, edgedb.ListLibrariesOfParams{Ids: jsonIDs(set.View.Libraries), Kinds: "[]"})
		if err != nil {
			return SearchPass{}, fmt.Errorf("edgecore: search pass: libraries: %w", err)
		}
		for _, l := range libs {
			if edge.ServiceOfLibraryKind(l.Kind) == sv {
				scope.Libraries = append(scope.Libraries, l.ID)
			}
		}
	}
	now := s.now()
	ps := edge.Pass{
		Service: sv, Session: p.SessionID, Scope: scope,
		Expires:        now.Add(edge.PassLife).UnixMilli(),
		AccessRevision: uint64(set.Revision),
	}
	if set.ValidUntil != 0 && set.ValidUntil < ps.Expires {
		ps.Expires = set.ValidUntil
	}
	if ps.Expires <= now.UnixMilli() {
		return SearchPass{}, errors.New("edgecore: search pass: the access set has already expired")
	}
	key, err := s.keys.EdgeTicketKey(entry.ID)
	if err != nil {
		return SearchPass{}, fmt.Errorf("edgecore: search pass key: %w", err)
	}
	tok, err := edge.EncodePass(ps, key, entry.ID, now)
	if errors.Is(err, edge.ErrPassTooLarge) {
		return SearchPass{}, ErrSearchScopeTooLarge
	}
	if err != nil {
		return SearchPass{}, fmt.Errorf("edgecore: search pass: %w", err)
	}
	return SearchPass{Edge: true, Pass: tok, Expires: ps.Expires, URL: entry.ObjectURL}, nil
}

// CreateSearchPass serves createSearchPass for a service this server runs
// (authapi checks that before it calls).
func (s *Service) CreateSearchPass(ctx context.Context, r coregen.CreateSearchPassRequestObject) (coregen.CreateSearchPassResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	sp, err := s.SearchPass(ctx, p, edge.Service(r.Body.Service))
	if err != nil {
		return nil, err
	}
	if !sp.Edge {
		return coregen.CreateSearchPass200JSONResponse{At: coregen.SearchPassAtCore}, nil
	}
	return coregen.CreateSearchPass200JSONResponse{At: coregen.SearchPassAtEdge, Pass: &sp.Pass, ExpiresAt: &sp.Expires, URL: &sp.URL}, nil
}

// jsonIDs is a list bound as a json_each parameter.
func jsonIDs(ids []string) string {
	if len(ids) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(ids) // a []string always marshals
	return string(b)
}
