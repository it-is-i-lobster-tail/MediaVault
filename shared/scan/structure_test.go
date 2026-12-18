package scan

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

// parsePackage parses this package's files, tests included when tests is
// set.
func parsePackage(t *testing.T, tests bool) map[string]*ast.File {
	t.Helper()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*ast.File{}
	fset := token.NewFileSet()
	for _, n := range names {
		if !tests && strings.HasSuffix(n, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, n, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		out[n] = f
	}
	return out
}

// TestImportsNoProduct: the framework is shared by every product and
// imports none of them.
func TestImportsNoProduct(t *testing.T) {
	const mod = "github.com/it-is-i-lobster-tail/mediavault/"
	for name, f := range parsePackage(t, true) {
		for _, im := range f.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			for _, product := range []string{"video", "music", "audiobooks", "podcasts"} {
				if p == mod+product || strings.HasPrefix(p, mod+product+"/") {
					t.Errorf("%s imports %s", name, p)
				}
			}
		}
	}
}

// TestFilesOnlyThroughSource: no code of the framework opens, lists or
// stats a file or directory except the import folder's Source
// (folder.go); everything else reads through a Source.
func TestFilesOnlyThroughSource(t *testing.T) {
	// Calls that reach the file system, on the os package or an os.Root or
	// file handle.
	fsCalls := map[string]bool{
		"Open": true, "OpenFile": true, "OpenRoot": true, "OpenInRoot": true, "Create": true,
		"ReadFile": true, "ReadDir": true, "ReadLink": true, "Readlink": true, "Stat": true, "Lstat": true,
		"WriteFile": true, "Mkdir": true, "MkdirAll": true, "Remove": true, "RemoveAll": true,
		"Rename": true, "Chmod": true, "Chown": true, "Chtimes": true, "Link": true, "Symlink": true,
		"DirFS": true, "Truncate": true, "Lchown": true,
	}
	for name, f := range parsePackage(t, false) {
		if name == "folder.go" {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if ok && fsCalls[sel.Sel.Name] {
				t.Errorf("%s calls %s outside the import folder's Source", name, sel.Sel.Name)
			}
			return true
		})
		for _, im := range f.Imports {
			if p, _ := strconv.Unquote(im.Path.Value); p == "os" || p == "io/ioutil" || p == "syscall" {
				if !strings.HasPrefix(name, "filekey") {
					t.Errorf("%s imports %s", name, p)
				}
			}
		}
	}
	if _, err := os.Stat("folder.go"); err != nil {
		t.Fatalf("the import folder's Source moved: %v", err)
	}
}
