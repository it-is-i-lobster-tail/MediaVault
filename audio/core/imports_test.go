package core

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestModuleImportRule enforces the composition seams: a media module may
// import core but never depend, even transitively, on another media module,
// and core depends on no module.
// A media module is any audio-side package (other than audio/core, its
// helpers and the audio/server composition root) that imports audio/core.
// media/audiotranscode is a kind-neutral shared service (like core) that
// modules may use. Test files may compose modules (as server does), so
// their imports are exempt from the media-to-media rule.
func TestModuleImportRule(t *testing.T) {
	const prefix = "github.com/it-is-i-lobster-tail/mediavault/"
	imports := map[string]map[string]bool{}     // package dir (relative to the module root) -> imported module packages
	prodImports := map[string]map[string]bool{} // the same, non-test files only
	root := filepath.Join("..", "..")
	// The library packages of the audio side; binaries, end-to-end suites
	// and scripts compose modules and are not checked.
	walked := map[string]bool{"audio": true, "music": true, "audiobooks": true, "podcasts": true, "shared": true, "webApp/server": true}
	skipped := map[string]bool{"audio/cmd": true, "audio/e2e": true, "audio/scripts": true}
	e := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if d.Name() == "testdata" || skipped[rel] {
				return filepath.SkipDir
			}
			if rel != "." && rel != "webApp" && !walked[rel] && !walked[strings.SplitN(rel, "/", 2)[0]] {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		pkg, _ := filepath.Rel(root, filepath.Dir(path))
		pkg = filepath.ToSlash(pkg)
		if imports[pkg] == nil {
			imports[pkg], prodImports[pkg] = map[string]bool{}, map[string]bool{}
		}
		for _, s := range f.Imports {
			p, _ := strconv.Unquote(s.Path.Value)
			if strings.HasPrefix(p, prefix) {
				imports[pkg][strings.TrimPrefix(p, prefix)] = true
				if !strings.HasSuffix(path, "_test.go") {
					prodImports[pkg][strings.TrimPrefix(p, prefix)] = true
				}
			}
		}
		return nil
	})
	if e != nil {
		t.Fatal(e)
	}
	infra := func(p string) bool {
		return p == "audio/core" || strings.HasPrefix(p, "audio/core/") || p == "audio/server" || p == "media/audiotranscode" || strings.HasPrefix(p, "media/audiotranscode/")
	}
	media := map[string]bool{"audiobooks": true, "podcasts": true, "music": true}
	for p, deps := range imports {
		if deps["audio/core"] && !infra(p) {
			media[p] = true
		}
	}
	for m := range media {
		if imports[m] == nil {
			t.Errorf("media module %s not found", m)
		}
	}
	for _, v := range importViolations(prodImports, media, infra) {
		t.Error(v)
	}
}

// importViolations checks the transitive closure, so a shared helper package
// cannot carry one media module into another.
func importViolations(imports map[string]map[string]bool, media map[string]bool, infra func(string) bool) (out []string) {
	reach := func(p string) map[string]bool {
		seen := map[string]bool{}
		stack := []string{p}
		for len(stack) > 0 {
			n := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for d := range imports[n] {
				if !seen[d] {
					seen[d] = true
					stack = append(stack, d)
				}
			}
		}
		return seen
	}
	for p := range imports {
		for d := range reach(p) {
			switch {
			case media[p] && media[d] && d != p:
				out = append(out, fmt.Sprintf("media module %s depends on media module %s", p, d))
			case infra(p) && p != "audio/server" && (media[d] || d == "audio/server"):
				out = append(out, fmt.Sprintf("%s depends on %s; core must not depend on modules", p, d))
			case media[p] && d == "audio/server":
				out = append(out, fmt.Sprintf("media module %s depends on the composition root", p))
			}
		}
	}
	return out
}

func TestImportViolationsAreTransitive(t *testing.T) {
	g := map[string]map[string]bool{
		"music":   {"core": true, "helper": true},
		"helper":  {"podcast": true},
		"podcast": {"core": true},
		"core":    {"catalog": true},
	}
	media := map[string]bool{"music": true, "podcast": true}
	infra := func(p string) bool { return p == "core" }
	if v := importViolations(g, media, infra); len(v) != 1 || !strings.Contains(v[0], "music depends on media module podcast") {
		t.Fatalf("%v", v)
	}
	g["core"]["helper"] = true
	if v := importViolations(g, media, infra); len(v) != 2 {
		t.Fatalf("core reaching a module through a helper not reported: %v", v)
	}
}
