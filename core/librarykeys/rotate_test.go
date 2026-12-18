package librarykeys

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"io"
	"sync/atomic"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// keyFiles returns key file A, then the same file with a new root line B
// added above A's, as an operator rotating the root key writes it, and a
// file holding only B.
func keyFiles(t *testing.T) (a, ba, b *vault.Keyring) {
	t.Helper()
	fa := bytes.Split(vault.GenerateKeyFile(), []byte{'\n'}) // header, root A, server, ""
	fb := bytes.Split(vault.GenerateKeyFile(), []byte{'\n'})
	parse := func(lines ...[]byte) *vault.Keyring {
		kr, err := vault.ParseKeyFile(append(bytes.Join(lines, []byte{'\n'}), '\n'))
		if err != nil {
			t.Fatal(err)
		}
		return kr
	}
	return parse(fa[0], fa[1], fa[2]), parse(fa[0], fb[1], fa[1], fa[2]), parse(fa[0], fb[1], fa[2])
}

// putCountingStore fails every Put after the first ok ones.
type putCountingStore struct {
	objectstore.Store
	ok  int32
	n   atomic.Int32
	err error
}

func (s *putCountingStore) Put(ctx context.Context, key string, r io.Reader, size int64, sum []byte) error {
	if s.n.Add(1) > s.ok {
		return s.err
	}
	return s.Store.Put(ctx, key, r, size, sum)
}

type rotation struct {
	*fixture
	ba, b *vault.Keyring
	libs  []string
	keks  map[string][]byte
}

