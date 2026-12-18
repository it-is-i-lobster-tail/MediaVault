package vault

import (
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"sync"
)

// Writer encrypts a stream into an object. The plaintext length need not
// be known in advance: a chunk is sealed only once the next byte (or
// Close) shows whether it is the last.
type Writer struct {
	// Two pointers from the Writer: fmt's bad-verb path (a verb wrong for
	// a pointer, such as %s) prints the pointer's target again with
	// methods off, following one pointer, and a Writer in an unexported
	// field has no methods called at all. Behind two pointers the pending
	// plaintext, the salt and the keys are only ever an address.
	s **writerState
}

func (w *Writer) state() *writerState {
	if w == nil || w.s == nil {
		return nil
	}
	return *w.s
}

type writerState struct {
	dst   io.Writer
	dek   Key
	salt  [SaltSize]byte
	ctx   []byte
	buf   []byte // plaintext of the pending chunk, capacity for its tag
	index int64  // index of the pending chunk
	total int64
	win   *openWindow // behind a pointer so fmt never reaches its key schedule
	err   error       // sticky
}

// NewWriter starts the object for c in a library: it draws a fresh DEK
// and a fresh salt, wraps the DEK under the library's KEK of the given
// generation, writes the 128-byte preamble to dst and returns the writer
// with the key block, whose WrappedDEK and KEKGeneration the catalog
// stores. One DEK seals exactly one object: no API takes a DEK or a salt
// for writing, so neither can be reused. The DEK is not returned; a
// caller that needs it unwraps it from the catalog with UnwrapDEK. Close
// must be called.
func NewWriter(dst io.Writer, kek Key, libraryID [16]byte, generation uint32, c Context) (*Writer, KeyBlock, error) {
	if err := c.Validate(); err != nil {
		return nil, KeyBlock{}, err
	}
	if !kek.valid() {
		return nil, KeyBlock{}, errNoKey
	}
	dek := NewKey()
	defer dek.Zero()
	kb, err := wrapDEK(kek, dek, c.BlobID, libraryID, generation)
	if err != nil {
		return nil, KeyBlock{}, err
	}
	w, err := writerWithDEK(dst, dek, c, kb)
	if err != nil {
		return nil, KeyBlock{}, err
	}
	return w, kb, nil
}

// writerWithDEK draws the salt as NewWriter does, for tests that need to
// know the DEK.
func writerWithDEK(dst io.Writer, dek Key, c Context, kb KeyBlock) (*Writer, error) {
	var salt [SaltSize]byte
	_, _ = rand.Read(salt[:]) // never fails: it crashes the program instead
	return newWriter(dst, dek, c, kb, salt)
}

// newWriter takes the salt as well: only the vectors and tests pass a
// fixed one.
func newWriter(dst io.Writer, dek Key, c Context, kb KeyBlock, salt [SaltSize]byte) (*Writer, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	own, err := dek.Clone()
	if err != nil {
		return nil, err
	}
	st := &writerState{dst: dst, dek: own, salt: salt, ctx: c.bytes(), buf: make([]byte, 0, sealedChunkSize)}
	w := &Writer{&st}
	preamble := append(headerBytes(salt), kb.bytes()...)
	if _, err := dst.Write(preamble); err != nil {
		own.Zero()
		return nil, fmt.Errorf("vault: write preamble: %w", err)
	}
	return w, nil
}

var (
	errNoWriter = errors.New("vault: writer not made by NewWriter")
	errNoReader = errors.New("vault: reader not made by NewReader")
)

// Write encrypts p. It returns the sticky error of an earlier failure.
func (w *Writer) Write(p []byte) (int, error) {
	st := w.state()
	if st == nil {
		return 0, errNoWriter
	}
	return st.write(p)
}

// Close seals the final chunk: the pending bytes, which are empty only
// when the whole object is. It does not close dst.
func (w *Writer) Close() error {
	st := w.state()
	if st == nil {
		return errNoWriter
	}
	return st.close()
}

// String returns "[redacted]".
func (Writer) String() string { return "[redacted]" }

// GoString returns "[redacted]".
func (Writer) GoString() string { return "[redacted]" }

// Format writes "[redacted]" for every verb.
func (Writer) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "[redacted]") }

func (w *writerState) write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	if int64(len(p)) > MaxPlaintext-w.total {
		w.err = errors.New("vault: plaintext longer than 2^40 bytes")
		return 0, w.err
	}
	n := 0
	for len(p) > 0 {
		if len(w.buf) == ChunkSize {
			// More data follows, so the full pending chunk is not the last.
			if err := w.seal(false); err != nil {
				return n, err
			}
		}
		k := copy(w.buf[len(w.buf):ChunkSize], p)
		w.buf = w.buf[:len(w.buf)+k]
		p = p[k:]
		n += k
		w.total += int64(k)
	}
	return n, nil
}

func (w *writerState) close() error {
	err := w.err
	if err == nil {
		err = w.seal(true)
	}
	w.dek.Zero() // the writer's own copy
	w.win = nil
	if w.err == nil {
		w.err = errors.New("vault: writer closed")
	}
	return err
}

func (w *writerState) seal(final bool) error {
	if win := w.index >> windowLog2; w.win == nil || w.win.index != win {
		aead, err := windowAEAD(w.dek, w.salt, w.ctx, uint64(win))
		if err != nil {
			w.err = err
			return err
		}
		w.win = &openWindow{index: win, aead: aead}
	}
	nonce := chunkNonce(w.index, final)
	sealed := w.win.aead.Seal(w.buf[:0], nonce[:], w.buf, nil)
	if _, err := w.dst.Write(sealed); err != nil {
		w.err = fmt.Errorf("vault: write chunk: %w", err)
		return w.err
	}
	w.index++
	w.buf = w.buf[:0]
	return nil
}

