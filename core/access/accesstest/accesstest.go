// Package accesstest makes libraries for tests the one way the server
// does, through core/access, with a key hook that makes no keys.
package accesstest

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// OwnerID is the user CreateLibrary makes libraries for: an ordinary user
// who may create libraries, so no test's "no admin yet" changes.
const OwnerID = "7d0c3c8e-5b1a-4f2e-9a6d-3e8f1b2c4a5d"

// Keys is a key hook that makes no keys (the real one is
// core/librarykeys').
type Keys struct{}

// Ensure makes nothing.
func (Keys) Ensure(context.Context, *sql.Tx, string) error { return nil }

// PutObject stores nothing.
func (Keys) PutObject(context.Context, string) error { return nil }

// CreateLibrary creates a library owned by OwnerID (made on first use)
// through core/access, step adding the caller's rows in its transaction.
// Errors are core/access's, or step's, unchanged.
func CreateLibrary(ctx context.Context, d *sql.DB, name, kind string, step access.LibraryStep) (access.Library, error) {
	return CreateLibraryWith(ctx, d, Keys{}, name, kind, step)
}

// CreateLibraryWith is CreateLibrary with another key hook (the real one,
// for tests of the keys).
func CreateLibraryWith(ctx context.Context, d *sql.DB, keys access.LibraryKeys, name, kind string, step access.LibraryStep) (access.Library, error) {
	if err := db.Tx(ctx, d, func(tx *sql.Tx) error { return InsertOwner(ctx, tx) }); err != nil {
		return access.Library{}, fmt.Errorf("accesstest: make the owner: %w", err)
	}
	return access.New(d, keys, nil).CreateLibrary(ctx, access.Actor{UserID: OwnerID}, access.LibraryInput{Name: name, Kind: kind, Step: step})
}

// CreateLibraryFor creates a library owned by an existing user, letting
// that user create libraries first (as an admin could).
func CreateLibraryFor(ctx context.Context, d *sql.DB, ownerID, name, kind string) (access.Library, error) {
	if err := db.Tx(ctx, d, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE users SET may_create_libraries = 1 WHERE id = ?`, ownerID)
		return err
	}); err != nil {
		return access.Library{}, fmt.Errorf("accesstest: let the owner create: %w", err)
	}
	return access.New(d, Keys{}, nil).CreateLibrary(ctx, access.Actor{UserID: ownerID}, access.LibraryInput{Name: name, Kind: kind})
}

// InsertOwner adds OwnerID's user row in tx unless it exists, for the few
// tests that write a library row by hand (a schema test, or a key test
// that needs the create's transaction for itself).
func InsertOwner(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO users (id, display_name, may_create_libraries, created_at, updated_at)
		VALUES (?, 'Library owner', 1, 0, 0) ON CONFLICT DO NOTHING`, OwnerID)
	return err
}

// UpdateLibrary changes a library as OwnerID, through core/access.
func UpdateLibrary(ctx context.Context, d *sql.DB, id string, p access.LibraryPatch) (access.Library, error) {
	return access.New(d, Keys{}, nil).UpdateLibrary(ctx, access.Actor{UserID: OwnerID}, id, p)
}

// Service supplies test keys for a server assembled by a product fixture.
func Service(d *sql.DB) *access.Service { return access.New(d, Keys{}, nil) }
