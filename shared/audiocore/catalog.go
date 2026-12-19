package audiocore

import (
	"context"
	"database/sql"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// RegisterCatalog binds the product's title lookup and removal to the core
// transaction. Capture document keys before the library cascade removes them.
func (a *App) RegisterCatalog(kind, titleQuery string, documents map[string]string, cleanup ...string) {
	for product, media := range mediaKinds {
		if media != kind {
			continue
		}
		kinds := []string{product}
		a.Access.RegisterTitles(kinds, func(ctx context.Context, id string) (string, error) {
			var lib string
			err := a.db.QueryRowContext(ctx, titleQuery, id).Scan(&lib)
			return lib, err
		})
		a.Access.OnLibraryDelete(kinds, func(ctx context.Context, tx *sql.Tx, lib string) (func(context.Context), error) {
			for doc, query := range documents {
				rows, err := tx.QueryContext(ctx, query, lib)
				if err != nil {
					return nil, err
				}
				var ids []string
				for rows.Next() {
					var id string
					if err = rows.Scan(&id); err != nil {
						rows.Close()
						return nil, err
					}
					ids = append(ids, id)
				}
				rows.Close()
				if err = rows.Err(); err != nil {
					return nil, err
				}
				for _, id := range ids {
					if err = db.RecordSearchChange(ctx, tx, product, doc, id); err != nil {
						return nil, err
					}
				}
			}
			for _, query := range cleanup {
				if _, err := tx.ExecContext(ctx, query, lib); err != nil {
					return nil, err
				}
			}
			return nil, nil
		})
	}
}
