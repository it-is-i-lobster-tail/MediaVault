package db

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestCoreImportsNoProduct: core is what the products run on, so nothing
// under core/ (tests included) imports a product's packages; a product
// needing something of another goes through core instead. core/cmd holds
// the composition roots, which wire the products together, and is the
// one exception.
func TestCoreImportsNoProduct(t *testing.T) {
	const module = "github.com/it-is-i-lobster-tail/mediavault/"
	products := []string{"video", "audio", "media", "music", "audiobooks", "podcasts", "webApp", "shared"}
	core, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	err = filepath.WalkDir(core, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != core && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" || path == filepath.Join(core, "cmd")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		checked++
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			rest, ok := strings.CutPrefix(p, module)
			if !ok {
				continue
			}
			top, _, _ := strings.Cut(rest, "/")
			for _, prod := range products {
				if top == prod {
					rel, _ := filepath.Rel(core, path)
					t.Errorf("core/%s imports %s", filepath.ToSlash(rel), p)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 50 {
		t.Fatalf("checked only %d files; the walk is broken", checked)
	}
}
