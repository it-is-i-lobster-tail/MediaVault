package librarykeys

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

func TestMalformedIDsRefusedEverywhere(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	good := db.NewID()
	bad := []string{
		"", "../x", strings.ToUpper(good), good[:35], good + "0", strings.Replace(good, good[:1], "g", 1),
		strings.Replace(good, "-", "_", 1), "k/" + good, good + "/../" + good, " " + good[1:],
		strings.Repeat("0", 36), good[:8] + good[9:] + "-",
	}
	for _, id := range bad {
		if id == strings.Repeat("0", 36) {
			continue // wrong shape: no dashes
		}
		if err := db.Tx(ctx, f.d, func(tx *sql.Tx) error { return f.k.Ensure(ctx, tx, id) }); err == nil {
			t.Errorf("Ensure accepted %q", id)
		}
		if err := f.k.PutObject(ctx, id); err == nil {
			t.Errorf("PutObject accepted %q", id)
		}
		if _, err := f.k.KEK(ctx, id, 1); err == nil {
			t.Errorf("KEK accepted %q", id)
		}
	}
}

func TestEnsureTwiceAndConcurrent(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	id := db.NewID()
	err := db.Tx(ctx, f.d, func(tx *sql.Tx) error {
		// By hand: the test needs the create's transaction for itself.
		if err := accesstest.InsertOwner(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO libraries (id, name, kind, created_at, updated_at, owner_id) VALUES (?, 'x', 'movies', 1, 1, ?)`, id, accesstest.OwnerID); err != nil {
			return err
		}
		if err := f.k.Ensure(ctx, tx, id); err != nil {
			return err
		}
		return f.k.Ensure(ctx, tx, id) // twice in one transaction
	})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 { // concurrent transactions on the same library
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- db.Tx(ctx, f.d, func(tx *sql.Tx) error { return f.k.Ensure(ctx, tx, id) })
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := f.d.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_keys WHERE library_id = ?`, id).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows %d, %v", n, err)
	}
}

func TestEnsureConcurrentNewLibraries(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.createLibrary(t, "vault")
		}()
	}
	wg.Wait()
	var n int
	if err := f.d.QueryRowContext(ctx, `SELECT COUNT(*) FROM libraries l JOIN library_keys k ON k.library_id = l.id`).Scan(&n); err != nil || n != 16 {
		t.Fatalf("keyed libraries %d, %v", n, err)
	}
}

func TestTamperedAndMisboundKeysFail(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	a := f.createLibrary(t, "vault")
	b := f.createLibrary(t, "native")
	// A wrap moved to another library row must not open (library bound in).
	var wrappedA []byte
	if err := f.d.QueryRowContext(ctx, `SELECT wrapped_kek FROM library_keys WHERE library_id = ?`, a).Scan(&wrappedA); err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.ExecContext(ctx, `UPDATE library_keys SET wrapped_kek = ? WHERE library_id = ?`, wrappedA, b); err != nil {
		t.Fatal(err)
	}
	if k, err := New(f.d, f.kr, f.store).KEK(ctx, b, 1); err == nil {
		k.Zero()
		t.Fatal("A's wrap opened as B")
	}
	// A wrap kept at another generation must not open (generation bound in).
	if _, err := f.d.ExecContext(ctx, `UPDATE library_keys SET generation = 2 WHERE library_id = ?`, a); err != nil {
		t.Fatal(err)
	}
	if k, err := New(f.d, f.kr, f.store).KEK(ctx, a, 2); err == nil {
		k.Zero()
		t.Fatal("generation 1 wrap opened as generation 2")
	}
	// Every single-byte flip is refused.
	c := f.createLibrary(t, "vault")
	var w []byte
	if err := f.d.QueryRowContext(ctx, `SELECT wrapped_kek FROM library_keys WHERE library_id = ?`, c).Scan(&w); err != nil {
		t.Fatal(err)
	}
	for i := range w {
		tam := bytes.Clone(w)
		tam[i] ^= 1
		if _, err := f.d.ExecContext(ctx, `UPDATE library_keys SET wrapped_kek = ? WHERE library_id = ?`, tam, c); err != nil {
			t.Fatal(err)
		}
		if k, err := New(f.d, f.kr, f.store).KEK(ctx, c, 1); err == nil {
			k.Zero()
			t.Fatalf("flip at byte %d opened", i)
		}
	}
	// A wrong stored root id is refused.
	if _, err := f.d.ExecContext(ctx, `UPDATE library_keys SET wrapped_kek = ?, root_key_id = ? WHERE library_id = ?`, w, strings.Repeat("ab", 16), c); err != nil {
		t.Fatal(err)
	}
	if k, err := New(f.d, f.kr, f.store).KEK(ctx, c, 1); err == nil {
		k.Zero()
		t.Fatal("unknown root opened")
	}
}

