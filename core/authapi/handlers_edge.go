package authapi

import (
	"context"
	"net/http"
	"slices"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// errNotImplemented answers the operations core.yaml specifies ahead
// of their handlers. The host has already checked the caller's class
// (signed in, or admin) before any of these runs, so an unbuilt route
// is no wider open than a built one.
var errNotImplemented = &httpapi.Error{Status: http.StatusNotImplemented, Code: "not_implemented", Detail: "specified, not built yet"}

// EdgeAdmin serves the admin edge routes (core/edgecore.Service).
type EdgeAdmin interface {
	ListEdges(context.Context, coregen.ListEdgesRequestObject) (coregen.ListEdgesResponseObject, error)
	CreateEdge(context.Context, coregen.CreateEdgeRequestObject) (coregen.CreateEdgeResponseObject, error)
	GetEdge(context.Context, coregen.GetEdgeRequestObject) (coregen.GetEdgeResponseObject, error)
	UpdateEdge(context.Context, coregen.UpdateEdgeRequestObject) (coregen.UpdateEdgeResponseObject, error)
	DeleteEdge(context.Context, coregen.DeleteEdgeRequestObject) (coregen.DeleteEdgeResponseObject, error)
	CreateEdgeEnrolmentCode(context.Context, coregen.CreateEdgeEnrolmentCodeRequestObject) (coregen.CreateEdgeEnrolmentCodeResponseObject, error)
	GetEdgePolicyAdmin(context.Context, coregen.GetEdgePolicyAdminRequestObject) (coregen.GetEdgePolicyAdminResponseObject, error)
	PutEdgePolicy(context.Context, coregen.PutEdgePolicyRequestObject) (coregen.PutEdgePolicyResponseObject, error)
	PurgeEdge(context.Context, coregen.PurgeEdgeRequestObject) (coregen.PurgeEdgeResponseObject, error)
	RebuildEdgeSearch(context.Context, coregen.RebuildEdgeSearchRequestObject) (coregen.RebuildEdgeSearchResponseObject, error)
	DropEdgeSearch(context.Context, coregen.DropEdgeSearchRequestObject) (coregen.DropEdgeSearchResponseObject, error)
	// CreateSearchPass is no admin route; the same service serves it.
	CreateSearchPass(context.Context, coregen.CreateSearchPassRequestObject) (coregen.CreateSearchPassResponseObject, error)
}

// errNoEdges answers the admin edge routes on a server without the edge
// link (no key file).
var errNoEdges = &httpapi.Error{Status: http.StatusNotImplemented, Code: "not_implemented", Detail: "the edge link needs the key file (MEDIAVAULT_KEY_FILE)"}

// CreateSearchPass is served by core/edgecore for a service this server
// runs. Without the edge link no request comes through an edge, so every
// search is at the core.
func (s *Server) CreateSearchPass(ctx context.Context, r coregen.CreateSearchPassRequestObject) (coregen.CreateSearchPassResponseObject, error) {
	if !r.Body.Service.Valid() {
		return nil, httpapi.BadRequest("service: video, music, audiobooks or podcasts")
	}
	if !slices.Contains(s.d.Services, coregen.ServiceName(r.Body.Service)) {
		return nil, errServiceUnavailableHere
	}
	if s.d.Edges == nil {
		if edge.Via(ctx) {
			return nil, errServiceUnavailableHere
		}
		return coregen.CreateSearchPass200JSONResponse{At: coregen.SearchPassAtCore}, nil
	}
	return s.d.Edges.CreateSearchPass(ctx, r)
}

// errServiceUnavailableHere is core/edgecore's answer for a service that
// has no search here.
var errServiceUnavailableHere = &httpapi.Error{Status: http.StatusNotFound, Code: "service_unavailable_here"}

// ListEdges is served by core/edgecore.
func (s *Server) ListEdges(ctx context.Context, r coregen.ListEdgesRequestObject) (coregen.ListEdgesResponseObject, error) {
	if s.d.Edges == nil {
		return nil, errNoEdges
	}
	return s.d.Edges.ListEdges(ctx, r)
}

// CreateEdge is served by core/edgecore.
func (s *Server) CreateEdge(ctx context.Context, r coregen.CreateEdgeRequestObject) (coregen.CreateEdgeResponseObject, error) {
	if s.d.Edges == nil {
		return nil, errNoEdges
	}
	return s.d.Edges.CreateEdge(ctx, r)
}

// GetEdge is served by core/edgecore.
func (s *Server) GetEdge(ctx context.Context, r coregen.GetEdgeRequestObject) (coregen.GetEdgeResponseObject, error) {
	if s.d.Edges == nil {
		return nil, errNoEdges
	}
	return s.d.Edges.GetEdge(ctx, r)
}

// UpdateEdge is served by core/edgecore.
func (s *Server) UpdateEdge(ctx context.Context, r coregen.UpdateEdgeRequestObject) (coregen.UpdateEdgeResponseObject, error) {
	if s.d.Edges == nil {
		return nil, errNoEdges
	}
	return s.d.Edges.UpdateEdge(ctx, r)
}

// DeleteEdge is served by core/edgecore.
func (s *Server) DeleteEdge(ctx context.Context, r coregen.DeleteEdgeRequestObject) (coregen.DeleteEdgeResponseObject, error) {
	if s.d.Edges == nil {
		return nil, errNoEdges
	}
	return s.d.Edges.DeleteEdge(ctx, r)
}

// CreateEdgeEnrolmentCode is served by core/edgecore.
func (s *Server) CreateEdgeEnrolmentCode(ctx context.Context, r coregen.CreateEdgeEnrolmentCodeRequestObject) (coregen.CreateEdgeEnrolmentCodeResponseObject, error) {
	if s.d.Edges == nil {
		return nil, errNoEdges
	}
	return s.d.Edges.CreateEdgeEnrolmentCode(ctx, r)
}

// GetEdgePolicyAdmin is served by core/edgecore.
func (s *Server) GetEdgePolicyAdmin(ctx context.Context, r coregen.GetEdgePolicyAdminRequestObject) (coregen.GetEdgePolicyAdminResponseObject, error) {
	if s.d.Edges == nil {
		return nil, errNoEdges
	}
	return s.d.Edges.GetEdgePolicyAdmin(ctx, r)
}

// PutEdgePolicy is served by core/edgecore.
func (s *Server) PutEdgePolicy(ctx context.Context, r coregen.PutEdgePolicyRequestObject) (coregen.PutEdgePolicyResponseObject, error) {
	if s.d.Edges == nil {
		return nil, errNoEdges
	}
	return s.d.Edges.PutEdgePolicy(ctx, r)
}

// PurgeEdge is served by core/edgecore.
func (s *Server) PurgeEdge(ctx context.Context, r coregen.PurgeEdgeRequestObject) (coregen.PurgeEdgeResponseObject, error) {
	if s.d.Edges == nil {
		return nil, errNoEdges
	}
	return s.d.Edges.PurgeEdge(ctx, r)
}

// RebuildEdgeSearch is served by core/edgecore.
func (s *Server) RebuildEdgeSearch(ctx context.Context, r coregen.RebuildEdgeSearchRequestObject) (coregen.RebuildEdgeSearchResponseObject, error) {
	if s.d.Edges == nil {
		return nil, errNoEdges
	}
	return s.d.Edges.RebuildEdgeSearch(ctx, r)
}

// DropEdgeSearch is served by core/edgecore.
func (s *Server) DropEdgeSearch(ctx context.Context, r coregen.DropEdgeSearchRequestObject) (coregen.DropEdgeSearchResponseObject, error) {
	if s.d.Edges == nil {
		return nil, errNoEdges
	}
	return s.d.Edges.DropEdgeSearch(ctx, r)
}
