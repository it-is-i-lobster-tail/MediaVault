package access

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/it-is-i-lobster-tail/mediavault/core/access/accessdb"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// Actor is the user making a change.
type Actor struct {
	UserID  string
	IsAdmin bool
}

// ShareInput is a new share.
type ShareInput struct {
	Kind Kind
	// ResourceID is the library's id for KindLibrary, the title's for
	// KindTitle.
	ResourceID string
	// GranteeID is the user shared with; "" shares with everyone on the
	// server, users created later included.
	GranteeID string
	Action    Action
	// ExpiresAt is when the share ends (unix ms), 0 never.
	ExpiresAt int64
}

// SharePatch changes the non-nil fields of a share. An ExpiresAt of 0
// makes it never expire.
type SharePatch struct {
	Action    *Action
	ExpiresAt *int64
}

// Share is a stored share.
type Share struct {
	ID         string
	LibraryID  string
	Kind       Kind
	ResourceID string
	// GranteeID is "" for everyone.
	GranteeID string
	Action    Action
	// ExpiresAt is 0 when the share never expires.
	ExpiresAt int64
	// Revision counts the share's edits, for optimistic concurrency.
	Revision  int64
	CreatedBy string
	CreatedAt int64
	UpdatedAt int64
}

// maxIDLen bounds an id from a request before it reaches a query.
const maxIDLen = 128

// errDenied ends a write the actor may not make; the caller works out
// which refusal to give, outside the transaction.
var errDenied = errors.New("access: denied")

// Share creates a share. Only the library's owner may: a caller who sees
// the resource through a share gets ErrReshareNotAllowed, an admin who
// does not own the library ErrNotOwner, and anyone else ErrNotFound.
func (s *Service) Share(ctx context.Context, actor Actor, in ShareInput) (Share, error) {
	now := s.nowMS()
	if in.ResourceID == "" || len(in.ResourceID) > maxIDLen || len(in.GranteeID) > maxIDLen {
		return Share{}, fmt.Errorf("%w: resource or grantee id", ErrInvalid)
	}
	if in.Action != View && in.Action != Download {
		return Share{}, fmt.Errorf("%w: unknown action", ErrInvalid)
	}
	if in.ExpiresAt < 0 || in.ExpiresAt != 0 && in.ExpiresAt <= now {
		return Share{}, fmt.Errorf("%w: expiry must be in the future", ErrInvalid)
	}
	if in.GranteeID == actor.UserID {
		return Share{}, fmt.Errorf("%w: an owner needs no share", ErrInvalid)
	}
	ref := Ref{LibraryID: in.ResourceID}
	var kinds []string
	switch in.Kind {
	case KindLibrary:
	case KindTitle:
		lib, k, err := s.resolveTitle(ctx, in.ResourceID)
		if err != nil {
			return Share{}, err
		}
		ref, kinds = Ref{LibraryID: lib, TitleID: in.ResourceID}, k
	default:
		return Share{}, fmt.Errorf("%w: unknown resource kind", ErrInvalid)
	}
	sh := Share{
		ID: db.NewID(), LibraryID: ref.LibraryID, Kind: in.Kind, ResourceID: in.ResourceID,
		GranteeID: in.GranteeID, Action: in.Action, ExpiresAt: in.ExpiresAt, Revision: 1,
		CreatedBy: actor.UserID, CreatedAt: now, UpdatedAt: now,
	}
	var rev int64
	err := db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		q := s.q.WithTx(tx)
		if err := activeActor(ctx, q, actor); err != nil {
			return err
		}
		lib, err := q.GetLibrary(ctx, ref.LibraryID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if kinds != nil && !slices.Contains(kinds, lib.Kind) {
			return ErrNotFound
		}
		if lib.OwnerID.String != actor.UserID || !lib.OwnerID.Valid {
			return errDenied
		}
		if in.GranteeID != "" {
			if err := enabledUser(ctx, q, in.GranteeID); err != nil {
				return err
			}
		}
		// An expired share still holds its slot; it gives way here, so
		// sharing again needs no revoke first.
		if _, err := q.DeleteExpiredShare(ctx, accessdb.DeleteExpiredShareParams{
			ResourceKind: string(sh.Kind), ResourceID: sh.ResourceID, GranteeID: sh.GranteeID, Now: now,
		}); err != nil {
			return err
		}
		err = q.InsertShare(ctx, accessdb.InsertShareParams{
			ID: sh.ID, LibraryID: sh.LibraryID, ResourceKind: string(sh.Kind), ResourceID: sh.ResourceID,
			GranteeID: nullString(sh.GranteeID), Action: sh.Action.String(), ExpiresAt: nullInt(sh.ExpiresAt),
			CreatedBy: sh.CreatedBy, CreatedAt: now, UpdatedAt: now,
		})
		if db.IsUniqueViolation(err) {
			return ErrShareExists
		}
		if err != nil {
			return err
		}
		rev, err = Bump(ctx, tx)
		return err
	})
	if errors.Is(err, errDenied) {
		return Share{}, s.refusal(ctx, actor, ref)
	}
	if err != nil {
		return Share{}, wrap("share", err)
	}
	s.changed(ctx, changeOf(rev, sh))
	return sh, nil
}

