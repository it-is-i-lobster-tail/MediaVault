package db

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestWritesGoThroughTx: every write of the server's code takes the writer
// gate, because it runs in Tx. Read from the source (core and video, outside core/db
// and the generated query packages, tests excluded):
//
//   - nothing begins a transaction itself (BeginTx, Begin);
//   - Exec and ExecContext are called only on a transaction (a *sql.Tx
//     parameter or variable, or the transaction a Tx callback is given);
//   - a generated query that writes (INSERT, UPDATE, DELETE, REPLACE) is
//     called only on Queries bound to a transaction (WithTx, or a
//     parameter or a field that is never set from New), never on the
//     Queries a package keeps on the pool;
//   - Query, QueryRow, Prepare (and their Context forms) with writing SQL
//     (a string literal or a package constant: INSERT ... RETURNING, say)
//     are called only on a transaction;
//   - no db.Tx or db.TryTx, and no function or method of the package that
//     calls one, is called inside a Tx callback: the gate is not
//     re-entrant, so that is a deadlock.
//
// It reads names, not types, so it follows the way the packages are
// written: a Queries made from the pool is a struct field or variable set
// from <pkg>db.New.
func TestWritesGoThroughTx(t *testing.T) {
	// The repository root: the packages on this database live in core and
	// video; the audio side has its own database layer.
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	writes := generatedWrites(t, root)
	if len(writes) < 20 {
		t.Fatalf("found only %d writing queries in the generated packages: %v", len(writes), writes)
	}
	// Known uses that are no write to the server's database.
	allowed := map[string][]string{
		"video/internal/backup/backup.go": {
			// VACUUM INTO writes the backup file; on the database it is a read.
			"VACUUM INTO",
			// A Postgres backup sets the journal mode of its own new file,
			// which no other connection has open.
			"PRAGMA journal_mode = DELETE",
		},
	}
	files := 0
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(dir string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, dir)
		rel = filepath.ToSlash(rel)
		switch {
		case strings.HasPrefix(d.Name(), ".") && rel != ".", rel == "core/db", rel == "video/clients", rel == "video/deploy":
			return filepath.SkipDir
		case rel != "." && !strings.Contains(rel, "/") && rel != "core" && rel != "video":
			return filepath.SkipDir
		}
		// One package's files together: a struct is set in one file and
		// used in another.
		ents, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		var pkg []*ast.File
		for _, e := range ents {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			src, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				return err
			}
			if generated(src) {
				continue
			}
			f, err := parser.ParseFile(fset, filepath.Join(dir, name), src, 0)
			if err != nil {
				return err
			}
			pkg = append(pkg, f)
		}
		files += len(pkg)
		for _, v := range writeViolations(pkg, writes) {
			pos := fset.Position(v.pos)
			frel, _ := filepath.Rel(root, pos.Filename)
			frel = filepath.ToSlash(frel)
			if slices.ContainsFunc(allowed[frel], func(a string) bool { return strings.Contains(v.text, a) }) {
				continue
			}
			t.Errorf("%s:%d: %s", frel, pos.Line, v.why)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 50 {
		t.Fatalf("read only %d files", files)
	}
}

