package api

import (
	"context"
	"net/http"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// errNotImplemented answers operations video.yaml specifies ahead of their
// handlers. The host has checked the caller's class before any runs.
var errNotImplemented = &apiError{Status: http.StatusNotImplemented, Code: "not_implemented", Detail: "specified, not built yet"}

// ResolveArtworkObjects is not built yet: artwork becomes stored objects
// with the encrypted store.
func (s *Server) ResolveArtworkObjects(context.Context, apigen.ResolveArtworkObjectsRequestObject) (apigen.ResolveArtworkObjectsResponseObject, error) {
	return nil, errNotImplemented
}
