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

// GetPublication is not built yet: publications come with the native lane.
func (s *Server) GetPublication(context.Context, coregen.GetPublicationRequestObject) (coregen.GetPublicationResponseObject, error) {
	return nil, errNotImplemented
}

// GetCoreStream gives every ticket the uniform 404 until the native lane
// serves streams: nothing here may ever read a native file.
func (s *Server) GetCoreStream(context.Context, coregen.GetCoreStreamRequestObject) (coregen.GetCoreStreamResponseObject, error) {
	return coregen.GetCoreStream404Response{}, nil
}
