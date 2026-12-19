package edgetest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
)

// noKeys is a library key hook that makes no keys: these tests write the
// catalog's ciphertext themselves.
type noKeys struct{}

func (noKeys) Ensure(context.Context, *sql.Tx, string) error { return nil }
func (noKeys) PutObject(context.Context, string) error       { return nil }

// library creates a movies library named name on the core's database
// through core/access, the only writer of the libraries table, as the
// harness's admin, who owns it.
func (h *Harness) library(t *testing.T, d *sql.DB, name string) string {
	t.Helper()
	lib, err := access.New(d, noKeys{}, nil).CreateLibrary(context.Background(), access.Actor{UserID: h.Admin.UserID, IsAdmin: true},
		access.LibraryInput{Name: name, Kind: "movies"})
	if err != nil {
		t.Fatalf("create library: %v", err)
	}
	return lib.ID
}
