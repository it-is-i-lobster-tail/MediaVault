package pgstore

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed schema.sql
var baseline string

func Install(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, baseline)
	return err
}
