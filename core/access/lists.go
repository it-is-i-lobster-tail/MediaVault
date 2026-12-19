package access

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/access/accessdb"
)

// ShareFilter narrows ListShares; "" fields do not filter. GranteeID
// matches shares to that user only, never shares to everyone.
type ShareFilter struct {
	LibraryID  string
	Kind       Kind
	ResourceID string
	GranteeID  string
}

func (f ShareFilter) match(sh Share) bool {
	return (f.LibraryID == "" || sh.LibraryID == f.LibraryID) &&
		(f.Kind == "" || sh.Kind == f.Kind) &&
		(f.ResourceID == "" || sh.ResourceID == f.ResourceID) &&
		(f.GranteeID == "" || sh.GranteeID == f.GranteeID)
}

// ListShares lists the shares on the actor's own libraries, or on every
// library for an admin, oldest first.
func (s *Service) ListShares(ctx context.Context, actor Actor, f ShareFilter) ([]Share, error) {
	var rows []accessdb.GetShareRow
	if actor.IsAdmin {
		rs, err := s.q.ListAllShares(ctx)
		if err != nil {
			return nil, fmt.Errorf("access: list shares: %w", err)
		}
		for _, r := range rs {
			rows = append(rows, accessdb.GetShareRow(r))
		}
	} else {
		rs, err := s.q.ListOwnedShares(ctx, nullString(actor.UserID))
		if err != nil {
			return nil, fmt.Errorf("access: list shares: %w", err)
		}
		for _, r := range rs {
			rows = append(rows, accessdb.GetShareRow(r))
		}
	}
	out := []Share{}
	for _, r := range rows {
		if sh := toShare(r); f.match(sh) {
			out = append(out, sh)
		}
	}
	return out, nil
}

// GetShare returns a share to its library's owner, an admin, or its
// grantee (a share to everyone while it lasts); to anyone else it does
// not exist.
func (s *Service) GetShare(ctx context.Context, actor Actor, id string) (Share, error) {
	if id == "" || len(id) > maxIDLen {
		return Share{}, ErrNotFound
	}
	row, err := s.q.GetShare(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Share{}, ErrNotFound
	}
	if err != nil {
		return Share{}, fmt.Errorf("access: read share: %w", err)
	}
	if !seesShare(actor, row, s.nowMS()) {
		return Share{}, ErrNotFound
	}
	return toShare(row), nil
}

// seesShare is the one decision of who may know a share exists: its
// library's owner, an admin, and its grantee (one user, or everyone)
// while it lasts. Get, change and revoke all ask it, so an expired share
// is the same 404 to its former grantee everywhere.
func seesShare(actor Actor, row accessdb.GetShareRow, now int64) bool {
	switch {
	case actor.IsAdmin, row.OwnerID.Valid && row.OwnerID.String == actor.UserID:
		return true
	case row.ExpiresAt.Valid && row.ExpiresAt.Int64 <= now:
		return false
	}
	return !row.GranteeID.Valid || row.GranteeID.String == actor.UserID
}

// SharedEntry is a live share the user holds, with where it leads.
type SharedEntry struct {
	ShareID     string
	Kind        Kind
	ResourceID  string
	LibraryID   string
	LibraryName string
	LibraryKind string
	OwnerID     string
	OwnerName   string
	Action      Action
	ExpiresAt   int64
}

// SharedWith lists the live shares to the user or to everyone on
// libraries the user does not own, newest first.
func (s *Service) SharedWith(ctx context.Context, userID string) ([]SharedEntry, error) {
	rows, err := s.q.ListSharedWith(ctx, accessdb.ListSharedWithParams{UserID: nullString(userID), Now: s.nowMS()})
	if err != nil {
		return nil, fmt.Errorf("access: list shares with user: %w", err)
	}
	out := make([]SharedEntry, 0, len(rows))
	for _, r := range rows {
		a, _ := ParseAction(r.Action) // the schema allows only the two
		out = append(out, SharedEntry{
			ShareID: r.ID, Kind: Kind(r.ResourceKind), ResourceID: r.ResourceID,
			LibraryID: r.LibraryID, LibraryName: r.LibraryName, LibraryKind: r.LibraryKind,
			OwnerID: r.OwnerID.String, OwnerName: r.OwnerName, Action: a, ExpiresAt: r.ExpiresAt.Int64,
		})
	}
	return out, nil
}

// Recipient is a user a library can be shared with.
type Recipient struct{ ID, DisplayName string }

// Recipients lists the enabled users other than the actor whose name
// starts with prefix (case ignored), by name. Only an admin or a user who
// owns a library may list them; anyone else gets none, so the list is no
// directory of the server's users.
func (s *Service) Recipients(ctx context.Context, actor Actor, prefix string) ([]Recipient, error) {
	if !actor.IsAdmin {
		n, err := s.q.CountOwned(ctx, nullString(actor.UserID))
		if err != nil {
			return nil, fmt.Errorf("access: count owned libraries: %w", err)
		}
		if n == 0 {
			return []Recipient{}, nil
		}
	}
	rows, err := s.q.ListEnabledUsers(ctx, actor.UserID)
	if err != nil {
		return nil, fmt.Errorf("access: list users: %w", err)
	}
	prefix = strings.ToLower(prefix)
	out := []Recipient{}
	for _, r := range rows {
		if strings.HasPrefix(strings.ToLower(r.DisplayName), prefix) {
			out = append(out, Recipient{ID: r.ID, DisplayName: r.DisplayName})
		}
	}
	return out, nil
}
