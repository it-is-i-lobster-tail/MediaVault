package db

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"sync"
	"testing"
)

// TestRewriteTypeEdges: INTEGER and BLOB change only where they are types,
// in shapes the basic table does not reach.
func TestRewriteTypeEdges(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"nested cast", `SELECT CAST(CAST(a AS integer) AS Blob), CAST((SELECT b AS integer FROM t) AS INTEGER)`,
			`SELECT CAST(CAST(a AS BIGINT) AS BYTEA), CAST((SELECT b AS integer FROM t) AS BIGINT)`},
		{"cast with space and newline", "SELECT CAST\n (a\nAS\n\tinteger)", "SELECT CAST\n (a\nAS\n\tBIGINT)"},
		{"cast in default and check", `CREATE TABLE t (a INTEGER DEFAULT (CAST('5' AS INTEGER)), b TEXT CHECK (CAST(b AS integer) > 0), c blob)`,
			`CREATE TABLE t (a BIGINT DEFAULT (CAST('5' AS BIGINT)), b TEXT CHECK (CAST(b AS BIGINT) > 0), c BYTEA)`},
		{"quoted names", `CREATE TABLE t ("integer" INTEGER, "a b" BLOB, [x] integer, "blob" TEXT)`,
			`CREATE TABLE t ("integer" BIGINT, "a b" BYTEA, [x] integer, "blob" TEXT)`},
		{"comments between tokens", "CREATE /* c */ TABLE t (a /* x */ INTEGER, -- y\n b -- z\n BLOB); SELECT CAST(a AS /* q */ INTEGER) -- AS integer\n",
			"CREATE /* c */ TABLE t (a /* x */ BIGINT, -- y\n b -- z\n BYTEA); SELECT CAST(a AS /* q */ BIGINT) -- AS integer\n"},
		{"several statements", `CREATE TABLE a (x INTEGER); SELECT integer FROM a; CREATE TABLE b (blob BLOB); SELECT CAST(blob AS integer) FROM b; ALTER TABLE b ADD z BLOB`,
			`CREATE TABLE a (x BIGINT); SELECT integer FROM a; CREATE TABLE b (blob BYTEA); SELECT CAST(blob AS BIGINT) FROM b; ALTER TABLE b ADD z BYTEA`},
		{"mixed case", `create temp table T (A Integer, b BlOb); alter table T add column c InTeGeR; select cast(a as InTeGeR)`,
			`create temp table T (A BIGINT, b BYTEA); alter table T add column c BIGINT; select cast(a as BIGINT)`},
		{"temp and if not exists", `CREATE TEMP TABLE IF NOT EXISTS s.t (a INTEGER)`, `CREATE TEMP TABLE IF NOT EXISTS s.t (a BIGINT)`},
		{"create as select", `CREATE TEMP TABLE u AS SELECT integer, CAST(blob AS INTEGER) AS integer FROM t`,
			`CREATE TEMP TABLE u AS SELECT integer, CAST(blob AS BIGINT) AS integer FROM t`},
		{"index on columns named like types", `CREATE INDEX i ON t (integer, blob); CREATE UNIQUE INDEX j ON t (integer)`,
			`CREATE INDEX i ON t (integer, blob); CREATE UNIQUE INDEX j ON t (integer)`},
		{"alter add constraint", `ALTER TABLE t ADD CONSTRAINT c CHECK (integer > 0)`, `ALTER TABLE t ADD CONSTRAINT c CHECK (integer > 0)`},
		{"alter add column then rename", `ALTER TABLE t ADD COLUMN a INTEGER; ALTER TABLE t RENAME COLUMN a TO integer; ALTER TABLE t DROP COLUMN blob`,
			`ALTER TABLE t ADD COLUMN a BIGINT; ALTER TABLE t RENAME COLUMN a TO integer; ALTER TABLE t DROP COLUMN blob`},
		{"dollar quoted", `SELECT $$ CAST(a AS integer) blob $$, CAST(b AS integer)`, `SELECT $$ CAST(a AS integer) blob $$, CAST(b AS BIGINT)`},
		{"strings", `SELECT 'AS integer', "blob", CAST('x' AS BLOB)`, `SELECT 'AS integer', "blob", CAST('x' AS BYTEA)`},
		{"foreign key and nested parens", `CREATE TABLE t (a INTEGER REFERENCES u(id), b INTEGER CHECK (b IN (1,2)), c BLOB, FOREIGN KEY (a) REFERENCES u (id))`,
			`CREATE TABLE t (a BIGINT REFERENCES u(id), b BIGINT CHECK (b IN (1,2)), c BYTEA, FOREIGN KEY (a) REFERENCES u (id))`},
		{"function named like a type", `SELECT integer(a), blob(b) FROM t`, `SELECT integer(a), blob(b) FROM t`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, _, err := rewriteText(c.in)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Errorf("\n in:   %s\n got:  %s\n want: %s", c.in, got, c.want)
			}
		})
	}
}

