package core

import (
	"context"
	"database/sql"
)

// Only the authenticated router may supply this key. Unknown callers,
// background jobs, enrollment and operator actions take the exclusive path.
type listenerWriteKey struct{}

// Coordinate read/check/write handlers before their first read. Listener
// accounts can progress independently. Admin and catalog transactions can
// affect many accounts (including grants), so form a short exclusive barrier.
// PostgreSQL releases all locks on commit or rollback.
func coordinateWrite(ctx context.Context, tx *sql.Tx) error {
	account, _ := ctx.Value(listenerWriteKey{}).(string)
	if account == "" {
		_, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(709825916427031002)")
		return err
	}
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock_shared(709825916427031002)"); err != nil {
		return err
	}
	// Two-int keys do not overlap the single-bigint lock space. A hash
	// collision can only serialize two unrelated accounts.
	_, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(7101,hashtext(?))", account)
	return err
}
