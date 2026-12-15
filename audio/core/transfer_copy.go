package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Foreign-key order. Neither untrusted SQLite identifiers nor PG catalog
// entries may introduce an additional table into the copy. Fail on drift so
// that a new module can't silently disappear from backups.
var transferTables = strings.Fields(`
 schema_migrations accounts devices libraries grants scans audit removal_approvals
 account_profiles device_state enrollments idempotency enrollment_misses retired_keys
 server_keys creation_keys
 books tracks progress bookmarks book_changes book_changes_feed book_scans
 podcast_shows podcast_episodes podcast_blobs podcast_editions podcast_receipts
 podcast_reservation_uses podcast_follows podcast_states podcast_progress podcast_queue
 podcast_queue_revisions podcast_bookmarks podcast_changes podcast_changes_feed
 music_scans music_artists music_albums music_tracks music_files music_track_artists
 music_genres music_track_genres music_changes music_feed music_playlists
 music_playlist_entries music_favourites music_ratings music_queues music_plays
 music_search music_search_rows music_genre_stats music_artist_stats
 transcode_policy transcode_sources transcode_jobs downloads download_files`)

var columnName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

func checkTables(ctx context.Context, tx *sql.Tx, postgres bool) error {
	// FTS shadow tables are implementation details. SQLite virtual tables for
	// books and podcasts correspond to PG views, maintained by triggers on restore.
	query := "SELECT name FROM pragma_table_list WHERE schema='main' AND type IN ('table','virtual') AND name NOT GLOB 'sqlite_*'"
	expected := slices.Clone(transferTables)
	if postgres {
		query = "SELECT tablename FROM pg_catalog.pg_tables WHERE schemaname='neptone'"
	} else {
		expected = append(expected, "book_search", "podcast_search")
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	var actual []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		actual = append(actual, name)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	slices.Sort(actual)
	slices.Sort(expected)
	if !slices.Equal(actual, expected) {
		return errors.New("transfer table inventory does not match this server")
	}
	return nil
}

func copyCatalog(ctx context.Context, src, dst *sql.Tx, toPostgres bool) error {
	pg := src
	if toPostgres {
		pg = dst
	}
	if err := checkTables(ctx, pg, true); err != nil {
		return err
	}
	// Replace the fresh baseline's seed rows and timestamps with source data.
	for _, table := range []string{"schema_migrations", "enrollment_misses", "music_feed", "book_changes_feed", "podcast_changes_feed"} {
		if _, err := dst.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			return err
		}
	}
	for _, table := range transferTables {
		if err := copyTable(ctx, src, dst, table, toPostgres); err != nil {
			return fmt.Errorf("transfer %s: %w", table, err)
		}
	}
	for _, table := range []string{"book_search", "podcast_search"} {
		if err := matchCounts(ctx, src, dst, table); err != nil {
			return fmt.Errorf("derived index %s: %w", table, err)
		}
	}
	for _, table := range []string{"book_changes", "podcast_changes", "music_changes", "podcast_episodes", "music_search"} {
		if err := syncHead(ctx, src, dst, table, toPostgres); err != nil {
			return fmt.Errorf("sequence %s: %w", table, err)
		}
	}
	return nil
}

func matchCounts(ctx context.Context, src, dst *sql.Tx, table string) error {
	var a, b int64
	q := "SELECT count(*) FROM " + table
	if err := src.QueryRowContext(ctx, q).Scan(&a); err != nil {
		return err
	}
	if err := dst.QueryRowContext(ctx, q).Scan(&b); err != nil {
		return err
	}
	if a != b {
		return fmt.Errorf("row count mismatch: expected %d, copied %d", a, b)
	}
	return nil
}

func columnsFor(ctx context.Context, tx *sql.Tx, table string, postgres bool) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "SELECT * FROM "+table+" LIMIT 0")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	names = slices.Clone(names)
	if table == "music_search" {
		if postgres {
			names = slices.DeleteFunc(names, func(name string) bool { return name == "rank" || name == "document" })
		} else {
			names = append(names, "rowid")
		}
	}
	for _, name := range names {
		if !columnName.MatchString(name) {
			return nil, errors.New("invalid column name")
		}
	}
	slices.Sort(names)
	return names, nil
}

