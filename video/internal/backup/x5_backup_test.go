package backup

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

var x5T0 = time.Date(2030, 5, 6, 7, 8, 9, 0, time.UTC)

func x5Names(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var n []string
	for _, e := range es {
		n = append(n, e.Name())
	}
	return n
}

func x5Stamp(i int) string { return x5T0.Add(time.Duration(i) * time.Second).Format(stampLayout) }

func x5Touch(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestX5OutDirKinds(t *testing.T) {
	ctx := context.Background()
	data, _ := newDataDir(t)
	root := t.TempDir()
	file := filepath.Join(root, "afile")
	os.WriteFile(file, nil, 0o600)
	real := filepath.Join(root, "real")
	os.Mkdir(real, 0o700)
	link := filepath.Join(root, "link")
	os.Symlink(real, link)
	ro := filepath.Join(root, "ro")
	os.Mkdir(ro, 0o500)
	defer os.Chmod(ro, 0o700)

	for _, tc := range []struct {
		name, out string
		ok        bool
		skipRoot  bool
	}{
		{"missing", filepath.Join(root, "missing"), false, false},
		{"a file", file, false, false},
		{"symlink to a directory", link, true, false},
		{"read-only", ro, false, true},
		{"relative", "relative/dir", false, false},
		{"empty", "", false, false},
		{"inside the data directory", filepath.Join(data, "backups"), true, false},
		{"the data directory itself", data, true, false},
		{"a dangling symlink", func() string {
			p := filepath.Join(root, "dangling")
			os.Symlink(filepath.Join(root, "nowhere"), p)
			return p
		}(), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skipRoot && os.Getuid() == 0 {
				t.Skip("root")
			}
			if tc.name == "inside the data directory" {
				os.Mkdir(tc.out, 0o700)
			}
			res, err := Run(ctx, opts(data, tc.out, x5T0))
			if tc.ok {
				if err != nil {
					t.Fatalf("Run: %v", err)
				}
				if _, err := os.Stat(res.Path); err != nil {
					t.Fatalf("result path: %v", err)
				}
				checkSnapshot(t, res.Path)
				if tc.name == "symlink to a directory" && len(x5Names(t, real)) != 1 {
					t.Errorf("link target holds %v", x5Names(t, real))
				}
				return
			}
			if err == nil {
				t.Fatalf("accepted: %+v", res)
			}
			if strings.Contains(err.Error(), "\n") {
				t.Errorf("multi-line error %q", err)
			}
		})
	}
	// Failed runs leave the sources alone.
	if n := x5Names(t, ro); len(n) != 0 {
		t.Errorf("read-only dir got %v", n)
	}
	if len(x5Names(t, root)) != 5 { // afile real link ro dangling... plus nothing else
		t.Logf("root holds %v", x5Names(t, root))
	}
}

