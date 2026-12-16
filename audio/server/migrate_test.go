package server

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/core/coretest"
	"github.com/it-is-i-lobster-tail/mediavault/audiobooks"
	"github.com/it-is-i-lobster-tail/mediavault/music"
	"github.com/it-is-i-lobster-tail/mediavault/podcasts"
	"github.com/it-is-i-lobster-tail/mediavault/shared/downloads"
)

func legacySQL(t *testing.T, version int) string {
	t.Helper()
	b, e := os.ReadFile("testdata/legacy_v1_schema.sql")
	if e != nil {
		t.Fatal(e)
	}
	s := string(b)
	if version == 2 {
		p, e := os.ReadFile("testdata/legacy_v2_podcast_schema.sql")
		if e != nil {
			t.Fatal(e)
		}
		s += string(p)
	}
	return s + fmt.Sprintf("PRAGMA user_version=%d;", version)
}

func openRaw(t *testing.T, path, mode string) *sql.DB {
	t.Helper()
	db, e := sql.Open("sqlite", core.DSN(path, mode))
	if e != nil {
		t.Fatal(e)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

// schemaDump lists every schema object except the migration ledger.
func schemaDump(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, e := db.Query("SELECT type,name,tbl_name,coalesce(sql,'') FROM sqlite_master WHERE tbl_name<>'schema_migrations' ORDER BY type,name")
	if e != nil {
		t.Fatal(e)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a, b, c, d string
		if e = rows.Scan(&a, &b, &c, &d); e != nil {
			t.Fatal(e)
		}
		out = append(out, a+"|"+b+"|"+c+"|"+d)
	}
	return out
}

func totalMigrations() int {
	n := len(core.Migrations())
	for _, m := range Modules() {
		n += len(m.Migrations())
	}
	return n
}

func TestFreshBaselineMatchesLegacySchema(t *testing.T) {
	d := t.TempDir()
	legacy := openRaw(t, filepath.Join(d, "legacy.db"), "rwc")
	if _, e := legacy.Exec(legacySQL(t, 2)); e != nil {
		t.Fatal(e)
	}
	baseline := openRaw(t, filepath.Join(d, "baseline.db"), "rwc")
	sets := []core.MigrationSet{{Module: core.CoreModule, Migrations: core.Migrations()}}
	for _, m := range Modules() {
		sets = append(sets, core.MigrationSet{Module: m.Name(), Migrations: m.Migrations()})
	}
	var legacyOnly []core.MigrationSet
	for _, s := range sets {
		var keep []core.Migration
		for _, m := range s.Migrations {
			if m.Legacy > 0 {
				keep = append(keep, m)
			}
		}
		legacyOnly = append(legacyOnly, core.MigrationSet{Module: s.Module, Migrations: keep})
	}
	if _, e := core.Migrate(t.Context(), baseline, legacyOnly, nil); e != nil {
		t.Fatal(e)
	}
	want, got := schemaDump(t, legacy), schemaDump(t, baseline)
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("baseline schema differs from the v2 layout:\nwant %q\ngot  %q", want, got)
	}
	// The full chain differs from the baseline only by later migrations.
	full := openRaw(t, filepath.Join(d, "full.db"), "rwc")
	n, e := core.Migrate(t.Context(), full, sets, nil)
	if e != nil || n != totalMigrations() {
		t.Fatalf("applied %d of %d: %v", n, totalMigrations(), e)
	}
	var kind string
	if e = full.QueryRow("SELECT dflt_value FROM pragma_table_info('scans') WHERE name='media_kind'").Scan(&kind); e != nil || kind != "'audiobook'" {
		t.Fatalf("scans.media_kind default %q %v", kind, e)
	}
	if n, e = core.Migrate(t.Context(), full, sets, nil); e != nil || n != 0 {
		t.Fatalf("second run applied %d: %v", n, e)
	}
}

// tableDump returns every row of every table present in the legacy layout,
// selecting only the legacy columns so added columns do not hide changes.
func tableDump(t *testing.T, db *sql.DB, columns map[string][]string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for table, cols := range columns {
		rows, e := db.Query(fmt.Sprintf("SELECT %s FROM %q ORDER BY rowid", strings.Join(cols, ","), table))
		if e != nil {
			// FTS shadow tables without rowid
			rows, e = db.Query(fmt.Sprintf("SELECT %s FROM %q", strings.Join(cols, ","), table))
			if e != nil {
				t.Fatal(table, e)
			}
		}
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if e = rows.Scan(ptrs...); e != nil {
				t.Fatal(e)
			}
			out[table] = append(out[table], fmt.Sprintf("%q", vals))
		}
		rows.Close()
	}
	return out
}
func legacyColumns(t *testing.T, db *sql.DB) map[string][]string {
	t.Helper()
	rows, e := db.Query("SELECT name FROM sqlite_master WHERE type='table'")
	if e != nil {
		t.Fatal(e)
	}
	var tables []string
	for rows.Next() {
		var n string
		if e = rows.Scan(&n); e != nil {
			t.Fatal(e)
		}
		tables = append(tables, n)
	}
	rows.Close()
	out := map[string][]string{}
	for _, table := range tables {
		cols, e := db.Query(fmt.Sprintf("SELECT name FROM pragma_table_info(%q)", table))
		if e != nil {
			t.Fatal(e)
		}
		for cols.Next() {
			var c string
			if e = cols.Scan(&c); e != nil {
				t.Fatal(e)
			}
			out[table] = append(out[table], fmt.Sprintf("%q", c))
		}
		cols.Close()
	}
	return out
}

