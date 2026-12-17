package db

import (
	"context"
	"database/sql/driver"
	"io/fs"
	"path"
	"slices"
	"strings"
	"testing"
)

func TestRewrite(t *testing.T) {
	cases := []struct {
		in, out string
		plan    bindPlan
	}{
		{`SELECT ?`, `SELECT $1`, bindPlan{{pos: 1}}},
		{`SELECT ?, ?`, `SELECT $1, $2`, bindPlan{{pos: 1}, {pos: 2}}},
		{`UPDATE t SET a = ?1 WHERE b = ?2 AND c = ?1`, `UPDATE t SET a = $1 WHERE b = $2 AND c = $1`, bindPlan{{pos: 1}, {pos: 2}}},
		{`SELECT a = ?1, b = ?1, c IN (?, ?)`, `SELECT a = $1, b = $1, c IN ($2, $3)`, bindPlan{{pos: 1}, {pos: 2}, {pos: 3}}},
		{`SELECT @a, @b, @a`, `SELECT $1, $2, $1`, bindPlan{{name: "a"}, {name: "b"}}},
		{`SELECT '?', "?", ? -- ?
/* ? @x */ FROM t`, `SELECT '?', "?", $1 -- ?
/* ? @x */ FROM t`, bindPlan{{pos: 1}}},
		{`SELECT 'it''s ?', ?`, `SELECT 'it''s ?', $1`, bindPlan{{pos: 1}}},
		{`SELECT $$ a ? b $$, $f$ ? $f$, ?`, `SELECT $$ a ? b $$, $f$ ? $f$, $1`, bindPlan{{pos: 1}}},
		{`SELECT value FROM json_each(?)`, `SELECT value FROM cm_json_each($1)`, bindPlan{{pos: 1}}},
		{`SELECT json_each_x(1), my_json_each(1)`, `SELECT json_each_x(1), my_json_each(1)`, bindPlan{}},
		{`SELECT CAST(? AS INTEGER), integer_col`, `SELECT CAST($1 AS BIGINT), integer_col`, bindPlan{{pos: 1}}},
		{`UPDATE t SET b = CAST('' AS BLOB), blob_col = ?`, `UPDATE t SET b = CAST('' AS BYTEA), blob_col = $1`, bindPlan{{pos: 1}}},
		{`SELECT x'', X'0aFF', max(x'01', ?), 'x''y', tax`, `SELECT '\x'::bytea, '\x0aFF'::bytea, max('\x01'::bytea, $1), 'x''y', tax`, bindPlan{{pos: 1}}},
		{`SELECT a @@ b, ? FROM t`, `SELECT a @@ b, $1 FROM t`, bindPlan{{pos: 1}}},
		{`SELECT x::text`, `SELECT x::text`, bindPlan{}},
	}
	for _, c := range cases {
		got, plan, err := rewrite(c.in)
		if err != nil {
			t.Errorf("rewrite(%q): %v", c.in, err)
			continue
		}
		if got != c.out {
			t.Errorf("rewrite(%q) = %q, want %q", c.in, got, c.out)
		}
		if !slices.Equal(plan, c.plan) {
			t.Errorf("rewrite(%q) plan = %v, want %v", c.in, plan, c.plan)
		}
	}
	if _, _, err := rewrite(`SELECT ?2`); err == nil {
		t.Error("a gap in the parameters was accepted")
	}
}

func TestBind(t *testing.T) {
	_, plan, err := rewrite(`SELECT @b, ?, @a, ?`)
	if err != nil {
		t.Fatal(err)
	}
	args := []driver.NamedValue{
		{Ordinal: 1, Value: "p1"},
		{Name: "a", Ordinal: 2, Value: true},
		{Ordinal: 3, Value: "bad\x00\xff"},
		{Name: "b", Ordinal: 4, Value: int64(7)},
	}
	got, err := plan.bind(args)
	if err != nil {
		t.Fatal(err)
	}
	var vals []any
	for i, a := range got {
		if a.Ordinal != i+1 || a.Name != "" {
			t.Errorf("arg %d = %+v", i, a)
		}
		vals = append(vals, a.Value)
	}
	want := []any{int64(7), "p1", int64(1), "bad��"}
	if !slices.Equal(vals, want) {
		t.Errorf("bound %q, want %q", vals, want)
	}
	if _, err := plan.bind(args[:2]); err == nil {
		t.Error("missing arguments were accepted")
	}
}