// Backing up into the data directory itself must not disturb the server's
// own files, and a later prune must never touch them.
func TestX5BackupIntoDataDirKeepsServerFiles(t *testing.T) {
	ctx := context.Background()
	data, d := newDataDir(t)
	for i := range 5 {
		o := opts(data, data, x5T0.Add(time.Duration(i)*time.Second))
		o.Keep = 2
		if _, err := Run(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"mediavault.db"} {
		if _, err := os.Stat(filepath.Join(data, n)); err != nil {
			t.Fatalf("server file %s: %v", n, err)
		}
	}
	if err := addPair(ctx, d); err != nil {
		t.Fatalf("server cannot write after backups: %v", err)
	}
	var dbs int
	for _, n := range x5Names(t, data) {
		if ownName.MatchString(n) {
			dbs++
		}
	}
	if dbs != 2 {
		t.Errorf("%d backups kept: %v", dbs, x5Names(t, data))
	}
}

func TestX5SymlinkSwappedIn(t *testing.T) {
	// A backup's name in the output directory is a symlink to a victim file
	// that someone placed before the run: it must not be written through.
	ctx := context.Background()
	data, _ := newDataDir(t)
	out, victimDir := t.TempDir(), t.TempDir()
	victim := filepath.Join(victimDir, "victim")
	os.WriteFile(victim, []byte("precious"), 0o600)
	name := prefix + x5T0.Format(stampLayout) + dbSuffix
	os.Symlink(victim, filepath.Join(out, name))
	_, err := Run(ctx, opts(data, out, x5T0))
	if !errors.Is(err, ErrExists) {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "precious" {
		t.Fatalf("victim overwritten: %q", b)
	}
	// A dangling link at the key's name.
	out2 := t.TempDir()
	os.Symlink(filepath.Join(victimDir, "newfile"), filepath.Join(out2, prefix+x5T0.Format(stampLayout)+keySuffix))
	os.WriteFile(filepath.Join(data, keyName), []byte("key-material-123"), 0o600)
	Run(ctx, opts(data, out2, x5T0))
	if _, err := os.Lstat(filepath.Join(victimDir, "newfile")); err == nil {
		t.Fatal("a key copy was written through a symlink")
	}
}

func TestX5OutDirSwappedForSymlinkDuringRun(t *testing.T) {
	// The directory is replaced by a link to elsewhere after Run opened it:
	// everything still lands in the directory that was opened.
	ctx := context.Background()
	data, _ := newDataDir(t)
	base := t.TempDir()
	out := filepath.Join(base, "out")
	os.Mkdir(out, 0o700)
	elsewhere := filepath.Join(base, "elsewhere")
	os.Mkdir(elsewhere, 0o700)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		moved := filepath.Join(base, "moved")
		for {
			select {
			case <-stop:
				return
			default:
			}
			if os.Rename(out, moved) == nil {
				os.Symlink(elsewhere, out)
				time.Sleep(time.Millisecond)
				os.Remove(out)
				os.Rename(moved, out)
			}
		}
	}()
	for i := range 20 {
		Run(ctx, opts(data, out, x5T0.Add(time.Duration(i)*time.Second)))
	}
	close(stop)
	<-done
	if n := x5Names(t, elsewhere); len(n) != 0 {
		t.Fatalf("backup files followed a swapped link: %v", n)
	}
}

func TestX5ExistingAndSameSecond(t *testing.T) {
	ctx := context.Background()
	data, _ := newDataDir(t)
	out := t.TempDir()
	first, err := Run(ctx, opts(data, out, x5T0))
	if err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(first.Path)
	_, err = Run(ctx, opts(data, out, x5T0.Add(500*time.Millisecond)))
	if !errors.Is(err, ErrExists) {
		t.Fatalf("same second: %v", err)
	}
	after, _ := os.ReadFile(first.Path)
	if !bytes.Equal(before, after) {
		t.Fatal("first backup changed")
	}
	for _, n := range x5Names(t, out) {
		if strings.HasSuffix(n, ".tmp") {
			t.Errorf("temp file left: %s", n)
		}
	}
	// A directory with the backup's name.
	os.Mkdir(filepath.Join(out, prefix+x5Stamp(10)+dbSuffix), 0o700)
	if _, err := Run(ctx, opts(data, out, x5T0.Add(10*time.Second))); !errors.Is(err, ErrExists) {
		t.Fatalf("directory in the way: %v", err)
	}
}

// A key copy left by an earlier crash at this very second must not turn a
// good run into one that reports failure while leaving a database copy.
func TestX5LeftoverKeyCopyAtSameSecond(t *testing.T) {
	ctx := context.Background()
	data, _ := newDataDir(t)
	os.WriteFile(filepath.Join(data, keyName), bytes.Repeat([]byte("k"), 32), 0o600)
	out := t.TempDir()
	x5Touch(t, out, prefix+x5Stamp(0)+keySuffix)
	res, err := Run(ctx, opts(data, out, x5T0))
	var dbs []string
	for _, n := range x5Names(t, out) {
		if strings.HasSuffix(n, dbSuffix) {
			dbs = append(dbs, n)
		}
	}
	if err != nil && len(dbs) != 0 {
		t.Fatalf("Run failed (%v) but left a database copy %v", err, dbs)
	}
	_ = res
}

func TestX5PruneRules(t *testing.T) {
	ctx := context.Background()
	data, _ := newDataDir(t)
	out := t.TempDir()
	// Existing backups 1..5 with keys for 1, 2, 4; an orphan key at 3 and 9.
	for _, i := range []int{1, 2, 3, 4, 5} {
		if i != 3 {
			x5Touch(t, out, prefix+x5Stamp(i)+dbSuffix)
		}
	}
	for _, i := range []int{1, 2, 3, 4, 9} {
		x5Touch(t, out, prefix+x5Stamp(i)+keySuffix)
	}
	// Look-alikes that must survive.
	alikes := []string{
		prefix + x5Stamp(0) + ".db.bak", prefix + x5Stamp(0) + ".db-wal", "x" + prefix + x5Stamp(0) + dbSuffix,
		"Mediavault-" + x5Stamp(0) + dbSuffix, "mediavault-2030050T070809Z.db",
		"mediavault-" + x5Stamp(0) + ".db\n", "mediavault-" + x5Stamp(0) + ".url-signing.key.old", "mediavault.db", "url-signing.key",
		"notes.txt", prefix + x5Stamp(0) + ".db.tmp", "mediavault-" + x5Stamp(0) + dbSuffix + "x",
	}
	for _, n := range alikes {
		x5Touch(t, out, n)
	}
	dirLike := prefix + x5Stamp(-5) + dbSuffix
	os.Mkdir(filepath.Join(out, dirLike), 0o700)
	x5Touch(t, filepath.Join(out, dirLike), "inner")
	os.Symlink(filepath.Join(data, "mediavault.db"), filepath.Join(out, prefix+x5Stamp(-4)+dbSuffix))

	o := opts(data, out, x5T0.Add(20*time.Second))
	o.Keep = 3 // this one, 5 and 4
	res, err := Run(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	names := x5Names(t, out)
	for _, n := range alikes {
		if !slices.Contains(names, n) {
			t.Errorf("look-alike %q was removed", n)
		}
	}
	for _, n := range []string{dirLike, prefix + x5Stamp(-4) + dbSuffix} {
		if !slices.Contains(names, n) {
			t.Errorf("%q removed", n)
		}
	}
	if _, err := os.Stat(filepath.Join(out, dirLike, "inner")); err != nil {
		t.Errorf("directory content: %v", err)
	}
	gone := []string{x5Stamp(1) + dbSuffix, x5Stamp(2) + dbSuffix, x5Stamp(1) + keySuffix, x5Stamp(2) + keySuffix, x5Stamp(3) + keySuffix}
	for _, g := range gone {
		if slices.Contains(names, prefix+g) {
			t.Errorf("%s not pruned; pruned = %v", g, res.Pruned)
		}
	}
	for _, k := range []string{x5Stamp(4) + dbSuffix, x5Stamp(4) + keySuffix, x5Stamp(5) + dbSuffix, x5Stamp(9) + keySuffix} {
		if !slices.Contains(names, prefix+k) {
			t.Errorf("%s wrongly pruned", k)
		}
	}
	// The data directory's database is untouched through the symlink.
	if _, err := os.Stat(filepath.Join(data, "mediavault.db")); err != nil {
		t.Fatal(err)
	}
}

func TestX5KeepValues(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		keep    int
		want    int // backups left after 4 existing + 1 new; -1 = error
		wantErr bool
	}{
		{0, 5, false}, {1, 1, false}, {2, 2, false}, {5, 5, false}, {6, 5, false},
		{math.MaxInt, 5, false}, {math.MaxInt32, 5, false}, {-1, 0, true}, {math.MinInt, 0, true},
	} {
		t.Run(fmt.Sprint(tc.keep), func(t *testing.T) {
			data, _ := newDataDir(t)
			out := t.TempDir()
			for i := 1; i <= 4; i++ {
				x5Touch(t, out, prefix+x5Stamp(i)+dbSuffix)
			}
			o := opts(data, out, x5T0.Add(10*time.Second))
			o.Keep = tc.keep
			res, err := Run(ctx, o)
			if tc.wantErr {
				if err == nil {
					t.Fatal("accepted")
				}
				if len(x5Names(t, out)) != 4 {
					t.Errorf("a refused run changed the directory: %v", x5Names(t, out))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, name := range x5Names(t, out) {
				if strings.HasSuffix(name, dbSuffix) {
					n++
				}
			}
			if n != tc.want {
				t.Errorf("%d backups left, want %d", n, tc.want)
			}
			if _, err := os.Stat(res.Path); err != nil {
				t.Errorf("the new backup is gone: %v", err)
			}
		})
	}
}

// The clock stepping back (NTP, a restored VM) must not make a run delete
// the backup it just made and report success.
func TestX5ClockBehindExistingBackups(t *testing.T) {
	ctx := context.Background()
	data, _ := newDataDir(t)
	out := t.TempDir()
	x5Touch(t, out, prefix+x5Stamp(100)+dbSuffix)
	o := opts(data, out, x5T0)
	o.Keep = 1
	res, err := Run(ctx, o)
	if err != nil {
		return // refusing is fine
	}
	if _, err := os.Stat(res.Path); err != nil {
		t.Fatalf("Run reported success for %s but pruned it itself: pruned=%v", res.Path, res.Pruned)
	}
}

func TestX5SourceStates(t *testing.T) {
	ctx := context.Background()
	t.Run("corrupt header", func(t *testing.T) {
		data, out := t.TempDir(), t.TempDir()
		os.WriteFile(filepath.Join(data, "mediavault.db"), []byte(strings.Repeat("this is not sqlite ", 500)), 0o600)
		if _, err := Run(ctx, opts(data, out, x5T0)); err == nil {
			t.Fatal("accepted")
		}
		if n := x5Names(t, out); len(n) != 0 {
			t.Fatalf("left %v", n)
		}
	})
	t.Run("damaged pages", func(t *testing.T) {
		data, d := newDataDir(t)
		for range 300 {
			addPair(ctx, d)
		}
		d.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		d.Close()
		p := filepath.Join(data, "mediavault.db")
		b, _ := os.ReadFile(p)
		for i := len(b) / 3; i < len(b)/3+8192 && i < len(b); i++ {
			b[i] ^= 0xff
		}
		os.WriteFile(p, b, 0o600)
		out := t.TempDir()
		res, err := Run(ctx, opts(data, out, x5T0))
		if err == nil {
			// A backup that passed must really be sound.
			checkSnapshot(t, res.Path)
			return
		}
		if n := x5Names(t, out); len(n) != 0 {
			t.Fatalf("left %v after %v", n, err)
		}
	})
	t.Run("empty file", func(t *testing.T) {
		data, out := t.TempDir(), t.TempDir()
		os.WriteFile(filepath.Join(data, "mediavault.db"), nil, 0o600)
		if _, err := Run(ctx, opts(data, out, x5T0)); err == nil {
			t.Fatal("an empty database was reported as backed up")
		}
		if n := x5Names(t, out); len(n) != 0 {
			t.Fatalf("left %v", n)
		}
		if st, _ := os.Stat(filepath.Join(data, "mediavault.db")); st.Size() != 0 {
			t.Error("source changed")
		}
	})
	t.Run("missing and directory", func(t *testing.T) {
		data, out := t.TempDir(), t.TempDir()
		if _, err := Run(ctx, opts(data, out, x5T0)); err == nil {
			t.Fatal("missing accepted")
		}
		if _, err := os.Stat(filepath.Join(data, "mediavault.db")); err == nil {
			t.Fatal("the backup created the database")
		}
		os.Mkdir(filepath.Join(data, "mediavault.db"), 0o700)
		if _, err := Run(ctx, opts(data, out, x5T0)); err == nil {
			t.Fatal("directory accepted")
		}
	})
	t.Run("a symlinked database", func(t *testing.T) {
		data, out, other := t.TempDir(), t.TempDir(), t.TempDir()
		d, _ := db.Open(ctx, filepath.Join(other, "real.db"))
		d.Close()
		os.Symlink(filepath.Join(other, "real.db"), filepath.Join(data, "mediavault.db"))
		if _, err := Run(ctx, opts(data, out, x5T0)); err == nil {
			t.Log("a database symlinked out of the data directory was backed up")
		}
	})
	t.Run("older schema", func(t *testing.T) {
		data, out := t.TempDir(), t.TempDir()
		p := filepath.Join(data, "mediavault.db")
		d, err := db.OpenAt(ctx, p, 1)
		if err != nil {
			t.Fatal(err)
		}
		d.Close()
		res, err := Run(ctx, opts(data, out, x5T0))
		if err != nil {
			t.Fatal(err)
		}
		if res.SchemaVersion != 1 {
			t.Errorf("schema %d", res.SchemaVersion)
		}
		src, _ := db.OpenExisting(ctx, p)
		defer src.Close()
		if v, _ := db.SchemaVersion(ctx, src); v != 1 {
			t.Errorf("the backup migrated the source to %d", v)
		}
	})
	t.Run("newer schema", func(t *testing.T) {
		data, out := t.TempDir(), t.TempDir()
		p := filepath.Join(data, "mediavault.db")
		d, _ := db.Open(ctx, p)
		d.Exec(`INSERT INTO schema_migrations VALUES (?, 'future.sql', 1)`, db.HeadVersion()+1)
		d.Close()
		res, err := Run(ctx, opts(data, out, x5T0))
		if err != nil {
			t.Fatalf("a plain copy of a newer database should work: %v", err)
		}
		if res.SchemaVersion != db.HeadVersion()+1 {
			t.Errorf("schema %d", res.SchemaVersion)
		}
	})
}

func TestX5WALUncheckpointed(t *testing.T) {
	ctx := context.Background()
	data, d := newDataDir(t)
	// Keep every commit in the WAL.
	conn, err := d.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA wal_autocheckpoint(0)`); err != nil {
		t.Fatal(err)
	}
	for range 50 {
		if err := db.Tx(ctx, d, func(tx *sql.Tx) error {
			id := db.NewID()
			_, err := tx.ExecContext(ctx, `INSERT INTO libraries (id, name, kind, created_at, updated_at) VALUES (?, ?, 'movies', 1, 1)`, id, id)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO library_folders (id, library_id, root, path) VALUES (?, ?, 'films', ?)`, db.NewID(), id, id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	st, err := os.Stat(filepath.Join(data, "mediavault.db-wal"))
	if err != nil || st.Size() == 0 {
		t.Skip("no WAL content to test with")
	}
	out := t.TempDir()
	res, err := Run(ctx, opts(data, out, x5T0))
	if err != nil {
		t.Fatal(err)
	}
	if n := checkSnapshot(t, res.Path); n != 50 {
		t.Fatalf("backup holds %d of 50 committed pairs", n)
	}
	if n := x5Names(t, out); len(n) != 1 {
		t.Fatalf("out dir: %v", n)
	}
}

func TestX5ModesWhateverTheUmask(t *testing.T) {
	ctx := context.Background()
	data, _ := newDataDir(t)
	os.WriteFile(filepath.Join(data, keyName), bytes.Repeat([]byte("k"), 32), 0o644)
	for _, mask := range []int{0, 0o022, 0o077} {
		old := syscall.Umask(mask)
		out := t.TempDir()
		res, err := Run(ctx, opts(data, out, x5T0))
		syscall.Umask(old)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{res.Path, res.KeyPath} {
			st, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm() != 0o600 {
				t.Errorf("umask %04o: %s is %v", mask, filepath.Base(p), st.Mode().Perm())
			}
		}
		// Never a world-readable window: nothing else in the directory.
		if n := x5Names(t, out); len(n) != 2 {
			t.Errorf("umask %04o: %v", mask, n)
		}
	}
}

func TestX5InterruptLeavesNoBackupName(t *testing.T) {
	ctx := context.Background()
	data, d := newDataDir(t)
	for range 4 {
		db.Tx(ctx, d, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO people (id, name, name_key, sort_name) SELECT hex(randomblob(16)), hex(randomblob(64)), hex(randomblob(16)), '' FROM (WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c LIMIT 20000) SELECT x FROM c)`)
			return err
		})
	}
	os.WriteFile(filepath.Join(data, keyName), bytes.Repeat([]byte("k"), 32), 0o600)
	for _, delay := range []time.Duration{0, 100 * time.Microsecond, time.Millisecond, 5 * time.Millisecond, 20 * time.Millisecond, 60 * time.Millisecond} {
		out := t.TempDir()
		cctx, cancel := context.WithCancel(ctx)
		time.AfterFunc(delay, cancel)
		res, err := Run(cctx, opts(data, out, x5T0))
		cancel()
		names := x5Names(t, out)
		if err != nil {
			for _, n := range names {
				if ownName.MatchString(n) && strings.HasSuffix(n, dbSuffix) {
					t.Errorf("delay %v: error %v but %s exists", delay, err, n)
				}
				if strings.HasSuffix(n, ".tmp") {
					t.Errorf("delay %v: temp file %s left", delay, n)
				}
			}
			continue
		}
		checkSnapshot(t, res.Path)
	}
	// Canceled before it starts.
	out := t.TempDir()
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Run(cctx, opts(data, out, x5T0)); err == nil {
		t.Error("canceled context accepted")
	}
	if n := x5Names(t, out); len(n) != 0 {
		t.Errorf("left %v", n)
	}
}

func TestX5KeyEdgeCases(t *testing.T) {
	ctx := context.Background()
	secret := "TOPSECRETKEYMATERIAL-0123456789abcdef"
	t.Run("too large", func(t *testing.T) {
		data, _ := newDataDir(t)
		os.WriteFile(filepath.Join(data, keyName), []byte(strings.Repeat(secret, 4000)), 0o600)
		out := t.TempDir()
		_, err := Run(ctx, opts(data, out, x5T0))
		if err == nil {
			t.Fatal("accepted")
		}
		if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("key in error: %v", err)
		}
		for _, n := range x5Names(t, out) {
			if strings.HasSuffix(n, ".tmp") {
				t.Errorf("temp left %s", n)
			}
		}
	})
	t.Run("symlink out of the data directory", func(t *testing.T) {
		data, _ := newDataDir(t)
		other := t.TempDir()
		os.WriteFile(filepath.Join(other, "k"), []byte(secret), 0o600)
		os.Symlink(filepath.Join(other, "k"), filepath.Join(data, keyName))
		out := t.TempDir()
		res, err := Run(ctx, opts(data, out, x5T0))
		if err == nil && res.KeyPath != "" {
			if b, _ := os.ReadFile(res.KeyPath); string(b) == secret {
				t.Error("a key outside the data directory was copied through a link")
			}
		}
		if err != nil && strings.Contains(err.Error(), "SECRET") {
			t.Errorf("key in error %v", err)
		}
	})
	t.Run("key is a directory", func(t *testing.T) {
		data, _ := newDataDir(t)
		os.Mkdir(filepath.Join(data, keyName), 0o700)
		out := t.TempDir()
		_, err := Run(ctx, opts(data, out, x5T0))
		if err == nil {
			t.Log("a directory in place of the key was accepted")
		}
	})
	t.Run("exact copy", func(t *testing.T) {
		data, _ := newDataDir(t)
		raw := []byte("\x00\xffbinary\nkey\r\n")
		os.WriteFile(filepath.Join(data, keyName), raw, 0o600)
		res, err := Run(ctx, opts(data, t.TempDir(), x5T0))
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(res.KeyPath); !bytes.Equal(b, raw) {
			t.Errorf("copy differs: %q", b)
		}
	})
	t.Run("nested key name", func(t *testing.T) {
		data, _ := newDataDir(t)
		os.MkdirAll(filepath.Join(data, "secrets"), 0o700)
		os.WriteFile(filepath.Join(data, "secrets", "key"), []byte(secret), 0o600)
		o := opts(data, t.TempDir(), x5T0)
		o.KeyFile = "secrets/key"
		res, err := Run(ctx, o)
		if err != nil || res.KeyPath == "" {
			t.Fatalf("%+v %v", res, err)
		}
	})
	t.Run("escaping names", func(t *testing.T) {
		data, _ := newDataDir(t)
		for _, o := range []Options{
			{Database: "../mediavault.db", KeyFile: keyName},
			{Database: "/abs.db"},
			{Database: "mediavault.db", KeyFile: "../k"},
			{Database: "mediavault.db", KeyFile: "/etc/passwd"},
			{Database: ""},
		} {
			o.DataDir, o.OutDir = data, t.TempDir()
			if _, err := Run(ctx, o); err == nil {
				t.Errorf("accepted %+v", o)
			}
		}
	})
}

// Restore as documented: copy the file in as mediavault.db, no -wal/-shm,
// the key as url-signing.key; the server database opens and works.
func TestX5RestoreYieldsWorkingDatabase(t *testing.T) {
	ctx := context.Background()
	for _, version := range []int{0, 1} { // 0 = head
		t.Run(fmt.Sprint("version ", version), func(t *testing.T) {
			data := t.TempDir()
			p := filepath.Join(data, "mediavault.db")
			var d *sql.DB
			var err error
			if version == 0 {
				d, err = db.Open(ctx, p)
			} else {
				d, err = db.OpenAt(ctx, p, version)
			}
			if err != nil {
				t.Fatal(err)
			}
			if version == 0 {
				for range 25 {
					addPair(ctx, d)
				}
			} else {
				d.Exec(`INSERT INTO libraries (id, name, kind, created_at, updated_at) VALUES ('l1', 'Films', 'movies', 1, 1)`)
			}
			os.WriteFile(filepath.Join(data, keyName), bytes.Repeat([]byte("k"), 32), 0o600)
			out := t.TempDir()
			res, err := Run(ctx, opts(data, out, x5T0))
			if err != nil {
				t.Fatal(err)
			}
			d.Close()

			fresh := t.TempDir()
			b, _ := os.ReadFile(res.Path)
			if err := os.WriteFile(filepath.Join(fresh, "mediavault.db"), b, 0o600); err != nil {
				t.Fatal(err)
			}
			kb, _ := os.ReadFile(res.KeyPath)
			os.WriteFile(filepath.Join(fresh, keyName), kb, 0o600)
			r, err := db.Open(ctx, filepath.Join(fresh, "mediavault.db"))
			if err != nil {
				t.Fatalf("restored database does not open: %v", err)
			}
			defer r.Close()
			var n int
			if err := r.QueryRow(`SELECT count(*) FROM libraries`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			want := 25
			if version == 1 {
				want = 1
			}
			if n != want {
				t.Errorf("%d libraries, want %d", n, want)
			}
			if v, _ := db.SchemaVersion(ctx, r); v != db.HeadVersion() {
				t.Errorf("restored database at %d, want head", v)
			}
			if err := addPair(ctx, r); err != nil {
				t.Fatalf("restored database cannot be written: %v", err)
			}
			var mode string
			r.QueryRow(`PRAGMA journal_mode`).Scan(&mode)
			if mode != "wal" {
				t.Errorf("journal mode %s", mode)
			}
			var fk int
			r.QueryRow(`PRAGMA foreign_keys`).Scan(&fk)
			if fk != 1 {
				t.Error("foreign keys off")
			}
		})
	}
}

var x5Secretish = regexp.MustCompile(`SECRET`)

func TestX5ResultStringsCarryNoKey(t *testing.T) {
	ctx := context.Background()
	data, _ := newDataDir(t)
	os.WriteFile(filepath.Join(data, keyName), []byte("SECRETSECRETSECRETSECRETSECRETSECRET"), 0o600)
	res, err := Run(ctx, opts(data, t.TempDir(), x5T0))
	if err != nil {
		t.Fatal(err)
	}
	if x5Secretish.MatchString(fmt.Sprintf("%+v", res)) {
		t.Fatal("key in result")
	}
	_ = fs.ErrNotExist
}
