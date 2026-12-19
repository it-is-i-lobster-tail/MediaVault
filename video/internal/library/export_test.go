package library

import (
	"context"
	"database/sql"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// DeleteLibraryForTest runs DeleteLibraryIn in a transaction of its own
// and then the change hooks, as the core API's delete does, for tests of
// the store alone.
func (s *Store) DeleteLibraryForTest(ctx context.Context, id string) ([]string, error) {
	var artwork []string
	err := db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		artwork, err = s.DeleteLibraryIn(ctx, tx, id)
		return err
	})
	if err == nil {
		s.LibrariesChanged()
	}
	return artwork, err
}
