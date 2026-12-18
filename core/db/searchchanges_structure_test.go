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

// searchTables are the tables whose rows make the in-memory search
// indexes' documents (shared/search/feed): what each product's feed
// source reads.
var searchTables = []string{
	// video
	"libraries", "items", "people", "item_people",
	// music
	"music_tracks", "music_albums", "music_artists", "music_genres", "music_track_artists", "music_track_genres",
	"music_artist_stats", "music_genre_stats",
	// audiobooks
	"books",
	// podcasts
	"podcast_shows", "podcast_episodes",
}

// searchWriteExempt are the functions that write a search table without
// recording a search change, each with the reason that is safe. The key is
// "<file from the repository root>:<function>".
var searchWriteExempt = map[string]string{
	// Music's import and track link compare a snapshot of the library's
	// album, artist and genre documents before and after their writes, and
	// record the tracks they changed by fingerprint, in their own
	// transaction (importManifest, link: searchRecorder).
	"music/import.go:writePlan":          "importManifest records what it changed",
	"music/import.go:refreshAlbums":      "importManifest and link record the snapshot's changes",
	"music/import.go:refreshArtistStats": "importManifest and link record the snapshot's changes",
	"music/admin.go:mergeTrack":          "link records both tracks and the snapshot's changes",
	// Video writes that change nothing a document holds.
	"video/internal/library/libraries.go:CreateLibrary": "a new library holds no items",
	"video/internal/library/scanner.go:SetItemScanKey":  "scan_key is not searched",
	"video/internal/library/writer.go:RecomputeLibrary": "runtimes and child counts are not searched",
	"video/internal/library/writer.go:RecomputeItems":   "runtimes and child counts are not searched",
}

// TestSearchWritesRecordChanges: the change-feed rule ("a write that
// changes searchable text records a change in the same transaction"),
// read from the source. Every function of the products' code (tests and
// generated code excluded) that writes one of searchTables (SQL in a
// string literal or a package constant, or a generated query whose SQL
// does) must record a search change itself: call db.RecordSearchChange,
// or a function or method of its package that does (directly or through
// another such function). Otherwise it is listed in searchWriteExempt
// with the reason.
//
// It is a guard, not a proof: it reads names, so it cannot tell whether
// the right documents are recorded, only that a new write to a search
// table is either next to the recording or explained. Whether the index
// equals the database after each product's writes is tested by each
// product (a restart's fresh build gives the same results).
func TestSearchWritesRecordChanges(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	writes := generatedSearchWrites(t, root)
	if len(writes) < 5 {
		t.Fatalf("found only %d generated queries writing search tables: %v", len(writes), writes)
	}
	used := map[string]bool{}
	files := 0
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(dir string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, dir)
		rel = filepath.ToSlash(rel)
		switch {
		case strings.HasPrefix(d.Name(), ".") && rel != ".", d.Name() == "node_modules", rel == "video/clients", rel == "video/deploy", rel == "webApp":
			return filepath.SkipDir
		}
		pkg, err := parsePackage(fset, dir)
		if err != nil {
			return err
		}
		files += len(pkg)
		// Generated queries are called by name, so only in the packages
		// that import a query package: elsewhere the same names are other
		// methods (the API calls the library's UpdateLibrary).
		gen := map[string]bool{}
		if importsQueries(pkg) {
			gen = writes
		}
		for _, v := range searchWriteViolations(pkg, gen) {
			pos := fset.Position(v.pos)
			frel, _ := filepath.Rel(root, pos.Filename)
			key := filepath.ToSlash(frel) + ":" + v.fn
			if _, ok := searchWriteExempt[key]; ok {
				used[key] = true
				continue
			}
			t.Errorf("%s:%d: %s", filepath.ToSlash(frel), pos.Line, v.why)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 100 {
		t.Fatalf("read only %d files", files)
	}
	for k := range searchWriteExempt {
		if !used[k] {
			t.Errorf("searchWriteExempt lists %s, which writes no search table without recording: remove it", k)
		}
	}
}

// TestSearchWritesRecordChangesCatches: the checker finds a write to a
// search table that records nothing, and accepts one that does, directly
// or through a helper.
func TestSearchWritesRecordChangesCatches(t *testing.T) {
	src := `package p
const insertBook = "INSERT INTO books(id) VALUES(?)"
func record(ctx context.Context, tx *sql.Tx, id string) error { return db.RecordSearchChange(ctx, tx, "audiobooks", "book", id) }
func recordAll(ctx context.Context, tx *sql.Tx) error { return record(ctx, tx, "x") }
func bad(ctx context.Context, tx *sql.Tx) { tx.ExecContext(ctx, "UPDATE books SET title=? WHERE id=?", "t", "b") }
func badConst(ctx context.Context, tx *sql.Tx) { tx.ExecContext(ctx, insertBook, "b") }
func badGen(ctx context.Context, q *xdb.Queries) { q.InsertItem(ctx) }
func badClosure(ctx context.Context, tx *sql.Tx) error {
	return db.Tx(ctx, nil, func(tx *sql.Tx) error { _, e := tx.ExecContext(ctx, "DELETE FROM items WHERE id=?", 1); return e })
}
func good(ctx context.Context, tx *sql.Tx) error {
	tx.ExecContext(ctx, "UPDATE books SET title=? WHERE id=?", "t", "b")
	return record(ctx, tx, "b")
}
func goodIndirect(ctx context.Context, tx *sql.Tx) error {
	tx.ExecContext(ctx, insertBook, "b")
	return recordAll(ctx, tx)
}
func other(ctx context.Context, tx *sql.Tx) { tx.ExecContext(ctx, "UPDATE booksellers SET a=1"); tx.QueryContext(ctx, "SELECT * FROM books") }
`
	f, err := parser.ParseFile(token.NewFileSet(), "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, v := range searchWriteViolations([]*ast.File{f}, map[string]bool{"InsertItem": true}) {
		got = append(got, v.fn)
	}
	if want := []string{"bad", "badConst", "badGen", "badClosure"}; !slices.Equal(got, want) {
		t.Errorf("violations in %q, want %q", got, want)
	}
}

// searchWriteSQL matches SQL that writes one of searchTables.
var searchWriteSQL = regexp.MustCompile(`(?i)\b(INSERT\s+INTO|UPDATE|DELETE\s+FROM|REPLACE\s+INTO)\s+"?(` + strings.Join(searchTables, "|") + `)"?(\s|\(|$)`)

// parsePackage parses dir's Go files, tests and generated files left out.
func parsePackage(fset *token.FileSet, dir string) ([]*ast.File, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var pkg []*ast.File
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		if generated(src) {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), src, 0)
		if err != nil {
			return nil, err
		}
		pkg = append(pkg, f)
	}
	return pkg, nil
}