func TestSchemaRefusesBadRows(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	id := f.createLibrary(t, "vault")
	for name, q := range map[string]string{
		"short wrap":    `INSERT INTO library_keys VALUES ('%s', 2, x'00', 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 1)`,
		"generation 0":  `INSERT INTO library_keys VALUES ('%s', 0, zeroblob(60), 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 1)`,
		"short root id": `INSERT INTO library_keys VALUES ('%s', 3, zeroblob(60), 'aa', 1)`,
		"duplicate key": `INSERT INTO library_keys VALUES ('%s', 1, zeroblob(60), 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 1)`,
	} {
		if _, err := f.d.ExecContext(ctx, fmt.Sprintf(q, id)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// Deleting the library deletes its keys.
	if _, err := f.d.ExecContext(ctx, `DELETE FROM libraries WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.d.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_keys`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("keys left %d, %v", n, err)
	}
}

type failingStore struct {
	objectstore.Store
	err error
}

func (s failingStore) Put(context.Context, string, io.Reader, int64, []byte) error { return s.err }

func TestSyncPutFailureAndPutObjectErrors(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	id := f.createLibrary(t, "vault")
	if err := f.store.Delete(ctx, "k/"+id+"/1"); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("disk full")
	k := New(f.d, f.kr, failingStore{f.store, boom})
	if err := k.Sync(ctx); !errors.Is(err, boom) {
		t.Fatalf("Sync with a failing Put = %v", err)
	}
	if err := k.PutObject(ctx, id); !errors.Is(err, boom) {
		t.Fatalf("PutObject with a failing Put = %v", err)
	}
	// The key is still there and Sync with a working store repairs it.
	if err := f.k.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Head(ctx, "k/"+id+"/1"); err != nil {
		t.Fatal(err)
	}
	if err := f.k.PutObject(ctx, db.NewID()); !errors.Is(err, ErrNoKey) {
		t.Fatalf("PutObject without a row = %v", err)
	}
}

func TestKEKCacheEvictionUnderConcurrency(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	ids := make([]string, 8)
	for i := range ids {
		ids[i] = f.createLibrary(t, "vault")
	}
	// Fill the cache so every miss evicts.
	for i := range cacheSize {
		k, err := vault.KeyFromBytes(bytes.Repeat([]byte{0x5a}, vault.KeySize))
		if err != nil {
			t.Fatal(err)
		}
		f.k.cache[cacheKey{generation: uint32(i + 10)}] = k
	}
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				if _, err := f.k.KEK(ctx, ids[(g+i)%len(ids)], 1); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	f.k.mu.Lock()
	n := len(f.k.cache)
	f.k.mu.Unlock()
	if n > cacheSize {
		t.Fatalf("cache grew to %d", n)
	}
}

func TestKeysNeverPrintedInStruct(t *testing.T) {
	f := setup(t)
	secret := bytes.Repeat([]byte{0xa7, 0x3c, 0x91, 0x5e}, vault.KeySize/4)
	k, err := vault.KeyFromBytes(secret)
	if err != nil {
		t.Fatal(err)
	}
	f.k.cache[cacheKey{generation: 1}] = k
	type holder struct {
		Name string
		K    *Keys
	}
	h := &holder{"h", f.k}
	secrettest.NeverPrinted(t, "holder", h, secret)
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%x", "%d", "%q"} {
		for _, v := range []any{f.k, h, *h, []*Keys{f.k}, map[string]*Keys{"k": f.k}} {
			out := fmt.Sprintf(verb, v)
			if strings.Contains(out, fmt.Sprintf("%x", secret[:8])) || strings.Contains(out, fmt.Sprint(secret[:8])) {
				t.Errorf("%s of %T leaked: %s", verb, v, out)
			}
		}
	}
}
