package authapi

import (
	"context"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
)

// ListKeptObjects is not built yet: the playback lane answers it once
// objects are handed out at all.
func (s *Server) ListKeptObjects(context.Context, coregen.ListKeptObjectsRequestObject) (coregen.ListKeptObjectsResponseObject, error) {
	return nil, errNotImplemented
}
