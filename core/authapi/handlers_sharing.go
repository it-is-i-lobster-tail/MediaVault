package authapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// The problem codes of libraries and sharing (core.yaml lists them).
const (
	codeNotOwner             = "not_owner"
	codeReshareNotAllowed    = "reshare_not_allowed"
	codeShareExists          = "share_exists"
	codeShareConflict        = "share_conflict"
	codeNativeAdminOnly      = "native_admin_only"
	codeNativeDisabled       = "native_disabled"
	codeSourceModeNotAllowed = "source_mode_not_allowed"
)

// accessProblem maps core/access's errors to their problem responses; the
// details name the rule, never a library, title or user.
func accessProblem(err error) error {
	e := func(status int, code, detail string) error {
		return &httpapi.Error{Status: status, Code: code, Detail: detail}
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, access.ErrNotFound):
		return e(http.StatusNotFound, httpapi.CodeNotFound, "")
	case errors.Is(err, access.ErrNotOwner):
		return e(http.StatusForbidden, codeNotOwner, "only the library's owner may do this")
	case errors.Is(err, access.ErrReshareNotAllowed):
		return e(http.StatusForbidden, codeReshareNotAllowed, "what was shared with you cannot be shared on")
	case errors.Is(err, access.ErrNativeAdminOnly):
		return e(http.StatusForbidden, codeNativeAdminOnly, "only an admin creates a native library")
	case errors.Is(err, access.ErrForbidden):
		return e(http.StatusForbidden, httpapi.CodeForbidden, "")
	case errors.Is(err, access.ErrShareExists):
		return e(http.StatusConflict, codeShareExists, "the resource is already shared with that grantee")
	case errors.Is(err, access.ErrConflict):
		return e(http.StatusConflict, codeShareConflict, "the share changed since the revision sent; read it again")
	case errors.Is(err, access.ErrNameTaken):
		return e(http.StatusConflict, httpapi.CodeConflict, "the owner already has a library of that name")
	case errors.Is(err, access.ErrNativeDisabled):
		return e(http.StatusConflict, codeNativeDisabled, "native libraries are not enabled on this server")
	case errors.Is(err, access.ErrSourceModeNotAllowed):
		return e(http.StatusUnprocessableEntity, codeSourceModeNotAllowed, "only a music library can be native")
	case errors.Is(err, access.ErrInvalid):
		// access.ErrInvalid messages name the field, never a value.
		d := strings.TrimPrefix(strings.TrimPrefix(err.Error(), access.ErrInvalid.Error()), ": ")
		return httpapi.BadRequest(d)
	}
	return err
}

func actorOf(p auth.Principal) access.Actor {
	return access.Actor{UserID: p.UserID, IsAdmin: p.IsAdmin}
}

func toLibrary(l access.Library) coregen.Library {
	return coregen.Library{
		ID: l.ID, Name: l.Name, Kind: coregen.LibraryKind(l.Kind), SourceMode: coregen.LibrarySourceMode(l.SourceMode),
		Owner:  coregen.UserRef{ID: l.OwnerID, DisplayName: l.OwnerName},
		MyRole: coregen.LibraryRole(l.Role), CanDownload: l.CanDownload, CreatedAt: l.CreatedAt, UpdatedAt: l.UpdatedAt,
	}
}

