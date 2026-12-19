package librarykeys

import (
	"bytes"
	"context"
	"crypto/sha512"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

type fixture struct {
	d     *sql.DB
	kr    *vault.Keyring
	store *objectstore.FS
	k     *Keys
}

func keyring(t *testing.T) *vault.Keyring {
	t.Helper()
	kr, err := vault.ParseKeyFile(vault.GenerateKeyFile())
	if err != nil {
		t.Fatal(err)
	}
	return kr
}

func setup(t *testing.T) *fixture {
	t.Helper()
	d, err := db.OpenTest(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	store, err := objectstore.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	kr := keyring(t)
	return &fixture{d: d, kr: kr, store: store, k: New(d, kr, store)}
}

// createLibrary creates a library through core/access with these keys as
// its key hook. core/access refuses native libraries until they can be
// bound, so a native one is written by hand, as that create will do: the
// row and its key in one transaction, then the key object.
func (f *fixture) createLibrary(t *testing.T, mode string) string {
	t.Helper()
	ctx := context.Background()
	if mode == "vault" {
		l, err := accesstest.CreateLibraryWith(ctx, f.d, f.k, db.NewID(), "movies", nil)
		if err != nil {
			t.Fatal(err)
		}
		return l.ID
	}
	id := db.NewID()
	err := db.Tx(ctx, f.d, func(tx *sql.Tx) error {
		if err := accesstest.InsertOwner(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO libraries (id, name, kind, created_at, updated_at, owner_id, source_mode) VALUES (?, ?, 'movies', 1, 1, ?, ?)`, id, id, accesstest.OwnerID, mode); err != nil {
			return err
		}
		return f.k.Ensure(ctx, tx, id)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.k.PutObject(ctx, id); err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *fixture) object(t *testing.T, key string) []byte {
	t.Helper()
	r, err := f.store.Get(context.Background(), key, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestEnsureAndPutObject(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	for _, mode := range []string{"vault", "native"} {
		id := f.createLibrary(t, mode)
		var n, gen int64
		var wrapped []byte
		var root string
		if err := f.d.QueryRowContext(ctx, `SELECT COUNT(*), MAX(generation) FROM library_keys WHERE library_id = ?`, id).Scan(&n, &gen); err != nil || n != 1 || gen != 1 {
			t.Fatalf("%s: rows %d gen %d, %v", mode, n, gen, err)
		}
		if err := f.d.QueryRowContext(ctx, `SELECT wrapped_kek, root_key_id FROM library_keys WHERE library_id = ?`, id).Scan(&wrapped, &root); err != nil {
			t.Fatal(err)
		}
		cur := f.kr.RootKeyID()
		if len(wrapped) != vault.WrappedKeySize || root != hex.EncodeToString(cur[:]) {
			t.Fatalf("%s: wrapped %d bytes, root %s", mode, len(wrapped), root)
		}
		if got := f.object(t, "k/"+id+"/1"); !bytes.Equal(got, wrapped) {
			t.Fatalf("%s: object differs from wrapped_kek", mode)
		}
		// Idempotent: a second Ensure keeps the key.
		if err := db.Tx(ctx, f.d, func(tx *sql.Tx) error { return f.k.Ensure(ctx, tx, id) }); err != nil {
			t.Fatal(err)
		}
		var again []byte
		if err := f.d.QueryRowContext(ctx, `SELECT wrapped_kek FROM library_keys WHERE library_id = ?`, id).Scan(&again); err != nil || !bytes.Equal(again, wrapped) {
			t.Fatalf("%s: second Ensure changed the key: %v", mode, err)
		}
	}
}

func TestEnsureErrorRollsBack(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	// A library row that does not exist makes the key insert fail on
	// its foreign key; the caller's earlier insert must go with it.
	other := db.NewID()
	err := db.Tx(ctx, f.d, func(tx *sql.Tx) error {
		if err := accesstest.InsertOwner(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO libraries (id, name, kind, created_at, updated_at, owner_id) VALUES (?, 'x', 'movies', 1, 1, ?)`, other, accesstest.OwnerID); err != nil {
			return err
		}
		return f.k.Ensure(ctx, tx, db.NewID())
	})
	if err == nil {
		t.Fatal("Ensure for a missing library succeeded")
	}
	var n int
	if err := f.d.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM libraries) + (SELECT COUNT(*) FROM library_keys)`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows left after rollback: %d, %v", n, err)
	}
	// A malformed id is refused before any SQL.
	err = db.Tx(ctx, f.d, func(tx *sql.Tx) error { return f.k.Ensure(ctx, tx, "../x") })
	if err == nil {
		t.Fatal("malformed id accepted")
	}
	if _, err := f.k.KEK(ctx, strings.ToUpper(db.NewID()), 1); err == nil {
		t.Fatal("upper-case id accepted")
	}
}

func TestSyncRewritesMissingObject(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	id := f.createLibrary(t, "vault")
	want := f.object(t, "k/"+id+"/1")
	if err := f.store.Delete(ctx, "k/"+id+"/1"); err != nil {
		t.Fatal(err)
	}
	if err := f.k.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.object(t, "k/"+id+"/1"); !bytes.Equal(got, want) {
		t.Fatal("rewritten object differs")
	}
	if err := f.k.Sync(ctx); err != nil { // nothing missing: a no-op
		t.Fatal(err)
	}
}

func TestSyncRefusesUnknownRoot(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	id := f.createLibrary(t, "vault")
	if err := f.store.Delete(ctx, "k/"+id+"/1"); err != nil {
		t.Fatal(err)
	}
	err := New(f.d, keyring(t), f.store).Sync(ctx)
	if err == nil {
		t.Fatal("Sync accepted a key file without the root key")
	}
	root := f.kr.RootKeyID()
	msg := err.Error()
	if strings.Contains(msg, "\n") || !strings.Contains(msg, hex.EncodeToString(root[:])) || !strings.Contains(msg, "MEDIAVAULT_KEY_FILE") {
		t.Fatalf("error = %q", msg)
	}
	if _, err := f.store.Head(ctx, "k/"+id+"/1"); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("refused Sync wrote objects: %v", err)
	}
}

func TestKEKRoundTripAndCache(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	id := f.createLibrary(t, "native")
	kek, err := f.k.KEK(ctx, id, 1)
	if err != nil {
		t.Fatal(err)
	}
	// The KEK is the one under the wrap: a DEK it wraps opens with a
	// fresh Keys' unwrap of the same row.
	lib, _ := RawID(id)
	var buf bytes.Buffer
	w, kb, err := vault.NewWriter(&buf, kek, lib, 1, vault.Context{BlobID: "b", Kind: "media"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	fresh, err := New(f.d, f.kr, f.store).KEK(ctx, id, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vault.UnwrapDEK(fresh, kb.WrappedDEK[:], "b", lib, 1); err != nil {
		t.Fatalf("KEK does not open its DEK: %v", err)
	}
	if _, err := f.k.KEK(ctx, id, 2); !errors.Is(err, ErrNoKey) {
		t.Fatalf("missing generation: %v", err)
	}
	// A caller zeroing its copy leaves the cached KEK intact.
	kek.Zero()
	again, err := f.k.KEK(ctx, id, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := again.MAC(sha512.New384, nil); err != nil {
		t.Fatalf("cache returned a zeroed key: %v", err)
	}
	// The cache stays bounded: full, a miss evicts one entry.
	clear(f.k.cache)
	for i := range cacheSize {
		k, err := vault.KeyFromBytes(bytes.Repeat([]byte{0x5a}, vault.KeySize))
		if err != nil {
			t.Fatal(err)
		}
		f.k.cache[cacheKey{generation: uint32(i + 10)}] = k
	}
	if _, err := f.k.KEK(ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.k.cache[cacheKey{lib, 1}]; !ok || len(f.k.cache) != cacheSize {
		t.Fatalf("cache holds %d, new entry %v", len(f.k.cache), ok)
	}
}

func TestKeysNeverPrinted(t *testing.T) {
	f := setup(t)
	secret := bytes.Repeat([]byte{0xa7, 0x3c, 0x91, 0x5e}, vault.KeySize/4)
	k, err := vault.KeyFromBytes(secret)
	if err != nil {
		t.Fatal(err)
	}
	f.k.cache[cacheKey{generation: 1}] = k
	secrettest.NeverPrinted(t, "Keys", f.k, secret)
}