// TestRewriteCacheConcurrent: many goroutines rewrite and bind the same
// cached statements (and enough others to make the cache start again);
// run under -race. The shared plan must stay unchanged by bind.
func TestRewriteCacheConcurrent(t *testing.T) {
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 2000 {
				q := `SELECT @a, ?, CAST(@b AS INTEGER), @a`
				if i%3 == 0 {
					q = fmt.Sprintf("SELECT %d, ?, @x%d", g*100000+i, i%7)
				}
				got, plan, err := rewrite(q)
				if err != nil {
					t.Error(err)
					return
				}
				if i%3 != 0 {
					if got != `SELECT $1, $2, CAST($3 AS BIGINT), $1` {
						t.Errorf("got %q", got)
						return
					}
					args := []driver.NamedValue{{Ordinal: 1, Name: "a", Value: int64(i)}, {Ordinal: 2, Value: int64(2)}, {Ordinal: 3, Name: "b", Value: int64(3)}}
					for range 2 {
						out, err := plan.bind(args)
						if err != nil || len(out) != 3 || out[0].Value != int64(i) || out[1].Value != int64(2) || out[2].Value != int64(3) {
							t.Errorf("bind = %v %v", out, err)
							return
						}
					}
				}
				rewritten.RLock()
				n := len(rewritten.m)
				rewritten.RUnlock()
				if n > rewriteCacheSize {
					t.Errorf("cache holds %d", n)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// TestTypeNamedColumnsRoundTrip: a column named integer or blob, written
// and read through the real database (Postgres when configured), with a
// 64-bit value, a CAST and ALTER TABLE ADD.
func TestTypeNamedColumnsRoundTrip(t *testing.T) {
	ctx := context.Background()
	d, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := Tx(ctx, d, func(tx *sql.Tx) error {
		for _, s := range []string{
			`CREATE TABLE edge_t (id INTEGER PRIMARY KEY, integer INTEGER NOT NULL DEFAULT (CAST('7' AS INTEGER)) CHECK (CAST(integer AS INTEGER) > 0), "blob" BLOB)`,
			`ALTER TABLE edge_t ADD COLUMN wide INTEGER`,
			`ALTER TABLE edge_t ADD raw BLOB`,
			`CREATE INDEX edge_i ON edge_t (integer)`,
		} {
			if _, err := tx.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("%s: %w", s, err)
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO edge_t (id, wide, raw, "blob") VALUES (1, ?, ?, x'0102')`, int64(1)<<40, []byte{9})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var (
		n, wide int64
		raw, b  []byte
	)
	if err := d.QueryRowContext(ctx, `SELECT integer, wide, raw, "blob" FROM edge_t WHERE integer > 0 AND CAST(wide AS INTEGER) > 0`).Scan(&n, &wide, &raw, &b); err != nil {
		t.Fatal(err)
	}
	if n != 7 || wide != 1<<40 || !bytes.Equal(raw, []byte{9}) || !bytes.Equal(b, []byte{1, 2}) {
		t.Errorf("read %d %d %x %x", n, wide, raw, b)
	}
}
