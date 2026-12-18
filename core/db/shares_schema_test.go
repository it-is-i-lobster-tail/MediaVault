package db

import (
	"context"
	"database/sql"
	"slices"
	"testing"
)

// TestPostgresSchemaMatchesSQLite: the two schemas have the same tables
// with the same columns in the same order, so a copy between them (a
// backup or a restore) carries every column and the one query set reads
// both alike.
func TestPostgresSchemaMatchesSQLite(t *testing.T) {
	if TestPostgresURL() == "" {
		t.Skip(TestPostgresEnv + " not set: no Postgres to test against")
	}
	ctx := context.Background()
	lite, err := OpenMemorySQLite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lite.Close()
	pg, err := OpenTestPostgres(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	shape := func(d *sql.DB) map[string][]string {
		tables, err := Tables(ctx, d)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string][]string{}
		for _, tb := range tables {
			cols, err := tableColumns(ctx, d, DialectOf(d), tb)
			if err != nil {
				t.Fatal(err)
			}
			out[tb] = cols
		}
		return out
	}
	s, p := shape(lite), shape(pg)
	for tb, cols := range s {
		if !slices.Equal(cols, p[tb]) {
			t.Errorf("%s: sqlite columns %v, postgres columns %v", tb, cols, p[tb])
		}
	}
	for tb := range p {
		if _, ok := s[tb]; !ok {
			t.Errorf("%s: only on postgres", tb)
		}
	}
}

// TestSharesSchema: a fresh schema starts the access revision, keeps one
// share per resource and grantee (everyone counting as one grantee), ties
// a library share to its own library, and refuses to delete a user who
// still owns a library, on whichever database the tests use.
func TestSharesSchema(t *testing.T) {
	ctx := context.Background()
	d, err := OpenTest(ctx, t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var rev int64
	if err := d.QueryRowContext(ctx, `SELECT revision FROM access_state WHERE id = 1`).Scan(&rev); err != nil || rev != 1 {
		t.Fatalf("access_state revision %d, %v; want 1", rev, err)
	}
	exec := func(q string, args ...any) error {
		return Tx(ctx, d, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, q, args...)
			return err
		})
	}
	for _, q := range []string{
		`INSERT INTO users (id, display_name, created_at, updated_at) VALUES ('u1', 'Owner', 1, 1)`,
		`INSERT INTO users (id, display_name, created_at, updated_at) VALUES ('u2', 'Friend', 1, 1)`,
		`INSERT INTO libraries (id, name, kind, created_at, updated_at, owner_id) VALUES ('l1', 'Music', 'music', 1, 1, 'u1')`,
		`INSERT INTO shares (id, library_id, resource_kind, resource_id, grantee_id, action, created_by, created_at, updated_at)
		 VALUES ('s1', 'l1', 'library', 'l1', NULL, 'view', 'u1', 1, 1)`,
		`INSERT INTO shares (id, library_id, resource_kind, resource_id, grantee_id, action, created_by, created_at, updated_at)
		 VALUES ('s2', 'l1', 'library', 'l1', 'u2', 'download', 'u1', 1, 1)`,
	} {
		if err := exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for name, q := range map[string]string{
		"a second everyone share": `INSERT INTO shares (id, library_id, resource_kind, resource_id, grantee_id, action, created_by, created_at, updated_at)
		 VALUES ('s3', 'l1', 'library', 'l1', NULL, 'download', 'u1', 1, 1)`,
		"a library share naming another library": `INSERT INTO shares (id, library_id, resource_kind, resource_id, grantee_id, action, created_by, created_at, updated_at)
		 VALUES ('s4', 'l1', 'library', 'other', 'u1', 'view', 'u1', 1, 1)`,
		"an unknown action": `INSERT INTO shares (id, library_id, resource_kind, resource_id, grantee_id, action, created_by, created_at, updated_at)
		 VALUES ('s5', 'l1', 'title', 't1', 'u2', 'edit', 'u1', 1, 1)`,
		"deleting a library's owner": `DELETE FROM users WHERE id = 'u1'`,
	} {
		if err := exec(q); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	// A grantee's shares go with the user.
	if err := exec(`DELETE FROM users WHERE id = 'u2'`); err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := d.QueryRowContext(ctx, `SELECT COUNT(*) FROM shares`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d shares left after deleting the grantee, %v; want 1", n, err)
	}
}