// refusal is why a caller who does not own ref's library may not share
// it.
func (s *Service) refusal(ctx context.Context, actor Actor, ref Ref) error {
	set, err := s.For(ctx, actor.UserID, 0)
	if err != nil {
		return err
	}
	switch {
	case set.Can(View, ref):
		return ErrReshareNotAllowed
	case actor.IsAdmin:
		return ErrNotOwner
	}
	return ErrNotFound
}

// resolveTitle asks each product in turn whose title titleID is.
func (s *Service) resolveTitle(ctx context.Context, titleID string) (libraryID string, kinds []string, err error) {
	s.mu.Lock()
	ts := slices.Clone(s.titles)
	s.mu.Unlock()
	for _, t := range ts {
		lib, err := t.resolve(ctx, titleID)
		if errors.Is(err, ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", nil, fmt.Errorf("access: resolve title: %w", err)
		}
		return lib, t.kinds, nil
	}
	return "", nil, ErrNotFound
}

// UpdateShare changes a share's action or expiry. Only the library's
// owner may; revision is the share's revision the caller read, and a
// share edited since is ErrConflict.
func (s *Service) UpdateShare(ctx context.Context, actor Actor, id string, revision int64, p SharePatch) (Share, error) {
	now := s.nowMS()
	var (
		sh  Share
		rev int64
	)
	err := db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		q := s.q.WithTx(tx)
		if err := activeActor(ctx, q, actor); err != nil {
			return err
		}
		row, err := q.GetShare(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if row.OwnerID.String != actor.UserID || !row.OwnerID.Valid {
			return refuseOnShare(actor, row)
		}
		sh = toShare(row)
		if p.Action != nil {
			if *p.Action != View && *p.Action != Download {
				return fmt.Errorf("%w: unknown action", ErrInvalid)
			}
			sh.Action = *p.Action
		}
		if p.ExpiresAt != nil {
			if *p.ExpiresAt < 0 || *p.ExpiresAt != 0 && *p.ExpiresAt <= now {
				return fmt.Errorf("%w: expiry must be in the future", ErrInvalid)
			}
			sh.ExpiresAt = *p.ExpiresAt
		}
		n, err := q.EditShare(ctx, accessdb.EditShareParams{
			Action: sh.Action.String(), ExpiresAt: nullInt(sh.ExpiresAt), UpdatedAt: now, ID: id, Revision: revision,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrConflict
		}
		sh.Revision, sh.UpdatedAt = revision+1, now
		rev, err = Bump(ctx, tx)
		return err
	})
	if err != nil {
		return Share{}, wrap("update share", err)
	}
	s.changed(ctx, changeOf(rev, sh))
	return sh, nil
}

// Revoke deletes a share. The library's owner may, and so may an admin
// (audited), whoever owns the library.
func (s *Service) Revoke(ctx context.Context, actor Actor, id string) error {
	var (
		sh  Share
		rev int64
	)
	err := db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		q := s.q.WithTx(tx)
		if err := activeActor(ctx, q, actor); err != nil {
			return err
		}
		row, err := q.GetShare(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		owner := row.OwnerID.Valid && row.OwnerID.String == actor.UserID
		if !owner && !actor.IsAdmin {
			return refuseOnShare(actor, row)
		}
		sh = toShare(row)
		if _, err := q.DeleteShare(ctx, id); err != nil {
			return err
		}
		if !owner {
			if err := s.audit(ctx, q, actor, "revoke-share", id); err != nil {
				return err
			}
		}
		rev, err = Bump(ctx, tx)
		return err
	})
	if err != nil {
		return wrap("revoke", err)
	}
	s.changed(ctx, changeOf(rev, sh))
	return nil
}

