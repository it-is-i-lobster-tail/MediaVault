package blobs

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"database/sql"
	"encoding/base64"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/librarykeys"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

type fixture struct {
	d    *sql.DB
	fs   *objectstore.FS
	keys *librarykeys.Keys
	s    *Service
	root []byte // the key file's root key, for NeverPrinted
}

func setup(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	d, err := db.OpenTest(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	fs, err := objectstore.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })
	file := vault.GenerateKeyFile()
	kr, err := vault.ParseKeyFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var root []byte
	for line := range strings.SplitSeq(string(file), "\n") {
		if v, ok := strings.CutPrefix(line, "root "); ok {
			root, _ = base64.RawURLEncoding.DecodeString(v)
		}
	}
	keys := librarykeys.New(d, kr, fs)
	return &fixture{d: d, fs: fs, keys: keys, s: New(d, keys, fs, nil), root: root}
}

// with returns a Service over another store (a fake wrapping the FS).
func (f *fixture) with(store objectstore.Store) *Service { return New(f.d, f.keys, store, nil) }

func (f *fixture) library(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	id := db.NewID()
	err := db.Tx(ctx, f.d, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO libraries (id, name, kind, created_at, updated_at) VALUES (?, ?, 'movies', 1, 1)`, id, id); err != nil {
			return err
		}
		return f.keys.Ensure(ctx, tx, id)
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func plain(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func (f *fixture) object(t *testing.T, id string) []byte {
	t.Helper()
	r, err := f.fs.Get(context.Background(), Key(id), 0, -1)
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

func (f *fixture) commit(t *testing.T, id, lib string) error {
	t.Helper()
	return db.Tx(context.Background(), f.d, func(tx *sql.Tx) error { return f.s.Commit(context.Background(), tx, id, lib) })
}

// states counts the rows by state.
func (f *fixture) states(t *testing.T) map[string]int {
	t.Helper()
	rows, err := f.d.QueryContext(context.Background(), `SELECT state FROM blobs`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out[s]++
	}
	return out
}

func (f *fixture) onlyStaging(t *testing.T, n int) {
	t.Helper()
	if got := f.states(t); len(got) != 1 || got[Staging] != n {
		t.Fatalf("rows by state %v, want %d staging", got, n)
	}
}

func req(lib string, b []byte) PublishRequest {
	return PublishRequest{LibraryID: lib, Kind: Original, Size: int64(len(b)), Reader: bytes.NewReader(b)}
}

func TestPublishCommitDecrypts(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	lib := f.library(t)
	p := plain(t, 3*vault.ChunkSize+1234)
	sum := sha512.Sum384(p)
	r := req(lib, p)
	r.ExpectedDigest = sum[:]
	b, err := f.s.Publish(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if b.State != Staging || b.ExpiresAt == 0 {
		t.Fatalf("published row %+v, want staging with an expiry", b)
	}
	if err := f.commit(t, b.ID, lib); err != nil {
		t.Fatal(err)
	}
	b, err = f.s.Get(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if b.State != Committed || b.ExpiresAt != 0 || b.LibraryID != lib || b.Kind != Original || b.PlainSize != int64(len(p)) {
		t.Fatalf("committed row %+v", b)
	}
	if Key(b.ID) != "b/"+b.ID[:2]+"/"+b.ID {
		t.Fatalf("key %q", Key(b.ID))
	}
	size, err := f.fs.Head(ctx, Key(b.ID))
	if err != nil {
		t.Fatal(err)
	}
	obj := f.object(t, b.ID)
	csum := sha512.Sum384(obj)
	if size != b.CipherSize || int64(len(obj)) != b.CipherSize || !bytes.Equal(csum[:], b.CipherSHA384) || !bytes.Equal(sum[:], b.PlainSHA384) {
		t.Fatal("the row's sizes or digests do not describe the stored object")
	}
	kek, err := f.keys.KEK(ctx, lib, b.KEKGeneration)
	if err != nil {
		t.Fatal(err)
	}
	defer kek.Zero()
	raw, _ := librarykeys.RawID(lib)
	dek, err := vault.UnwrapDEK(kek, b.WrappedDEK, b.ID, raw, b.KEKGeneration)
	if err != nil {
		t.Fatal(err)
	}
	defer dek.Zero()
	vr, err := vault.NewReader(bytes.NewReader(obj), b.CipherSize, b.PlainSize, dek, vault.Context{BlobID: b.ID, Kind: string(b.Kind)})
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(p))
	if _, err := vr.ReadAt(got, 0); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	if !bytes.Equal(got, p) {
		t.Fatal("the object does not decrypt to the plaintext")
	}
	// The key block names the library, the generation and the wrap.
	kb, err := vault.ParseKeyBlock(obj)
	if err != nil || kb.LibraryID != raw || kb.KEKGeneration != b.KEKGeneration || !bytes.Equal(kb.WrappedDEK[:], b.WrappedDEK) {
		t.Fatal("the object's key block does not match the row")
	}
}

func TestPublishEmpty(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	b, err := f.s.Publish(context.Background(), req(lib, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.commit(t, b.ID, lib); err != nil {
		t.Fatal(err)
	}
}

func TestPublishWrongLength(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	p := plain(t, 100000)
	for _, tc := range []struct {
		name string
		size int64
	}{{"shorter", 100001}, {"longer", 99999}, {"much longer", 10}} {
		r := req(lib, p)
		r.Size = tc.size
		_, err := f.s.Publish(context.Background(), r)
		if !errors.Is(err, ErrSize) {
			t.Fatalf("%s: %v, want ErrSize", tc.name, err)
		}
	}
	f.onlyStaging(t, 3)
	f.noObjects(t)
}

func (f *fixture) noObjects(t *testing.T) {
	t.Helper()
	got, _, err := f.fs.List(context.Background(), "b/", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("%d objects stored, want none", len(got))
	}
}

// corruptStore flips one byte of what it is given at offset at before the
// real store reads it.
type corruptStore struct {
	objectstore.Store
	at int64
}

func (c corruptStore) Put(ctx context.Context, key string, r io.Reader, size int64, sha384 []byte) error {
	return c.Store.Put(ctx, key, &flipper{r: r, at: c.at}, size, sha384)
}

type flipper struct {
	r   io.Reader
	at  int64
	off int64
}

func (f *flipper) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if f.at >= f.off && f.at < f.off+int64(n) {
		p[f.at-f.off] ^= 0x01
	}
	f.off += int64(n)
	return n, err
}

// lyingHead reports a size one byte off.
type lyingHead struct{ objectstore.Store }

func (l lyingHead) Head(ctx context.Context, key string) (int64, error) {
	n, err := l.Store.Head(ctx, key)
	return n + 1, err
}

func TestCorruptingStoreFails(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	p := plain(t, 2*vault.ChunkSize)
	for _, at := range []int64{0, 100, vault.PreambleSize + vault.ChunkSize + 7} {
		_, err := f.with(corruptStore{f.fs, at}).Publish(context.Background(), req(lib, p))
		if !errors.Is(err, objectstore.ErrDigestMismatch) {
			t.Fatalf("flip at %d: %v, want the store's digest mismatch", at, err)
		}
	}
	f.noObjects(t)
	if _, err := f.with(lyingHead{f.fs}).Publish(context.Background(), req(lib, p)); err == nil {
		t.Fatal("a stored size that differs from cipher_size was accepted")
	}
	f.onlyStaging(t, 4)
}

func TestSameBytesTwoBlobs(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	p := plain(t, 5000)
	a, err := f.s.Publish(context.Background(), req(lib, p))
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.s.Publish(context.Background(), req(lib, p))
	if err != nil {
		t.Fatal(err)
	}
	oa, ob := f.object(t, a.ID), f.object(t, b.ID)
	if a.ID == b.ID || bytes.Equal(a.WrappedDEK, b.WrappedDEK) || bytes.Equal(a.CipherSHA384, b.CipherSHA384) ||
		bytes.Equal(oa[16:vault.HeaderSize], ob[16:vault.HeaderSize]) || !bytes.Equal(a.PlainSHA384, b.PlainSHA384) {
		t.Fatal("two publishes of the same bytes share an id, a DEK wrap, a salt or a ciphertext")
	}
	if dekOf(t, f, a).Equal(t, dekOf(t, f, b)) {
		t.Fatal("two publishes share a DEK")
	}
}

type dekBytes struct{ k vault.Key }

// Equal compares two DEKs by what they seal: the same one-byte probe
// under each must differ unless the keys are equal.
func (d dekBytes) Equal(t *testing.T, o dekBytes) bool {
	t.Helper()
	mac := func(k vault.Key) []byte {
		m, err := k.MAC(sha512.New384, []byte("probe"))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	return bytes.Equal(mac(d.k), mac(o.k))
}

func dekOf(t *testing.T, f *fixture, b Blob) dekBytes {
	t.Helper()
	kek, err := f.keys.KEK(context.Background(), b.LibraryID, b.KEKGeneration)
	if err != nil {
		t.Fatal(err)
	}
	defer kek.Zero()
	raw, _ := librarykeys.RawID(b.LibraryID)
	dek, err := vault.UnwrapDEK(kek, b.WrappedDEK, b.ID, raw, b.KEKGeneration)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dek.Zero)
	return dekBytes{dek}
}

type failingReader struct {
	r     io.Reader
	after int64
	n     int64
}

var errSource = errors.New("source broke")

func (f *failingReader) Read(p []byte) (int, error) {
	if f.n >= f.after {
		return 0, errSource
	}
	p = p[:min(int64(len(p)), f.after-f.n)]
	n, err := f.r.Read(p)
	f.n += int64(n)
	return n, err
}

func TestReaderErrorAndDigestMismatch(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	p := plain(t, 4*vault.ChunkSize)
	r := req(lib, p)
	r.Reader = &failingReader{r: bytes.NewReader(p), after: int64(len(p) / 2)}
	if _, err := f.s.Publish(context.Background(), r); !errors.Is(err, errSource) {
		t.Fatalf("reader error: %v", err)
	}
	r = req(lib, p)
	wrong := sha512.Sum384(p[1:])
	r.ExpectedDigest = wrong[:]
	if _, err := f.s.Publish(context.Background(), r); !errors.Is(err, ErrDigest) {
		t.Fatalf("digest mismatch: %v", err)
	}
	f.onlyStaging(t, 2)
	f.noObjects(t)
}

func TestCrossLibraryReferenceImpossible(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	libA, libB := f.library(t), f.library(t)
	b, err := f.s.Publish(ctx, req(libA, []byte("x")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.d.ExecContext(ctx, `CREATE TABLE product_rows (
		id TEXT PRIMARY KEY, blob_id TEXT NOT NULL, library_id TEXT NOT NULL,
		FOREIGN KEY (blob_id, library_id) REFERENCES blobs(id, library_id))`); err != nil {
		t.Fatal(err)
	}
	insert := func(lib string) error {
		return db.Tx(ctx, f.d, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO product_rows (id, blob_id, library_id) VALUES (?, ?, ?)`, db.NewID(), b.ID, lib)
			return err
		})
	}
	if err := insert(libB); !db.IsForeignKeyViolation(err) {
		t.Fatalf("a row of library B pointing at a blob of library A: %v, want a foreign key violation", err)
	}
	if err := insert(libA); err != nil {
		t.Fatal(err)
	}
}

