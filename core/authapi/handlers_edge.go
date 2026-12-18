package authapi

import (
	"context"
	"net/http"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// errNotImplemented answers the edge operations core.yaml specifies ahead
// of their handlers. The host has already checked the caller's class
// (signed in, or admin) before any of these runs, so an unbuilt route
// is no wider open than a built one.
var errNotImplemented = &httpapi.Error{Status: http.StatusNotImplemented, Code: "not_implemented", Detail: "specified, not built yet"}

// CreateSearchPass is not built yet.
func (s *Server) CreateSearchPass(context.Context, coregen.CreateSearchPassRequestObject) (coregen.CreateSearchPassResponseObject, error) {
	return nil, errNotImplemented
}

// ListEdges is not built yet.
func (s *Server) ListEdges(context.Context, coregen.ListEdgesRequestObject) (coregen.ListEdgesResponseObject, error) {
	return nil, errNotImplemented
}

// CreateEdge is not built yet.
func (s *Server) CreateEdge(context.Context, coregen.CreateEdgeRequestObject) (coregen.CreateEdgeResponseObject, error) {
	return nil, errNotImplemented
}

// GetEdge is not built yet.
func (s *Server) GetEdge(context.Context, coregen.GetEdgeRequestObject) (coregen.GetEdgeResponseObject, error) {
	return nil, errNotImplemented
}

// UpdateEdge is not built yet.
func (s *Server) UpdateEdge(context.Context, coregen.UpdateEdgeRequestObject) (coregen.UpdateEdgeResponseObject, error) {
	return nil, errNotImplemented
}

// DeleteEdge is not built yet.
func (s *Server) DeleteEdge(context.Context, coregen.DeleteEdgeRequestObject) (coregen.DeleteEdgeResponseObject, error) {
	return nil, errNotImplemented
}

// CreateEdgeEnrolmentCode is not built yet.
func (s *Server) CreateEdgeEnrolmentCode(context.Context, coregen.CreateEdgeEnrolmentCodeRequestObject) (coregen.CreateEdgeEnrolmentCodeResponseObject, error) {
	return nil, errNotImplemented
}

// GetEdgePolicyAdmin is not built yet.
func (s *Server) GetEdgePolicyAdmin(context.Context, coregen.GetEdgePolicyAdminRequestObject) (coregen.GetEdgePolicyAdminResponseObject, error) {
	return nil, errNotImplemented
}

// PutEdgePolicy is not built yet.
func (s *Server) PutEdgePolicy(context.Context, coregen.PutEdgePolicyRequestObject) (coregen.PutEdgePolicyResponseObject, error) {
	return nil, errNotImplemented
}

// PurgeEdge is not built yet.
func (s *Server) PurgeEdge(context.Context, coregen.PurgeEdgeRequestObject) (coregen.PurgeEdgeResponseObject, error) {
	return nil, errNotImplemented
}

// RebuildEdgeSearch is not built yet.
func (s *Server) RebuildEdgeSearch(context.Context, coregen.RebuildEdgeSearchRequestObject) (coregen.RebuildEdgeSearchResponseObject, error) {
	return nil, errNotImplemented
}

// DropEdgeSearch is not built yet.
func (s *Server) DropEdgeSearch(context.Context, coregen.DropEdgeSearchRequestObject) (coregen.DropEdgeSearchResponseObject, error) {
	return nil, errNotImplemented
}