// TransferLibrary makes newOwnerID the owner of a library. Only an admin
// may, and it is audited: an admin could make itself the owner, so the
// record says who did.
func (s *Service) TransferLibrary(ctx context.Context, actor Actor, libraryID, newOwnerID string) error {
	if !actor.IsAdmin {
		return ErrForbidden
	}
	if len(newOwnerID) > maxIDLen || newOwnerID == "" {
		return fmt.Errorf("%w: owner id", ErrInvalid)
	}
	var (
		c     Change
		moved bool
	)
	err := db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		q := s.q.WithTx(tx)
		if err := activeActor(ctx, q, actor); err != nil {
			return err
		}
		lib, err := q.GetLibrary(ctx, libraryID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if lib.OwnerID.Valid && lib.OwnerID.String == newOwnerID {
			return nil
		}
		if err := enabledUser(ctx, q, newOwnerID); err != nil {
			return err
		}
		if err := q.DeleteGranteeShares(ctx, accessdb.DeleteGranteeSharesParams{LibraryID: libraryID, GranteeID: nullString(newOwnerID)}); err != nil {
			return err
		}
		if _, err := q.SetLibraryOwner(ctx, accessdb.SetLibraryOwnerParams{OwnerID: nullString(newOwnerID), UpdatedAt: s.nowMS(), ID: libraryID}); err != nil {
			return err
		}
		if err := s.audit(ctx, q, actor, "transfer-library", libraryID); err != nil {
			return err
		}
		rev, err := Bump(ctx, tx)
		if err != nil {
			return err
		}
		c = Change{Revision: rev, LibraryID: libraryID, UserIDs: []string{newOwnerID}}
		if lib.OwnerID.Valid {
			c.UserIDs = append(c.UserIDs, lib.OwnerID.String)
		}
		moved = true
		return nil
	})
	if err != nil {
		return wrap("transfer library", err)
	}
	if moved {
		s.changed(ctx, c)
	}
	return nil
}

// audit records an admin's change in the audit log, in the change's
// transaction. created is unix seconds, as the log's other writers write.
func (s *Service) audit(ctx context.Context, q *accessdb.Queries, actor Actor, operation, target string) error {
	return q.InsertAudit(ctx, accessdb.InsertAuditParams{
		ID: db.NewID(), Actor: actor.UserID, Operation: operation, Target: target, Created: s.now().Unix(),
	})
}

// refuseOnShare is why a caller who does not own a share's library may
// not change it: its grantee learns it is not the owner, anyone else that
// there is no such share.
func refuseOnShare(actor Actor, row accessdb.GetShareRow) error {
	if actor.IsAdmin || row.GranteeID.Valid && row.GranteeID.String == actor.UserID {
		return ErrNotOwner
	}
	return ErrNotFound
}

// activeActor checks, in the change's transaction, that the acting user
// still exists and is enabled: a request authenticated just before the
// user was disabled or deleted must not change access afterwards.
func activeActor(ctx context.Context, q *accessdb.Queries, actor Actor) error {
	disabled, err := q.GetUserDisabled(ctx, actor.UserID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && disabled != 0 {
		return fmt.Errorf("%w: the acting user is disabled or gone", ErrForbidden)
	}
	return err
}

// enabledUser checks that a grantee or new owner is a user who may sign in.
func enabledUser(ctx context.Context, q *accessdb.Queries, id string) error {
	disabled, err := q.GetUserDisabled(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: no such user", ErrInvalid)
	}
	if err != nil {
		return err
	}
	if disabled != 0 {
		return fmt.Errorf("%w: the user is disabled", ErrInvalid)
	}
	return nil
}

func changeOf(rev int64, sh Share) Change {
	c := Change{Revision: rev, LibraryID: sh.LibraryID, Everyone: sh.GranteeID == ""}
	if !c.Everyone {
		c.UserIDs = []string{sh.GranteeID}
	}
	return c
}

func toShare(r accessdb.GetShareRow) Share {
	a, _ := ParseAction(r.Action) // the schema allows only the two
	return Share{
		ID: r.ID, LibraryID: r.LibraryID, Kind: Kind(r.ResourceKind), ResourceID: r.ResourceID,
		GranteeID: r.GranteeID.String, Action: a, ExpiresAt: r.ExpiresAt.Int64, Revision: r.Revision,
		CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

// wrap adds context to an unexpected error and passes the package's own
// errors through for errors.Is.
func wrap(op string, err error) error {
	for _, e := range []error{ErrNotFound, ErrNotOwner, ErrReshareNotAllowed, ErrForbidden, ErrShareExists, ErrConflict, ErrInvalid} {
		if errors.Is(err, e) {
			return err
		}
	}
	return fmt.Errorf("access: %s: %w", op, err)
}

func nullString(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }

func nullInt(n int64) sql.NullInt64 { return sql.NullInt64{Int64: n, Valid: n != 0} }
