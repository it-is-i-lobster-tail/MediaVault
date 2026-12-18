package auth

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth/authdb"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/mail"
)

// User is an account. Times are unix milliseconds; Email is "" when unset.
type User struct {
	ID           string
	DisplayName  string
	Email        string
	IsAdmin      bool
	AllLibraries bool
	// MayDownload: the user may create download grants.
	MayDownload bool
	Disabled    bool
	CreatedAt   int64
	UpdatedAt   int64
}

// CreateUserParams creates a user. OIDCSubject, if set, pre-links the user
// to that subject at the configured issuer so their first sign-in finds them.
type CreateUserParams struct {
	DisplayName  string
	Email        string
	IsAdmin      bool
	AllLibraries bool
	OIDCSubject  string
	// NoDownloads creates the user without permission to download (the
	// zero value keeps the default, may download).
	NoDownloads bool
}

// UserPatch changes the non-nil fields. An Email of "" clears it.
type UserPatch struct {
	DisplayName  *string
	Email        *string
	IsAdmin      *bool
	AllLibraries *bool
	Disabled     *bool
	MayDownload  *bool
}

const maxPageLimit = 500

func toUser(u authdb.User) User {
	return User{
		ID: u.ID, DisplayName: u.DisplayName, Email: u.Email.String,
		IsAdmin: u.IsAdmin != 0, AllLibraries: u.AllLibraries != 0, MayDownload: u.MayDownload != 0, Disabled: u.Disabled != 0,
		CreatedAt: u.CreatedAt, UpdatedAt: u.UpdatedAt,
	}
}

func cleanName(n string) (string, error) {
	n = strings.TrimSpace(n)
	if n == "" || len(n) > 128 {
		return "", fmt.Errorf("%w: display name must be 1-128 bytes", ErrInvalid)
	}
	if !plainText(n) {
		return "", fmt.Errorf("%w: display name holds a control or format character, or is not UTF-8", ErrInvalid)
	}
	return n, nil
}

func cleanEmail(e string) (sql.NullString, error) {
	e = strings.ToLower(strings.TrimSpace(e))
	if e == "" {
		return sql.NullString{}, nil
	}
	if !validEmail(e) {
		return sql.NullString{}, fmt.Errorf("%w: email is not valid", ErrInvalid)
	}
	return sql.NullString{String: e, Valid: true}, nil
}

// validEmail accepts exactly the addresses the mail sender delivers
// (mail.ValidAddress): an address an admin stores must be able to receive
// a code. The address is never used to link or identify an OIDC identity.
func validEmail(e string) bool { return mail.ValidAddress(e) == nil }

// maxSubjectLen bounds an OIDC subject; OpenID Connect Core 1.0 section 2
// caps sub at 255 ASCII characters.
const maxSubjectLen = 255

// validSubject reports whether sub can identify an account.
func validSubject(sub string) bool {
	return strings.TrimSpace(sub) != "" && len(sub) <= maxSubjectLen
}