// TestWritesGoThroughTxCatches: the checker finds each way around the gate.
func TestWritesGoThroughTxCatches(t *testing.T) {
	src := `package p
type Store struct{ db *sql.DB; q *xdb.Queries }
type Writer struct{ q *xdb.Queries }
func New(d *sql.DB) *Store { return &Store{db: d, q: xdb.New(d)} }
func (s *Store) begin(ctx context.Context) { s.db.BeginTx(ctx, nil) }
func (s *Store) exec(ctx context.Context) { s.db.ExecContext(ctx, "UPDATE t SET a = 1") }
func (s *Store) poolWrite(ctx context.Context) { s.q.InsertThing(ctx) }
func (s *Store) newWrite(ctx context.Context) { q := xdb.New(s.db); q.InsertThing(ctx) }
func (s *Store) ok(ctx context.Context) error {
	s.q.GetThing(ctx)
	return db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		tx.ExecContext(ctx, "DELETE FROM t")
		s.q.WithTx(tx).InsertThing(ctx)
		q := s.q.WithTx(tx)
		q.InsertThing(ctx)
		w := &Writer{q: q}
		w.q.InsertThing(ctx)
		return nil
	})
}
func (w *Writer) ok(ctx context.Context) { w.q.InsertThing(ctx) }
func helper(ctx context.Context, q *xdb.Queries) { q.InsertThing(ctx) }
const insertSQL = "INSERT INTO t (a) VALUES (1) RETURNING a"
func (s *Store) queryWrite(ctx context.Context) { s.db.QueryRowContext(ctx, "UPDATE t SET a = 2 RETURNING a") }
func (s *Store) prepareWrite(ctx context.Context) { s.db.PrepareContext(ctx, "DELETE FROM t") }
func (s *Store) constWrite(ctx context.Context) { s.db.QueryContext(ctx, insertSQL) }
func (s *Store) reads(ctx context.Context) error {
	s.db.QueryRowContext(ctx, "SELECT a FROM t")
	s.db.QueryContext(ctx, "-- UPDATE in a comment only\nSELECT a FROM t")
	return db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		tx.QueryRowContext(ctx, insertSQL)
		return nil
	})
}
func (s *Store) write(ctx context.Context) error {
	return db.Tx(ctx, s.db, func(tx *sql.Tx) error { return nil })
}
func (s *Store) nested(ctx context.Context) error {
	return db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		db.TryTx(ctx, s.db, 0, func(*sql.Tx) error { return nil })
		return s.write(ctx)
	})
}
func (s *Store) sequential(ctx context.Context) error {
	if err := s.write(ctx); err != nil {
		return err
	}
	return db.Tx(ctx, s.db, func(tx *sql.Tx) error { return nil })
}
`
	f, err := parser.ParseFile(token.NewFileSet(), "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, v := range writeViolations([]*ast.File{f}, map[string]bool{"InsertThing": true}) {
		got = append(got, v.why)
	}
	want := []string{"begins a transaction", "ExecContext on", "InsertThing on", "InsertThing on",
		"QueryRowContext with writing SQL on", "PrepareContext with writing SQL on", "QueryContext with writing SQL on",
		"db.TryTx inside a Tx callback", "s.write inside a Tx callback"}
	if len(got) != len(want) {
		t.Fatalf("violations %q, want %d like %q", got, len(want), want)
	}
	for i := range want {
		if !strings.Contains(got[i], want[i]) {
			t.Errorf("violation %d = %q, want %q", i, got[i], want[i])
		}
	}
}

var generatedHeader = regexp.MustCompile(`(?m)^// Code generated .* DO NOT EDIT\.$`)

func generated(src []byte) bool { return generatedHeader.Match(src) }

var writeSQL = regexp.MustCompile(`(?i)\b(INSERT|UPDATE|DELETE|REPLACE)\b`)

// generatedWrites lists the methods of the sqlc packages whose SQL writes.
func generatedWrites(t *testing.T, root string) map[string]bool {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(root, "core", "*", "*db", "*.sql.go"))
	more, err2 := filepath.Glob(filepath.Join(root, "video", "internal", "*", "*db", "*.sql.go"))
	paths = append(paths, more...)
	if err == nil {
		err = err2
	}
	if err != nil || len(paths) == 0 {
		t.Fatalf("no generated query files: %v", err)
	}
	out := map[string]bool{}
	for _, p := range paths {
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		consts := map[string]string{}
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.CONST {
				continue
			}
			for _, s := range g.Specs {
				vs := s.(*ast.ValueSpec)
				for i, n := range vs.Names {
					if i < len(vs.Values) {
						if lit, ok := vs.Values[i].(*ast.BasicLit); ok {
							if v, err := strconv.Unquote(lit.Value); err == nil {
								consts[n.Name] = v
							}
						}
					}
				}
			}
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok {
					if q, ok := consts[id.Name]; ok && writeSQL.MatchString(stripSQLComments(q)) {
						out[fn.Name.Name] = true
					}
				}
				return true
			})
		}
	}
	return out
}

func stripSQLComments(q string) string {
	var b strings.Builder
	for line := range strings.SplitSeq(q, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			b.WriteString(line + "\n")
		}
	}
	return b.String()
}

type writeViolation struct {
	pos  token.Pos
	why  string
	text string // the call's string arguments
}