func TestLegacyV2UpgradeKeepsEveryRow(t *testing.T) {
	d := t.TempDir()
	c := Config{ServerName: "localhost", StateDir: d + "/state", BackupDir: d + "/backup", ExchangeDir: d + "/exchange", TLSDir: d + "/tls", ScratchDir: d + "/scratch",
		Libraries: map[string]string{"demo": d + "/media", "pods": ""},
		Podcasts:  &PodcastConfig{Staging: d + "/pod-input", Reports: d + "/pod-reports", Store: d + "/pod-store", MaxBytes: 512 << 20, Sources: []PodcastSource{{ID: "source", Library: "pods", Title: "Fixture"}}}}
	for _, p := range []string{c.StateDir, c.BackupDir, c.ExchangeDir, c.TLSDir, c.ScratchDir, c.Libraries["demo"], c.Podcasts.Staging, c.Podcasts.Reports, c.Podcasts.Store, c.Podcasts.Store + "/pods"} {
		if e := os.Mkdir(p, 0700); e != nil {
			t.Fatal(e)
		}
	}
	if e := c.ValidatePodcasts(); e != nil {
		t.Fatal(e)
	}
	blob := []byte("episode audio")
	sum := sha256.Sum256(blob)
	digest := hex.EncodeToString(sum[:])
	blobPath := filepath.Join(c.Podcasts.Store, "pods", digest)
	if e := os.WriteFile(blobPath, blob, 0600); e != nil {
		t.Fatal(e)
	}
	st, e := os.Stat(blobPath)
	if e != nil {
		t.Fatal(e)
	}
	cert, fp := coretest.Device(t, "operator")
	path := filepath.Join(c.StateDir, "neptone.db")
	db := openRaw(t, path, "rwc")
	h := func(n int) string { return fmt.Sprintf("%032x", n) }
	stmts := legacySQL(t, 2) + fmt.Sprintf(`
INSERT INTO libraries VALUES('demo'),('pods');
INSERT INTO accounts VALUES('operator','operator'),('listener','listener');
INSERT INTO devices VALUES('%[1]s','%[3]s','%[4]s','operator',1),('%[2]s','urn:neptone:device:old','%[5]s','listener',0);
INSERT INTO grants VALUES('operator','demo'),('operator','pods'),('listener','demo');
INSERT INTO books VALUES('%[6]s','demo','Été Title','Author','Narrator','Series',1);
INSERT INTO tracks VALUES('%[7]s','%[6]s','book/01.mp3','%[5]s',10,99,2000,'mp3',0,'[{"title":"One","start_ms":0,"end_ms":2000}]',1);
INSERT INTO progress VALUES('operator','%[6]s','%[7]s',800,'%[5]s',0,'%[8]s',5);
INSERT INTO bookmarks VALUES('%[9]s','operator','%[6]s','%[7]s',100,'%[5]s','Mark');
INSERT INTO scans VALUES('demo',3,'%[5]s',7,1,0);
INSERT INTO audit VALUES('%[10]s','operator','bootstrap','operator',1);
INSERT INTO removal_approvals VALUES('demo','%[5]s');
INSERT INTO podcast_shows VALUES('%[11]s','source','pods','Show','Publisher',4,6);
INSERT INTO podcast_episodes(id,show_id,source_key,title,notes,published,seen_generation,status,current_edition) VALUES('%[12]s','%[11]s','key','Episode','Notes','2026-01-01T00:00:00Z',4,'available','%[13]s');
INSERT INTO podcast_blobs VALUES('pods','%[14]s',%[15]d,%[16]d,1);
INSERT INTO podcast_editions VALUES('%[13]s','%[12]s','%[14]s','mp3',1000);
INSERT INTO podcast_receipts VALUES('source','batch',4,'%[5]s',6);
INSERT INTO podcast_reservation_uses VALUES('source','reservation');
INSERT INTO podcast_follows VALUES('operator','%[11]s',0);
INSERT INTO podcast_states VALUES('operator','%[12]s',1,1,0,0);
INSERT INTO podcast_progress VALUES('operator','%[12]s','%[13]s',300,0,'%[17]s',8);
INSERT INTO podcast_queue VALUES('operator','%[12]s',0);
INSERT INTO podcast_queue_revisions VALUES('operator','%[18]s');
INSERT INTO podcast_bookmarks VALUES('%[19]s','operator','%[12]s','%[13]s',200,'Pod mark');
`, h(1), h(2), cert.URIs[0].String(), fp, strings.Repeat("ab", 32), h(3), h(4), h(5), h(6), h(7), h(8), h(9), h(10), digest, len(blob), st.ModTime().UnixNano(), h(11), h(12), h(13))
	if _, e = db.Exec(stmts); e != nil {
		t.Fatal(e)
	}
	columns := legacyColumns(t, db)
	before := tableDump(t, db, columns)
	for table, cols := range columns {
		if !strings.HasPrefix(table, "book_search") && table != "sqlite_sequence" && len(before[table]) == 0 {
			t.Fatalf("fixture leaves %s (%v) empty", table, cols)
		}
	}
	db.Close()

	a, e := Open(c)
	if e != nil {
		t.Fatal(e)
	}
	a.Log = coretest.Quiet()
	if a.Schema() != totalMigrations() {
		t.Fatalf("schema %d, want %d", a.Schema(), totalMigrations())
	}
	hd := a.Handler()
	req := func(method, path, body string, hdr map[string]string) string {
		t.Helper()
		w := coretest.Serve(hd, coretest.Request(cert, method, path, body, hdr))
		if w.Code/100 != 2 {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return w.Body.String()
	}
	if b := req("GET", "/v1/books?q=ete", "", nil); !strings.Contains(b, h(3)) {
		t.Fatalf("FTS search lost: %s", b)
	}
	if b := req("GET", "/v1/me/progress/"+h(3), "", nil); !strings.Contains(b, h(5)) {
		t.Fatalf("progress lost: %s", b)
	}
	if b := req("GET", "/v1/me/bookmarks", "", nil); !strings.Contains(b, h(6)) || !strings.Contains(b, h(13)) {
		t.Fatalf("bookmarks lost: %s", b)
	}
	if b := req("GET", "/v1/me/continue", "", nil); !strings.Contains(b, `"chapter":"One"`) || !strings.Contains(b, h(11)) {
		t.Fatalf("continue lost: %s", b)
	}
	if b := req("GET", "/v1/me/queue", "", nil); !strings.Contains(b, h(9)) {
		t.Fatalf("queue lost: %s", b)
	}
	req("GET", "/v1/episodes/"+h(9)+"/audio", "", nil)
	a.Close()

	after := openRaw(t, path, "ro")
	if got := tableDump(t, after, columns); !reflect.DeepEqual(before, got) {
		for table := range before {
			if !reflect.DeepEqual(before[table], got[table]) {
				t.Errorf("%s changed:\n%v\n%v", table, before[table], got[table])
			}
		}
		t.FailNow()
	}
	var kind string
	if e = after.QueryRow("SELECT media_kind FROM scans WHERE library_id='demo'").Scan(&kind); e != nil || kind != "audiobook" {
		t.Fatalf("media_kind %q %v", kind, e)
	}
	var unordered int
	if e = after.QueryRow("SELECT (SELECT count(*) FROM bookmarks WHERE created_seq<1)+(SELECT count(*) FROM podcast_bookmarks WHERE created_seq<1)").Scan(&unordered); e != nil || unordered != 0 {
		t.Fatalf("bookmarks without a creation order: %d %v", unordered, e)
	}
	rows, e := after.Query("SELECT module||':'||version FROM schema_migrations ORDER BY module,version")
	if e != nil {
		t.Fatal(e)
	}
	var ledger []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		ledger = append(ledger, s)
	}
	rows.Close()
	var want []string
	for _, set := range []struct {
		name string
		n    int
	}{{"audiobook", len(audiobook.New().Migrations())}, {"core", len(core.Migrations())}, {"downloads", len(downloads.New().Migrations())}, {"music", len(music.New().Migrations())}, {"podcast", len(podcast.New().Migrations())}} {
		for v := 1; v <= set.n; v++ {
			want = append(want, fmt.Sprintf("%s:%d", set.name, v))
		}
	}
	if !reflect.DeepEqual(ledger, want) {
		t.Fatalf("ledger %v", ledger)
	}
	// Core migration 8 adds server_keys; the sync cursor key is generated
	// once on the first open and kept.
	if !slices.Contains(ledger, "core:8") {
		t.Fatalf("ledger lacks core:8 (server keys): %v", ledger)
	}
	var keyLen int
	if e = after.QueryRow("SELECT length(key) FROM server_keys WHERE name='sync_cursor'").Scan(&keyLen); e != nil || keyLen != 32 {
		t.Fatalf("sync cursor key: %d bytes, %v", keyLen, e)
	}
	snapshots, e := filepath.Glob(c.BackupDir + "/snapshot-*/manifest.json")
	if e != nil || len(snapshots) != 1 {
		t.Fatal("pre-migration snapshot missing", e)
	}
	raw, e := os.ReadFile(snapshots[0])
	if e != nil || !strings.Contains(string(raw), `"schema":2`) || !strings.Contains(string(raw), digest) {
		t.Fatalf("pre-migration snapshot %s %v", raw, e)
	}
	// A reopen with nothing pending takes no further snapshot.
	again, e := Open(c)
	if e != nil {
		t.Fatal(e)
	}
	again.Close()
	if s, _ := filepath.Glob(c.BackupDir + "/snapshot-*"); len(s) != 1 {
		t.Fatalf("snapshots after reopen: %d", len(s))
	}
}

