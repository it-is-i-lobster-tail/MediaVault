package db

import (
	"context"
	"database/sql"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestPostgresSchemaMatchesSQLite: the two schemas have the same tables
// with the same columns in the same order, so the one query set reads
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
			cols, err := tableColumns(ctx, d, tb)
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
		// Names are unique per owner: another owner may use the name.
		`INSERT INTO libraries (id, name, kind, created_at, updated_at, owner_id) VALUES ('l2', 'Music', 'music', 1, 1, 'u2')`,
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
		"deleting a library's owner":           `DELETE FROM users WHERE id = 'u1'`,
		"a library without an owner":           `INSERT INTO libraries (id, name, kind, created_at, updated_at) VALUES ('l3', 'Films', 'movies', 1, 1)`,
		"a second library of one owner's name": `INSERT INTO libraries (id, name, kind, created_at, updated_at, owner_id) VALUES ('l4', 'Music', 'movies', 1, 1, 'u1')`,
	} {
		if err := exec(q); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	// A grantee's shares go with the user (once its own library has gone).
	if err := exec(`DELETE FROM libraries WHERE id = 'l2'`); err != nil {
		t.Fatal(err)
	}
	if err := exec(`DELETE FROM users WHERE id = 'u2'`); err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := d.QueryRowContext(ctx, `SELECT COUNT(*) FROM shares`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d shares left after deleting the grantee, %v; want 1", n, err)
	}
}

// TestLibrarySourceMode: a library is vault unless created native, and
// nothing else is accepted, on whichever database the tests use.
func TestLibrarySourceMode(t *testing.T) {
	ctx := context.Background()
	d, err := OpenTest(ctx, t.TempDir()+"/t.db")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := Tx(ctx, d, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO users (id, display_name, created_at, updated_at) VALUES ('u', 'u', 1, 1)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	insert := func(id, mode string) error {
		return Tx(ctx, d, func(tx *sql.Tx) error {
			if mode == "" {
				_, err := tx.ExecContext(ctx, `INSERT INTO libraries (id, name, kind, created_at, updated_at, owner_id) VALUES (?, ?, 'movies', 1, 1, 'u')`, id, id)
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO libraries (id, name, kind, created_at, updated_at, owner_id, source_mode) VALUES (?, ?, 'movies', 1, 1, 'u', ?)`, id, id, mode)
			return err
		})
	}
	if err := insert("l1", ""); err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := d.QueryRowContext(ctx, `SELECT source_mode FROM libraries WHERE id = 'l1'`).Scan(&mode); err != nil || mode != "vault" {
		t.Errorf("default source_mode %q, %v; want vault", mode, err)
	}
	for _, m := range []string{"Vault", "linked", " "} {
		if err := insert("l-"+m, m); err == nil {
			t.Errorf("source_mode %q was accepted", m)
		}
	}
}

// updatesSourceMode matches one SQL statement that writes source_mode by
// an UPDATE (an upsert's DO UPDATE included).
var updatesSourceMode = regexp.MustCompile(`(?is)\bupdate\b[^;]*\bsource_mode\b`)

// TestSourceModeIsNeverUpdated: a library's mode is fixed at create; there
// is no conversion, so no non-test source holds SQL that updates it.
func TestSourceModeIsNeverUpdated(t *testing.T) {
	for s, want := range map[string]bool{
		"UPDATE libraries SET source_mode = ? WHERE id = ?":                                                                       true,
		"update libraries\n set name = ?, source_mode = 'native'":                                                                 true,
		"INSERT INTO libraries (id, source_mode) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET source_mode = excluded.source_mode": true,
		"INSERT INTO libraries (id, source_mode) VALUES (?, ?)":                                                                   false,
		"UPDATE libraries SET name = ?; SELECT source_mode FROM libraries":                                                        false,
	} {
		if updatesSourceMode.MatchString(s) != want {
			t.Errorf("pattern on %q: want %v", s, want)
		}
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	files := 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		switch {
		case strings.HasSuffix(path, ".sql"):
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files++
			if updatesSourceMode.Match(b) {
				t.Errorf("%s updates source_mode", rel)
			}
		case strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go"):
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			files++
			ast.Inspect(f, func(n ast.Node) bool {
				if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if s, err := strconv.Unquote(lit.Value); err == nil && updatesSourceMode.MatchString(s) {
						t.Errorf("%s:%d updates source_mode", rel, fset.Position(lit.Pos()).Line)
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 200 {
		t.Fatalf("read only %d files", files)
	}
}

// tableColumns lists t's columns in d, in table order.
func tableColumns(ctx context.Context, d *sql.DB, t string) ([]string, error) {
	q := `SELECT name FROM pragma_table_info(?) ORDER BY cid`
	if DialectOf(d) == Postgres {
		q = `SELECT column_name FROM information_schema.columns
WHERE table_schema = current_schema() AND table_name = ? ORDER BY ordinal_position`
	}
	rows, err := d.QueryContext(ctx, q, t)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		cols = append(cols, c)
	}
	return cols, rows.Err()
}