// newRotation makes five libraries (one with a second generation) under
// root A and records their KEKs.
func newRotation(t *testing.T) *rotation {
	t.Helper()
	ctx := context.Background()
	f := setup(t)
	a, ba, b := keyFiles(t)
	f.kr, f.k = a, New(f.d, a, f.store)
	r := &rotation{fixture: f, ba: ba, b: b, keks: map[string][]byte{}}
	for range 5 {
		r.libs = append(r.libs, f.createLibrary(t, "vault"))
	}
	// A second generation, wrapped as the keyring does, so rotation is
	// seen to keep each wrap bound to its own generation.
	kek := vault.NewKey()
	lid, _ := libraryID(r.libs[0])
	w, root, err := a.WrapLibraryKey(kek, lid, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.ExecContext(ctx, `INSERT INTO library_keys (library_id, generation, wrapped_kek, root_key_id, created_at) VALUES (?, 2, ?, ?, 1)`, r.libs[0], w[:], hex.EncodeToString(root[:])); err != nil {
		t.Fatal(err)
	}
	if err := f.k.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	for _, row := range r.rows(t) {
		got, err := f.k.KEK(ctx, row.lib, row.gen)
		if err != nil {
			t.Fatal(err)
		}
		r.keks[objectKey(row.lib, int64(row.gen))] = fingerprint(t, got)
	}
	if len(r.keks) != 6 {
		t.Fatalf("%d KEKs", len(r.keks))
	}
	return r
}

// fingerprint stands for a key's bytes, which vault keeps to itself: equal
// keys give equal MACs.
func fingerprint(t *testing.T, k vault.Key) []byte {
	t.Helper()
	m, err := k.MAC(sha512.New384, []byte("fingerprint"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

type keyRow struct {
	lib     string
	gen     uint32
	wrapped []byte
	root    string
}

func (r *rotation) rows(t *testing.T) []keyRow {
	t.Helper()
	rs, err := r.d.QueryContext(context.Background(), `SELECT library_id, generation, wrapped_kek, root_key_id FROM library_keys ORDER BY library_id, generation`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var out []keyRow
	for rs.Next() {
		var k keyRow
		var g int64
		if err := rs.Scan(&k.lib, &g, &k.wrapped, &k.root); err != nil {
			t.Fatal(err)
		}
		k.gen = uint32(g)
		out = append(out, k)
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// check proves the rotation finished: a keyring holding only B opens every
// KEK to the bytes read before, every row names B and every object equals
// its row.
func (r *rotation) check(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	bid := r.b.RootKeyID()
	onlyB := New(r.d, r.b, r.store)
	if err := onlyB.Sync(ctx); err != nil {
		t.Fatalf("Sync with only B: %v", err)
	}
	for _, row := range r.rows(t) {
		if row.root != hex.EncodeToString(bid[:]) {
			t.Fatalf("row %s/%d still under %s", row.lib, row.gen, row.root)
		}
		key := objectKey(row.lib, int64(row.gen))
		if !bytes.Equal(r.object(t, key), row.wrapped) {
			t.Fatalf("object %s differs from its row", key)
		}
		kek, err := onlyB.KEK(ctx, row.lib, row.gen)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(fingerprint(t, kek), r.keks[key]) {
			t.Fatalf("KEK %s changed", key)
		}
	}
}

func TestRotateRoot(t *testing.T) {
	r := newRotation(t)
	remaining, err := New(r.d, r.ba, r.store).RotateRoot(context.Background(), 2)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("RotateRoot = %v, %v", remaining, err)
	}
	r.check(t)
	// Again: nothing to do, still done.
	remaining, err = New(r.d, r.ba, r.store).RotateRoot(context.Background(), 2)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("second RotateRoot = %v, %v", remaining, err)
	}
	r.check(t)
}

func TestRotateRootInterruptedThenRunAgain(t *testing.T) {
	ctx := context.Background()
	r := newRotation(t)
	a := r.kr.RootKeyID()
	aid := hex.EncodeToString(a[:])
	boom := errors.New("store down")
	// The first batch commits, then its second object write fails: one
	// row is under B while its object still holds the wrap under A.
	failing := &putCountingStore{Store: r.store, ok: 1, err: boom}
	if _, err := New(r.d, r.ba, failing).RotateRoot(ctx, 2); !errors.Is(err, boom) {
		t.Fatalf("RotateRoot with a failing store = %v", err)
	}
	under := 0
	for _, row := range r.rows(t) {
		if row.root == aid {
			under++
		}
	}
	if under != 4 {
		t.Fatalf("%d rows under A after one batch, want 4", under)
	}
	// Without A the key file is refused until the rotation finishes.
	if err := New(r.d, r.b, r.store).Sync(ctx); err == nil {
		t.Fatal("Sync accepted a key file without A while keys are under A")
	}
	remaining, err := New(r.d, r.ba, r.store).RotateRoot(ctx, 2)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("RotateRoot again = %v, %v", remaining, err)
	}
	r.check(t)
}

func TestRotateRootReportsRemaining(t *testing.T) {
	ctx := context.Background()
	r := newRotation(t)
	a := r.kr.RootKeyID()
	aid := hex.EncodeToString(a[:])
	// A rotation whose primary is still A (the operator forgot the new
	// line) does nothing and reports no older roots.
	remaining, err := r.k.RotateRoot(ctx, 10)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("RotateRoot with A primary = %v, %v", remaining, err)
	}
	// A server still on key file A creates a library after the rotation:
	// the next run reports it and fails, then a run catches it up.
	if _, err := New(r.d, r.ba, r.store).RotateRoot(ctx, 10); err != nil {
		t.Fatal(err)
	}
	id := r.createLibrary(t, "vault") // r.k is keyring A
	remaining, err = New(r.d, r.b, r.store).RotateRoot(ctx, 10)
	if err == nil || remaining != nil {
		t.Fatalf("RotateRoot without A's line = %v, %v", remaining, err)
	}
	if !errors.Is(err, vault.ErrUnknownRoot) {
		t.Fatalf("err = %v", err)
	}
	kek, err := r.k.KEK(ctx, id, 1)
	if err != nil {
		t.Fatal(err)
	}
	r.keks[objectKey(id, 1)] = fingerprint(t, kek)
	remaining, err = New(r.d, r.ba, r.store).RotateRoot(ctx, 10)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("catch-up RotateRoot = %v, %v (A is %s)", remaining, err, aid)
	}
	r.check(t)
	if _, err := r.k.RotateRoot(ctx, 0); err == nil {
		t.Fatal("batch 0 accepted")
	}
}

// racingStore runs once, on its first Put, what a server still on the
// old key file does meanwhile.
type racingStore struct {
	objectstore.Store
	once func()
}

func (s *racingStore) Put(ctx context.Context, key string, r io.Reader, size int64, sum []byte) error {
	if s.once != nil {
		s.once()
		s.once = nil
	}
	return s.Store.Put(ctx, key, r, size, sum)
}

func TestRotateRootFailsWhileRowsRemain(t *testing.T) {
	ctx := context.Background()
	r := newRotation(t)
	a := r.kr.RootKeyID()
	aid := hex.EncodeToString(a[:])
	var id string
	racing := &racingStore{Store: r.store, once: func() { id = r.createLibrary(t, "vault") }}
	remaining, err := New(r.d, r.ba, racing).RotateRoot(ctx, 10)
	if err == nil || len(remaining) != 1 || remaining[aid] != 1 {
		t.Fatalf("RotateRoot with a library made under A meanwhile = %v, %v", remaining, err)
	}
	kek, err := r.k.KEK(ctx, id, 1)
	if err != nil {
		t.Fatal(err)
	}
	r.keks[objectKey(id, 1)] = fingerprint(t, kek)
	remaining, err = New(r.d, r.ba, r.store).RotateRoot(ctx, 10)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("RotateRoot again = %v, %v", remaining, err)
	}
	r.check(t)
}

func TestRotateRootRepairsTamperedObject(t *testing.T) {
	ctx := context.Background()
	r := newRotation(t)
	if _, err := New(r.d, r.ba, r.store).RotateRoot(ctx, 3); err != nil {
		t.Fatal(err)
	}
	key := objectKey(r.libs[1], 1)
	junk := bytes.Repeat([]byte{7}, 61)
	if err := r.store.Put(ctx, key, bytes.NewReader(junk), int64(len(junk)), nil); err != nil {
		t.Fatal(err)
	}
	if err := r.store.Delete(ctx, objectKey(r.libs[2], 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := New(r.d, r.ba, r.store).RotateRoot(ctx, 3); err != nil {
		t.Fatal(err)
	}
	r.check(t)
}