func TestOpenRefusesNewerDatabase(t *testing.T) {
	f := coretest.New(t, Modules)
	f.App.Close()
	db := openRaw(t, filepath.Join(f.Config.StateDir, "neptone.db"), "rw")
	if _, e := db.Exec("INSERT INTO schema_migrations VALUES('music',99,'future',0)"); e != nil {
		t.Fatal(e)
	}
	db.Close()
	if a, e := Open(f.Config); e == nil {
		a.Close()
		t.Fatal("opened a database with an unknown migration")
	}
}

func TestPodcastMigrationPreservesAudiobookProgress(t *testing.T) {
	d := t.TempDir()
	c := Config{StateDir: d + "/state", BackupDir: d + "/backup", Libraries: map[string]string{"books": d + "/books"}}
	for _, p := range []string{c.StateDir, c.BackupDir} {
		if e := os.Mkdir(p, 0700); e != nil {
			t.Fatal(e)
		}
	}
	path := filepath.Join(c.StateDir, "neptone.db")
	db, e := sql.Open("sqlite", core.DSN(path, "rwc"))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec(legacySQL(t, 1) + `
 INSERT INTO libraries VALUES('books');
 INSERT INTO accounts VALUES('listener','listener');
 INSERT INTO books VALUES('book','books','Title','','','',1);
 INSERT INTO tracks VALUES('track','book','file.mp3','hash',1,1,2000,'mp3',1,'[]',1);
 INSERT INTO progress VALUES('listener','book','track',800,'hash',0,'unchanged',1);
 `); e != nil {
		t.Fatal(e)
	}
	db.Close()
	a, e := Open(c)
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
	var revision string
	var position, version int
	if e = a.Read().QueryRow("SELECT revision,position_ms FROM progress WHERE book_id=?", "book").Scan(&revision, &position); e != nil || revision != "unchanged" || position != 800 {
		t.Fatalf("progress changed: %d %q %v", position, revision, e)
	}
	// user_version now counts applied migrations, so v1/v2 binaries refuse the database.
	if e = a.Read().QueryRow("PRAGMA user_version").Scan(&version); e != nil || version != totalMigrations() {
		t.Fatalf("schema=%d %v", version, e)
	}
	var tables int
	if e = a.Read().QueryRow("SELECT count(*) FROM sqlite_master WHERE name='podcast_blobs'").Scan(&tables); e != nil || tables != 1 {
		t.Fatal("podcast tables not created", e)
	}
	snapshots, e := filepath.Glob(c.BackupDir + "/snapshot-*/manifest.json")
	if e != nil || len(snapshots) != 1 {
		t.Fatal("pre-migration snapshot missing", e)
	}
	raw, e := os.ReadFile(snapshots[0])
	if e != nil || !strings.Contains(string(raw), `"schema":1`) {
		t.Fatal("wrong backup schema", e)
	}
}

