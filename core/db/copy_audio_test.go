package db

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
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

// Postgres has no audio tables yet: a copy that would drop a configured
// audio side's rows is refused.
func TestCopyRefusesAudioIntoPostgres(t *testing.T) {
	if TestPostgresURL() == "" {
		t.Skip(TestPostgresEnv + " not set: no Postgres to test against")
	}
	ctx := context.Background()
	src, err := Open(ctx, filepath.Join(t.TempDir(), "src.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if _, err := src.ExecContext(ctx, `INSERT INTO audio_libraries VALUES('demo')`); err != nil {
		t.Fatal(err)
	}
	dsn, drop, err := NewTestPostgresSchema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer drop()
	dst, err := OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := Copy(ctx, src, SQLite, dst); err == nil || !strings.Contains(err.Error(), "music, audiobook or podcast") {
		t.Fatalf("err = %v, want the audio refusal", err)
	}
}
