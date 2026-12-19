package access

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/it-is-i-lobster-tail/mediavault/core/access/accessdb"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// Library kinds, as the schema and the API name them.
var libraryKinds = []string{"movies", "shows", "youtube", "music", "audiobooks", "podcasts"}

// LibraryKinds returns every library kind: a deleter that concerns every
// library (the blob catalog's) registers for all of them.
func LibraryKinds() []string { return slices.Clone(libraryKinds) }

// Source modes: where a library's originals live, fixed at create.
const (
	SourceVault  = "vault"
	SourceNative = "native"
)

// nativeKinds are the kinds a native library may have (lead ruling 12:
// music only in the first beta).
var nativeKinds = []string{"music"}

// nativeCreateOn is the MEDIAVAULT_NATIVE_CREATE switch. It is off until
// native folders can be bound (H2.4), which fills it in from the
// configuration; until then every native create is refused before
// anything touches a file system.
func nativeCreateOn() bool { return false }

// Role is the caller's relation to a library.
type Role string

// The roles: an admin who neither owns a library nor holds a share on it
// sees its name, kind, owner and size, never its contents.
const (
	RoleOwner  Role = "owner"
	RoleViewer Role = "viewer"
	RoleAdmin  Role = "admin"
)

// Library is a library as its owner, a viewer or an admin sees it.
type Library struct {
	ID, Name, Kind, SourceMode string
	OwnerID, OwnerName         string
	Role                       Role
	// CanDownload: the caller may download from the whole library.
	CanDownload          bool
	CreatedAt, UpdatedAt int64
}

// LibraryInput is a new library.
type LibraryInput struct {
	Name, Kind string
	// OwnerID is the owner, the actor when "" (only an admin may name
	// another user).
	OwnerID string
	// SourceMode is SourceVault when "".
	SourceMode             string
	FolderRoot, FolderPath string
	// NativeFolder reports whether a folder was supplied.
	NativeFolder bool
	// Step, if not nil, adds the caller's rows of the new library (a
	// product's folders, say) in the create's transaction.
	Step LibraryStep
}

// LibraryPatch changes the non-nil fields of a library. The source mode
// has no field: it never changes.
type LibraryPatch struct {
	Name *string
	// OwnerID transfers the library (admins only).
	OwnerID *string
	// Step, if not nil, changes the caller's rows of the library in the
	// update's transaction, so a rename and a product's own change land
	// together or not at all.
	Step LibraryStep
}

// LibraryStep writes a product's rows of a library in the transaction
// that creates or updates it, after access's own writes and before the
// audit row; its error rolls everything back. It must not call db.Tx (the
// writer gate is not re-entrant). after, if not nil, runs once the
// transaction has committed (telling a watcher, say).
type LibraryStep func(ctx context.Context, tx *sql.Tx, libraryID string) (after func(context.Context), err error)

// stepError carries a step's error out of the transaction unchanged: it
// is the caller's own, worded for its own answers.
type stepError struct{ err error }

func (e stepError) Error() string { return e.err.Error() }
func (e stepError) Unwrap() error { return e.err }

// LibraryKeys makes and stores the per-library keys (MV-178).
type LibraryKeys interface {
	// Ensure makes the library's key inside the transaction that creates
	// the library, so no library exists without one; it is idempotent and
	// its error rolls the create back.
	Ensure(ctx context.Context, tx *sql.Tx, libraryID string) error
	// PutObject stores the key's object once the create has committed. A
	// failure is only logged: a start-up sync repairs it.
	PutObject(ctx context.Context, libraryID string) error
}

// LibraryDeleter removes a product's rows of a library, in the
// transaction that deletes it and before the library row goes (it may
// delete that row itself). after, if not nil, runs once the delete has
// committed (removing files, say).
type LibraryDeleter func(ctx context.Context, tx *sql.Tx, libraryID string) (after func(context.Context), err error)

type deleter struct {
	kinds []string
	fn    LibraryDeleter
}

// OnLibraryDelete registers fn for libraries of the given kinds. Call it
// while wiring, before serving.
func (s *Service) OnLibraryDelete(kinds []string, fn LibraryDeleter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleters = append(s.deleters, deleter{kinds: slices.Clone(kinds), fn: fn})
}

