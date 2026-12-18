package servercmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/librarykeys"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/server"
)

// TestKeysRotateRoot: with a key file holding a new root line above the
// old one, rotate-root moves every library key under the new root and
// rewrites its object, on whichever database the run uses; a key file of
// the new root alone then opens every key. It prints counts, never a
// root key id.
func TestKeysRotateRoot(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	fa := bytes.Split(vault.GenerateKeyFile(), []byte{'\n'}) // header, root A, server, ""
	fb := bytes.Split(vault.GenerateKeyFile(), []byte{'\n'})
	write := func(name string, lines ...[]byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, append(bytes.Join(lines, []byte{'\n'}), '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	fileA, fileBA, fileB := write("a.keys", fa[0], fa[1], fa[2]), write("ba.keys", fa[0], fb[1], fa[1], fa[2]), write("b.keys", fa[0], fb[1], fa[2])

	env := map[string]string{
		"MEDIAVAULT_DATA_DIR": filepath.Join(dir, "data"), "MEDIAVAULT_KEY_FILE": fileA,
		"MEDIAVAULT_STORE": "fs", "MEDIAVAULT_STORE_DIR": filepath.Join(dir, "store"),
	}
	if db.TestPostgresURL() != "" {
		dsn, drop, err := db.NewTestPostgresSchema(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(drop)
		file := filepath.Join(dir, "postgres-url")
		if err := os.WriteFile(file, []byte(dsn), 0o600); err != nil {
			t.Fatal(err)
		}
		env["MEDIAVAULT_DATABASE"], env["MEDIAVAULT_POSTGRES_URL_FILE"] = "postgres", file
	}
	open := func(keyFile string) (*sql.DB, *librarykeys.Keys, func()) {
		env["MEDIAVAULT_KEY_FILE"] = keyFile
		cfg, err := config.LoadServer(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		d, err := server.OpenDB(ctx, cfg, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		st, err := server.OpenStore(cfg.Store)
		if err != nil {
			t.Fatal(err)
		}
		return d, librarykeys.New(d, cfg.Keyring, st), func() { st.(interface{ Close() error }).Close(); d.Close() }
	}

	// Five libraries under root A.
	d, keys, closeAll := open(fileA)
	var libs []string
	for range 5 {
		id := db.NewID()
		err := db.Tx(ctx, d, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO libraries (id, name, kind, created_at, updated_at, source_mode) VALUES (?, ?, 'movies', 1, 1, 'vault')`, id, id); err != nil {
				return err
			}
			return keys.Ensure(ctx, tx, id)
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := keys.PutObject(ctx, id); err != nil {
			t.Fatal(err)
		}
		libs = append(libs, id)
	}
	closeAll()

	// A key file of root B alone cannot open them yet.
	env["MEDIAVAULT_KEY_FILE"] = fileB
	krA, _ := vault.ParseKeyFile(append(bytes.Join([][]byte{fa[0], fa[1], fa[2]}, []byte{'\n'}), '\n'))
	krB, _ := vault.ParseKeyFile(append(bytes.Join([][]byte{fa[0], fb[1], fa[2]}, []byte{'\n'}), '\n'))
	idA, idB := krA.RootKeyID(), krB.RootKeyID()
	if out, errOut, code := runCmd(env, "keys", "rotate-root"); code == 0 || !strings.Contains(errOut, "keep the old root line") ||
		strings.Contains(out+errOut, hex.EncodeToString(idA[:])) {
		t.Fatalf("rotate-root without the old root: exit %d, %s", code, errOut)
	}

	env["MEDIAVAULT_KEY_FILE"] = fileBA
	out, errOut, code := runCmd(env, "keys", "rotate-root", "--batch", "2")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "older root key: 5 library keys before, 0 left") || !strings.Contains(out, "every library key is wrapped under the current root key") {
		t.Fatalf("output %q", out)
	}
	for _, id := range [][16]byte{idA, idB} {
		if s := out + errOut; strings.Contains(s, hex.EncodeToString(id[:])) || strings.Contains(strings.ToLower(s), hex.EncodeToString(id[:4])) {
			t.Fatalf("a root key id was printed: %q", s)
		}
	}

	// Every row is under B, and root B alone opens every key and finds
	// every object as its row says.
	d, keys, closeAll = open(fileB)
	defer closeAll()
	var n int
	if err := d.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_keys WHERE root_key_id = ?`, hex.EncodeToString(idB[:])).Scan(&n); err != nil || n != len(libs) {
		t.Fatalf("%d of %d keys under the new root (%v)", n, len(libs), err)
	}
	if err := keys.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range libs {
		k, err := keys.KEK(ctx, id, 1)
		if err != nil {
			t.Fatal(err)
		}
		k.Zero()
	}

	// Again: nothing left to move.
	out, _, code = runCmd(env, "keys", "rotate-root")
	if code != 0 || strings.Contains(out, "older root key") {
		t.Fatalf("second run: exit %d, %q", code, out)
	}
}

func TestKeysRotateRootNeedsItsSettings(t *testing.T) {
	_, errOut, code := runCmd(map[string]string{"MEDIAVAULT_DATA_DIR": t.TempDir()}, "keys", "rotate-root")
	if code != 2 || !strings.Contains(errOut, "MEDIAVAULT_KEY_FILE: required") || !strings.Contains(errOut, "MEDIAVAULT_STORE: required") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if _, _, code := runCmd(nil, "keys", "rotate-root", "--batch", "0"); code != 2 {
		t.Fatalf("--batch 0: exit %d", code)
	}
}
