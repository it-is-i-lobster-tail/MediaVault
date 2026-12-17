package servercmd

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search/feed"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// seedForCopy writes a little of everything a copy must carry: items with
// parents and credits, a keyframe index measured
// without bytes (an empty blob, not NULL) and one stored before bytes were
// recorded (NULL), scan entries, and text with diacritics.
func seedForCopy(t *testing.T, d *sql.DB) {
	t.Helper()
	ctx := context.Background()
	s := library.New(d, nil)
	lib, err := s.CreateLibrary(ctx, "Films", library.KindMovies, []library.Folder{{Root: "films", Path: "."}})
	if err != nil {
		t.Fatal(err)
	}
	var movie string
	if err := s.Write(ctx, func(w *library.Writer) error {
		var err error
		movie, _, err = w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: "amelie", Title: "Amélie", Overview: "Une fille à Montmartre."})
		if err != nil {
			return err
		}
		if _, _, err := w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "extra", ScanKey: "amelie/trailer", ParentID: movie, Title: "Trailer", ExtraKind: "trailer"}); err != nil {
			return err
		}
		_, err = w.SetItemPeople(ctx, movie, []library.CreditInput{{Name: "Audrey Tautou", Role: "actor", Character: "Amélie"}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Tx(ctx, d, func(tx *sql.Tx) error {
		var folder string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM library_folders`).Scan(&folder); err != nil {
			return err
		}
		for i, gop := range [][]byte{{}, nil} {
			mf := db.NewID()
			if _, err := tx.ExecContext(ctx, `INSERT INTO media_files (id, library_id, folder_id, item_id, rel_path, file_key, size, mtime, added_at)
VALUES (?, ?, ?, ?, ?, ?, 10, 20, 30)`, mf, lib.ID, folder, movie, fmt.Sprintf("a%d.mkv", i), fmt.Sprint(i)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO media_keyframes (media_file_id, stream, size, mtime, times, duration_ms, created_at, gop_bytes)
VALUES (?, 0, 10, 20, ?, 1000, 1, ?)`, mf, []byte{1, 2, 3}, gop); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sc, err := s.CreateScan(ctx, lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddScanEntries(ctx, sc.ID, []library.ScanEntry{
		{Severity: "info", Code: "a", RelPath: "x", Message: "one"},
		{Severity: "warning", Code: "b", RelPath: "y", Message: "two ünï"},
	}); err != nil {
		t.Fatal(err)
	}
}

// dumpTables renders every cuemarkd table's rows as sorted text (music's
// search table by its text columns), for comparing a database with its
// copies across the two dialects.
func dumpTables(t *testing.T, d *sql.DB) map[string]string {
	t.Helper()
	ctx := context.Background()
	// db.Tables leaves out SQLite's FTS5 shadow tables and the search tables
	// triggers fill.
	names, err := db.Tables(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	names = slices.DeleteFunc(names, func(n string) bool { return n == "schema_migrations" })
	out := map[string]string{}
	for _, n := range names {
		cols := "*"
		switch n {
		case "music_search":
			cols = "kind, id, name, extra"
		}
		r, err := d.QueryContext(ctx, `SELECT `+cols+` FROM "`+n+`"`)
		if err != nil {
			t.Fatal(err)
		}
		cn, _ := r.Columns()
		var lines []string
		for r.Next() {
			vals := make([]any, len(cn))
			ptrs := make([]any, len(cn))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := r.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			var b strings.Builder
			for i, v := range vals {
				switch x := v.(type) {
				case nil:
					fmt.Fprintf(&b, "%s=NULL ", cn[i])
				case []byte:
					fmt.Fprintf(&b, "%s=x%x ", cn[i], x)
				default:
					fmt.Fprintf(&b, "%s=%v ", cn[i], x)
				}
			}
			lines = append(lines, b.String())
		}
		r.Close()
		slices.Sort(lines)
		out[n] = strings.Join(lines, "\n")
	}
	return out
}

var restoreOut = regexp.MustCompile(`^restore: loaded (\d+) rows from \S+ \(schema version (\d+)\) into .+, now at schema version (\d+); (.+)\n$`)

// TestPostgresBackupAndRestore: a SQLite database backed up, restored into
// Postgres, backed up from Postgres while writers run, and restored into a
// new SQLite file comes back row for row; the Postgres copy searches,
// continues its scan entry ids, and keeps an empty blob apart from NULL;
// and restore refuses a database that already holds anything.
func TestPostgresBackupAndRestore(t *testing.T) {
	if db.TestPostgresURL() == "" {
		t.Skip(db.TestPostgresEnv + " not set: no Postgres to test against")
	}
	ctx := context.Background()
	data, out := t.TempDir(), t.TempDir()
	lite, err := db.Open(ctx, filepath.Join(data, "cuemarkd.db"))
	if err != nil {
		t.Fatal(err)
	}
	seedForCopy(t, lite)
	want := dumpTables(t, lite)
	lite.Close()
	if err := os.WriteFile(filepath.Join(data, "url-signing.key"), bytes.Repeat([]byte("k"), 32), 0o600); err != nil {
		t.Fatal(err)
	}

	so, se, code := runCmd(map[string]string{"CUEMARKD_DATA_DIR": data}, "backup", "--out", out)
	m := backupOut.FindStringSubmatch(so)
	if code != 0 || m == nil {
		t.Fatalf("sqlite backup: code %d\n%s%s", code, so, se)
	}
	fromSQLite := m[1]

	// Restore into Postgres: a fresh schema, its URL in a file.
	dsn, drop, err := db.NewTestPostgresSchema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer drop()
	urlFile := filepath.Join(t.TempDir(), "pg-url")
	if err := os.WriteFile(urlFile, []byte(dsn+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pgData := t.TempDir()
	pgEnv := map[string]string{"CUEMARKD_DATA_DIR": pgData, "CUEMARKD_DATABASE": "postgres", "CUEMARKD_POSTGRES_URL_FILE": urlFile}
	so, se, code = runCmd(pgEnv, "restore", "--from", fromSQLite)
	m = restoreOut.FindStringSubmatch(so)
	if code != 0 || m == nil {
		t.Fatalf("restore into postgres: code %d\n%s%s", code, so, se)
	}
	if !strings.Contains(m[4], "url-signing key restored") {
		t.Errorf("restore key: %s", m[4])
	}
	if strings.Contains(so+se, dsn) || strings.Contains(so+se, "cuemarkd:cuemarkd") {
		t.Error("restore printed the connection string")
	}
	pg, err := db.OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	if got := dumpTables(t, pg); !equalDumps(t, "postgres restore", want, got) {
		t.FailNow()
	}
	// The copy works as a database, not only as rows: its search index
	// builds from what was restored.
	s := library.New(pg, nil)
	defer searchOn(t, s).Close()
	for _, q := range []string{"amelie", "AMÉL", "tautou", "montmartre"} {
		res, err := s.Search(ctx, library.SystemAccess, q, "", 10)
		if err != nil || len(res.Items)+len(res.People) == 0 {
			t.Errorf("search %q on the restored postgres: %+v, %v", q, res, err)
		}
	}
	var empty, null int
	if err := pg.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM media_keyframes WHERE gop_bytes IS NOT NULL AND length(gop_bytes) = 0),
		(SELECT COUNT(*) FROM media_keyframes WHERE gop_bytes IS NULL)`).Scan(&empty, &null); err != nil || empty != 1 || null != 1 {
		t.Errorf("gop_bytes: %d empty, %d NULL (%v), want 1 and 1", empty, null, err)
	}
	var scanID string
	if err := pg.QueryRowContext(ctx, `SELECT id FROM scans`).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	if err := s.AddScanEntries(ctx, scanID, []library.ScanEntry{{Severity: "info", Code: "c", RelPath: "z", Message: "three"}}); err != nil {
		t.Errorf("a scan entry after the restore: %v", err)
	}

	// A second restore into the same database is refused, and changes
	// nothing.
	before := dumpTables(t, pg)
	if so, se, code := runCmd(pgEnv, "restore", "--from", fromSQLite); code == 0 || !strings.Contains(se, "empty") {
		t.Errorf("restore into a database with rows: code %d\n%s%s", code, so, se)
	}
	if after := dumpTables(t, pg); !equalDumps(t, "after a refused restore", before, after) {
		t.Error("a refused restore changed the database")
	}

	// Back up Postgres while writers add libraries with their folders, two
	// rows per transaction: a consistent snapshot holds both or neither.
	var stop atomic.Bool
	var wg sync.WaitGroup
	var commits atomic.Int64
	for range 2 {
		wg.Go(func() {
			for !stop.Load() {
				if err := addPair(ctx, pg); err != nil {
					t.Errorf("writer: %v", err)
					return
				}
				commits.Add(1)
				time.Sleep(time.Millisecond)
			}
		})
	}
	time.Sleep(50 * time.Millisecond)
	// Its own directory: backups are named to the second, and the SQLite
	// one above can be that recent.
	bo, be, code := runCmd(pgEnv, "backup", "--out", t.TempDir())
	stop.Store(true)
	wg.Wait()
	m = backupOut.FindStringSubmatch(bo)
	if code != 0 || m == nil {
		t.Fatalf("postgres backup: code %d\n%s%s", code, bo, be)
	}
	if commits.Load() == 0 {
		t.Error("no writer committed during the backup")
	}
	fromPG := m[1]
	b, err := db.OpenReadOnly(ctx, fromPG)
	if err != nil {
		t.Fatal(err)
	}
	var libs, folders int
	if err := b.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM libraries), (SELECT COUNT(*) FROM library_folders)`).Scan(&libs, &folders); err != nil || libs != folders {
		t.Errorf("backup of postgres: %d libraries, %d folders (%v): not one snapshot", libs, folders, err)
	}
	b.Close()

	// Restore the Postgres backup into a new SQLite file: the rows of the
	// first database are all there.
	liteData := t.TempDir()
	so, se, code = runCmd(map[string]string{"CUEMARKD_DATA_DIR": liteData}, "restore", "--from", fromPG)
	if code != 0 || !restoreOut.MatchString(so) {
		t.Fatalf("restore into sqlite: code %d\n%s%s", code, so, se)
	}
	back, err := db.Open(ctx, filepath.Join(liteData, "cuemarkd.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	bs := library.New(back, nil)
	defer searchOn(t, bs).Close()
	if res, err := bs.Search(ctx, library.SystemAccess, "amel", "", 10); err != nil || len(res.Items) != 1 {
		t.Errorf("search on the sqlite restore of the postgres backup: %+v, %v", res, err)
	}
	got := dumpTables(t, back)
	for _, k := range []string{"libraries", "library_folders", "scan_entries"} {
		delete(got, k)
		delete(want, k)
	}
	equalDumps(t, "sqlite restore of the postgres backup", want, got)
	// And a restore over an existing SQLite file is refused.
	if so, se, code := runCmd(map[string]string{"CUEMARKD_DATA_DIR": liteData}, "restore", "--from", fromPG); code == 0 {
		t.Errorf("restore over an existing file: code %d\n%s%s", code, so, se)
	}
}

// searchOn starts s's search index and waits for its build; the caller
// closes it before the database.
func searchOn(t *testing.T, s *library.Store) *library.SearchIndex {
	t.Helper()
	x, err := s.StartSearch(feed.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := x.CatchUp(ctx); err != nil {
		_ = x.Close()
		t.Fatal(err)
	}
	return x
}

func equalDumps(t *testing.T, what string, want, got map[string]string) bool {
	t.Helper()
	ok := len(want) == len(got)
	if !ok {
		t.Errorf("%s: %d tables, want %d", what, len(got), len(want))
	}
	for k, w := range want {
		if g, found := got[k]; !found || g != w {
			ok = false
			t.Errorf("%s: table %s differs:\nwant\n%s\ngot\n%s", what, k, w, g)
		}
	}
	return ok
}