// importsQueries reports whether a file of pkg imports a generated query
// package (video/internal/<pkg>/<pkg>db).
func importsQueries(pkg []*ast.File) bool {
	for _, f := range pkg {
		for _, im := range f.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			if strings.Contains(p, "/video/internal/") && strings.HasSuffix(p, "db") {
				return true
			}
		}
	}
	return false
}

// generatedSearchWrites lists the methods of the sqlc packages whose SQL
// writes a search table.
func generatedSearchWrites(t *testing.T, root string) map[string]bool {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(root, "video", "internal", "*", "*db", "*.sql.go"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no generated query files: %v", err)
	}
	out := map[string]bool{}
	for _, p := range paths {
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		consts := stringConsts([]*ast.File{f})
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok {
					if q, ok := consts[id.Name]; ok && searchWriteSQL.MatchString(stripSQLComments(q)) {
						out[fn.Name.Name] = true
					}
				}
				return true
			})
		}
	}
	return out
}

// stringConsts are the package-level string constants of files.
func stringConsts(files []*ast.File) map[string]string {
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
	return consts
}

type searchWriteViolation struct {
	pos token.Pos
	fn  string // the top-level function or method
	why string
}

// searchWriteViolations finds the package's functions that write a search
// table and record no search change, one per function.
func searchWriteViolations(files []*ast.File, writes map[string]bool) []searchWriteViolation {
	consts := stringConsts(files)
	// recorders are the package's functions and methods (by name) that
	// record a search change, directly or through another recorder.
	recorders := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for _, d := range decls(files) {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil || recorders[fn.Name.Name] {
				continue
			}
			if callsRecorder(fn.Body, recorders) {
				recorders[fn.Name.Name] = true
				changed = true
			}
		}
	}
	var out []searchWriteViolation
	for _, d := range decls(files) {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil || recorders[fn.Name.Name] {
			continue
		}
		var first token.Pos
		var why string
		// Every string in the body counts, not only call arguments: SQL is
		// also kept in slices and variables before it is run.
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if first.IsValid() {
				return false
			}
			var text string
			switch n := n.(type) {
			case *ast.CallExpr:
				if name := calleeName(n); writes[name] {
					first, why = n.Pos(), name+" writes a search table"
				}
				return true
			case *ast.BasicLit:
				if n.Kind == token.STRING {
					text, _ = strconv.Unquote(n.Value)
				}
			case *ast.Ident:
				text = consts[n.Name]
			}
			if text != "" && searchWriteSQL.MatchString(stripSQLComments(text)) {
				first, why = n.Pos(), "SQL that writes a search table"
			}
			return true
		})
		if first.IsValid() {
			out = append(out, searchWriteViolation{pos: first, fn: fn.Name.Name,
				why: fn.Name.Name + ": " + why + " and records no search change (db.RecordSearchChange in the same transaction), nor is it in searchWriteExempt"})
		}
	}
	return out
}

// callsRecorder reports whether body calls db.RecordSearchChange or one of
// recorders.
func callsRecorder(body *ast.BlockStmt, recorders map[string]bool) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || found {
			return !found
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "RecordSearchChange" {
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "db" {
				found = true
			}
		}
		if recorders[calleeName(call)] {
			found = true
		}
		return !found
	})
	return found
}