// CreateUser creates a user with no library access unless AllLibraries.
func (s *Service) CreateUser(ctx context.Context, p CreateUserParams) (User, error) {
	name, err := cleanName(p.DisplayName)
	if err != nil {
		return User{}, err
	}
	email, err := cleanEmail(p.Email)
	if err != nil {
		return User{}, err
	}
	if p.OIDCSubject != "" && s.cfg.Issuer == "" {
		return User{}, fmt.Errorf("%w: cannot link an OIDC subject without a configured issuer", ErrInvalid)
	}
	if p.OIDCSubject != "" && !validSubject(p.OIDCSubject) {
		return User{}, fmt.Errorf("%w: OIDC subject must be 1-%d bytes and not blank", ErrInvalid, maxSubjectLen)
	}
	if p.OIDCSubject != "" && email.Valid {
		return User{}, ErrEmailOIDCLinked
	}
	id := db.NewID()
	err = s.tx(ctx, func(q *authdb.Queries) error {
		now := s.nowMS()
		if err := q.InsertUser(ctx, authdb.InsertUserParams{
			ID: id, DisplayName: name, Email: email, IsAdmin: b2i(p.IsAdmin),
			AllLibraries: b2i(p.AllLibraries), MayDownload: b2i(!p.NoDownloads), CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			if db.IsUniqueViolation(err) {
				return ErrEmailTaken
			}
			return err
		}
		if p.OIDCSubject != "" {
			if err := q.InsertOIDCLink(ctx, authdb.InsertOIDCLinkParams{
				Issuer: s.cfg.Issuer, Subject: p.OIDCSubject, UserID: id, CreatedAt: now,
			}); err != nil {
				if db.IsUniqueViolation(err) {
					return ErrSubjectTaken
				}
				return err
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrConflict) {
			return User{}, err
		}
		return User{}, fmt.Errorf("auth: create user: %w", err)
	}
	return s.GetUser(ctx, id)
}

// GetUser returns a user or ErrNotFound.
func (s *Service) GetUser(ctx context.Context, id string) (User, error) {
	u, err := s.q.GetUser(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("auth: get user: %w", err)
	}
	return toUser(u), nil
}

// ListUsers returns up to limit users ordered by (display_name, id) after
// cursor ("" for the first page), and the cursor of the next page ("" at the
// end).
func (s *Service) ListUsers(ctx context.Context, cursor string, limit int) ([]User, string, error) {
	if limit <= 0 || limit > maxPageLimit {
		limit = maxPageLimit
	}
	var (
		rows []authdb.User
		err  error
	)
	if cursor == "" {
		rows, err = s.q.ListUsersFirst(ctx, int64(limit+1))
	} else {
		var k []string
		if derr := DecodeCursor(cursor, &k); derr != nil || len(k) != 2 {
			return nil, "", fmt.Errorf("%w: bad cursor", ErrInvalid)
		}
		rows, err = s.q.ListUsersAfter(ctx, authdb.ListUsersAfterParams{DisplayName: k[0], ID: k[1], Lim: int64(limit + 1)})
	}
	if err != nil {
		return nil, "", fmt.Errorf("auth: list users: %w", err)
	}
	next := ""
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		next = EncodeCursor([]string{last.DisplayName, last.ID})
	}
	out := make([]User, 0, len(rows))
	for _, r := range rows {
		out = append(out, toUser(r))
	}
	return out, next, nil
}

// UpdateUser applies a patch. Demoting or disabling the last enabled admin
// is ErrLastAdmin. Disabling revokes the user's sessions.
func (s *Service) UpdateUser(ctx context.Context, id string, p UserPatch) (User, error) {
	var (
		revoked []ended
		after   []func()
	)
	err := s.txq(ctx, func(q *authdb.Queries, tx *sql.Tx) error {
		u, err := q.GetUser(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		next := u
		if p.DisplayName != nil {
			if next.DisplayName, err = cleanName(*p.DisplayName); err != nil {
				return err
			}
		}
		if p.Email != nil {
			if next.Email, err = cleanEmail(*p.Email); err != nil {
				return err
			}
			if next.Email.Valid && next.Email != u.Email {
				n, err := q.CountUserOIDCLinks(ctx, id)
				if err != nil {
					return err
				}
				if n > 0 {
					return ErrEmailOIDCLinked
				}
			}
		}
		if p.IsAdmin != nil {
			next.IsAdmin = b2i(*p.IsAdmin)
		}
		if p.AllLibraries != nil {
			next.AllLibraries = b2i(*p.AllLibraries)
		}
		if p.Disabled != nil {
			next.Disabled = b2i(*p.Disabled)
		}
		if p.MayDownload != nil {
			next.MayDownload = b2i(*p.MayDownload)
		}
		wasActiveAdmin := u.IsAdmin != 0 && u.Disabled == 0
		staysActiveAdmin := next.IsAdmin != 0 && next.Disabled == 0
		if wasActiveAdmin && !staysActiveAdmin {
			if err := ensureNotLastAdmin(ctx, q); err != nil {
				return err
			}
		}
		if err := q.UpdateUser(ctx, authdb.UpdateUserParams{
			DisplayName: next.DisplayName, Email: next.Email, IsAdmin: next.IsAdmin,
			AllLibraries: next.AllLibraries, MayDownload: next.MayDownload, Disabled: next.Disabled, UpdatedAt: s.nowMS(), ID: id,
		}); err != nil {
			if db.IsUniqueViolation(err) {
				return ErrEmailTaken
			}
			return err
		}
		if u.Disabled != next.Disabled {
			// A disabled user's access set is empty: cached sets must go.
			if _, err := access.Bump(ctx, tx); err != nil {
				return err
			}
		}
		if u.Disabled == 0 && next.Disabled != 0 {
			revoked, after, err = s.endUserSessions(ctx, q, tx, id)
			return err
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) || errors.Is(err, ErrInvalid) {
			return User{}, err
		}
		return User{}, fmt.Errorf("auth: update user: %w", err)
	}
	s.finish(after, revoked...)
	return s.GetUser(ctx, id)
}

// DeleteUser deletes a user, their devices, sessions, links and grants.
// Deleting the last enabled admin is ErrLastAdmin, and a user who owns a
// library ErrOwnsLibraries (ownership moves first).
func (s *Service) DeleteUser(ctx context.Context, id string) error {
	var (
		revoked []ended
		after   []func()
	)
	err := s.txq(ctx, func(q *authdb.Queries, tx *sql.Tx) error {
		u, err := q.GetUser(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if u.IsAdmin != 0 && u.Disabled == 0 {
			if err := ensureNotLastAdmin(ctx, q); err != nil {
				return err
			}
		}
		// Checked first: the schema refuses it too, but each database
		// names that refusal differently.
		owned, err := q.CountOwnedLibraries(ctx, sql.NullString{String: id, Valid: true})
		if err != nil {
			return err
		}
		if owned > 0 {
			return ErrOwnsLibraries
		}
		if revoked, after, err = s.endUserSessions(ctx, q, tx, id); err != nil {
			return err
		}
		if _, err = q.DeleteUser(ctx, id); err != nil {
			return err
		}
		// The user's shares went with them.
		_, err = access.Bump(ctx, tx)
		return err
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
			return err
		}
		return fmt.Errorf("auth: delete user: %w", err)
	}
	s.finish(after, revoked...)
	return nil
}

// ensureNotLastAdmin is called when one enabled admin is about to stop
// being one.
func ensureNotLastAdmin(ctx context.Context, q *authdb.Queries) error {
	n, err := q.CountActiveAdmins(ctx)
	if err != nil {
		return err
	}
	if n <= 1 {
		return ErrLastAdmin
	}
	return nil
}

// SetLibraryAccess replaces a user's grants: all_libraries and the explicit
// library list. Unknown library ids are ErrInvalid.
func (s *Service) SetLibraryAccess(ctx context.Context, userID string, allLibraries bool, libraryIDs []string) error {
	err := s.tx(ctx, func(q *authdb.Queries) error {
		if _, err := q.GetUser(ctx, userID); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if err := q.SetAllLibraries(ctx, authdb.SetAllLibrariesParams{AllLibraries: b2i(allLibraries), UpdatedAt: s.nowMS(), ID: userID}); err != nil {
			return err
		}
		if err := q.DeleteLibraryAccess(ctx, userID); err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, lib := range libraryIDs {
			if seen[lib] {
				continue
			}
			seen[lib] = true
			if err := q.InsertLibraryAccess(ctx, authdb.InsertLibraryAccessParams{UserID: userID, LibraryID: lib}); err != nil {
				if db.IsForeignKeyViolation(err) {
					return fmt.Errorf("%w: unknown library %q", ErrInvalid, truncate(lib, maxIDInMessage))
				}
				return err
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalid) {
			return err
		}
		return fmt.Errorf("auth: set library access: %w", err)
	}
	return nil
}

// ListLibraryAccess returns the library ids explicitly granted to a user
// (not implied by all_libraries).
func (s *Service) ListLibraryAccess(ctx context.Context, userID string) ([]string, error) {
	if _, err := s.GetUser(ctx, userID); err != nil {
		return nil, err
	}
	ids, err := s.q.ListLibraryAccess(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("auth: list library access: %w", err)
	}
	return ids, nil
}

// EncodeCursor makes an opaque page cursor from a keyset value.
func EncodeCursor(key any) string {
	b, _ := json.Marshal(key)
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeCursor reverses EncodeCursor into dst.
func DecodeCursor(c string, dst any) error {
	if len(c) > 1024 {
		return errors.New("cursor too long")
	}
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst)
}

// AdminExists reports whether at least one enabled admin exists.
func (s *Service) AdminExists(ctx context.Context) (bool, error) {
	n, err := s.q.CountActiveAdmins(ctx)
	if err != nil {
		return false, fmt.Errorf("auth: count admins: %w", err)
	}
	return n > 0, nil
}

// CountUsers returns the number of users, disabled ones included.
func (s *Service) CountUsers(ctx context.Context) (int64, error) {
	n, err := s.q.CountUsers(ctx)
	if err != nil {
		return 0, fmt.Errorf("auth: count users: %w", err)
	}
	return n, nil
}

// Identity is an OIDC identity linked to a user.
type Identity struct {
	Issuer  string
	Subject string
}

// ListIdentities returns the OIDC identities linked to a user, or
// ErrNotFound for an unknown user.
func (s *Service) ListIdentities(ctx context.Context, userID string) ([]Identity, error) {
	if _, err := s.GetUser(ctx, userID); err != nil {
		return nil, err
	}
	rows, err := s.q.ListUserOIDCLinks(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("auth: list identities: %w", err)
	}
	out := make([]Identity, len(rows))
	for i, r := range rows {
		out[i] = Identity{Issuer: r.Issuer, Subject: r.Subject}
	}
	return out, nil
}

// UsersWithLibraryAccess lists the enabled users who can see a library
// (all_libraries or a grant), for notifying them of changes to it.
func (s *Service) UsersWithLibraryAccess(ctx context.Context, libraryID string) ([]string, error) {
	ids, err := s.q.ListUsersWithLibraryAccess(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("auth: users with library access: %w", err)
	}
	return ids, nil
}
