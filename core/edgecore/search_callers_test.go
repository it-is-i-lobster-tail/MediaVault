package edgecore

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestSearchCopyCallersAreTheLink: Feeder.Load, Feeder.Keys and
// Index.Keys return documents or keys with no access filter, so the only
// code that may call them is the edge link's snapshot and change routes
// (search_link.go), the composition root's adapter that hands the
// feeder to the link, and the packages that define them. A user-facing
// handler that called one would show a user what they may not see. The
// test reads the source of every non-test file of the module.
func TestSearchCopyCallersAreTheLink(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	allowed := []string{
		"core/edgecore/search_link.go",
		"core/cmd/mediavault/main.go",
		"shared/search/feed/feed.go",
		"shared/search/keys.go",
	}
	var hits []string
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == "node_modules" || n == ".git" || n == "webApp" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || slices.Contains(allowed, filepath.ToSlash(rel)) {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := c.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			// maps.Keys and a store's Load(ctx, id) take other
			// arguments: the copy calls are Keys(after, limit, keep) and
			// Load(ctx, []Key).
			switch {
			case sel.Sel.Name == "Keys" && len(c.Args) == 3:
			case sel.Sel.Name == "Load" && len(c.Args) == 2 && isKeySlice(c.Args[1]):
			default:
				return true
			}
			hits = append(hits, filepath.ToSlash(rel)+":"+fset.Position(c.Pos()).String()[len(path)+1:])
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) > 0 {
		t.Errorf("search copy calls outside the edge link: %v", hits)
	}
	// The allowed files do call them, so the walk and the match work.
	for _, rel := range allowed[:2] {
		f, err := parser.ParseFile(fset, filepath.Join(root, rel), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		ast.Inspect(f, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if sel, ok := c.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "Keys" && len(c.Args) == 3 || sel.Sel.Name == "Load" && len(c.Args) == 2) {
					found = true
				}
			}
			return true
		})
		if !found {
			t.Errorf("%s: no copy call found; the test's match is stale", rel)
		}
	}
}

// isKeySlice reports whether e looks like a slice of keys: a variable or
// literal, not a string or a number.
func isKeySlice(e ast.Expr) bool {
	switch v := e.(type) {
	case *ast.BasicLit:
		return false
	case *ast.CompositeLit:
		return true
	case *ast.Ident:
		return v.Name != "nil"
	case *ast.SelectorExpr, *ast.SliceExpr, *ast.CallExpr:
		return true
	}
	return false
}