// watchStore checks, as the first byte arrives, that the staging row is
// visible from another connection, and slows the copy so the row's
// expiry is renewed meanwhile.
type watchStore struct {
	objectstore.Store
	t            *testing.T
	d            *sql.DB
	first, after atomic.Int64
}

func (w *watchStore) expiry(ctx context.Context, key string) int64 {
	conn, err := w.d.Conn(ctx)
	if err != nil {
		w.t.Error(err)
		return 0
	}
	defer conn.Close()
	var state string
	var exp sql.NullInt64
	id := key[strings.LastIndexByte(key, '/')+1:]
	if err := conn.QueryRowContext(ctx, `SELECT state, expires_at FROM blobs WHERE id = ?`, id).Scan(&state, &exp); err != nil {
		w.t.Errorf("the staging row is not visible: %v", err)
		return 0
	}
	if state != Staging || !exp.Valid {
		w.t.Errorf("row %s with expiry %v during the put", state, exp)
	}
	return exp.Int64
}

func (w *watchStore) Put(ctx context.Context, key string, r io.Reader, size int64, sha384 []byte) error {
	w.first.Store(w.expiry(ctx, key))
	time.Sleep(400 * time.Millisecond) // three renewals at a 300 ms TTL
	w.after.Store(w.expiry(ctx, key))
	return w.Store.Put(ctx, key, r, size, sha384)
}

