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
	dst    io.Writer
	dek    Key
	salt   [SaltSize]byte
	ctx    []byte
	buf    []byte // plaintext of the pending chunk, capacity for its tag
	index  int64  // index of the pending chunk
	total  int64
	window int64
	aead   cipher.AEAD
	err    error // sticky
}

// NewWriter starts an object for c with its own DEK; kb is the key block
// from WrapDEK. It draws a fresh salt every time (callers cannot supply
// one: a repeated salt under one DEK would repeat GCM nonces), writes the
// 128-byte preamble to dst and returns the writer. Close must be called.
func NewWriter(dst io.Writer, dek Key, c Context, kb KeyBlock) (*Writer, error) {
	var salt [SaltSize]byte
	_, _ = rand.Read(salt[:]) // never fails: it crashes the program instead
	return newWriter(dst, dek, c, kb, salt)
}

// newWriter takes the salt for the test vectors only.
func newWriter(dst io.Writer, dek Key, c Context, kb KeyBlock, salt [SaltSize]byte) (*Writer, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	w := &Writer{dst: dst, dek: dek, salt: salt, ctx: c.bytes(), buf: make([]byte, 0, sealedChunkSize), window: -1}
	preamble := append(headerBytes(salt), kb.bytes()...)
	if _, err := dst.Write(preamble); err != nil {
		return nil, fmt.Errorf("vault: write preamble: %w", err)
	}
	return w, nil
}

// Write encrypts p. It returns the sticky error of an earlier failure.
func (w *Writer) Write(p []byte) (int, error) {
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

// Close seals the final chunk: the pending bytes, which are empty only
// when the whole object is. It does not close dst.
func (w *Writer) Close() error {
	if w.err != nil {
		return w.err
	}
	err := w.seal(true)
	w.dek.Zero()
	if err == nil {
		w.err = errors.New("vault: writer closed")
	}
	return err
}

func (w *Writer) seal(final bool) error {
	if win := w.index >> windowLog2; win != w.window {
		aead, err := windowAEAD(w.dek, w.salt, w.ctx, uint64(win))
		if err != nil {
			w.err = err
			return err
		}
		w.aead, w.window = aead, win
	}
	nonce := chunkNonce(w.index, final)
	sealed := w.aead.Seal(w.buf[:0], nonce[:], w.buf, nil)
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
// a header a v1 reader refuses, is ErrAuth.
func NewReader(src io.ReaderAt, size, plaintextLen int64, dek Key, c Context) (*Reader, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	want, err := CiphertextSize(plaintextLen)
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
	return &Reader{src: src, plen: plaintextLen, chunks: chunkCount(plaintextLen), dek: dek, salt: salt, ctx: c.bytes()}, nil
}

// Size is the plaintext length.
func (r *Reader) Size() int64 { return r.plen }

// ReadAt reads plaintext. On ErrAuth, n counts only the bytes of the
// chunks before the failing one, all authenticated; nothing of the
// failing chunk reaches p.
func (r *Reader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("vault: negative offset")
	}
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

func (r *Reader) chunk(i int64) ([]byte, error) {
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
