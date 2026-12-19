package audiocore_test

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

// No product owns an access table. Check literals as well as stand-alone SQL
// so a quoted table, comma join or multiline subquery is caught too.
func TestAudioSQLUsesScope(t *testing.T) {
	tables := regexp.MustCompile(`(?i)\b(grants|shares|audio_libraries)\b`)
	for _, dir := range []string{"music", "audiobooks", "podcasts", "shared/audiocore", "shared/downloads"} {
		err := filepath.WalkDir(filepath.Join("../..", dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			if strings.HasSuffix(path, ".sql") {
				b, e := os.ReadFile(path)
				if tables.Match(b) {
					t.Errorf("%s names an access table", path)
				}
				return e
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			set := token.NewFileSet()
			file, e := parser.ParseFile(set, path, nil, 0)
			if e != nil {
				return e
			}
			ast.Inspect(file, func(n ast.Node) bool {
				if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					value, _ := strconv.Unquote(lit.Value)
					if tables.MatchString(value) {
						t.Errorf("%s names an access table", set.Position(lit.Pos()))
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