// Reader decrypts any plaintext range of an object read through an
// io.ReaderAt. Every chunk's tag is verified before any of its bytes is
// copied out. It is safe for parallel ReadAt calls.
type Reader struct {
	// Two pointers from the Reader, for the reason Writer gives: the
	// plaintext cache, the salt and the keys are never one pointer from a
	// printable value.
	s **readerState
}

func (r *Reader) state() *readerState {
	if r == nil || r.s == nil {
		return nil
	}
	return *r.s
}

type readerState struct {
	src    io.ReaderAt
	plen   int64
	chunks int64
	dek    Key
	salt   [SaltSize]byte
	ctx    []byte

	mu   sync.Mutex
	last *openChunk // the most recent chunk, for callers that read less than a chunk at a time
	win  *openWindow
}

type openChunk struct {
	index int64
	plain []byte
}

type openWindow struct {
	index int64
	aead  cipher.AEAD
}

// NewReader opens an object of size bytes whose plaintext length,
// plaintextLen, comes from the catalog, never from the object: the
// length decides which chunk carries the final flag, so truncation at a
// chunk boundary cannot pass. A size that does not match the length, or
// a header a v1 reader refuses, is ErrAuth. An invalid context, length
// or key is a caller error, reported before any read. An empty object's
// one empty chunk is opened here, since no read would ever open it: a
// wrong key or context is ErrAuth for empty objects too. The reader
// keeps its own copy of dek for its life.
func NewReader(src io.ReaderAt, size, plaintextLen int64, dek Key, c Context) (*Reader, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	want, err := CiphertextSize(plaintextLen)
	if err != nil {
		return nil, err
	}
	own, err := dek.Clone()
	if err != nil {
		return nil, err
	}
	if size != want {
		return nil, ErrAuth
	}
	h := make([]byte, HeaderSize)
	if err := readFull(src, h, 0); err != nil {
		return nil, err
	}
	salt, ok := parseHeader(h)
	if !ok {
		return nil, ErrAuth
	}
	st := &readerState{src: src, plen: plaintextLen, chunks: chunkCount(plaintextLen), dek: own, salt: salt, ctx: c.bytes()}
	if plaintextLen == 0 {
		if _, err := st.chunk(0); err != nil {
			return nil, err
		}
	}
	return &Reader{&st}, nil
}

// Size is the plaintext length.
func (r *Reader) Size() int64 {
	if st := r.state(); st != nil {
		return st.plen
	}
	return 0
}

// Close zeroes the reader's copy of the DEK and clears its cached
// plaintext; every later read fails. It must not run concurrently with
// ReadAt, as with a file.
func (r *Reader) Close() error {
	st := r.state()
	if st == nil {
		return errNoReader
	}
	st.mu.Lock()
	if st.last != nil {
		clear(st.last.plain)
	}
	st.last, st.win = nil, nil
	st.mu.Unlock()
	st.dek.Zero()
	return nil
}

// String returns "[redacted]": a Reader holds decrypted plaintext.
func (Reader) String() string { return "[redacted]" }

// GoString returns "[redacted]".
func (Reader) GoString() string { return "[redacted]" }

// Format writes "[redacted]" for every verb.
func (Reader) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "[redacted]") }

// ReadAt reads plaintext. On ErrAuth, n counts only the bytes of the
// chunks before the failing one, all authenticated; nothing of the
// failing chunk reaches p.
func (r *Reader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("vault: negative offset")
	}
	st := r.state()
	if st == nil {
		// Never io.EOF: an empty read nobody authenticated must not pass
		// for an empty object.
		return 0, errNoReader
	}
	return st.readAt(p, off)
}

func (r *readerState) readAt(p []byte, off int64) (int, error) {
	if off >= r.plen {
		return 0, io.EOF
	}
	want := int(min(int64(len(p)), r.plen-off))
	n := 0
	for n < want {
		pos := off + int64(n)
		i := pos / ChunkSize
		plain, err := r.chunk(i)
		if err != nil {
			return n, err
		}
		n += copy(p[n:want], plain[pos-i*ChunkSize:])
	}
	if want < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (r *readerState) chunk(i int64) ([]byte, error) {
	r.mu.Lock()
	last, win := r.last, r.win
	r.mu.Unlock()
	if last != nil && last.index == i {
		return last.plain, nil
	}
	w := i >> windowLog2
	if win == nil || win.index != w {
		aead, err := windowAEAD(r.dek, r.salt, r.ctx, uint64(w))
		if err != nil {
			return nil, err
		}
		win = &openWindow{index: w, aead: aead}
	}
	buf := make([]byte, sealedLen(r.plen, i))
	if err := readFull(r.src, buf, PreambleSize+i*sealedChunkSize); err != nil {
		return nil, err
	}
	nonce := chunkNonce(i, i == r.chunks-1)
	plain, err := win.aead.Open(buf[:0], nonce[:], buf, nil)
	if err != nil {
		return nil, ErrAuth
	}
	r.mu.Lock()
	r.last, r.win = &openChunk{index: i, plain: plain}, win
	r.mu.Unlock()
	return plain, nil
}

// readFull reads len(b) bytes at off. An object shorter than the size it
// was opened with is a truncated object, so ErrAuth; any other source
// error is passed on.
func readFull(src io.ReaderAt, b []byte, off int64) error {
	n, err := src.ReadAt(b, off)
	if n == len(b) {
		return nil
	}
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return ErrAuth
	}
	return fmt.Errorf("vault: read object: %w", err)
}
