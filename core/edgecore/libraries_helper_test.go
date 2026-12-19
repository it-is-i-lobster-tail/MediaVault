package edgecore

import (
	"context"
	"database/sql"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// noKeys is a library key hook that makes no keys: these tests read no
// library's contents.
type noKeys struct{}

func (noKeys) Ensure(context.Context, *sql.Tx, string) error { return nil }
func (noKeys) PutObject(context.Context, string) error       { return nil }

// libraryMaker creates libraries through core/access, the only writer of
// the libraries table, acting as an admin of its own.
type libraryMaker struct {
	t     *testing.T
	d     *sql.DB
	a     *access.Service
	admin access.Actor
}

// newLibraryMaker creates through a, or through an access service of its
// own when a is nil (a must have a key hook: noKeys).
func newLibraryMaker(t *testing.T, d *sql.DB, a *access.Service) *libraryMaker {
	t.Helper()
	admin := db.NewID()
	exec(t, d, `INSERT INTO users (id, display_name, is_admin, created_at, updated_at) VALUES (?, 'library maker', 1, 1, 1)`, admin)
	if a == nil {
		a = access.New(d, noKeys{}, nil)
	}
	return &libraryMaker{t: t, d: d, a: a, admin: access.Actor{UserID: admin, IsAdmin: true}}
}

// add creates a vault library of kind owned by owner (the maker's admin
// when ""), named name, and returns its id.
func (m *libraryMaker) add(owner, kind, name string) string {
	m.t.Helper()
	lib, err := m.a.CreateLibrary(context.Background(), m.admin, access.LibraryInput{Name: name, Kind: kind, OwnerID: owner})
	if err != nil {
		m.t.Fatalf("create library: %v", err)
	}
	return lib.ID
}

// addNative adds a native library row, owned by owner (the maker's admin
// when ""). core/access refuses every native create while native folders
// cannot be bound, but the database holds them, and what the edge may
// carry must leave them out, so this one row is written directly.
func (m *libraryMaker) addNative(owner, kind, name string) string {
	m.t.Helper()
	if owner == "" {
		owner = m.admin.UserID
	}
	id := db.NewID()
	exec(m.t, m.d, `INSERT INTO libraries (id, name, kind, created_at, updated_at, source_mode, owner_id) VALUES (?, ?, ?, 1, 1, 'native', ?)`, id, name, kind, owner)
	return id
}
