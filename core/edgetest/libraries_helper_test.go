package edgetest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
)

// library creates a movies library named name on the core's database
// through core/access, the only writer of the libraries table, owned by
// the harness's admin.
func (h *Harness) library(t *testing.T, d *sql.DB, name string) string {
	t.Helper()
	lib, err := accesstest.CreateLibraryFor(context.Background(), d, h.Admin.UserID, name, "movies")
	if err != nil {
		t.Fatalf("create library: %v", err)
	}
	return lib.ID
}
