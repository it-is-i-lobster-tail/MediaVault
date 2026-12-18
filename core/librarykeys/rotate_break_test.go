package librarykeys

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// keyFile3 returns rings A, B+A, C+B+A and C alone, sharing a server key.
func keyFile3(t *testing.T) (a, ba, cba, c *vault.Keyring) {
	t.Helper()
	ln := func() [][]byte { return bytes.Split(vault.GenerateKeyFile(), []byte{'\n'}) }
	fa, fb, fc := ln(), ln(), ln()
	parse := func(lines ...[]byte) *vault.Keyring {
		kr, err := vault.ParseKeyFile(append(bytes.Join(lines, []byte{'\n'}), '\n'))
		if err != nil {
			t.Fatal(err)
		}
		return kr
	}
	return parse(fa[0], fa[1], fa[2]), parse(fa[0], fb[1], fa[1], fa[2]),
		parse(fa[0], fc[1], fb[1], fa[1], fa[2]), parse(fa[0], fc[1], fa[2])
}

func rowRoots(t *testing.T, d *sql.DB) map[string]int {
	t.Helper()
	m := map[string]int{}
	rs, err := d.QueryContext(context.Background(), `SELECT root_key_id FROM library_keys`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	for rs.Next() {
		var s string
		if err := rs.Scan(&s); err != nil {
			t.Fatal(err)
		}
		m[s]++
	}
	return m
}

func TestRotateRootThreeRootsBatchOneAndDEKStillOpens(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	a, ba, cba, c := keyFile3(t)
	idOf := func(kr *vault.Keyring) string { i := kr.RootKeyID(); return hex.EncodeToString(i[:]) }
	var libs []string
	f.k = New(f.d, a, f.store)
	for range 3 {
		libs = append(libs, f.createLibrary(t, "vault"))
	}
	lid, _ := libraryID(libs[0])
	kek, err := f.k.KEK(ctx, libs[0], 1)
	if err != nil {
		t.Fatal(err)
	}
	vc := vault.Context{BlobID: "blob1", Kind: "media"}
	var enc bytes.Buffer
	w, kb, err := vault.NewWriter(&enc, kek, lid, 1, vc)
	if err != nil {
		t.Fatal(err)
	}
	plain := []byte("secret media bytes")
	if _, err := w.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := New(f.d, ba, f.store).RotateRoot(ctx, 1); err != nil {
		t.Fatal(err)
	}
	libs = append(libs, f.createLibrary(t, "vault")) // f.k is still A
	if m := rowRoots(t, f.d); m[idOf(a)] != 1 || m[idOf(ba)] != 3 {
		t.Fatalf("roots = %v", m)
	}
	rem, err := New(f.d, cba, f.store).RotateRoot(ctx, 1)
	if err != nil || len(rem) != 0 {
		t.Fatalf("A,B -> C = %v, %v", rem, err)
	}
	if m := rowRoots(t, f.d); len(m) != 1 || m[idOf(c)] != 4 {
		t.Fatalf("roots after = %v", m)
	}
	onlyC := New(f.d, c, f.store)
	if err := onlyC.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	kek2, err := onlyC.KEK(ctx, libs[0], 1)
	if err != nil {
		t.Fatal(err)
	}
	dek, err := vault.UnwrapDEK(kek2, kb.WrappedDEK[:], "blob1", lid, 1)
	if err != nil {
		t.Fatalf("DEK sealed before rotation no longer opens: %v", err)
	}
	r, err := vault.NewReader(bytes.NewReader(enc.Bytes()), int64(enc.Len()), int64(len(plain)), dek, vc)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(plain))
	if _, err := r.ReadAt(got, 0); err != nil && err.Error() != "EOF" {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatal("plaintext differs after rotation")
	}
}

func TestRotateRootCorruptRowFailsLoudlyAndIsNotRewritten(t *testing.T) {
	ctx := context.Background()
	r := newRotation(t)
	bad := r.libs[2]
	var orig []byte
	if err := r.d.QueryRowContext(ctx, `SELECT wrapped_kek FROM library_keys WHERE library_id = ?`, bad).Scan(&orig); err != nil {
		t.Fatal(err)
	}
	corrupt := append([]byte(nil), orig...)
	corrupt[len(corrupt)-1] ^= 1
	if _, err := r.d.ExecContext(ctx, `UPDATE library_keys SET wrapped_kek = ? WHERE library_id = ?`, corrupt, bad); err != nil {
		t.Fatal(err)
	}
	a := r.kr.RootKeyID()
	for i := 0; i < 2; i++ { // not skipped the second time either
		rem, err := New(r.d, r.ba, r.store).RotateRoot(ctx, 2)
		if err == nil || rem != nil {
			t.Fatalf("run %d: corrupt row accepted: %v, %v", i, rem, err)
		}
		if strings.Contains(err.Error(), hex.EncodeToString(corrupt)) {
			t.Fatal("error leaks wrapped key")
		}
		var got []byte
		var root string
		if err := r.d.QueryRowContext(ctx, `SELECT wrapped_kek, root_key_id FROM library_keys WHERE library_id = ?`, bad).Scan(&got, &root); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, corrupt) || root != hex.EncodeToString(a[:]) {
			t.Fatal("corrupt row was modified")
		}
	}
}

func TestRotateRootRowUnderUnknownRoot(t *testing.T) {
	ctx := context.Background()
	r := newRotation(t)
	other := hex.EncodeToString(bytes.Repeat([]byte{9}, 16))
	if _, err := r.d.ExecContext(ctx, `UPDATE library_keys SET root_key_id = ? WHERE library_id = ?`, other, r.libs[1]); err != nil {
		t.Fatal(err)
	}
	rem, err := New(r.d, r.ba, r.store).RotateRoot(ctx, 10)
	if err == nil || rem != nil || !errors.Is(err, vault.ErrUnknownRoot) {
		t.Fatalf("unknown root = %v, %v", rem, err)
	}
	if err := New(r.d, r.ba, r.store).Sync(ctx); err == nil {
		t.Fatal("Sync accepted unknown root")
	}
}

func TestRotateRootConcurrentRunsAndEnsure(t *testing.T) {
	ctx := context.Background()
	r := newRotation(t)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := New(r.d, r.ba, r.store).RotateRoot(ctx, 1); err != nil {
				errs <- err
			}
		}()
	}
	// Libraries made meanwhile by a server already on the new key file.
	wg.Add(1)
	go func() {
		defer wg.Done()
		k := New(r.d, r.ba, r.store)
		for range 5 {
			id := db.NewID()
			err := db.Tx(ctx, r.d, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO libraries (id, name, kind, created_at, updated_at, source_mode) VALUES (?, ?, 'movies', 1, 1, 'vault')`, id, id); err != nil {
					return err
				}
				return k.Ensure(ctx, tx, id)
			})
			if err == nil {
				err = k.PutObject(ctx, id)
			}
			if err != nil {
				errs <- err
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent: %v", err)
	}
	rem, err := New(r.d, r.ba, r.store).RotateRoot(ctx, 3)
	if err != nil || len(rem) != 0 {
		t.Fatalf("final run = %v, %v", rem, err)
	}
	if err := New(r.d, r.b, r.store).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	for _, row := range r.rows(t) {
		if !bytes.Equal(r.object(t, objectKey(row.lib, int64(row.gen))), row.wrapped) {
			t.Fatalf("object %s/%d differs from its row", row.lib, row.gen)
		}
	}
}