// CreateLibrary creates a library. An admin may create one for anyone; a
// user with may_create_libraries only for themself. An error that is
// ErrKeyObject comes with the created library.
func (s *Service) CreateLibrary(ctx context.Context, actor Actor, in LibraryInput) (Library, error) {
	name, err := libraryName(in.Name)
	if err != nil {
		return Library{}, err
	}
	if !slices.Contains(libraryKinds, in.Kind) {
		return Library{}, fmt.Errorf("%w: unknown library kind", ErrInvalid)
	}
	mode := in.SourceMode
	if mode == "" {
		mode = SourceVault
	}
	if mode == SourceVault && in.NativeFolder && s.folder != nil && (in.Kind == "music" || in.Kind == "audiobooks") {
		if !actor.IsAdmin {
			return Library{}, ErrNativeAdminOnly
		}
		if in.Step != nil {
			return Library{}, ErrInvalid
		}
		in.Step = s.folder(in.Kind, in.FolderRoot, in.FolderPath)
		in.NativeFolder = false
	}
	switch {
	case mode != SourceVault && mode != SourceNative:
		return Library{}, fmt.Errorf("%w: unknown source mode", ErrInvalid)
	case mode == SourceVault && in.NativeFolder:
		return Library{}, fmt.Errorf("%w: native_folder is only for a native library", ErrInvalid)
	case mode == SourceNative && !in.NativeFolder:
		return Library{}, fmt.Errorf("%w: a native library needs native_folder", ErrInvalid)
	case mode == SourceNative && !slices.Contains(nativeKinds, in.Kind):
		return Library{}, ErrSourceModeNotAllowed
	case mode == SourceNative && !actor.IsAdmin:
		return Library{}, ErrNativeAdminOnly
	case mode == SourceNative && !nativeCreateOn():
		return Library{}, ErrNativeDisabled
	}
	owner := in.OwnerID
	if owner == "" {
		owner = actor.UserID
	}
	if len(owner) > maxIDLen {
		return Library{}, fmt.Errorf("%w: owner id", ErrInvalid)
	}
	if owner != actor.UserID && !actor.IsAdmin {
		return Library{}, fmt.Errorf("%w: only an admin creates a library for someone else", ErrForbidden)
	}
	now := s.nowMS()
	lib := Library{
		ID: db.NewID(), Name: name, Kind: in.Kind, SourceMode: mode, OwnerID: owner,
		Role: RoleOwner, CanDownload: true, CreatedAt: now, UpdatedAt: now,
	}
	if owner != actor.UserID {
		// As the creating admin sees it: metadata, not contents.
		lib.Role, lib.CanDownload = RoleAdmin, false
	}
	var (
		rev   int64
		after func(context.Context)
	)
	err = db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		after = nil
		q := s.q.WithTx(tx)
		a, err := q.GetActor(ctx, actor.UserID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && a.Disabled != 0 {
			return fmt.Errorf("%w: the acting user is disabled or gone", ErrForbidden)
		}
		if err != nil {
			return err
		}
		if a.IsAdmin == 0 && a.MayCreateLibraries == 0 {
			return fmt.Errorf("%w: may not create libraries", ErrForbidden)
		}
		if owner != actor.UserID {
			if err := enabledUser(ctx, q, owner); err != nil {
				return err
			}
		}
		err = q.InsertLibrary(ctx, accessdb.InsertLibraryParams{
			ID: lib.ID, Name: lib.Name, Kind: lib.Kind, CreatedAt: now, UpdatedAt: now,
			OwnerID: owner, SourceMode: mode,
		})
		// Names are unique per owner, so this tells the caller only about
		// the owner's own libraries.
		if db.IsUniqueViolation(err) {
			return ErrNameTaken
		}
		if err != nil {
			return err
		}
		if err := s.keys.Ensure(ctx, tx, lib.ID); err != nil {
			return fmt.Errorf("make library key: %w", err)
		}
		if in.Step != nil {
			if after, err = in.Step(ctx, tx, lib.ID); err != nil {
				return stepError{err}
			}
		}
		if err := s.audit(ctx, q, actor, "create-library", lib.ID); err != nil {
			return err
		}
		rev, err = Bump(ctx, tx)
		return err
	})
	if se := (stepError{}); errors.As(err, &se) {
		return Library{}, se.err
	}
	if err != nil {
		return Library{}, wrap("create library", err)
	}
	if info, err := s.q.GetLibraryInfo(ctx, lib.ID); err == nil {
		lib.OwnerName = info.OwnerName
	}
	s.changed(ctx, Change{Revision: rev, LibraryID: lib.ID, UserIDs: []string{owner}})
	if after != nil {
		after(ctx)
	}
	if err := s.keys.PutObject(ctx, lib.ID); err != nil {
		return lib, fmt.Errorf("%w: %w", ErrKeyObject, err)
	}
	return lib, nil
}

// libraryName trims a name and refuses an empty, overlong or unprintable
// one.
func libraryName(in string) (string, error) {
	n := strings.TrimSpace(in)
	if n == "" || utf8.RuneCountInString(n) > 100 || !utf8.ValidString(n) {
		return "", fmt.Errorf("%w: name must be 1 to 100 characters", ErrInvalid)
	}
	for _, r := range n {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) && r != '\u200c' && r != '\u200d' {
			return "", fmt.Errorf("%w: name has control or format characters", ErrInvalid)
		}
	}
	return n, nil
}

