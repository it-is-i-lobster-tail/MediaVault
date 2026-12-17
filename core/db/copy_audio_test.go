package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"unicode"
)

// A SQLite database with music, audiobook and podcast rows copies into a
// fresh SQLite database whole: the trigger-fed search tables are rebuilt,
// music_search keeps its rowids, and the change feeds' counters come over.
func TestCopyCarriesAudioTables(t *testing.T) {
	ctx := context.Background()
	src, err := Open(ctx, filepath.Join(t.TempDir(), "src.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	for _, q := range []string{
		`INSERT INTO audio_libraries VALUES('demo')`,
		`INSERT INTO books(id,library_id,title,author,narrator,series) VALUES('b1','demo','Walden','Thoreau','','')`,
		`INSERT INTO music_search(rowid,kind,id,name,extra) VALUES(7,'track','t1','Blue','')`,
		`INSERT INTO music_search_rows VALUES('track','t1',7)`,
		`UPDATE music_feed SET pruned_through = 5`,
	} {
		if _, err := src.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	dst, err := Open(ctx, filepath.Join(t.TempDir(), "dst.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := Copy(ctx, src, SQLite, dst); err != nil {
		t.Fatal(err)
	}
	var book string
	var row, pruned int64
	if err := dst.QueryRowContext(ctx, `SELECT id FROM book_search WHERE book_search MATCH 'walden'`).Scan(&book); err != nil || book != "b1" {
		t.Errorf("book search after the copy: %q, %v", book, err)
	}
	if err := dst.QueryRowContext(ctx, `SELECT rowid FROM music_search WHERE music_search MATCH 'blue'`).Scan(&row); err != nil || row != 7 {
		t.Errorf("music search rowid after the copy: %d, %v", row, err)
	}
	if err := dst.QueryRowContext(ctx, `SELECT pruned_through FROM music_feed`).Scan(&pruned); err != nil || pruned != 5 {
		t.Errorf("music feed after the copy: %d, %v", pruned, err)
	}
}

// The audio rows go from SQLite into Postgres and back into SQLite: the
// search tables are rebuilt on each side (triggers on Postgres compute the
// terms; the SQLite copy gets its rowid map afresh) and the change log
// continues after the copied numbers.
func TestCopyCarriesAudioTablesThroughPostgres(t *testing.T) {
	if TestPostgresURL() == "" {
		t.Skip(TestPostgresEnv + " not set: no Postgres to test against")
	}
	ctx := context.Background()
	src, err := Open(ctx, filepath.Join(t.TempDir(), "src.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	for _, q := range []string{
		`INSERT INTO audio_libraries VALUES('demo')`,
		`INSERT INTO books(id,library_id,title,author,narrator,series) VALUES('b1','demo','Walden','Thoreau','','')`,
		`INSERT INTO podcast_shows(id,source,library,title,publisher) VALUES('s1','src','demo','Évening Radio','Someone')`,
		`INSERT INTO music_search(rowid,kind,id,name,extra) VALUES(7,'track','t1','Blue Train','')`,
		`INSERT INTO music_search_rows VALUES('track','t1',7)`,
		`INSERT INTO book_changes(seq,library_id,account_id,kind,item_id,at_ns) VALUES(41,'demo','','book','b1',1)`,
		`UPDATE music_feed SET pruned_through = 5`,
	} {
		if _, err := src.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	pg, err := OpenTestPostgres(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	if _, err := Copy(ctx, src, SQLite, pg); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ q, tsq, want string }{
		{`SELECT id FROM book_search WHERE terms @@ CAST(? AS tsquery)`, `'walden'`, "b1"},
		{`SELECT id FROM podcast_search WHERE terms @@ CAST(? AS tsquery)`, `'evening' <-> 'rad':*`, "s1"},
		{`SELECT id FROM music_search WHERE kind = 'track' AND terms @@ CAST(? AS tsquery)`, `'blue' <-> 'tr':*`, "t1"},
	} {
		var got string
		if err := pg.QueryRowContext(ctx, c.q, c.tsq).Scan(&got); err != nil || got != c.want {
			t.Errorf("on Postgres, %s with %s: %q, %v", c.q, c.tsq, got, err)
		}
	}
	var seq, pruned, rows int64
	if err := Tx(ctx, pg, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `INSERT INTO book_changes(library_id,account_id,kind,item_id,at_ns) VALUES('demo','','book','b1',2) RETURNING seq`).Scan(&seq)
	}); err != nil || seq != 42 {
		t.Errorf("the change log continued at %d, %v; want 42", seq, err)
	}

	back, err := Open(ctx, filepath.Join(t.TempDir(), "back.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	if err := Snapshot(ctx, pg, func(tx *sql.Tx) error { _, err := Copy(ctx, tx, Postgres, back); return err }); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := back.QueryRowContext(ctx, `SELECT id FROM book_search WHERE book_search MATCH 'walden'`).Scan(&id); err != nil || id != "b1" {
		t.Errorf("book search after the copy back: %q, %v", id, err)
	}
	if err := back.QueryRowContext(ctx, `SELECT r.id FROM music_search s JOIN music_search_rows r ON r.row = s.rowid WHERE music_search MATCH 'blue'`).Scan(&id); err != nil || id != "t1" {
		t.Errorf("music search and its row map after the copy back: %q, %v", id, err)
	}
	if err := back.QueryRowContext(ctx, `SELECT pruned_through, (SELECT COUNT(*) FROM book_changes) FROM music_feed`).Scan(&pruned, &rows); err != nil || pruned != 5 || rows != 2 {
		t.Errorf("after the copy back: pruned_through %d, %d change rows, %v", pruned, rows, err)
	}
}

// The search words Postgres makes in SQL (mv_search_fold) are the ones Go
// makes for the queries (SearchWord): every letter the fold table knows,
// in both cases.
func TestPostgresSearchFoldMatchesGo(t *testing.T) {
	if TestPostgresURL() == "" {
		t.Skip(TestPostgresEnv + " not set: no Postgres to test against")
	}
	ctx := context.Background()
	pg, err := OpenTestPostgres(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	var all []rune
	for r := range searchFold {
		all = append(all, r, unicode.ToUpper(r))
	}
	all = append(all, []rune("AZaz09ßæÆЖжΣσ")...)
	for _, r := range all {
		in := "x" + string(r) + "y"
		var got string
		if err := pg.QueryRowContext(ctx, `SELECT mv_search_fold(?)`, in).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if want := SearchWord(in); got != want {
			t.Errorf("mv_search_fold(%q) = %q, Go makes %q", in, got, want)
		}
	}
	var vec string
	if err := pg.QueryRowContext(ctx, `SELECT CAST(mv_search_vector(?) AS text)`, "Café-Zürich, 2nd  time").Scan(&vec); err != nil || vec != `'2nd':3 'cafe':1 'time':4 'zurich':2` {
		t.Errorf("mv_search_vector = %q, %v", vec, err)
	}
}
