package objectstore

import (
	"context"
	"crypto/sha512"
	"crypto/subtle"
	"errors"
	"hash"
	"io"
	"time"
)

// Store is where MediaVault keeps objects: byte strings under keys the
// caller chooses. Put a reader, read a range back, ask the size, delete,
// list. Nothing else, so every backend can offer all of it.
//
// Keys follow one rule (see validKey) and form a tree, as files do: "a"
// and "a/b" are never both objects. Callers never do this; FS refuses it
// with ErrInvalidKey, S3 does not detect it.
//
// A key is written once. Concurrent Puts of one key are safe only when
// they carry the same bytes; with different bytes one wins, and a loser
// may fail with an error saying its outcome is unknown.
type Store interface {
	// Put stores r's bytes under key. size is the exact length, or -1
	// when unknown. sha384, when not nil, is the SHA-384 the bytes must
	// have; a mismatch is ErrDigestMismatch. The digest is checked once
	// every byte is read, so a mismatch costs a full upload (never a
	// visible object). The object becomes visible only once complete: a
	// reader that ends early, runs long or fails, or a mismatch, leaves key
	// as it was and no partial write behind. Put never returns an error
	// matching ErrNotFound. When an S3 store drops the upload before
	// confirming it (a lost answer, a competing put), the key is read back
	// and the put succeeds only if the key holds exactly the bytes this
	// put read; otherwise it fails as an unknown outcome.
	Put(ctx context.Context, key string, r io.Reader, size int64, sha384 []byte) error
	// Get reads n bytes from off (n == -1: to the end); a range past the
	// end is cut at the end. Only Get(key, 0, -1) may read an empty object:
	// any other range must start inside it, else ErrInvalidRange, and
	// n == 0 is ErrInvalidRange too.
	Get(ctx context.Context, key string, off, n int64) (io.ReadCloser, error)
	// Head returns the object's size and nothing else on purpose: digests
	// live in the blob catalog, not in the store.
	Head(ctx context.Context, key string) (size int64, err error)
	// Delete removes the object; a missing one is not an error, a missing
	// S3 bucket is.
	Delete(ctx context.Context, key string) error
	// List returns up to limit objects whose keys start with prefix and
	// sort after after, in byte order. next is the after of the following
	// page, empty on the last one.
	List(ctx context.Context, prefix, after string, limit int) (entries []Entry, next string, err error)
}

// Entry is one listed object.
type Entry struct {
	Key  string
	Size int64
	// Modified is when the object was last written: the blob sweep keeps
	// an object without a catalog row until it is a day old.
	Modified time.Time
}

var (
	// ErrNotFound is a missing object.
	ErrNotFound = errors.New("objectstore: no such object")
	// ErrInvalidKey is a key, prefix or cursor outside the key rule, or
	// (FS) a Put of a key that is another key's directory or has an object
	// as its directory.
	ErrInvalidKey = errors.New("objectstore: invalid key")
	// ErrInvalidRange is a range that does not start inside the object.
	ErrInvalidRange = errors.New("objectstore: range outside the object")
	// ErrDigestMismatch is a Put whose bytes do not have the SHA-384 the
	// caller expected.
	ErrDigestMismatch = errors.New("objectstore: the bytes do not have the expected SHA-384")
)

// maxListLimit is S3's page size; a larger limit is cut to it.
const maxListLimit = 1000

// validKey is the key rule shared by every adapter: '/'-separated
// segments of lower-case ASCII letters, digits, '.', '_' and '-', none
// empty or starting with '.', at most 512 bytes. A filesystem can hold
// every such key as a relative path that stays inside its root ('.' and
// '..' cannot occur), case-insensitive filesystems cannot fold two keys
// together, and the FS adapter's own files (which start with '.') can
// never collide with one.
func validKey(k string) bool {
	if k == "" || len(k) > 512 {
		return false
	}
	segStart := true
	for i := 0; i < len(k); i++ {
		c := k[i]
		switch {
		case c == '/':
			if segStart {
				return false
			}
			segStart = true
			continue
		case c == '.':
			if segStart {
				return false
			}
		case 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '_', c == '-':
		default:
			return false
		}
		segStart = false
	}
	return !segStart
}

// validPrefix accepts "" and anything a valid key can start with.
func validPrefix(p string) bool {
	return p == "" || validKey(p+"x")
}

func checkList(prefix, after string, limit int) (int, error) {
	if !validPrefix(prefix) || (after != "" && !validKey(after)) {
		return 0, ErrInvalidKey
	}
	if limit <= 0 || limit > maxListLimit {
		limit = maxListLimit
	}
	return limit, nil
}

// digester hashes a Put's source with SHA-384 as it is read. want, the
// caller's digest, may be nil: the hash is still what identifies the
// bytes this put read (S3 settles a dropped upload with it).
type digester struct {
	want []byte
	h    hash.Hash
}

func newDigester(r io.Reader, sha384 []byte) (io.Reader, *digester, error) {
	if sha384 != nil && len(sha384) != sha512.Size384 {
		return nil, nil, errors.New("objectstore: the expected digest is not a SHA-384")
	}
	d := &digester{want: sha384, h: sha512.New384()}
	return io.TeeReader(r, d.h), d, nil
}

// check compares what was read with the caller's digest, if any.
func (d *digester) check() error {
	if d.want == nil || subtle.ConstantTimeCompare(d.h.Sum(nil), d.want) == 1 {
		return nil
	}
	return ErrDigestMismatch
}

// read returns the SHA-384 of what was read so far.
func (d *digester) read() []byte { return d.h.Sum(nil) }

func checkRange(off, n int64) error {
	if off < 0 || n < -1 || n == 0 {
		return ErrInvalidRange
	}
	return nil
}