// libraryFor is a library row as set's user sees it, or ErrNotFound. An
// admin sees every library's metadata.
func libraryFor(actor Actor, set Set, r accessdb.GetLibraryInfoRow) (Library, error) {
	l := Library{
		ID: r.ID, Name: r.Name, Kind: r.Kind, SourceMode: r.SourceMode,
		OwnerID: r.OwnerID, OwnerName: r.OwnerName, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
	switch {
	case r.OwnerID == actor.UserID:
		l.Role, l.CanDownload = RoleOwner, true
	case set.Can(View, Ref{LibraryID: r.ID}):
		_, dl := slices.BinarySearch(set.Download.Libraries, r.ID)
		l.Role, l.CanDownload = RoleViewer, dl
	case actor.IsAdmin:
		l.Role = RoleAdmin
	default:
		return Library{}, ErrNotFound
	}
	return l, nil
}

// GetLibrary returns a library the actor owns or sees, or any library's
// metadata to an admin. revision is as for For.
func (s *Service) GetLibrary(ctx context.Context, actor Actor, revision int64, id string) (Library, error) {
	if id == "" || len(id) > maxIDLen {
		return Library{}, ErrNotFound
	}
	set, err := s.For(ctx, actor.UserID, revision)
	if err != nil {
		return Library{}, err
	}
	r, err := s.q.GetLibraryInfo(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Library{}, ErrNotFound
	}
	if err != nil {
		return Library{}, fmt.Errorf("access: read library: %w", err)
	}
	return libraryFor(actor, set, accessdb.GetLibraryInfoRow(r))
}

// ListLibraries lists the libraries the actor owns or sees, by name; with
// all, every library (admins only).
func (s *Service) ListLibraries(ctx context.Context, actor Actor, revision int64, all bool) ([]Library, error) {
	if all && !actor.IsAdmin {
		return nil, fmt.Errorf("%w: only an admin lists every library", ErrForbidden)
	}
	set, err := s.For(ctx, actor.UserID, revision)
	if err != nil {
		return nil, err
	}
	rows, err := s.q.ListLibraryInfo(ctx)
	if err != nil {
		return nil, fmt.Errorf("access: list libraries: %w", err)
	}
	if !all {
		actor.IsAdmin = false
	}
	out := []Library{}
	for _, r := range rows {
		if l, err := libraryFor(actor, set, accessdb.GetLibraryInfoRow(r)); err == nil {
			out = append(out, l)
		}
	}
	return out, nil
}

// UpdateLibrary renames a library (its owner or an admin) or transfers it
// (an admin), in one transaction with p.Step. Each change is audited and
// bumps the revision.
func (s *Service) UpdateLibrary(ctx context.Context, actor Actor, id string, p LibraryPatch) (Library, error) {
	var name string
	if p.Name != nil {
		n, err := libraryName(*p.Name)
		if err != nil {
			return Library{}, err
		}
		name = n
	}
	if p.OwnerID != nil {
		if !actor.IsAdmin {
			return Library{}, fmt.Errorf("%w: only an admin transfers a library", ErrForbidden)
		}
		if *p.OwnerID == "" || len(*p.OwnerID) > maxIDLen {
			return Library{}, fmt.Errorf("%w: owner id", ErrInvalid)
		}
	}
	if id == "" || len(id) > maxIDLen {
		return Library{}, ErrNotFound
	}
	var (
		c       Change
		changed bool
		after   func(context.Context)
	)
	err := db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		c, changed, after = Change{}, false, nil
		q := s.q.WithTx(tx)
		if err := activeActor(ctx, q, actor); err != nil {
			return err
		}
		lib, err := q.GetLibrary(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if lib.OwnerID != actor.UserID && !actor.IsAdmin {
			return errDenied
		}
		now := s.nowMS()
		if p.Name != nil && name != lib.Name {
			_, err := q.RenameLibrary(ctx, accessdb.RenameLibraryParams{Name: name, UpdatedAt: now, ID: id})
			// Unique per owner: the clash is with the owner's own library.
			if db.IsUniqueViolation(err) {
				return ErrNameTaken
			}
			if err != nil {
				return err
			}
			if err := s.audit(ctx, q, actor, "rename-library", id); err != nil {
				return err
			}
			rev, err := Bump(ctx, tx)
			if err != nil {
				return err
			}
			c = Change{Revision: rev, LibraryID: id, Everyone: true}
			changed = true
		}
		if p.OwnerID != nil && lib.OwnerID != *p.OwnerID {
			tc, err := s.transfer(ctx, q, tx, actor, id, lib.OwnerID, *p.OwnerID, now)
			if err != nil {
				return err
			}
			if changed {
				tc.Everyone = true
			}
			c, changed = tc, true
		}
		if p.Step != nil {
			if after, err = p.Step(ctx, tx, id); err != nil {
				return stepError{err}
			}
		}
		return nil
	})
	if errors.Is(err, errDenied) {
		return Library{}, s.libraryRefusal(ctx, actor, id)
	}
	if se := (stepError{}); errors.As(err, &se) {
		return Library{}, se.err
	}
	if err != nil {
		return Library{}, wrap("update library", err)
	}
	if changed {
		s.changed(ctx, c)
	}
	if after != nil {
		after(ctx)
	}
	return s.GetLibrary(ctx, actor, c.Revision, id)
}

