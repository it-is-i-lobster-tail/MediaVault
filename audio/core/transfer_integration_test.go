//go:build postgres18 && pg_integration

package core_test

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/core/coretest"
	"github.com/it-is-i-lobster-tail/mediavault/audio/pgstore"
	"github.com/it-is-i-lobster-tail/mediavault/audio/server"
)

func transferTarget(t *testing.T, f *coretest.Fixture, name string) core.Config {
	t.Helper()
	dir := os.Getenv("NEPTONE_TEST_PG_DIR")
	if dir == "" {
		t.Fatal("requires isolated PostgreSQL harness")
	}
	c := f.Config
	c.StateDir = t.TempDir()
	c.Storage = pgstore.Config{Engine: "postgresql", Host: "localhost", Port: 5432, Database: name, User: "reviewer", RootCA: dir + "/ca.crt", Certificate: dir + "/reviewer.crt", Key: dir + "/reviewer.key"}
	return c
}

func TestTransferRoundTrip(t *testing.T) {
	ctx := t.Context()
	f := coretest.New(t, server.Modules)
	source := f.Config.StateDir
	c := transferTarget(t, f, "transfer1")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var key []byte
	check(f.App.Read().QueryRow("SELECT key FROM server_keys WHERE name='sync_cursor'").Scan(&key))
	check(f.App.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`
   INSERT INTO creation_keys VALUES('operator','stable-key','fingerprint','music','playlist-id');
   INSERT INTO idempotency VALUES('operator','stable-key','fingerprint',204,'','','',x'',1);
   INSERT INTO books(id,library_id,title,author,narrator,series) VALUES('b','demo','Test','A','N','S');
   INSERT INTO tracks VALUES('track','b','path','digest',4,5,6,'mp3',1,x'005cff',1);
   INSERT INTO book_changes VALUES(901,'demo','','book','b',1);
   DELETE FROM book_changes;
   UPDATE book_changes_feed SET pruned_through=901;
   INSERT INTO podcast_shows(id,source,library,title,publisher) VALUES('show','source','demo','Podcast','Publisher');
   INSERT INTO podcast_episodes(seq,id,show_id,source_key,title,notes,published,seen_generation,status) VALUES(43,'ep','show','s','Episode','','',1,'ready');
   INSERT INTO music_search(rowid,kind,id,name,extra) VALUES(800,'artist','artist-id','Artist','');
   INSERT INTO music_search_rows VALUES('artist','artist-id',800);
   UPDATE enrollment_misses SET n=23;
  `)
		if err != nil {
			return err
		}
		for i := range 275 {
			if _, err := tx.Exec("INSERT INTO audit(id,actor,operation,target,created) VALUES(?,'operator','test','target',1)", fmt.Sprint(i)); err != nil {
				return err
			}
		}
		return nil
	}))
	if err := core.TransferSQLite(ctx, c, source, server.Modules()...); err == nil || !strings.Contains(err.Error(), "SQLite state lock") {
		t.Fatalf("live source: %v", err)
	}
	f.App.Close()
	check(core.TransferSQLite(ctx, c, source, server.Modules()...))
	if err := core.TransferSQLite(ctx, c, source, server.Modules()...); err == nil || !strings.Contains(err.Error(), "fresh, dedicated") {
		t.Fatalf("reused target: %v", err)
	}
	target, err := server.Open(c)
	check(err)
	defer target.Close()
	assertData := func(db *sql.DB) {
		t.Helper()
		var gotKey, chapters []byte
		check(db.QueryRow("SELECT key FROM server_keys WHERE name='sync_cursor'").Scan(&gotKey))
		check(db.QueryRow("SELECT chapters FROM tracks WHERE id='track'").Scan(&chapters))
		if !bytes.Equal(gotKey, key) || !bytes.Equal(chapters, []byte{0, 92, 255}) {
			t.Fatal("binary data changed")
		}
		for q, want := range map[string]int{
			"SELECT count(*) FROM audit WHERE operation='test'":                                                             275,
			"SELECT count(*) FROM creation_keys WHERE key='stable-key' AND object_id='playlist-id'":                         1,
			"SELECT length(body) FROM idempotency WHERE key='stable-key'":                                                   0,
			"SELECT count(*) FROM book_search WHERE title='Test'":                                                           1,
			"SELECT count(*) FROM podcast_search":                                                                           2,
			"SELECT n FROM enrollment_misses":                                                                               23,
			"SELECT seq FROM sqlite_sequence WHERE name='book_changes'":                                                     901,
			"SELECT seq FROM sqlite_sequence WHERE name='podcast_episodes'":                                                 43,
			"SELECT count(*) FROM music_search_rows m JOIN music_search s ON s.rowid=m.row AND s.id=m.id WHERE s.rowid=800": 1,
		} {
			var got int
			check(db.QueryRow(q).Scan(&got))
			if got != want {
				t.Fatalf("%s: got %d, want %d", q, got, want)
			}
		}
	}
	assertData(target.Read())
	check(target.Backup(ctx))
	paths, err := filepath.Glob(filepath.Join(c.BackupDir, "snapshot-*", "neptone.db"))
	check(err)
	if len(paths) != 1 {
		t.Fatal(paths)
	}
	backup, err := sql.Open("sqlite", core.DSN(paths[0], "ro"))
	check(err)
	defer backup.Close()
	assertData(backup)

	check(target.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO book_changes(library_id,account_id,kind,item_id,at_ns) VALUES('demo','','book','b',2)"); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO music_search(kind,id,name,extra) VALUES('artist','second','Second','')"); err != nil {
			return err
		}
		var seq, row int
		if err := tx.QueryRow("SELECT max(seq) FROM book_changes").Scan(&seq); err != nil {
			return err
		}
		if err := tx.QueryRow("SELECT rowid FROM music_search WHERE id='second'").Scan(&row); err != nil {
			return err
		}
		if seq != 902 || row != 801 {
			return fmt.Errorf("next identities: %d %d", seq, row)
		}
		return nil
	}))
	c.StateDir = t.TempDir()
	if err := core.TransferSQLite(ctx, c, filepath.Dir(paths[0]), server.Modules()...); !errors.Is(err, core.ErrRestoreRequired) {
		t.Fatalf("quarantined source: %v", err)
	}
}

func TestTransferRollback(t *testing.T) {
	ctx := t.Context()
	f := coretest.New(t, server.Modules)
	c := transferTarget(t, f, "transfer2")
	source := f.Config.StateDir
	if err := f.App.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO music_playlists VALUES('playlist','operator','name',?,'rev',1,2)", "unsupported\x00text")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f.App.Close()
	if err := core.TransferSQLite(ctx, c, source, server.Modules()...); err == nil || !strings.Contains(err.Error(), "music_playlists") {
		t.Fatalf("expected late table failure: %v", err)
	}
	db, err := pgstore.Open(ctx, c.Storage, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var installed bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname='neptone')").Scan(&installed); err != nil || installed {
		t.Fatalf("rollback: installed=%v err=%v", installed, err)
	}
	if err := core.TransferSQLite(ctx, c, source, server.Modules()...); !errors.Is(err, pgstore.ErrInUse) {
		t.Fatalf("occupied destination: %v", err)
	}
}
