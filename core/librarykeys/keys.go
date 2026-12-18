// Package librarykeys keeps each library's key encryption key (KEK): drawn
// when the library is made, kept only wrapped under the key file's root
// key, in library_keys and as the object k/<library>/<generation>, so the
// bucket and the key file can be read without the database. Every library
// has one, whatever its source mode or kind.
package librarykeys

import (
	"bytes"
	"context"
	"crypto/sha512"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/librarykeys/librarykeysdb"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// cacheSize bounds the unwrapped KEKs held in memory.
const cacheSize = 256

// Keys creates, stores and opens library KEKs.
type Keys struct {
	d     *sql.DB
	q     *librarykeysdb.Queries
	kr    *vault.Keyring
	store objectstore.Store

	mu    sync.Mutex
	cache map[cacheKey]vault.Key // vault.Key keeps its bytes two pointers deep
}

type cacheKey struct {
	library    [16]byte
	generation uint32
}

// New returns Keys over the database, the key file's keyring and the
// object store.
func New(d *sql.DB, kr *vault.Keyring, store objectstore.Store) *Keys {
	return &Keys{d: d, q: librarykeysdb.New(d), kr: kr, store: store, cache: make(map[cacheKey]vault.Key)}
}

// ErrNoKey is a library, or a generation of it, without a key row.
var ErrNoKey = errors.New("librarykeys: the library has no such key")

// RawID turns a library id (a UUID as db.NewID writes it) into the
// 16 bytes vault binds into a wrap.
func RawID(id string) ([16]byte, error) {
	var out [16]byte
	if !db.ValidID(id) {
		return out, errors.New("librarykeys: malformed library id")
	}
	b, err := hex.DecodeString(id[0:8] + id[9:13] + id[14:18] + id[19:23] + id[24:])
	if err != nil {
		return out, errors.New("librarykeys: malformed library id")
	}
	return [16]byte(b), nil
}

func objectKey(libraryID string, generation int64) string {
	return "k/" + libraryID + "/" + strconv.FormatInt(generation, 10)
}

// Ensure gives the library its first KEK inside the caller's transaction,
// which also creates the library: an error here rolls both back. A
// library that already has a key is left alone. It does no store I/O:
// PutObject writes the object after the commit, and Sync repairs a crash
// in between.
func (k *Keys) Ensure(ctx context.Context, tx *sql.Tx, library string) error {
	id, err := RawID(library)
	if err != nil {
		return err
	}
	q := k.q.WithTx(tx)
	n, err := q.CountKeys(ctx, library)
	if err != nil {
		return fmt.Errorf("librarykeys: read key: %w", err)
	}
	if n > 0 {
		return nil
	}
	kek := vault.NewKey()
	defer kek.Zero()
	wrapped, root, err := k.kr.WrapLibraryKey(kek, id, 1)
	if err != nil {
		return fmt.Errorf("librarykeys: wrap key: %w", err)
	}
	err = q.InsertKey(ctx, librarykeysdb.InsertKeyParams{
		LibraryID:  library,
		Generation: 1,
		WrappedKek: wrapped[:],
		RootKeyID:  hex.EncodeToString(root[:]),
		CreatedAt:  time.Now().UnixMilli(),
	})
	if err != nil {
		return fmt.Errorf("librarykeys: store key: %w", err)
	}
	return nil
}

// PutObject writes the library's current wrapped KEK to the store. Call it
// after the transaction that ran Ensure has committed, never inside one.
func (k *Keys) PutObject(ctx context.Context, library string) error {
	if _, err := RawID(library); err != nil {
		return err
	}
	row, err := k.q.CurrentKey(ctx, library)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoKey
	}
	if err != nil {
		return fmt.Errorf("librarykeys: read key: %w", err)
	}
	return k.put(ctx, library, row.Generation, row.WrappedKek)
}

func (k *Keys) put(ctx context.Context, library string, generation int64, wrapped []byte) error {
	sum := sha512.Sum384(wrapped)
	err := k.store.Put(ctx, objectKey(library, generation), bytes.NewReader(wrapped), int64(len(wrapped)), sum[:])
	if err != nil {
		return fmt.Errorf("librarykeys: write key object: %w", err)
	}
	return nil
}

