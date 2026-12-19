package mediaworker

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// execHome is the one package that may start processes: the media worker is
// the only process that runs ffmpeg or ffprobe on untrusted media.
const execHome = "media/mediaworker"

// execAllowed are packages outside the worker that may import os/exec for
// good, because they never run inside the server.
var execAllowed = map[string]string{
	"video/internal/ctl":             "the CLI opens the browser for sign-in and runs a local ffprobe for check playback",
	"video/tools/fixtures":           "generates the fixture library with ffmpeg on a developer machine",
	"video/deploy/test/images-smoke": "the never-shipped image smoke driver runs the real mediavaultctl",
	"media/audiotranscode/mediatest": "makes test media with ffmpeg",
}

// execUntilRemoved are server packages that still start processes; each is
// removed by the named issue, and an entry whose package no longer imports
// os/exec fails, so the list only shrinks.
var execUntilRemoved = map[string]string{
	"media/audiotranscode": "MV-210",
	"shared/catalog":       "MV-241, MV-248, MV-251",
	"podcasts/feed":        "MV-265",
}

// processStarts are calls that start a process without os/exec. They are
// refused in every file outside the worker, tests included, since no list
// above allows them.
var processStarts = map[string][]string{
	"os":                       {"StartProcess"},
	"syscall":                  {"Exec", "ForkExec", "StartProcess"},
	"golang.org/x/sys/unix":    {"Exec"},
	"golang.org/x/sys/windows": {"CreateProcess", "CreateProcessAsUser"},
}

// TestOnlyWorkerStartsProcesses walks the whole module, every top-level
// folder, because a per-package check misses the package nobody thought to
// list.
func TestOnlyWorkerStartsProcesses(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("module root not found: %v", err)
	}
	importers, files := scanProcessStarts(t, root)
	if files < 500 {
		t.Fatalf("checked only %d files; the walk is broken", files)
	}
	for _, pkg := range slices.Sorted(maps.Keys(importers)) {
		if pkg == execHome || execAllowed[pkg] != "" || execUntilRemoved[pkg] != "" {
			continue
		}
		t.Errorf("%s imports os/exec (%s): only %s may start processes (architecture section 5); move the work to the media worker",
			pkg, strings.Join(importers[pkg], ", "), execHome)
	}
	// A tree without some of the layout's folders (the worker image's test
	// stage copies only a few, from a build context its .dockerignore
	// filters) cannot tell a removed package from an absent one, so there
	// an entry whose own directory is absent goes unchecked. A directory
	// that is there is always checked, and on a whole tree an absent one
	// means the package was removed.
	missing := missingTopLevel(root)
	var excused []string
	stale := func(pkg string) bool {
		if importers[pkg] != nil {
			return false
		}
		if excusedEntry(root, pkg, missing) {
			excused = append(excused, pkg)
			return false
		}
		return true
	}
	for pkg, why := range execAllowed {
		if stale(pkg) {
			t.Errorf("%s is allowed os/exec (%s) but no longer imports it: delete its entry", pkg, why)
		}
	}
	for pkg, issue := range execUntilRemoved {
		if stale(pkg) {
			t.Errorf("%s no longer imports os/exec: delete its entry (removed by %s)", pkg, issue)
		}
	}
	if len(missing) > 0 {
		slices.Sort(excused)
		t.Logf("partial tree, missing %s: \"no longer imports\" checks left out for the entries not in it: %s",
			strings.Join(missing, ", "), strings.Join(excused, ", "))
	}
}

// layout is the module's final set of top-level folders (CLAUDE.md).
var layout = []string{"core", "video", "music", "audiobooks", "podcasts", "webApp", "shared", "media"}

// missingTopLevel names the folders of layout that root lacks.
func missingTopLevel(root string) []string {
	var missing []string
	for _, d := range layout {
		if fi, err := os.Stat(filepath.Join(root, d)); err != nil || !fi.IsDir() {
			missing = append(missing, d)
		}
	}
	return missing
}

// excusedEntry reports whether an entry for pkg is spared the "no longer
// imports" check: only on a partial tree, and only when pkg's directory is
// not in it.
func excusedEntry(root, pkg string, missing []string) bool {
	if len(missing) == 0 {
		return false
	}
	fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(pkg)))
	return err != nil || !fi.IsDir()
}

