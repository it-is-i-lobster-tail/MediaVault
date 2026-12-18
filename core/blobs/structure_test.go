package blobs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestNoPaths: the catalog never names a file. Sources are readers and
// objects are keys; only core/objectstore does I/O.
func TestNoPaths(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	banned := map[string]bool{"os": true, "io/fs": true, "path": true, "path/filepath": true, "io/ioutil": true}
	pathy := []string{"path", "file", "dir"}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if banned[p] {
				t.Errorf("%s imports %s", name, p)
			}
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || !fn.Name.IsExported() {
				continue
			}
			for _, field := range fn.Type.Params.List {
				if id, ok := field.Type.(*ast.Ident); !ok || id.Name != "string" {
					continue
				}
				for _, n := range field.Names {
					for _, w := range pathy {
						if strings.Contains(strings.ToLower(n.Name), w) {
							t.Errorf("%s: %s takes a string named %s", name, fn.Name.Name, n.Name)
						}
					}
				}
			}
		}
	}
}
