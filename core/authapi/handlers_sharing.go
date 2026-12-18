package authapi

import (
	"context"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
)

// The library and sharing operations are specified ahead of their
// handlers (MV-116); like the edge ones they answer 501 once the host has
// checked the caller's class.

// ListLibraries is not built yet.
func (s *Server) ListLibraries(context.Context, coregen.ListLibrariesRequestObject) (coregen.ListLibrariesResponseObject, error) {
	return nil, errNotImplemented
}

// CreateLibrary is not built yet.
func (s *Server) CreateLibrary(context.Context, coregen.CreateLibraryRequestObject) (coregen.CreateLibraryResponseObject, error) {
	return nil, errNotImplemented
}

// GetLibrary is not built yet.
func (s *Server) GetLibrary(context.Context, coregen.GetLibraryRequestObject) (coregen.GetLibraryResponseObject, error) {
	return nil, errNotImplemented
}

// UpdateLibrary is not built yet.
func (s *Server) UpdateLibrary(context.Context, coregen.UpdateLibraryRequestObject) (coregen.UpdateLibraryResponseObject, error) {
	return nil, errNotImplemented
}

// DeleteLibrary is not built yet.
func (s *Server) DeleteLibrary(context.Context, coregen.DeleteLibraryRequestObject) (coregen.DeleteLibraryResponseObject, error) {
	return nil, errNotImplemented
}

// ListShares is not built yet.
func (s *Server) ListShares(context.Context, coregen.ListSharesRequestObject) (coregen.ListSharesResponseObject, error) {
	return nil, errNotImplemented
}

// CreateShare is not built yet.
func (s *Server) CreateShare(context.Context, coregen.CreateShareRequestObject) (coregen.CreateShareResponseObject, error) {
	return nil, errNotImplemented
}

// GetShare is not built yet.
func (s *Server) GetShare(context.Context, coregen.GetShareRequestObject) (coregen.GetShareResponseObject, error) {
	return nil, errNotImplemented
}

// UpdateShare is not built yet.
func (s *Server) UpdateShare(context.Context, coregen.UpdateShareRequestObject) (coregen.UpdateShareResponseObject, error) {
	return nil, errNotImplemented
}

// RevokeShare is not built yet.
func (s *Server) RevokeShare(context.Context, coregen.RevokeShareRequestObject) (coregen.RevokeShareResponseObject, error) {
	return nil, errNotImplemented
}

// ListSharedWithMe is not built yet.
func (s *Server) ListSharedWithMe(context.Context, coregen.ListSharedWithMeRequestObject) (coregen.ListSharedWithMeResponseObject, error) {
	return nil, errNotImplemented
}

// GetMyAccess is not built yet.
func (s *Server) GetMyAccess(context.Context, coregen.GetMyAccessRequestObject) (coregen.GetMyAccessResponseObject, error) {
	return nil, errNotImplemented
}

// ListShareRecipients is not built yet.
func (s *Server) ListShareRecipients(context.Context, coregen.ListShareRecipientsRequestObject) (coregen.ListShareRecipientsResponseObject, error) {
	return nil, errNotImplemented
}