func TestStagingRowFirstAndRenewed(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	w := &watchStore{Store: f.fs, t: t, d: f.d}
	r := req(lib, plain(t, 1000))
	r.StagingTTL = 300 * time.Millisecond
	if _, err := f.with(w).Publish(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if w.first.Load() == 0 || w.after.Load() <= w.first.Load() {
		t.Fatalf("expiry %d before the write, %d during it: not renewed", w.first.Load(), w.after.Load())
	}
}

func TestCommitChangesExactlyOneRow(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	libA, libB := f.library(t), f.library(t)
	pub := func() Blob {
		b, err := f.s.Publish(ctx, req(libA, []byte("abc")))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	b := pub()
	if err := f.commit(t, b.ID, libB); !errors.Is(err, ErrState) {
		t.Fatalf("commit under another library: %v", err)
	}
	if err := f.commit(t, b.ID, libA); err != nil {
		t.Fatal(err)
	}
	if err := f.commit(t, b.ID, libA); !errors.Is(err, ErrState) {
		t.Fatalf("second commit: %v", err)
	}
	if err := f.commit(t, db.NewID(), libA); !errors.Is(err, ErrState) {
		t.Fatalf("commit of an unknown id: %v", err)
	}
	r := pub()
	before := time.Now()
	err := db.Tx(ctx, f.d, func(tx *sql.Tx) error { return f.s.Retire(ctx, tx, r.ID, time.Hour) })
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.s.Get(ctx, r.ID)
	if err != nil || got.State != Retired || got.ExpiresAt < before.Add(time.Hour).UnixMilli() {
		t.Fatalf("retired row %+v, %v", got, err)
	}
	if err := f.commit(t, r.ID, libA); !errors.Is(err, ErrState) {
		t.Fatalf("commit of a retired blob: %v", err)
	}
	err = db.Tx(ctx, f.d, func(tx *sql.Tx) error { return f.s.Retire(ctx, tx, r.ID, time.Hour) })
	if !errors.Is(err, ErrState) {
		t.Fatalf("second retire: %v", err)
	}
}

// timeoutStore stores the bytes and then reports a timeout: the outcome
// is not known to the caller.
type timeoutStore struct{ objectstore.Store }

func (s timeoutStore) Put(ctx context.Context, key string, r io.Reader, size int64, sha384 []byte) error {
	if err := s.Store.Put(ctx, key, r, size, sha384); err != nil {
		return err
	}
	return context.DeadlineExceeded
}

func TestStoreTimeoutLeavesStagingRetryIsNew(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	lib := f.library(t)
	p := plain(t, 777)
	_, err := f.with(timeoutStore{f.fs}).Publish(ctx, req(lib, p))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout: %v", err)
	}
	f.onlyStaging(t, 1)
	var first Blob
	var id string
	if err := f.d.QueryRowContext(ctx, `SELECT id FROM blobs`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	first, err = f.s.Get(ctx, id)
	if err != nil || first.PlainSHA384 != nil {
		t.Fatalf("timed-out row %+v, %v: want no digests", first, err)
	}
	second, err := f.s.Publish(ctx, req(lib, p))
	if err != nil {
		t.Fatal(err)
	}
	o1, o2 := f.object(t, first.ID), f.object(t, second.ID)
	if first.ID == second.ID || bytes.Equal(first.WrappedDEK, second.WrappedDEK) ||
		bytes.Equal(o1[16:vault.HeaderSize], o2[16:vault.HeaderSize]) {
		t.Fatal("the retry reused an id, a DEK wrap or a salt")
	}
	if dekOf(t, f, first).Equal(t, dekOf(t, f, second)) {
		t.Fatal("the retry reused the DEK")
	}
	if err := f.commit(t, first.ID, lib); !errors.Is(err, ErrState) {
		t.Fatalf("commit of the timed-out publish: %v, want ErrState", err)
	}
}

func TestMarkDamaged(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	lib := f.library(t)
	b, err := f.s.Publish(ctx, req(lib, []byte("abc")))
	if err != nil {
		t.Fatal(err)
	}
	if b.DamagedAt != 0 {
		t.Fatal("a new blob is damaged")
	}
	if err := f.s.MarkDamaged(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := f.s.Get(ctx, b.ID)
	if got.DamagedAt == 0 {
		t.Fatal("damaged_at not set")
	}
	time.Sleep(2 * time.Millisecond)
	if err := f.s.MarkDamaged(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if again, _ := f.s.Get(ctx, b.ID); again.DamagedAt != got.DamagedAt {
		t.Fatal("a second mark moved damaged_at")
	}
	if err := f.s.MarkDamaged(ctx, db.NewID()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown blob: %v", err)
	}
}

func TestHoldRelease(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	lib := f.library(t)
	b, err := f.s.Publish(ctx, req(lib, []byte("abc")))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.Hold(ctx, b.ID, "early", time.Now().Add(time.Hour)); !errors.Is(err, ErrState) {
		t.Fatalf("hold of a staging blob: %v", err)
	}
	if err := f.commit(t, b.ID, lib); err != nil {
		t.Fatal(err)
	}
	held := func() bool {
		h, err := f.s.Held(ctx, b.ID)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	if held() {
		t.Fatal("held before any hold")
	}
	if err := f.s.Hold(ctx, b.ID, "download:1", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Hold(ctx, b.ID, "reader:2", time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	err = db.Tx(ctx, f.d, func(tx *sql.Tx) error { return f.s.Retire(ctx, tx, b.ID, 0) })
	if err != nil {
		t.Fatal(err)
	}
	if !held() {
		t.Fatal("a held retired blob reads as not held")
	}
	if err := f.s.Release(ctx, b.ID, "download:1"); err != nil {
		t.Fatal(err)
	}
	if held() {
		t.Fatal("held after release (an expired hold counted)")
	}
	// reader:2's hold has passed; moving it, or a new one, is refused on
	// a retired blob.
	for _, h := range []string{"reader:2", "download:3"} {
		if err := f.s.Hold(ctx, b.ID, h, time.Now().Add(time.Hour)); !errors.Is(err, ErrState) {
			t.Fatalf("hold of a retired blob: %v", err)
		}
	}
	if held() {
		t.Fatal("a refused hold holds")
	}
	if err := f.s.Hold(ctx, db.NewID(), "x", time.Now().Add(time.Hour)); !errors.Is(err, ErrState) {
		t.Fatalf("hold of an unknown blob: %v", err)
	}
	if err := f.s.Release(ctx, b.ID, "nobody"); err != nil {
		t.Fatal(err)
	}
}

func TestServiceNeverPrinted(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	if _, err := f.s.Publish(context.Background(), req(lib, []byte("abc"))); err != nil {
		t.Fatal(err)
	}
	if len(f.root) != vault.KeySize {
		t.Fatal("no root key parsed")
	}
	secrettest.NeverPrinted(t, "Service", f.s, f.root)
}
