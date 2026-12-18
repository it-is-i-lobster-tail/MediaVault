package vault

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// writeKeyCallers are the only non-test files that may hand a key's bytes
// out through Key.WriteBase64URL: the enrolment answer that gives an edge
// its ticket key, and the edge node's own state file (core/edgenode).
func writeKeyCallerAllowed(rel string) bool {
	return rel == "core/edgecore/link.go" || strings.HasPrefix(rel, "core/edgenode/")
}

// TestWriteBase64URLCallers reads every non-test Go file of the
// repository and fails on any use of WriteBase64URL outside the allowed
// callers, so a new way for key bytes to leave the vault is a reviewed
// change to this list, not an edit elsewhere.
func TestWriteBase64URLCallers(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	found := map[string]bool{}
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
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel := filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "WriteBase64URL" {
				found[rel] = true
				if !writeKeyCallerAllowed(rel) {
					t.Errorf("%s: %s uses Key.WriteBase64URL, which only the edge enrolment answer and the edge state file may", rel, fset.Position(sel.Pos()))
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !found["core/edgecore/link.go"] {
		t.Error("the enrolment answer no longer uses WriteBase64URL: update this test")
	}
}
