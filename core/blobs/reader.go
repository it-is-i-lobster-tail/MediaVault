package blobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/it-is-i-lobster-tail/mediavault/core/librarykeys"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// ErrDamaged is a blob a chunk of which failed authentication on one of
// the core's own reads (architecture 18.3). It is never served again:
// repair is a new blob, and there is no fallback to a source file or
// another copy.
var ErrDamaged = errors.New("blobs: the blob is damaged")

// errShortRead is a store answer that ended before its range did. It is
// kept apart from io.EOF and io.ErrUnexpectedEOF, which the vault reads as
// a truncated object: a dropped connection is not damage.
var errShortRead = errors.New("blobs: the store's answer ended early")

const (
	sealedChunk = vault.ChunkSize + vault.TagSize
	// fetchSize is one store GET: 64 sealed chunks, 4 MiB of plaintext,
	// so a sequential read of 1 GiB costs 256 GETs, not 16384.
	fetchSize = 64 * sealedChunk
)

// ETag is the blob's strong entity tag. Blobs are immutable and an id is
// never reused, so the id names the bytes, plaintext and ciphertext alike.
func ETag(id string) string { return `"` + id + `"` }

// Reader is the plaintext of a committed (or retired, not yet swept)
// blob. Every chunk is authenticated before any of its bytes is returned.
// A chunk that fails marks the blob damaged and the read fails with
// ErrDamaged, never with a clean io.EOF. It is not safe for concurrent
// use.
type Reader struct {
	s    *Service
	id   string
	ctx  context.Context
	vr   *vault.Reader
	f    *fetcher
	pos  int64
	err  error // sticky ErrDamaged
	done bool
}

// Open opens the blob's plaintext for reading. ctx governs the store
// reads for the reader's whole life. The length and the DEK come from the
// catalog; the object's key block is never read. A missing row, or a
// blob of a deleted library, is ErrNotFound, a staging blob ErrState, a
// damaged one ErrDamaged (with no store read), and an object whose size
// or header is wrong is marked damaged and is ErrDamaged. Close must be
// called.
func (s *Service) Open(ctx context.Context, id string) (*Reader, error) {
	b, err := s.readable(ctx, id)
	if err != nil {
		return nil, err
	}
	size, err := s.store.Head(ctx, Key(id))
	if err != nil {
		return nil, fmt.Errorf("blobs: open: %w", err)
	}
	if size != b.CipherSize {
		return nil, s.damaged(ctx, id)
	}
	dek, err := s.dek(ctx, b)
	if err != nil {
		return nil, err
	}
	defer dek.Zero() // the vault reader keeps its own copy
	fctx, cancel := context.WithCancel(ctx)
	f := &fetcher{ctx: fctx, cancel: cancel, store: s.store, key: Key(id), size: size}
	vr, err := vault.NewReader(f, size, b.PlainSize, dek, vault.Context{BlobID: id, Kind: string(b.Kind)})
	if err != nil {
		f.close()
		if errors.Is(err, vault.ErrAuth) {
			return nil, s.damaged(ctx, id)
		}
		return nil, fmt.Errorf("blobs: open: %w", err)
	}
	return &Reader{s: s, id: id, ctx: ctx, vr: vr, f: f}, nil
}

// OpenCipher reads n bytes of the blob's stored object from off (n == -1:
// to the end), as objectstore.Store.Get does, and returns the object's
// size from the catalog: the raw ciphertext a class 1 route serves. It
// refuses what Open refuses, damaged and staging blobs included, and
// decrypts nothing.
func (s *Service) OpenCipher(ctx context.Context, id string, off, n int64) (io.ReadCloser, int64, error) {
	b, err := s.readable(ctx, id)
	if err != nil {
		return nil, 0, err
	}
	body, err := s.store.Get(ctx, Key(id), off, n)
	if err != nil {
		return nil, 0, fmt.Errorf("blobs: read object: %w", err)
	}
	return body, b.CipherSize, nil
}

// readable is the row of a blob that may be read: committed or retired,
// not damaged, of a library that still exists. A deleted library's blobs
// wait for the sweep as retired rows, and the key cache may still hold
// its KEK, so the library row is what refuses them.
func (s *Service) readable(ctx context.Context, id string) (Blob, error) {
	b, err := s.Get(ctx, id)
	if err != nil {
		return Blob{}, err
	}
	if b.DamagedAt != 0 {
		return Blob{}, ErrDamaged
	}
	if b.State == Staging {
		return Blob{}, ErrState
	}
	n, err := s.q.LibraryExists(ctx, b.LibraryID)
	if err != nil {
		return Blob{}, fmt.Errorf("blobs: read library: %w", err)
	}
	if n == 0 {
		return Blob{}, ErrNotFound
	}
	return b, nil
}

// dek unwraps the blob's DEK with its library's KEK of the row's
// generation.
func (s *Service) dek(ctx context.Context, b Blob) (vault.Key, error) {
	rawLib, err := librarykeys.RawID(b.LibraryID)
	if err != nil {
		return vault.Key{}, err
	}
	kek, err := s.keys.KEK(ctx, b.LibraryID, b.KEKGeneration)
	if err != nil {
		return vault.Key{}, fmt.Errorf("blobs: open: %w", err)
	}
	defer kek.Zero()
	dek, err := vault.UnwrapDEK(kek, b.WrappedDEK, b.ID, rawLib, b.KEKGeneration)
	if err != nil {
		return vault.Key{}, fmt.Errorf("blobs: unwrap the blob's key: %w", err)
	}
	return dek, nil
}