// A database holding podcast blobs while the podcasts section is absent
// served before the migration framework; it must still start. The
// pre-migration snapshot is database-only, marked partial and logged, while
// regular backups keep failing as before.
func TestUpgradeWithoutPodcastStoreStillServes(t *testing.T) {
	d := t.TempDir()
	c := Config{ServerName: "localhost", StateDir: d + "/state", BackupDir: d + "/backup", ExchangeDir: d + "/exchange", Libraries: map[string]string{"demo": d + "/media"}}
	for _, p := range []string{c.StateDir, c.BackupDir} {
		if e := os.Mkdir(p, 0700); e != nil {
			t.Fatal(e)
		}
	}
	db := openRaw(t, filepath.Join(c.StateDir, "neptone.db"), "rwc")
	if _, e := db.Exec(legacySQL(t, 2) + `INSERT INTO libraries VALUES('demo'); INSERT INTO podcast_blobs VALUES('demo','` + strings.Repeat("a", 64) + `',1,1,1);`); e != nil {
		t.Fatal(e)
	}
	db.Close()
	var logs strings.Builder
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	a, e := Open(c)
	slog.SetDefault(prev)
	if e != nil {
		t.Fatal(e)
	}
	defer a.Close()
	if !strings.Contains(logs.String(), `"msg":"backup_files_unavailable","module":"podcast"`) {
		t.Fatalf("missing backup error log: %s", logs.String())
	}
	snapshots, _ := filepath.Glob(c.BackupDir + "/snapshot-*/manifest.json")
	if len(snapshots) != 1 {
		t.Fatal("pre-migration snapshot missing")
	}
	if raw, _ := os.ReadFile(snapshots[0]); !strings.Contains(string(raw), `"partial_modules":["podcast"]`) {
		t.Fatalf("snapshot not marked partial: %s", raw)
	}
	if e = a.Backup(t.Context()); e == nil {
		t.Fatal("regular backup accepted missing podcast media")
	}
}
