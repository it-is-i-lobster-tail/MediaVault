package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Copying a database between SQLite and Postgres (either way, or between
// two of one kind): backups of a Postgres database are SQLite files, and a
// restore loads such a file into whichever database is configured. Both
// databases are at the same schema version (the caller opens the
// destination with OpenAt or OpenPostgresAt), so they have the same tables
// and columns; the destination's list is the one copied.

// Querier is what Copy reads from: a *sql.DB, *sql.Conn or *sql.Tx (a
// read-only snapshot, for a consistent copy of a live database).
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// CopyResult is what Copy copied.
type CopyResult struct {
	// Rows is the number of rows copied, by table (schema_migrations
	// included).
	Rows map[string]int64
}

// Total is the number of rows copied in all.
func (r CopyResult) Total() int64 {
	var n int64
	for _, v := range r.Rows {
		n += v
	}
	return n
}

// Copy copies every row of src (a database of dialect from) into dst, an
// empty database of the same schema version, in one write transaction on
// dst, and then checks that each destination table holds as many rows as
// its source. src is read as it is given: pass a snapshot transaction to
// copy a database that is in use.
func Copy(ctx context.Context, src Querier, from Dialect, dst *sql.DB) (CopyResult, error) {
	res := CopyResult{Rows: map[string]int64{}}
	to := DialectOf(dst)
	srcVersion, err := schemaVersion(ctx, src, from)
	if err != nil {
		return res, err
	}
	dstVersion, err := SchemaVersion(ctx, dst)
	if err != nil {
		return res, err
	}
	if srcVersion == 0 {
		return res, errors.New("db: copy: the source has no schema_migrations table: not a cuemarkd database")
	}
	if srcVersion != dstVersion {
		return res, fmt.Errorf("db: copy: the source is at schema version %d and the destination at %d", srcVersion, dstVersion)
	}
	tables, err := listTables(ctx, dst, to)
	if err != nil {
		return res, err
	}
	bothSQLite := from == SQLite && to == SQLite
	err = Tx(ctx, dst, func(tx *sql.Tx) error {
		if to == SQLite {
			// The tables are copied in name order, children before their
			// parents included: check the foreign keys at the commit.
			if _, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys = ON`); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `SET CONSTRAINTS ALL DEFERRED`); err != nil {
				return err
			}
		}
		for _, t := range tables {
			if n, err := tableRows(ctx, tx, t); err != nil {
				return err
			} else if n != 0 && !slices.Contains(seeded, t) {
				return fmt.Errorf("db: copy: the destination table %s is not empty", t)
			}
			if slices.Contains(seeded, t) {
				// The rows the destination's schema came with (its own
				// history, applied times included, and the change feeds'
				// counters) give way to the source's.
				if _, err := tx.ExecContext(ctx, `DELETE FROM "`+t+`"`); err != nil {
					return err
				}
			}
			if t == "music_search_rows" && !bothSQLite {
				// The map from music's search rows to FTS5 rowids: PostgreSQL
				// has no use for it, and a SQLite copy of a PostgreSQL
				// database numbers its rows afresh.
				if to == SQLite {
					r, err := tx.ExecContext(ctx, `INSERT INTO music_search_rows SELECT kind, id, rowid FROM music_search`)
					if err != nil {
						return fmt.Errorf("db: copy %s: %w", t, err)
					}
					res.Rows[t], _ = r.RowsAffected()
				}
				continue
			}
			cols, err := tableColumns(ctx, tx, to, t, bothSQLite)
			if err != nil {
				return err
			}
			n, err := copyTable(ctx, src, tx, to, t, cols)
			if err != nil {
				return fmt.Errorf("db: copy %s: %w", t, err)
			}
			res.Rows[t] = n
		}
		if to == Postgres {
			if err := resetIdentities(ctx, tx); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return res, err
	}
	for _, t := range tables {
		if t == "music_search_rows" && !bothSQLite {
			continue
		}
		want, err := tableRows(ctx, src, t)
		if err != nil {
			return res, fmt.Errorf("db: copy: count the source's %s: %w", t, err)
		}
		got, err := tableRows(ctx, dst, t)
		if err != nil {
			return res, fmt.Errorf("db: copy: count the copy's %s: %w", t, err)
		}
		if got != want || got != res.Rows[t] {
			return res, fmt.Errorf("db: copy: %s has %d rows in the source and %d in the copy", t, want, got)
		}
	}
	return res, nil
}

// Snapshot runs fn in a read-only REPEATABLE READ transaction on d: one
// consistent view of the whole database that no writer waits for (on
// Postgres; a backup's source). It always rolls back: nothing is written.
func Snapshot(ctx context.Context, d *sql.DB, fn func(tx *sql.Tx) error) error {
	tx, err := d.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return fmt.Errorf("db: begin snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return fn(tx)
}

// Tables lists cuemarkd's tables in d, sorted by name: on SQLite without
// its own tables and the FTS5 shadow tables, and on both without the
// tables Copy leaves out (the trigger-fed audio search tables and
// search_changes). Tests walk the schema with it.
func Tables(ctx context.Context, d *sql.DB) ([]string, error) {
	return listTables(ctx, d, DialectOf(d))
}

// listTables lists the cuemarkd tables of d (SQLite's own and the FTS5
// table's shadow tables left out), in name order.
func listTables(ctx context.Context, d Querier, dialect Dialect) ([]string, error) {
	// Without the FTS5 tables' shadow tables, without the two search
	// tables that triggers fill as their source rows are copied, and
	// without search_changes: the in-memory search indexes are rebuilt
	// from the data at start-up, so their change feed is no state.
	q := `SELECT name FROM pragma_table_list WHERE schema = 'main' AND type IN ('table', 'virtual')
  AND name NOT LIKE 'sqlite\_%' ESCAPE '\' AND name NOT IN ('book_search', 'podcast_search', 'search_changes') ORDER BY name`
	if dialect == Postgres {
		q = `SELECT table_name FROM information_schema.tables
WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'
  AND table_name NOT IN ('book_search', 'podcast_search', 'search_changes') ORDER BY table_name`
	}
	rows, err := d.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("db: list tables: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Sort(out) // one order whatever the collation
	return out, nil
}

// seeded are the tables a fresh schema already has rows in.
var seeded = []string{"schema_migrations", "book_changes_feed", "podcast_changes_feed", "music_feed"}

// tableColumns lists t's columns in d as the copy addresses them: on
// search_index, the FTS5 table's rowid first and Postgres's terms left out
// (computed from the text); on music_search likewise, the rowid only
// between two SQLite files.
func tableColumns(ctx context.Context, d Querier, dialect Dialect, t string, bothSQLite bool) ([]string, error) {
	var q string
	var args []any
	if dialect == Postgres {
		q = `SELECT column_name FROM information_schema.columns
WHERE table_schema = current_schema() AND table_name = ? ORDER BY ordinal_position`
		args = []any{t}
	} else {
		// The table name comes from listTables, never from input.
		q = `SELECT name FROM pragma_table_info(?) ORDER BY cid`
		args = []any{t}
	}
	rows, err := d.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("db: columns of %s: %w", t, err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		if (t == "search_index" && (c == "terms" || c == "rowid")) || (t == "music_search" && c == "terms") {
			continue
		}
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("db: table %s has no columns", t)
	}
	// music_search_rows refers to music_search's rows by rowid, between two
	// SQLite files; PostgreSQL computes music_search's terms by trigger.
	if t == "search_index" || (t == "music_search" && bothSQLite) {
		cols = append([]string{"rowid"}, cols...)
	}
	return cols, nil
}

// copyTable copies t's columns cols from src into tx, row by row through
// one prepared insert. Names are quoted; they come from the schema.
func copyTable(ctx context.Context, src Querier, tx *sql.Tx, to Dialect, t string, cols []string) (int64, error) {
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = `"` + c + `"`
	}
	rows, err := src.QueryContext(ctx, `SELECT `+strings.Join(quoted, ", ")+` FROM "`+t+`"`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var insert string
	searchPG := t == "search_index" && to == Postgres
	if searchPG {
		if !slices.Equal(cols, []string{"rowid", "title", "original_title", "overview", "people", "ref_id", "ref_kind", "library_id"}) {
			return 0, fmt.Errorf("unexpected search_index columns %v", cols)
		}
		insert = InsertSearchRowPostgres
	} else {
		insert = `INSERT INTO "` + t + `" (` + strings.Join(quoted, ", ") + `) VALUES (` +
			strings.TrimSuffix(strings.Repeat("?, ", len(cols)), ", ") + `)`
	}
	st, err := tx.PrepareContext(ctx, insert)
	if err != nil {
		return 0, err
	}
	defer st.Close()
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	var n int64
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return n, err
		}
		args := vals
		if searchPG {
			text := func(i int) string { s, _ := vals[i].(string); return s }
			args = append(slices.Clone(vals),
				SearchTerms(text(1)+" "+text(2)), SearchTerms(text(4)), SearchTerms(text(3)))
		}
		if _, err := st.ExecContext(ctx, args...); err != nil {
			return n, err
		}
		n++
	}
	return n, rows.Err()
}

// tableRows counts t's rows.
func tableRows(ctx context.Context, d Querier, t string) (int64, error) {
	var n int64
	err := d.QueryRowContext(ctx, `SELECT COUNT(*) FROM "`+t+`"`).Scan(&n)
	return n, err
}

// resetIdentities moves each identity column's sequence past the largest
// value copied, as SQLite's INTEGER PRIMARY KEY would continue.
func resetIdentities(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT table_name, column_name FROM information_schema.columns
WHERE table_schema = current_schema() AND is_identity = 'YES' ORDER BY table_name`)
	if err != nil {
		return err
	}
	var pairs [][2]string
	for rows.Next() {
		var t, c string
		if err := rows.Scan(&t, &c); err != nil {
			rows.Close()
			return err
		}
		pairs = append(pairs, [2]string{t, c})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range pairs {
		if _, err := tx.ExecContext(ctx, `SELECT setval(pg_get_serial_sequence(?, ?), COALESCE((SELECT MAX("`+p[1]+`") FROM "`+p[0]+`"), 0) + 1, false)`,
			p[0], p[1]); err != nil {
			return fmt.Errorf("db: reset the identity of %s.%s: %w", p[0], p[1], err)
		}
	}
	return nil
}