// TestPartialTreeDecision: a tree lacking one layout folder names exactly
// it; there an entry whose directory is absent (under the missing folder
// or a present one) is excused and one whose directory is present is not;
// a whole tree excuses none.
func TestPartialTreeDecision(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, d := range layout {
		if d != "podcasts" {
			if err := os.Mkdir(filepath.Join(root, d), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "video", "internal", "ctl"), 0o700); err != nil {
		t.Fatal(err)
	}
	missing := missingTopLevel(root)
	if !slices.Equal(missing, []string{"podcasts"}) {
		t.Fatalf("missing = %v, want [podcasts]", missing)
	}
	for pkg, want := range map[string]bool{
		"podcasts/feed":                  true,  // under the missing folder
		"video/deploy/test/images-smoke": true,  // filtered out under a present folder
		"video/internal/ctl":             false, // present: always checked
	} {
		if got := excusedEntry(root, pkg, missing); got != want {
			t.Errorf("partial tree, %s: excused = %v, want %v", pkg, got, want)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "podcasts"), 0o700); err != nil {
		t.Fatal(err)
	}
	missing = missingTopLevel(root)
	if len(missing) != 0 {
		t.Fatalf("a whole tree reads as missing %v", missing)
	}
	if excusedEntry(root, "video/deploy/test/images-smoke", missing) {
		t.Error("whole tree: an absent entry directory is excused")
	}
}

// scanProcessStarts returns, per package directory relative to root, the
// non-test files importing os/exec, and the number of files read. Process
// starts by other means are reported as test errors directly. Test files
// may import os/exec (they build the binaries and make test media), because
// they are never part of a shipped binary.
func scanProcessStarts(t *testing.T, root string) (map[string][]string, int) {
	t.Helper()
	importers := map[string][]string{}
	fset := token.NewFileSet()
	files := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			n := d.Name()
			if path != root && (strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") || n == "testdata" || n == "node_modules" || n == "vendor") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files++
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		pkg := filepath.ToSlash(filepath.Dir(rel))
		test := strings.HasSuffix(path, "_test.go")
		for _, name := range processStartCalls(f) {
			if pkg != execHome {
				t.Errorf("%s calls %s: only %s may start processes", rel, name, execHome)
			}
		}
		for _, imp := range f.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == "os/exec" && !test {
				importers[pkg] = append(importers[pkg], filepath.Base(rel))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return importers, files
}

// processStartCalls names the calls in f of a processStarts function,
// following the file's own name for each import so a renamed import does
// not hide one; a dot import of such a package counts as a call.
func processStartCalls(f *ast.File) []string {
	local := map[string]string{}
	var found []string
	for _, imp := range f.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		if processStarts[p] == nil {
			continue
		}
		name := p[strings.LastIndex(p, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		if name == "." {
			found = append(found, "a dot import of "+p)
			continue
		}
		local[name] = p
	}
	if len(local) == 0 {
		return found
	}
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		x, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		if p, ok := local[x.Name]; ok && slices.Contains(processStarts[p], sel.Sel.Name) {
			found = append(found, p+"."+sel.Sel.Name)
		}
		return true
	})
	return found
}

// TestProcessStartCalls proves the selector check on the shapes it must
// catch, since the module today has none of them outside the worker.
func TestProcessStartCalls(t *testing.T) {
	for src, want := range map[string]int{
		"package p\nimport \"os\"\nvar _ = os.StartProcess":                      1,
		"package p\nimport sc \"syscall\"\nfunc f() { sc.Exec(\"\", nil, nil) }": 1,
		"package p\nimport \"golang.org/x/sys/unix\"\nvar _ = unix.Exec":         1,
		"package p\nimport . \"syscall\"\nvar _ = Getpid":                        1,
		"package p\nimport \"syscall\"\nvar _ = syscall.Getpid":                  0,
		"package p\nimport \"os\"\nvar _ = os.Getpid":                            0,
		"package p\nimport os \"strings\"\nvar _ = os.StartProcess":              0,
	} {
		f, err := parser.ParseFile(token.NewFileSet(), "p.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := processStartCalls(f); len(got) != want {
			t.Errorf("%q: found %v, want %d", src, got, want)
		}
	}
}
