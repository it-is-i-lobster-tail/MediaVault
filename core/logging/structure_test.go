package logging

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// slogUses walks every non-test Go file outside core/logging and returns
// "file:line slog.Name" for each use of a log/slog package-level function
// in banned, found by import path so that an import alias does not hide it.
// Files of package main are skipped when mainOK: a main is where a process
// chooses its logger.
func slogUses(t *testing.T, banned map[string]bool, mainOK bool) []string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	here, _ := filepath.Abs(".")
	var hits []string
	files := 0
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules" || d.Name() == "testdata" || path == here) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		files++
		if mainOK && f.Name.Name == "main" {
			return nil
		}
		names := map[string]bool{} // local names of log/slog
		for _, im := range f.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			if p != "log/slog" {
				continue
			}
			n := "slog"
			if im.Name != nil {
				n = im.Name.Name
			}
			names[n] = true
		}
		if len(names) == 0 {
			return nil
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			id, ok := sel.X.(*ast.Ident)
			if !ok || !names[id.Name] || id.Obj != nil || !banned[sel.Sel.Name] {
				return true
			}
			rel, _ := filepath.Rel(root, path)
			hits = append(hits, filepath.ToSlash(rel)+":"+strconv.Itoa(fset.Position(sel.Pos()).Line)+" slog."+sel.Sel.Name)
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 100 {
		t.Fatalf("checked only %d files: wrong root?", files)
	}
	sort.Strings(hits)
	return hits
}

// TestNoOtherHandlers: TestOneConstructor reads for "slog.New(", which an
// import alias or a bare handler passes. This finds the calls by import
// path: no package makes a logger or a handler, or sets the default logger,
// except a main (SetDefault) and this package.
func TestNoOtherHandlers(t *testing.T) {
	for _, h := range slogUses(t, map[string]bool{"New": true, "NewJSONHandler": true, "NewTextHandler": true}, false) {
		t.Errorf("%s: make loggers with core/logging", h)
	}
	for _, h := range slogUses(t, map[string]bool{"SetDefault": true}, true) {
		t.Errorf("%s: only a main sets the default logger", h)
	}
}

// TestNoPackageLevelLogging: slog.Info and its kin write through the
// default logger, whose lines (before a main sets it) have neither service
// nor version and go to stderr as plain text.
func TestNoPackageLevelLogging(t *testing.T) {
	banned := map[string]bool{"Debug": true, "Info": true, "Warn": true, "Error": true, "Log": true, "LogAttrs": true,
		"DebugContext": true, "InfoContext": true, "WarnContext": true, "ErrorContext": true}
	for _, h := range slogUses(t, banned, true) {
		t.Errorf("%s: log through the logger the package was given", h)
	}
}
