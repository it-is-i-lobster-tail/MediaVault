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

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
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
			checkScopeConcat(t, set, file)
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

// Follow local aliases of scope ids, including ids extracted by range and
// both results of Scope.Args. The feed's "t-" tag is data, not SQL.
func checkScopeConcat(t *testing.T, set *token.FileSet, file *ast.File) {
	ids := map[*ast.Object]bool{}
	fromScope := func(expr ast.Expr) bool {
		found := false
		ast.Inspect(expr, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CallExpr:
				// A query result is not its bindings. Follow calls that return
				// the ids themselves or format them into a string.
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
					switch sel.Sel.Name {
					case "Single", "Args", "VisibleArgs", "SearchLibraries", "VisibleLibraries", "FeedScopes":
						found = true
					case "Join", "Sprintf", "Sprint", "Quote":
						return true
					}
				}
				return false
			case *ast.SelectorExpr:
				switch x.Sel.Name {
				case "Libraries", "Titles":
					found = true
				}
			case *ast.Ident:
				if ids[x.Obj] {
					found = true
				}
			}
			return !found
		})
		return found
	}
	mark := func(lhs ast.Expr) {
		if id, ok := lhs.(*ast.Ident); ok && id.Obj != nil {
			ids[id.Obj] = true
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for i, rhs := range x.Rhs {
				if fromScope(rhs) {
					if x.Tok == token.ADD_ASSIGN {
						t.Errorf("%s appends a scope value", set.Position(x.Pos()))
					}
					if len(x.Rhs) == 1 {
						for _, lhs := range x.Lhs {
							mark(lhs)
						}
					} else {
						mark(x.Lhs[i])
					}
				}
			}
		case *ast.ValueSpec:
			for i, v := range x.Values {
				if fromScope(v) {
					mark(x.Names[i])
				}
			}
		case *ast.RangeStmt:
			if fromScope(x.X) {
				mark(x.Value)
			}
		case *ast.BinaryExpr:
			if x.Op == token.ADD && fromScope(x) {
				if lit, ok := x.X.(*ast.BasicLit); ok && lit.Value == `"t-"` {
					break
				}
				t.Errorf("%s concatenates a scope value", set.Position(x.Pos()))
			}
		}
		return true
	})
}

func TestScopeBindings(t *testing.T) {
	ctx := t.Context()
	d, err := db.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, tc := range []struct {
		name           string
		a, b           access.Set
		args           int
		library, title bool
	}{
		{"system", access.System, access.System, 0, true, true},
		{"none", access.Set{}, access.Set{}, 0, false, false},
		{"single", access.Set{View: access.Scope{Libraries: []string{"one"}}}, access.Set{View: access.Scope{Libraries: []string{"two"}}}, 1, true, false},
		{"general", access.Set{View: access.Scope{Libraries: []string{"one", "two"}, Titles: []string{"shared"}}}, access.Set{View: access.Scope{Titles: []string{"other"}}}, 2, true, true},
		{"titles", access.Set{View: access.Scope{Titles: []string{"shared"}}}, access.Set{View: access.Scope{Libraries: []string{"two", "three"}}}, 2, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, q := audiocore.Principal{Scope: tc.a}, audiocore.Principal{Scope: tc.b}
			if p.VisibleSQL("lib", "title") != q.VisibleSQL("lib", "title") || len(p.VisibleArgs()) != tc.args {
				t.Fatal("scope fragment or binding count differs within shape")
			}
			pred := p.VisibleAfter(1, "lib", "title")
			query := "SELECT " + pred + ", NOT (" + pred + "), " + p.VisibleAfter(1, "lib", "NULL") + " FROM (SELECT CAST(?1 AS TEXT) lib,CAST('shared' AS TEXT) title) s WHERE CAST(? AS TEXT)='end'"
			for _, lib := range []string{"one", "other"} {
				var visible, hidden, whole bool
				err := d.QueryRowContext(ctx, query, append([]any{lib}, p.VisibleArgs("end")...)...).Scan(&visible, &hidden, &whole)
				if err != nil {
					t.Fatal(err)
				}
				want := tc.library && lib == "one" || tc.a.Unrestricted()
				if whole != want || visible != (want || tc.title) || hidden == visible {
					t.Error("incorrect repeated or negated scope")
				}
			}
		})
	}
}
