package access

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// namesShares matches the shares table's name as a bare word, in any
// position and any case: a comma join, a quoted or schema-qualified name
// or a subquery all name it so, and SQL text has no other use for it.
var namesShares = regexp.MustCompile(`(?i)\bshares\b`)

// TestOnlyAccessNamesShares: products bind a user's access set and never
// read the shares table themselves, so this package's evaluation is the
// only one and "every read is filtered by it" can be checked. Outside
// core/access and the two schema files, no .sql file and no string
// literal of non-test Go code holds the word. The API code generated
// from the specs (.gen.go) is left out: its strings are the /shares
// routes, and sqlc's output (.sql.go), which holds SQL, is not.
func TestOnlyAccessNamesShares(t *testing.T) {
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
		rel := filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))
		if d.IsDir() {
			switch {
			case path == root:
			case strings.HasPrefix(d.Name(), "."), d.Name() == "node_modules", rel == "core/access":
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case rel == "core/db/migrations/0001_init.sql", rel == "core/db/migrations_postgres/0001_init.sql":
		case strings.HasSuffix(path, ".sql"):
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files++
			if namesShares.Match(b) {
				t.Errorf("%s names the shares table", rel)
			}
		case strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") && !strings.HasSuffix(path, ".gen.go"):
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			files++
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				if s, err := strconv.Unquote(lit.Value); err == nil && namesShares.MatchString(s) {
					t.Errorf("%s:%d names the shares table", rel, fset.Position(lit.Pos()).Line)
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

// TestNamesSharesCatches: the pattern finds every way SQL can name the
// table and leaves other identifiers alone.
func TestNamesSharesCatches(t *testing.T) {
	for _, s := range []string{
		"SELECT * FROM shares WHERE id = ?",
		"select 1 from\n  shares s",
		`DELETE FROM "shares"`,
		"INSERT INTO shares (id) VALUES (?)",
		"UPDATE shares SET action = 'view'",
		"JOIN shares g ON g.library_id = l.id",
		"WHERE EXISTS (SELECT 1 FROM shares)",
		"SELECT * FROM libraries l, shares s",
		"SELECT * FROM `shares`",
		"SELECT * FROM main.shares",
		"WITH x AS (SELECT * FROM SHARES) SELECT 1",
	} {
		if !namesShares.MatchString(s) {
			t.Errorf("missed %q", s)
		}
	}
	for _, s := range []string{"FROM share_links", "FROM user_shares", "shared", "FROM libraries"} {
		if namesShares.MatchString(s) {
			t.Errorf("flagged %q", s)
		}
	}
}
