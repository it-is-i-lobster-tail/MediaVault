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

// namesShares matches SQL that reads or writes the shares table.
var namesShares = regexp.MustCompile(`(?i)\b(from|join|into|update|table|exists)\s+"?shares\b`)

// TestOnlyAccessNamesShares: products bind a user's access set and never
// read the shares table themselves, so this package's evaluation is the
// only one and "every read is filtered by it" can be checked. Read from
// the source of every Go package and query file outside core/access and
// the schema (tests excluded).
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
			case strings.HasPrefix(d.Name(), "."), d.Name() == "node_modules", d.Name() == "testdata",
				rel == "core/access", rel == "core/db/migrations", rel == "core/db/migrations_postgres", rel == "webApp":
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case strings.HasSuffix(path, ".sql"):
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files++
			if namesShares.Match(b) {
				t.Errorf("%s names the shares table", rel)
			}
		case strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go"):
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

// TestNamesSharesCatches: the pattern finds the ways SQL names the table
// and leaves prose and other tables alone.
func TestNamesSharesCatches(t *testing.T) {
	for _, s := range []string{
		"SELECT * FROM shares WHERE id = ?",
		"select 1 from\n  shares s",
		`DELETE FROM "shares"`,
		"INSERT INTO shares (id) VALUES (?)",
		"UPDATE shares SET action = 'view'",
		"JOIN shares g ON g.library_id = l.id",
		"WHERE EXISTS (SELECT 1 FROM shares)",
	} {
		if !namesShares.MatchString(s) {
			t.Errorf("missed %q", s)
		}
	}
	for _, s := range []string{"FROM share_links", "the shares of a library", "FROM libraries"} {
		if namesShares.MatchString(s) {
			t.Errorf("flagged %q", s)
		}
	}
}
