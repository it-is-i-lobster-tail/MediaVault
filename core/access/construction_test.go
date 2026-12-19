package access

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Constructing a second service silently splits the revision cache, title
// resolvers and change hooks. Include aliases and references passed as values.
func TestOneAccessService(t *testing.T) {
	const pkg = "github.com/it-is-i-lobster-tail/mediavault/core/access"
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	count := 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if path != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules" || rel == "core/access/accesstest" || rel == "video/internal/library/librarytest") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range file.Imports {
			name, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}
			if name != pkg {
				continue
			}
			alias := "access"
			if imp.Name != nil {
				alias = imp.Name.Name
			}
			if alias == "." {
				t.Errorf("%s: dot import hides the access constructor", rel)
			}
			src, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			for sel := range ast.Preorder(src) {
				x, ok := sel.(*ast.SelectorExpr)
				if !ok || x.Sel.Name != "New" {
					continue
				}
				id, ok := x.X.(*ast.Ident)
				if !ok || id.Name != alias || id.Obj != nil {
					continue
				}
				count++
				if rel != "video/server/server.go" {
					t.Errorf("%s: pass the server's access service", fset.Position(x.Pos()))
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("found %d references to access.New in server code, want one", count)
	}
}