// writeViolations finds the writes of a package's files that do not go
// through Tx.
func writeViolations(files []*ast.File, writes map[string]bool) []writeViolation {
	// Struct fields set from a <pkg>db.New call hold Queries on the pool,
	// by struct type name and field; fieldTypes are the declared types of
	// struct fields.
	pool := map[string]bool{} // "Type.field"
	poolField := map[string]bool{}
	fieldTypes := map[string]string{} // "Type.field" -> type
	var out []writeViolation
	inspect := func(fn func(ast.Node) bool) {
		for _, f := range files {
			ast.Inspect(f, fn)
		}
	}
	// Package-level string constants, for SQL passed by name.
	consts := map[string]string{}
	for _, d := range decls(files) {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, sp := range g.Specs {
			vs := sp.(*ast.ValueSpec)
			for i, n := range vs.Names {
				if i < len(vs.Values) {
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if v, err := strconv.Unquote(lit.Value); err == nil {
							consts[n.Name] = v
						}
					}
				}
			}
		}
	}
	// txFuncs are the package's functions and methods (by name) that call
	// db.Tx or db.TryTx: calling one inside a Tx callback nests the gate.
	txFuncs := map[string]bool{}
	for _, d := range decls(files) {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && isDBTx(call) {
				txFuncs[fn.Name.Name] = true
			}
			return true
		})
	}
	// txCallback reports whether call opens a Tx and passes it a callback:
	// db.Tx, db.TryTx, or one of the package's wrappers around them.
	txCallback := func(call *ast.CallExpr) bool {
		if isDBTx(call) {
			return true
		}
		return txFuncs[calleeName(call)] && hasFuncLit(call)
	}
	inspect(func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok {
			return true
		}
		if st, ok := ts.Type.(*ast.StructType); ok {
			for _, fld := range st.Fields.List {
				for _, nm := range fld.Names {
					fieldTypes[ts.Name.Name+"."+nm.Name] = exprString(fld.Type)
				}
			}
		}
		return true
	})
	inspect(func(n ast.Node) bool {
		cl, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		typ := typeName(cl.Type)
		for _, e := range cl.Elts {
			kv, ok := e.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			if k, ok := kv.Key.(*ast.Ident); ok && isQueriesNew(kv.Value) {
				pool[typ+"."+k.Name] = true
				poolField[k.Name] = true
			}
		}
		return true
	})
	inspect(func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != len(as.Rhs) {
			return true
		}
		for i, l := range as.Lhs {
			if sel, ok := l.(*ast.SelectorExpr); ok && isQueriesNew(as.Rhs[i]) {
				poolField[sel.Sel.Name] = true
				pool["?."+sel.Sel.Name] = true
			}
		}
		return true
	})

	for _, d := range decls(files) {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		// Names declared in the function and its closures: their type
		// (parameters) or what they were set from (:=). Shadowing is not
		// followed; the packages do not reuse these names for other things.
		types := map[string]ast.Expr{}
		inits := map[string]ast.Expr{}
		addFields := func(fl *ast.FieldList) {
			if fl == nil {
				return
			}
			for _, fld := range fl.List {
				for _, n := range fld.Names {
					types[n.Name] = fld.Type
				}
			}
		}
		addFields(fn.Recv)
		addFields(fn.Type.Params)
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncLit:
				addFields(n.Type.Params)
			case *ast.AssignStmt:
				if n.Tok == token.DEFINE && len(n.Lhs) == len(n.Rhs) {
					for i, l := range n.Lhs {
						if id, ok := l.(*ast.Ident); ok {
							inits[id.Name] = n.Rhs[i]
						}
					}
				}
			case *ast.ValueSpec:
				for i, id := range n.Names {
					if n.Type != nil {
						types[id.Name] = n.Type
					}
					if i < len(n.Values) {
						inits[id.Name] = n.Values[i]
					}
				}
			}
			return true
		})
		// typeOf is the type name of identifier x: declared, or of the
		// composite literal it was set from.
		typeOf := func(x ast.Expr) string {
			id, ok := x.(*ast.Ident)
			if !ok {
				return "?"
			}
			if typ, ok := types[id.Name]; ok {
				return typeName(typ)
			}
			if init, ok := inits[id.Name]; ok {
				if u, ok := init.(*ast.UnaryExpr); ok {
					init = u.X
				}
				if cl, ok := init.(*ast.CompositeLit); ok {
					return typeName(cl.Type)
				}
			}
			return "?"
		}
		isTx := func(e ast.Expr) bool {
			switch e := e.(type) {
			case *ast.Ident:
				if typ, ok := types[e.Name]; ok {
					return exprString(typ) == "*sql.Tx"
				}
			case *ast.SelectorExpr:
				return fieldTypes[typeOf(e.X)+"."+e.Sel.Name] == "*sql.Tx"
			}
			return false
		}
		// poolQueries reports whether e is Queries on the pool.
		poolQueries := func(e ast.Expr) bool {
			switch e := e.(type) {
			case *ast.CallExpr:
				return isQueriesNew(e)
			case *ast.Ident:
				if init, ok := inits[e.Name]; ok {
					return isQueriesNew(init) || poolSelector(init, typeOf, pool, poolField)
				}
				return false
			case *ast.SelectorExpr:
				return poolSelector(e, typeOf, pool, poolField)
			}
			return false
		}
		// Calls lexically inside a Tx callback must not open another Tx.
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !txCallback(call) {
				return true
			}
			for _, a := range call.Args {
				lit, ok := a.(*ast.FuncLit)
				if !ok {
					continue
				}
				ast.Inspect(lit.Body, func(n ast.Node) bool {
					inner, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					if isDBTx(inner) || txFuncs[calleeName(inner)] {
						out = append(out, writeViolation{pos: inner.Pos(), text: stringArgs(inner),
							why: exprString(inner.Fun) + " inside a Tx callback: the writer gate is not re-entrant (deadlock)"})
						return false // its own callback is reported with it
					}
					return true
				})
			}
			return true
		})
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			v := writeViolation{pos: call.Pos(), text: stringArgs(call)}
			switch name := sel.Sel.Name; {
			case name == "BeginTx" || name == "Begin":
				v.why = "begins a transaction itself: write in db.Tx"
			case name == "Exec" || name == "ExecContext":
				if !isTx(sel.X) {
					v.why = name + " on " + exprString(sel.X) + ", not a transaction: write in db.Tx"
				}
			case queryCalls[name]:
				if !isTx(sel.X) && writeSQL.MatchString(stripSQLComments(sqlArgs(call, consts))) {
					v.why = name + " with writing SQL on " + exprString(sel.X) + ", not a transaction: write in db.Tx"
				}
			case writes[name]:
				if poolQueries(sel.X) {
					v.why = name + " on " + exprString(sel.X) + ", Queries on the pool: write in db.Tx with WithTx"
				}
			}
			if v.why != "" {
				out = append(out, v)
			}
			return true
		})
	}
	return out
}