func toShareOut(sh access.Share) coregen.Share {
	out := coregen.Share{
		ID: sh.ID, LibraryID: sh.LibraryID,
		Resource: coregen.ShareResource{Kind: coregen.ShareResourceKind(sh.Kind), ID: sh.ResourceID},
		Grantee:  coregen.ShareGrantee{Kind: "everyone"},
		Action:   coregen.ShareAction(sh.Action.String()), Revision: sh.Revision,
		CreatedBy: sh.CreatedBy, CreatedAt: sh.CreatedAt, UpdatedAt: sh.UpdatedAt,
	}
	if sh.GranteeID != "" {
		id, name := sh.GranteeID, sh.GranteeName
		out.Grantee = coregen.ShareGrantee{Kind: "user", UserID: &id, UserDisplayName: &name}
	}
	if sh.ExpiresAt != 0 {
		at := sh.ExpiresAt
		out.ExpiresAt = &at
	}
	return out
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ListLibraries lists the caller's libraries, or every one for an admin
// who asks.
func (s *Server) ListLibraries(ctx context.Context, req coregen.ListLibrariesRequestObject) (coregen.ListLibrariesResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := httpapi.ParsePage(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	all := req.Params.All != nil && *req.Params.All
	libs, err := s.d.Access.ListLibraries(ctx, actorOf(p), p.AccessRevision, all)
	if err != nil {
		return nil, accessProblem(err)
	}
	list := "libraries"
	if all {
		list = "libraries-all"
	}
	items, next, err := httpapi.PageSlice(list, libs, func(l access.Library) string { return l.ID }, page)
	if err != nil {
		return nil, err
	}
	out := coregen.LibraryPage{Items: make([]coregen.Library, len(items)), NextCursor: next}
	for i, l := range items {
		out.Items[i] = toLibrary(l)
	}
	return coregen.ListLibraries200JSONResponse(out), nil
}

// CreateLibrary creates a library, vault unless asked otherwise.
func (s *Server) CreateLibrary(ctx context.Context, req coregen.CreateLibraryRequestObject) (coregen.CreateLibraryResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	b := req.Body
	in := access.LibraryInput{Name: b.Name, Kind: string(b.Kind), OwnerID: str(b.OwnerID), NativeFolder: b.NativeFolder != nil}
	if b.NativeFolder != nil {
		in.FolderRoot = b.NativeFolder.Root
		in.FolderPath = b.NativeFolder.Path
	}
	if b.SourceMode != nil {
		in.SourceMode = string(*b.SourceMode)
	}
	l, err := s.d.Access.CreateLibrary(ctx, actorOf(p), in)
	if errors.Is(err, access.ErrKeyObject) {
		// The library exists; only its key's object is missing, which the
		// start-up sync stores. Never the name in the log.
		s.d.Logger.WarnContext(ctx, "authapi: new library's key object not stored", "library_id", l.ID, "error", err)
		err = nil
	}
	if err != nil {
		return nil, accessProblem(err)
	}
	return coregen.CreateLibrary201JSONResponse(toLibrary(l)), nil
}

// GetLibrary returns one library the caller may see.
func (s *Server) GetLibrary(ctx context.Context, req coregen.GetLibraryRequestObject) (coregen.GetLibraryResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	l, err := s.d.Access.GetLibrary(ctx, actorOf(p), p.AccessRevision, req.LibraryID)
	if err != nil {
		return nil, accessProblem(err)
	}
	return coregen.GetLibrary200JSONResponse(toLibrary(l)), nil
}

// UpdateLibrary renames a library or transfers it.
func (s *Server) UpdateLibrary(ctx context.Context, req coregen.UpdateLibraryRequestObject) (coregen.UpdateLibraryResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	l, err := s.d.Access.UpdateLibrary(ctx, actorOf(p), req.LibraryID, access.LibraryPatch{Name: req.Body.Name, OwnerID: req.Body.OwnerID})
	if err != nil {
		return nil, accessProblem(err)
	}
	return coregen.UpdateLibrary200JSONResponse(toLibrary(l)), nil
}

// DeleteLibrary deletes a library, its catalog and its shares.
func (s *Server) DeleteLibrary(ctx context.Context, req coregen.DeleteLibraryRequestObject) (coregen.DeleteLibraryResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.d.Access.DeleteLibrary(ctx, actorOf(p), req.LibraryID); err != nil {
		return nil, accessProblem(err)
	}
	return coregen.DeleteLibrary204Response{}, nil
}

// ListShares lists the shares on the caller's libraries (an admin's, on
// every library).
func (s *Server) ListShares(ctx context.Context, req coregen.ListSharesRequestObject) (coregen.ListSharesResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := httpapi.ParsePage(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	f := access.ShareFilter{LibraryID: str(req.Params.LibraryID), ResourceID: str(req.Params.ResourceID), GranteeID: str(req.Params.GranteeID)}
	if req.Params.ResourceKind != nil {
		f.Kind = access.Kind(*req.Params.ResourceKind)
	}
	shares, err := s.d.Access.ListShares(ctx, actorOf(p), f)
	if err != nil {
		return nil, accessProblem(err)
	}
	items, next, err := httpapi.PageSlice("share-list", shares, func(sh access.Share) string { return sh.ID }, page)
	if err != nil {
		return nil, err
	}
	out := coregen.SharePage{Items: make([]coregen.Share, len(items)), NextCursor: next}
	for i, sh := range items {
		out.Items[i] = toShareOut(sh)
	}
	return coregen.ListShares200JSONResponse(out), nil
}

// CreateShare shares a library or a title in it.
func (s *Server) CreateShare(ctx context.Context, req coregen.CreateShareRequestObject) (coregen.CreateShareResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	b := req.Body
	in := access.ShareInput{Kind: access.Kind(b.Resource.Kind), ResourceID: b.Resource.ID}
	switch b.Grantee.Kind {
	case "user":
		if b.Grantee.UserID == nil || *b.Grantee.UserID == "" {
			return nil, httpapi.BadRequest("grantee.user_id is required for a user")
		}
		in.GranteeID = *b.Grantee.UserID
	case "everyone":
		if b.Grantee.UserID != nil {
			return nil, httpapi.BadRequest("grantee.user_id is only for a user")
		}
	default:
		return nil, httpapi.BadRequest("grantee.kind must be user or everyone")
	}
	if in.Action, err = access.ParseAction(string(b.Action)); err != nil {
		return nil, accessProblem(err)
	}
	if b.ExpiresAt != nil {
		if *b.ExpiresAt <= 0 {
			return nil, httpapi.BadRequest("expires_at must be in the future")
		}
		in.ExpiresAt = *b.ExpiresAt
	}
	sh, err := s.d.Access.Share(ctx, actorOf(p), in)
	if err != nil {
		return nil, accessProblem(err)
	}
	return coregen.CreateShare201JSONResponse(toShareOut(sh)), nil
}

// GetShare returns one share.
func (s *Server) GetShare(ctx context.Context, req coregen.GetShareRequestObject) (coregen.GetShareResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	sh, err := s.d.Access.GetShare(ctx, actorOf(p), req.ShareID)
	if err != nil {
		return nil, accessProblem(err)
	}
	return coregen.GetShare200JSONResponse(toShareOut(sh)), nil
}

// UpdateShare changes a share's action or expiry.
func (s *Server) UpdateShare(ctx context.Context, req coregen.UpdateShareRequestObject) (coregen.UpdateShareResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	b := req.Body
	// revision is required, and an absent one decodes as 0; revisions
	// start at 1. Refused before the share is looked up, so the answer
	// says nothing about whether it exists.
	if b.Revision < 1 {
		return nil, httpapi.BadRequest("revision is required: send the share's revision as read")
	}
	var patch access.SharePatch
	if b.Action != nil {
		a, err := access.ParseAction(string(*b.Action))
		if err != nil {
			return nil, accessProblem(err)
		}
		patch.Action = &a
	}
	patch.ExpiresAt = b.ExpiresAt
	sh, err := s.d.Access.UpdateShare(ctx, actorOf(p), req.ShareID, b.Revision, patch)
	if err != nil {
		return nil, accessProblem(err)
	}
	return coregen.UpdateShare200JSONResponse(toShareOut(sh)), nil
}

// RevokeShare deletes a share.
func (s *Server) RevokeShare(ctx context.Context, req coregen.RevokeShareRequestObject) (coregen.RevokeShareResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.d.Access.Revoke(ctx, actorOf(p), req.ShareID); err != nil {
		return nil, accessProblem(err)
	}
	return coregen.RevokeShare204Response{}, nil
}

// ListSharedWithMe lists the live shares the caller holds.
func (s *Server) ListSharedWithMe(ctx context.Context, req coregen.ListSharedWithMeRequestObject) (coregen.ListSharedWithMeResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := httpapi.ParsePage(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	entries, err := s.d.Access.SharedWith(ctx, p.UserID)
	if err != nil {
		return nil, err
	}
	items, next, err := httpapi.PageSlice("shared-with-me", entries, func(e access.SharedEntry) string { return e.ShareID }, page)
	if err != nil {
		return nil, err
	}
	out := coregen.SharedWithMePage{Items: make([]coregen.SharedWithMeEntry, len(items)), NextCursor: next}
	for i, e := range items {
		out.Items[i] = coregen.SharedWithMeEntry{
			ShareID:  e.ShareID,
			Resource: coregen.ShareResource{Kind: coregen.ShareResourceKind(e.Kind), ID: e.ResourceID},
			Library:  coregen.LibraryRef{ID: e.LibraryID, Name: e.LibraryName, Kind: coregen.LibraryKind(e.LibraryKind)},
			Owner:    coregen.UserRef{ID: e.OwnerID, DisplayName: e.OwnerName},
			Action:   coregen.ShareAction(e.Action.String()),
		}
		if e.ExpiresAt != 0 {
			at := e.ExpiresAt
			out.Items[i].ExpiresAt = &at
		}
	}
	return coregen.ListSharedWithMe200JSONResponse(out), nil
}

// GetMyAccess is everything the caller may view and download, as ids.
func (s *Server) GetMyAccess(ctx context.Context, _ coregen.GetMyAccessRequestObject) (coregen.GetMyAccessResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	set, err := s.d.Access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return nil, err
	}
	scope := func(sc access.Scope) coregen.AccessScope {
		out := coregen.AccessScope{LibraryIds: sc.Libraries, TitleIds: sc.Titles}
		if out.LibraryIds == nil {
			out.LibraryIds = []string{}
		}
		if out.TitleIds == nil {
			out.TitleIds = []string{}
		}
		return out
	}
	out := coregen.AccessSummary{Revision: set.Revision, View: scope(set.View), Download: scope(set.Download)}
	if set.ValidUntil != 0 {
		v := set.ValidUntil
		out.ValidUntil = &v
	}
	return coregen.GetMyAccess200JSONResponse(out), nil
}

// ListShareRecipients lists users a library owner may share with.
func (s *Server) ListShareRecipients(ctx context.Context, req coregen.ListShareRecipientsRequestObject) (coregen.ListShareRecipientsResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := httpapi.ParsePage(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	q := str(req.Params.Q)
	if len(q) > 400 {
		return nil, httpapi.BadRequest("q is too long")
	}
	rs, err := s.d.Access.Recipients(ctx, actorOf(p), q)
	if err != nil {
		return nil, err
	}
	// The prefix is part of the list's name, so a cursor from one search
	// is not taken by another.
	items, next, err := httpapi.PageSlice("recipients:"+q, rs, func(r access.Recipient) string { return r.ID }, page)
	if err != nil {
		return nil, err
	}
	out := coregen.UserRefPage{Items: make([]coregen.UserRef, len(items)), NextCursor: next}
	for i, r := range items {
		out.Items[i] = coregen.UserRef{ID: r.ID, DisplayName: r.DisplayName}
	}
	return coregen.ListShareRecipients200JSONResponse(out), nil
}