func copyTable(ctx context.Context, src, dst *sql.Tx, table string, toPostgres bool) error {
	columns, err := columnsFor(ctx, src, table, !toPostgres)
	if err != nil {
		return err
	}
	dest, err := columnsFor(ctx, dst, table, toPostgres)
	if err != nil {
		return err
	}
	if !slices.Equal(columns, dest) {
		return errors.New("different column sets")
	}
	fields := `"` + strings.Join(columns, `","`) + `"`
	query := "SELECT " + fields + " FROM " + table
	insert := "INSERT INTO " + table + " (" + fields + ") VALUES "
	if toPostgres {
		rows, err := src.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()
		if _, err = transferRows(ctx, dst, rows, table, columns, insert); err != nil {
			return err
		}
	} else {
		// libpq buffers every returned row. A server cursor bounds memory by
		// batch size, regardless of the number of tracks or audit records.
		if _, err = src.ExecContext(ctx, "DECLARE transfer_rows NO SCROLL CURSOR FOR "+query); err != nil {
			return err
		}
		for {
			rows, err := src.QueryContext(ctx, "FETCH FORWARD 128 FROM transfer_rows")
			if err != nil {
				return err
			}
			n, err := transferRows(ctx, dst, rows, table, columns, insert)
			rows.Close()
			if err != nil {
				return err
			}
			if n < 128 {
				break
			}
		}
		if _, err = src.ExecContext(ctx, "CLOSE transfer_rows"); err != nil {
			return err
		}
	}
	return matchCounts(ctx, src, dst, table)
}

func transferRows(ctx context.Context, dst *sql.Tx, rows *sql.Rows, table string, columns []string, insert string) (int, error) {
	width := len(columns)
	tuple := "(" + strings.Repeat("?,", width-1) + "?)"
	args := make([]any, 0, 64*width)
	values := make([]any, width)
	scan := make([]any, width)
	for i := range values {
		scan[i] = &values[i]
	}
	count, size := 0, 0
	flush := func() error {
		if len(args) == 0 {
			return nil
		}
		query := insert + strings.Repeat(tuple+",", len(args)/width-1) + tuple
		if _, err := dst.ExecContext(ctx, query, args...); err != nil {
			return err
		}
		clear(args)
		args = args[:0]
		size = 0
		return nil
	}
	for rows.Next() {
		if err := rows.Scan(scan...); err != nil {
			return 0, err
		}
		for i, v := range values {
			// SQLite allows BLOB values in TEXT columns and vice versa. Bind by
			// logical type so libpq never turns JSON bytes into hex text.
			binary := table == "tracks" && columns[i] == "chapters" || table == "server_keys" && columns[i] == "key" || table == "idempotency" && columns[i] == "body"
			if b, ok := v.([]byte); ok {
				if !binary {
					v = string(b)
				} else if b == nil {
					v = []byte{}
				}
			}
			if s, ok := v.(string); ok {
				if binary {
					v = []byte(s)
				} else if !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
					return 0, fmt.Errorf("unrepresentable text in %s", columns[i])
				}
				size += len(s)
			} else if b, ok := v.([]byte); ok {
				size += len(b)
			}
			args = append(args, v)
		}
		count++
		if len(args) == cap(args) || size >= 1<<20 {
			if err := flush(); err != nil {
				return 0, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return count, flush()
}

// An emptied/pruned change feed must never reuse sequence numbers. Preserve
// both the highest extant value and any higher AUTOINCREMENT/identity head.
// SQLite FTS rowids aren't AUTOINCREMENT but the row map refers to them.
func syncHead(ctx context.Context, src, dst *sql.Tx, table string, toPostgres bool) error {
	column := "seq"
	if table == "music_search" {
		column = "rowid"
	}
	var high, assigned int64
	if err := src.QueryRowContext(ctx, "SELECT coalesce(max("+column+"),0) FROM "+table).Scan(&high); err != nil {
		return err
	}
	if column == "seq" {
		if err := src.QueryRowContext(ctx, "SELECT coalesce(max(seq),0) FROM sqlite_sequence WHERE name=?", table).Scan(&assigned); err != nil {
			return err
		}
	}
	high = max(high, assigned)
	if high == math.MaxInt64 {
		return errors.New("identity exhausted")
	}
	if toPostgres {
		if high == 0 {
			return nil
		}
		// These sequences only exist inside this transaction's new schema. Mark
		// them called so sequence_heads sees the prior value even for empty feeds.
		_, err := dst.ExecContext(ctx, "SELECT pg_catalog.setval(pg_catalog.pg_get_serial_sequence(?,?)::regclass,?::bigint,true)", "neptone."+table, column, high)
		return err
	}
	if column == "seq" {
		if _, err := dst.ExecContext(ctx, "DELETE FROM sqlite_sequence WHERE name=?", table); err != nil {
			return err
		}
		_, err := dst.ExecContext(ctx, "INSERT INTO sqlite_sequence(name,seq) VALUES(?,?)", table, high)
		return err
	}
	return nil
}