// queryCalls are the database/sql calls that take SQL but are not Exec.
var queryCalls = map[string]bool{
	"Query": true, "QueryContext": true, "QueryRow": true, "QueryRowContext": true,
	"Prepare": true, "PrepareContext": true,
}

// isDBTx reports whether call is db.Tx or db.TryTx.
func isDBTx(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || (sel.Sel.Name != "Tx" && sel.Sel.Name != "TryTx") {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "db"
}

// calleeName is the called function's or method's name.
func calleeName(call *ast.CallExpr) string {
	switch f := call.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

func hasFuncLit(call *ast.CallExpr) bool {
	for _, a := range call.Args {
		if _, ok := a.(*ast.FuncLit); ok {
			return true
		}
	}
	return false
}

// sqlArgs is the call's string literal arguments and the values of the
// package constants it passes.
func sqlArgs(call *ast.CallExpr, consts map[string]string) string {
	var b strings.Builder
	for _, a := range call.Args {
		switch a := a.(type) {
		case *ast.BasicLit:
			if a.Kind == token.STRING {
				if v, err := strconv.Unquote(a.Value); err == nil {
					b.WriteString(v + "\n")
				}
			}
		case *ast.Ident:
			if v, ok := consts[a.Name]; ok {
				b.WriteString(v + "\n")
			}
		}
	}
	return b.String()
}

// poolSelector reports whether e is x.f naming a pool Queries field, by
// x's type where known (any field of that name otherwise).
func poolSelector(e ast.Expr, typeOf func(ast.Expr) string, pool, poolField map[string]bool) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || !poolField[sel.Sel.Name] {
		return false
	}
	if pool["?."+sel.Sel.Name] {
		return true
	}
	if typ := typeOf(sel.X); typ != "?" {
		return pool[typ+"."+sel.Sel.Name]
	}
	return true
}

func decls(files []*ast.File) []ast.Decl {
	var out []ast.Decl
	for _, f := range files {
		out = append(out, f.Decls...)
	}
	return out
}

// isQueriesNew reports whether e is a call of New from a generated query
// package (authdb.New, librarydb.New, ...).
func isQueriesNew(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "New" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && strings.HasSuffix(pkg.Name, "db") && pkg.Name != "db"
}

func typeName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.StarExpr:
		return typeName(e.X)
	case *ast.UnaryExpr:
		return typeName(e.X)
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return "?"
}

func exprString(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.StarExpr:
		return "*" + exprString(e.X)
	case *ast.SelectorExpr:
		return exprString(e.X) + "." + e.Sel.Name
	case *ast.CallExpr:
		return exprString(e.Fun) + "(...)"
	case *ast.UnaryExpr:
		return e.Op.String() + exprString(e.X)
	}
	return "?"
}

func stringArgs(call *ast.CallExpr) string {
	var b strings.Builder
	for _, a := range call.Args {
		if lit, ok := a.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			b.WriteString(lit.Value)
		}
	}
	return b.String()
}