// Sync runs at start-up. It refuses a key file that lacks a root key some
// library's KEK is wrapped under, then writes every k/ object that is
// missing from the store (a crash between a commit and PutObject, or a
// store restored without them).
func (k *Keys) Sync(ctx context.Context) error {
	rows, err := k.q.ListKeys(ctx)
	if err != nil {
		return fmt.Errorf("librarykeys: list keys: %w", err)
	}
	for _, r := range rows {
		root, err := hex.DecodeString(r.RootKeyID)
		if err != nil || len(root) != 16 || !k.kr.HasRoot([16]byte(root)) {
			return fmt.Errorf("librarykeys: root key %s, which library keys are wrapped under, is not in MEDIAVAULT_KEY_FILE", r.RootKeyID)
		}
	}
	for _, r := range rows {
		_, err := k.store.Head(ctx, objectKey(r.LibraryID, r.Generation))
		if errors.Is(err, objectstore.ErrNotFound) {
			err = k.put(ctx, r.LibraryID, r.Generation, r.WrappedKek)
		}
		if err != nil {
			return fmt.Errorf("librarykeys: sync key object: %w", err)
		}
	}
	return nil
}

// RotateRoot rewraps, under the key file's primary (first) root key,
// every library KEK still wrapped under an older one, batch rows to a
// short transaction (it takes the writer lock, so a running server only
// waits), and writes each batch's k/ objects after its commit. The KEKs
// themselves do not change, so nothing they protect is re-encrypted. It
// then rewrites every k/ object that differs from its row, which repairs
// a run stopped between a commit and its writes; running it again is
// always safe. remaining counts the rows still under each older root id
// (hex); it succeeds only when there are none, and only then may the old
// root line leave the key file.
func (k *Keys) RotateRoot(ctx context.Context, batch int) (remaining map[string]int, err error) {
	if batch < 1 {
		return nil, errors.New("librarykeys: rotation batch must be at least 1")
	}
	pid := k.kr.RootKeyID()
	primary := hex.EncodeToString(pid[:])
	for {
		var done []librarykeysdb.KeysNotUnderRootRow
		err := db.Tx(ctx, k.d, func(tx *sql.Tx) error {
			done = done[:0]
			q := k.q.WithTx(tx)
			rows, err := q.KeysNotUnderRoot(ctx, librarykeysdb.KeysNotUnderRootParams{RootKeyID: primary, Limit: int64(batch)})
			if err != nil {
				return fmt.Errorf("librarykeys: read keys: %w", err)
			}
			for _, r := range rows {
				wrapped, err := k.rewrap(r)
				if err != nil {
					return err
				}
				err = q.RewrapKey(ctx, librarykeysdb.RewrapKeyParams{
					WrappedKek: wrapped, RootKeyID: primary,
					LibraryID: r.LibraryID, Generation: r.Generation, RootKeyID_2: r.RootKeyID,
				})
				if err != nil {
					return fmt.Errorf("librarykeys: store rewrapped key: %w", err)
				}
				r.WrappedKek = wrapped
				done = append(done, r)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		for _, r := range done {
			if err := k.put(ctx, r.LibraryID, r.Generation, r.WrappedKek); err != nil {
				return nil, err
			}
		}
		if len(done) < batch {
			break
		}
	}
	if err := k.repairObjects(ctx); err != nil {
		return nil, err
	}
	counts, err := k.q.CountKeysNotUnderRoot(ctx, primary)
	if err != nil {
		return nil, fmt.Errorf("librarykeys: count keys: %w", err)
	}
	remaining = make(map[string]int, len(counts))
	for _, c := range counts {
		remaining[c.RootKeyID] = int(c.N)
	}
	if len(remaining) > 0 {
		// A server still running with the old key file wraps new
		// libraries' keys under the old root.
		return remaining, errors.New("librarykeys: library keys remain under older root keys; run the rotation again")
	}
	return remaining, nil
}

// rewrap opens a KEK under the root key named in its row and wraps it
// again under the primary root key.
func (k *Keys) rewrap(r librarykeysdb.KeysNotUnderRootRow) ([]byte, error) {
	id, err := RawID(r.LibraryID)
	if err != nil {
		return nil, err
	}
	root, err := hex.DecodeString(r.RootKeyID)
	if err != nil || len(root) != 16 {
		return nil, errors.New("librarykeys: malformed root key id")
	}
	if r.Generation < 1 || r.Generation > math.MaxUint32 {
		return nil, errors.New("librarykeys: malformed generation")
	}
	kek, err := k.kr.UnwrapLibraryKey(r.WrappedKek, id, uint32(r.Generation), [16]byte(root))
	if err != nil {
		return nil, fmt.Errorf("librarykeys: unwrap key: %w", err)
	}
	defer kek.Zero()
	wrapped, _, err := k.kr.WrapLibraryKey(kek, id, uint32(r.Generation))
	if err != nil {
		return nil, fmt.Errorf("librarykeys: wrap key: %w", err)
	}
	return wrapped[:], nil
}

// repairObjects rewrites every k/ object that is missing or differs from
// its row.
func (k *Keys) repairObjects(ctx context.Context) error {
	rows, err := k.q.ListKeys(ctx)
	if err != nil {
		return fmt.Errorf("librarykeys: list keys: %w", err)
	}
	for _, r := range rows {
		same, err := k.objectEquals(ctx, objectKey(r.LibraryID, r.Generation), r.WrappedKek)
		if err != nil {
			return err
		}
		if !same {
			if err := k.put(ctx, r.LibraryID, r.Generation, r.WrappedKek); err != nil {
				return err
			}
		}
	}
	return nil
}

func (k *Keys) objectEquals(ctx context.Context, key string, want []byte) (bool, error) {
	rc, err := k.store.Get(ctx, key, 0, -1)
	if errors.Is(err, objectstore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("librarykeys: read key object: %w", err)
	}
	defer rc.Close()
	// One byte past a wrap is enough to see a longer object.
	got, err := io.ReadAll(io.LimitReader(rc, int64(len(want))+1))
	if err != nil {
		return false, fmt.Errorf("librarykeys: read key object: %w", err)
	}
	return bytes.Equal(got, want), nil
}

// KEK returns the library's KEK of a generation, unwrapped: the caller's
// own copy, which it may zero; the cache keeps its own.
func (k *Keys) KEK(ctx context.Context, library string, generation uint32) (vault.Key, error) {
	id, err := RawID(library)
	if err != nil {
		return vault.Key{}, err
	}
	ck := cacheKey{id, generation}
	k.mu.Lock()
	kek, ok := k.cache[ck]
	k.mu.Unlock()
	if ok {
		return kek.Clone()
	}
	row, err := k.q.GetKey(ctx, librarykeysdb.GetKeyParams{LibraryID: library, Generation: int64(generation)})
	if errors.Is(err, sql.ErrNoRows) {
		return vault.Key{}, ErrNoKey
	}
	if err != nil {
		return vault.Key{}, fmt.Errorf("librarykeys: read key: %w", err)
	}
	root, err := hex.DecodeString(row.RootKeyID)
	if err != nil || len(root) != 16 {
		return vault.Key{}, errors.New("librarykeys: malformed root key id")
	}
	kek, err = k.kr.UnwrapLibraryKey(row.WrappedKek, id, generation, [16]byte(root))
	if err != nil {
		return vault.Key{}, fmt.Errorf("librarykeys: unwrap key: %w", err)
	}
	k.mu.Lock()
	if len(k.cache) >= cacheSize {
		for old := range k.cache { // evict any one; a miss costs one unwrap
			delete(k.cache, old)
			break
		}
	}
	k.cache[ck] = kek
	k.mu.Unlock()
	return kek.Clone()
}

// Current returns the library's newest KEK, unwrapped (the caller's own
// copy, which it zeroes), with its generation: the key new objects are
// sealed under.
func (k *Keys) Current(ctx context.Context, library string) (vault.Key, uint32, error) {
	if _, err := RawID(library); err != nil {
		return vault.Key{}, 0, err
	}
	row, err := k.q.CurrentKey(ctx, library)
	if errors.Is(err, sql.ErrNoRows) {
		return vault.Key{}, 0, ErrNoKey
	}
	if err != nil {
		return vault.Key{}, 0, fmt.Errorf("librarykeys: read key: %w", err)
	}
	if row.Generation < 1 || row.Generation > math.MaxUint32 {
		return vault.Key{}, 0, errors.New("librarykeys: generation out of range")
	}
	gen := uint32(row.Generation)
	kek, err := k.KEK(ctx, library, gen)
	if err != nil {
		return vault.Key{}, 0, err
	}
	return kek, gen, nil
}

// String returns "[redacted]": Keys holds unwrapped KEKs.
func (*Keys) String() string { return "[redacted]" }

// GoString returns "[redacted]".
func (*Keys) GoString() string { return "[redacted]" }

// Format writes "[redacted]" for every verb.
func (*Keys) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "[redacted]") }