// TestPostgresMigrationsMirrorSQLite: each SQLite migration has a Postgres
// one of the same name, so both record the same history and a backup
// (always a SQLite file) restores into either at the same version.
func TestPostgresMigrationsMirrorSQLite(t *testing.T) {
	names := func(d Dialect) []string {
		ms, err := migrations(d)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, m := range ms {
			out = append(out, m.name)
		}
		return out
	}
	if s, p := names(SQLite), names(Postgres); !slices.Equal(s, p) {
		t.Errorf("sqlite migrations %v, postgres migrations %v", s, p)
	}
	// The connector reads every statement as SQLite text, where '?' is a
	// parameter: a migration with one outside a comment, string or
	// dollar-quoted body would fail.
	files, _ := fs.Glob(migrationFS, "migrations_postgres/*.sql")
	for _, f := range files {
		b, _ := migrationFS.ReadFile(f)
		if _, plan, err := rewrite(string(b)); err != nil || len(plan) != 0 {
			t.Errorf("%s: has parameters as the connector reads it (%v, %v)", path.Base(f), plan, err)
		}
	}
}

func TestSearchTerms(t *testing.T) {
	got := SearchTerms("Amélie — the CAFÉ's Œuvre, part2 (Ærø) éte")
	want := []string{"amelie", "the", "cafe", "s", "œuvre", "part2", "æro", "ete"}
	if !slices.Equal(got, want) {
		t.Errorf("SearchTerms = %q, want %q", got, want)
	}
}

// TestPostgresCompatFunctions checks the SQLite functions the Postgres
// schema defines against SQLite itself.
func TestPostgresCompatFunctions(t *testing.T) {
	if TestPostgresURL() == "" {
		t.Skip(TestPostgresEnv + " not set: no Postgres to test against")
	}
	ctx := context.Background()
	pg, err := OpenTestPostgres(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	lite, err := OpenMemorySQLite(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lite.Close()
	exprs := []string{
		`printf('%06d', 1999)`, `printf('%06d', 12345678)`, `printf('%06d', -5)`, `printf('%08.3f', 7.5)`,
		`printf('%08.3f', 7.25)`, `printf('%08.3f', 10)`, `printf('%06d|%09d|', 3, 12)`, `printf('%%|%d', 4)`,
		`CAST(instr('abcabc', 'ca') AS TEXT)`, `CAST(instr('abc', 'z') AS TEXT)`,
		`json_extract('{"video":{"encoder":"nvenc"}}', '$.video.encoder')`,
		`(SELECT group_concat(v, ' ') FROM (SELECT 'a' AS v UNION ALL SELECT NULL UNION ALL SELECT 'b') x)`,
		`(SELECT CAST(COUNT(*) AS TEXT) FROM json_each('["a","b","c"]'))`,
		`(SELECT CAST(COUNT(*) AS TEXT) FROM json_each('[]'))`,
		`ifnull(NULL, 'x')`, `CAST(ifnull(NULL, -1) AS TEXT)`,
	}
	for _, e := range exprs {
		var a, b *string
		if err := lite.QueryRowContext(ctx, `SELECT `+e).Scan(&a); err != nil {
			t.Errorf("sqlite %s: %v", e, err)
			continue
		}
		if err := pg.QueryRowContext(ctx, `SELECT `+e).Scan(&b); err != nil {
			t.Errorf("postgres %s: %v", e, err)
			continue
		}
		if (a == nil) != (b == nil) || (a != nil && *a != *b) {
			t.Errorf("%s: sqlite %v, postgres %v", e, deref(a), deref(b))
		}
	}
	// Text sorts by byte, as SQLite's BINARY collation.
	for i, name := range []string{"b", "B", "a", "é"} {
		if _, err := pg.ExecContext(ctx, `INSERT INTO users (id, display_name, created_at, updated_at) VALUES (?, ?, 0, 0)`, string(rune('0'+i)), name); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := pg.QueryContext(ctx, `SELECT display_name FROM users ORDER BY display_name`)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		order = append(order, s)
	}
	rows.Close()
	if want := []string{"B", "a", "b", "é"}; !slices.Equal(order, want) {
		t.Errorf("order = %q, want %q", order, want)
	}
	// A NUL escaped in a JSON id list matches nothing, and is no error.
	var n int
	if err := pg.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE id IN (SELECT value FROM json_each(?))`, `["a\u0000b"]`).Scan(&n); err != nil || n != 0 {
		t.Errorf("NUL id: %d, %v", n, err)
	}
}

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return strings.Clone(*s)
}