// damaged marks the blob and returns ErrDamaged, joined with the marking's
// own failure if it had one. The mark outlives a cancelled request.
func (s *Service) damaged(ctx context.Context, id string) error {
	if err := s.MarkDamaged(context.WithoutCancel(ctx), id); err != nil {
		return errors.Join(ErrDamaged, err)
	}
	return ErrDamaged
}

// fail turns a vault error into the reader's error.
func (r *Reader) fail(err error) error {
	if errors.Is(err, vault.ErrAuth) {
		r.err = r.s.damaged(r.ctx, r.id)
		return r.err
	}
	return err
}

// Size is the plaintext length.
func (r *Reader) Size() int64 { return r.vr.Size() }

// Read reads plaintext from the current position. On an error, n counts
// only bytes of chunks before the failing one, all authenticated.
func (r *Reader) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	if r.done {
		return 0, errors.New("blobs: reader closed")
	}
	if len(p) == 0 {
		return 0, nil
	}
	n, err := r.vr.ReadAt(p, r.pos)
	r.pos += int64(n)
	if err != nil && err != io.EOF {
		return n, r.fail(err)
	}
	return n, err
}

// Seek sets the position for the next Read, as io.Seeker says. Nothing
// is read.
func (r *Reader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += r.pos
	case io.SeekEnd:
		offset += r.Size()
	default:
		return 0, errors.New("blobs: invalid whence")
	}
	if offset < 0 {
		return 0, errors.New("blobs: negative position")
	}
	r.pos = offset
	return offset, nil
}

// ReadyAt fetches and authenticates the chunk holding plaintext byte off
// without moving the position. A route calls it with the first byte it
// will send before writing its status line (architecture 18.2), so that
// damage there is an error answer, not a 200 cut short; the chunk stays
// cached for the read that follows. An offset at or past the end has
// nothing to check.
func (r *Reader) ReadyAt(off int64) error {
	if r.err != nil {
		return r.err
	}
	if off < 0 || off >= r.Size() {
		return nil
	}
	if _, err := r.vr.ReadAt(make([]byte, 1), off); err != nil && err != io.EOF {
		return r.fail(err)
	}
	return nil
}

// Close zeroes the DEK, drops the plaintext and ends any store read.
func (r *Reader) Close() error {
	if r.done {
		return nil
	}
	r.done = true
	r.f.close()
	return r.vr.Close()
}

// fetcher is the vault reader's io.ReaderAt over the store. It reads the
// 48-byte header on its own and the chunks in fetchSize spans on a grid
// that starts after the preamble, so a chunk never straddles two spans.
// Once a read reaches the second half of a span it fetches the next one
// ahead. Only the Reader's goroutine calls it.
type fetcher struct {
	ctx    context.Context
	cancel context.CancelFunc
	store  objectstore.Store
	key    string
	size   int64
	cur    *span
	ahead  *span
	wg     sync.WaitGroup
}

// span is one GET's bytes; buf and err are set before done closes.
type span struct {
	off    int64
	buf    []byte
	err    error
	done   chan struct{}
	cancel context.CancelFunc
}

func (f *fetcher) ReadAt(p []byte, off int64) (int, error) {
	if off < vault.PreambleSize {
		// The header; the vault never asks for the key block.
		if err := f.get(f.ctx, off, p); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	s, err := f.spanAt(vault.PreambleSize + (off-vault.PreambleSize)/fetchSize*fetchSize)
	if err != nil {
		return 0, err
	}
	n := copy(p, s.buf[min(off-s.off, int64(len(s.buf))):])
	if n < len(p) {
		return n, errShortRead
	}
	if next := s.off + int64(len(s.buf)); off-s.off >= int64(len(s.buf))/2 && next < f.size && f.ahead == nil {
		f.ahead = f.start(next)
	}
	return n, nil
}

// spanAt returns the span starting at off, from the read-ahead when it
// is that span, else fetched now.
func (f *fetcher) spanAt(off int64) (*span, error) {
	if f.cur != nil && f.cur.off == off {
		return f.cur, nil
	}
	s := f.ahead
	f.ahead = nil
	if s != nil && s.off != off {
		s.cancel()
		s = nil
	}
	if s == nil {
		s = f.start(off)
	}
	<-s.done // a cancelled ctx ends the GET
	s.cancel()
	if s.err != nil {
		return nil, s.err
	}
	f.cur = s
	return s, nil
}

func (f *fetcher) start(off int64) *span {
	ctx, cancel := context.WithCancel(f.ctx)
	s := &span{off: off, done: make(chan struct{}), cancel: cancel}
	n := min(fetchSize, f.size-off)
	f.wg.Go(func() {
		defer close(s.done)
		buf := make([]byte, n)
		if s.err = f.get(ctx, off, buf); s.err == nil {
			s.buf = buf
		}
	})
	return s
}

// get fills buf from the object at off.
func (f *fetcher) get(ctx context.Context, off int64, buf []byte) error {
	body, err := f.store.Get(ctx, f.key, off, int64(len(buf)))
	if err != nil {
		return storeErr(err)
	}
	defer body.Close()
	_, err = io.ReadFull(body, buf)
	return storeErr(err)
}

func storeErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return errShortRead
	}
	return fmt.Errorf("blobs: read object: %w", err)
}

// close ends every GET and waits for them, so nothing outlives the
// Reader.
func (f *fetcher) close() {
	f.cancel()
	f.wg.Wait()
	f.cur, f.ahead = nil, nil
}
