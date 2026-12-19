package servercmd

import (
	"bytes"
	"context"
	"crypto/sha512"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/librarykeys"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/server"
)

type rotationFixture struct {
	env      map[string]string
	a, ba, b string
	libs     []string
	idA, idB [16]byte
}

func newRotation(t *testing.T) *rotationFixture {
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

	env["MEDIAVAULT_MEDIA_URL"] = "http://127.0.0.1:1"
	env["MEDIAVAULT_VIDEO_WATCH"] = "off"
	r := &rotationFixture{env: env, a: fileA, ba: fileBA, b: fileB}
	r.idA = r.config(t, fileA).Keyring.RootKeyID()
	r.idB = r.config(t, fileB).Keyring.RootKeyID()
	f := r.open(t, fileA)
	defer f.close()
	for range 5 {
		lib, err := accesstest.CreateLibraryWith(ctx, f.d, f.keys, db.NewID(), "movies", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.libs = append(r.libs, lib.ID)
	}
	return r
}

func (r *rotationFixture) config(t *testing.T, file string) server.Config {
	t.Helper()
	r.env["MEDIAVAULT_KEY_FILE"] = file
	cfg, err := config.LoadServer(func(k string) string { return r.env[k] })
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

type rotationDB struct {
	d     *sql.DB
	st    objectstore.Store
	keys  *librarykeys.Keys
	close func()
}

func (r *rotationFixture) open(t *testing.T, file string) *rotationDB {
	t.Helper()
	return openRotationDB(t, r.config(t, file))
}

func openRotationDB(t *testing.T, cfg server.Config) *rotationDB {
	t.Helper()
	d, err := server.OpenDB(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	st, err := server.OpenStore(cfg.Store)
	if err != nil {
		d.Close()
		t.Fatal(err)
	}
	closeAll := sync.OnceFunc(func() { st.(io.Closer).Close(); d.Close() })
	t.Cleanup(closeAll)
	return &rotationDB{d, st, librarykeys.New(d, cfg.Keyring, st), closeAll}
}

// TestKeysRotateRoot: with a key file holding a new root line above the
// old one, rotate-root moves every library key under the new root and
// rewrites its object, on whichever database the run uses; a key file of
// the new root alone then opens every key. It prints counts, never a
// root key id.
func TestKeysRotateRoot(t *testing.T) {
	ctx := t.Context()
	r := newRotation(t)
	env, idA, idB := r.env, r.idA, r.idB
	// A key file of root B alone cannot open them yet.
	env["MEDIAVAULT_KEY_FILE"] = r.b
	if out, errOut, code := runCmd(env, "keys", "rotate-root"); code == 0 || !strings.Contains(errOut, "keep the old root line") ||
		strings.Contains(out+errOut, hex.EncodeToString(idA[:])) {
		t.Fatalf("rotate-root without the old root: exit %d, %s", code, errOut)
	}

	env["MEDIAVAULT_KEY_FILE"] = r.ba
	out, errOut, code := runCmd(env, "keys", "rotate-root", "--batch", "2")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "older root key: 5 library keys before, 0 left") || !strings.Contains(out, "every library key is wrapped under the current root key") {
		t.Fatalf("output %q", out)
	}
	for _, id := range [][16]byte{idA, idB} {
		if s := out + errOut; strings.Contains(s, hex.EncodeToString(id[:])) || strings.Contains(strings.ToLower(s), hex.EncodeToString(id[:4])) {
			t.Fatalf("a root key id was printed")
		}
	}

	// Every row is under B, and root B alone opens every key and finds
	// every object as its row says.
	f := r.open(t, r.b)
	d, keys := f.d, f.keys
	var n int
	if err := d.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_keys WHERE root_key_id = ?`, hex.EncodeToString(idB[:])).Scan(&n); err != nil || n != len(r.libs) {
		t.Fatalf("%d of %d keys under the new root (%v)", n, len(r.libs), err)
	}
	if err := keys.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range r.libs {
		k, err := keys.KEK(ctx, id, 1)
		if err != nil {
			t.Fatal(err)
		}
		k.Zero()
	}

	f.close()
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

// Block the second Put of the first batch. Both rows have committed,
// but only the first object's new bytes have reached the store.
type blockingStore struct {
	objectstore.Store
	puts int
}

func (s *blockingStore) Put(ctx context.Context, key string, r io.Reader, n int64, sum []byte) error {
	s.puts++
	if s.puts == 2 {
		if _, err := os.Stdout.WriteString("ready"); err != nil {
			return err
		}
		// The parent holds stdin open until it kills us.
		_, err := io.ReadFull(os.Stdin, make([]byte, 1))
		return err
	}
	return s.Store.Put(ctx, key, r, n, sum)
}

type keyState struct {
	library, root       string
	generation, created int64
	wrapped, object     []byte
}

func (r *rotationFixture) snapshot(t *testing.T) []keyState {
	t.Helper()
	f := r.open(t, r.ba)
	defer f.close()
	rows, err := f.d.QueryContext(t.Context(), `SELECT library_id, generation, root_key_id, wrapped_kek, created_at FROM library_keys ORDER BY library_id, generation`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var states []keyState
	for rows.Next() {
		var s keyState
		if err := rows.Scan(&s.library, &s.generation, &s.root, &s.wrapped, &s.created); err != nil {
			t.Fatal(err)
		}
		obj, err := f.st.Get(t.Context(), fmt.Sprintf("k/%s/%d", s.library, s.generation), 0, -1)
		if err != nil {
			t.Fatal(err)
		}
		s.object, err = io.ReadAll(obj)
		obj.Close()
		if err != nil {
			t.Fatal(err)
		}
		states = append(states, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(states) != len(r.libs) {
		t.Fatal("unexpected key count")
	}
	return states
}

func (r *rotationFixture) interrupt(t *testing.T) []keyState {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestKeysRotateRootInterrupted$")
	r.env["MEDIAVAULT_KEY_FILE"] = r.ba
	cmd.Env = []string{"ROTATION_CHILD=1"}
	for k, v := range r.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	signal, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	hold, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var msg [5]byte
	_, readErr := io.ReadFull(signal, msg[:])
	killErr := cmd.Process.Kill()
	waitErr := cmd.Wait()
	if readErr != nil || string(msg[:]) != "ready" || killErr != nil || waitErr == nil || cmd.ProcessState.Exited() {
		t.Fatalf("interrupt rotation: signal %v, kill %v, wait %v", readErr, killErr, waitErr)
	}
	states := r.snapshot(t)
	var old, newCount, stale int
	for _, s := range states {
		switch s.root {
		case hex.EncodeToString(r.idA[:]):
			old++
		case hex.EncodeToString(r.idB[:]):
			newCount++
		}
		if !bytes.Equal(s.wrapped, s.object) {
			stale++
		}
	}
	if old != 3 || newCount != 2 || stale != 1 {
		t.Fatalf("after kill: %d old, %d new, %d stale", old, newCount, stale)
	}
	return states
}

func (r *rotationFixture) fingerprints(t *testing.T, file string) map[string]string {
	f := r.open(t, file)
	defer f.close()
	result := map[string]string{}
	for _, id := range r.libs {
		k, err := f.keys.KEK(t.Context(), id, 1)
		if err != nil {
			t.Fatal(err)
		}
		mac, err := k.MAC(sha512.New384, []byte("fingerprint"))
		k.Zero()
		if err != nil {
			t.Fatal(err)
		}
		result[id] = string(mac)
	}
	return result
}

func (r *rotationFixture) rotate(t *testing.T) {
	t.Helper()
	r.env["MEDIAVAULT_KEY_FILE"] = r.ba
	if _, _, code := runCmd(r.env, "keys", "rotate-root", "--batch", "2"); code != 0 {
		t.Fatalf("rotate-root exit %d", code)
	}
}

func TestKeysRotateRootInterrupted(t *testing.T) {
	if os.Getenv("ROTATION_CHILD") == "1" {
		cfg, err := config.LoadServer(os.Getenv)
		if err != nil {
			t.Fatal(err)
		}
		f := openRotationDB(t, cfg)
		_, err = librarykeys.New(f.d, cfg.Keyring, &blockingStore{Store: f.st}).RotateRoot(t.Context(), 2)
		t.Fatalf("rotation returned: %v", err)
	}
	r := newRotation(t)
	before := r.fingerprints(t, r.a)
	r.interrupt(t)
	r.rotate(t)
	// Inspect the command's work before any start-up Sync can repair it.
	for _, s := range r.snapshot(t) {
		if s.root != hex.EncodeToString(r.idB[:]) || !bytes.Equal(s.wrapped, s.object) {
			t.Fatal("rotation left an old row or stale object")
		}
	}
	if !maps.Equal(before, r.fingerprints(t, r.b)) {
		t.Fatal("rotation changed a KEK")
	}
}

func TestKeysRotateRootStartup(t *testing.T) {
	r := newRotation(t)
	before := r.interrupt(t)
	start := func(file string) error {
		cfg := r.config(t, file)
		ctx, cancel := context.WithCancel(t.Context())
		s, err := server.Start(ctx, cfg, "test", slog.New(slog.DiscardHandler), nil, []coregen.ServiceName{coregen.ServiceNameVideo})
		cancel()
		if err == nil {
			s.Close(context.Background())
		}
		return err
	}
	err := start(r.b)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("root key %x, which library keys are wrapped under, is not in MEDIAVAULT_KEY_FILE", r.idA)) {
		t.Fatal("expected start-up refusal for the missing old root")
	}
	if !reflect.DeepEqual(before, r.snapshot(t)) {
		t.Fatal("refused start changed key rows or objects")
	}
	if err := start(r.ba); err != nil {
		t.Fatal("start with both roots failed")
	}
}

func TestKeysRotateRootBlob(t *testing.T) {
	r := newRotation(t)
	ctx := t.Context()
	plain := []byte("published before rotation")
	lib := r.libs[0]
	read := func(s *blobs.Service, id string) {
		t.Helper()
		reader, err := s.Open(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		got, err := io.ReadAll(reader)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("wrong blob plaintext (%v)", err)
		}
	}
	f := r.open(t, r.a)
	svc := blobs.New(f.d, f.keys, f.st, nil)
	b, err := svc.Publish(ctx, blobs.PublishRequest{LibraryID: lib, Kind: blobs.Original, Size: int64(len(plain)), Reader: bytes.NewReader(plain)})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Tx(ctx, f.d, func(tx *sql.Tx) error { return svc.Commit(ctx, tx, b.ID, lib) }); err != nil {
		t.Fatal(err)
	}
	read(svc, b.ID)
	f.close()
	r.rotate(t)
	fresh := r.open(t, r.b)
	defer fresh.close()
	read(blobs.New(fresh.d, fresh.keys, fresh.st, nil), b.ID)
}