// TransferLibrary makes newOwnerID the owner of a library. Only an admin
// may, and it is audited: an admin could make itself the owner, so the
// record says who did.
func (s *Service) TransferLibrary(ctx context.Context, actor Actor, libraryID, newOwnerID string) error {
	_, err := s.UpdateLibrary(ctx, actor, libraryID, LibraryPatch{OwnerID: &newOwnerID})
	return err
}

// transfer moves a library to newOwner in tx: the new owner's own shares
// on it go (an owner needs none), and the change is audited and bumps the
// revision.
func (s *Service) transfer(ctx context.Context, q *accessdb.Queries, tx *sql.Tx, actor Actor, id, oldOwner, newOwner string, now int64) (Change, error) {
	if err := enabledUser(ctx, q, newOwner); err != nil {
		return Change{}, err
	}
	if err := q.DeleteGranteeShares(ctx, accessdb.DeleteGranteeSharesParams{LibraryID: id, GranteeID: nullString(newOwner)}); err != nil {
		return Change{}, err
	}
	if _, err := q.SetLibraryOwner(ctx, accessdb.SetLibraryOwnerParams{OwnerID: newOwner, UpdatedAt: now, ID: id}); err != nil {
		return Change{}, err
	}
	if err := s.audit(ctx, q, actor, "transfer-library", id); err != nil {
		return Change{}, err
	}
	rev, err := Bump(ctx, tx)
	if err != nil {
		return Change{}, err
	}
	return Change{Revision: rev, LibraryID: id, UserIDs: []string{newOwner, oldOwner}}, nil
}

// DeleteLibrary deletes a library and everything in it: its owner or an
// admin may. Each product's deleter for the kind runs in the same
// transaction, and the delete is audited and bumps the revision.
func (s *Service) DeleteLibrary(ctx context.Context, actor Actor, id string) error {
	if id == "" || len(id) > maxIDLen {
		return ErrNotFound
	}
	s.mu.Lock()
	dels := slices.Clone(s.deleters)
	s.mu.Unlock()
	var (
		rev    int64
		afters []func(context.Context)
	)
	err := db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		afters = nil
		q := s.q.WithTx(tx)
		if err := activeActor(ctx, q, actor); err != nil {
			return err
		}
		lib, err := q.GetLibrary(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if lib.OwnerID != actor.UserID && !actor.IsAdmin {
			return errDenied
		}
		for _, d := range dels {
			if !slices.Contains(d.kinds, lib.Kind) {
				continue
			}
			after, err := d.fn(ctx, tx, id)
			if err != nil {
				return err
			}
			if after != nil {
				afters = append(afters, after)
			}
		}
		// A deleter may have taken the row already.
		if _, err := q.RemoveLibrary(ctx, id); err != nil {
			return err
		}
		if err := s.audit(ctx, q, actor, "delete-library", id); err != nil {
			return err
		}
		rev, err = Bump(ctx, tx)
		return err
	})
	if errors.Is(err, errDenied) {
		return s.libraryRefusal(ctx, actor, id)
	}
	if err != nil {
		return wrap("delete library", err)
	}
	for _, a := range afters {
		a(ctx)
	}
	s.changed(ctx, Change{Revision: rev, LibraryID: id, Everyone: true})
	return nil
}

// libraryRefusal is why a caller who neither owns a library nor is an
// admin may not change it: a viewer learns it is not the owner, anyone
// else that there is no such library.
func (s *Service) libraryRefusal(ctx context.Context, actor Actor, id string) error {
	set, err := s.For(ctx, actor.UserID, 0)
	if err != nil {
		return err
	}
	if set.Can(View, Ref{LibraryID: id}) {
		return ErrNotOwner
	}
	return ErrNotFound
}

// RegisterScanFolder installs the audio attachment step before serving requests.
func (s *Service) RegisterScanFolder(step func(kind, root, path string) LibraryStep) { s.folder = step }
