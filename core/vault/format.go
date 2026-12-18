// Package vault is MediaVault's encrypted object format, MVOB v1, and the
// MVWK v1 key wraps that keep its keys. README.md states both in bytes.
//
// An object is a 128-byte preamble (a 48-byte header and an 80-byte key
// block) followed by AES-256-GCM chunks of 64 KiB plaintext each, sealed
// as a STREAM under keys derived with HKDF-SHA384 from the object's own
// DEK, a fresh random salt and the object's context, one key per 64 MiB
// window. The package is pure: it reads and writes bytes and knows
// nothing of the catalog, the store or the keyring.
//
// One DEK seals exactly one object: NewWriter draws the DEK and the salt
// itself and returns the key block that wraps that DEK, so no API takes
// a caller's DEK or salt for writing or resumes sealing under an old
// header. The key block is not covered by any chunk tag. It is
// authenticated only through the DEK wrap, whose associated data binds
// the blob id, library id and KEK generation; normal reads take the DEK
// from the catalog and skip the key block.
package vault

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha512"
	"encoding/binary"
	"errors"
	"fmt"
)

// Format constants. They are fixed for suite 1 of format version 1.
const (
	FormatVersion  = 1
	HeaderSize     = 48                        // magic, version, suite, parameters, salt
	KeyBlockSize   = 80                        // library id, KEK generation, wrapped DEK
	PreambleSize   = HeaderSize + KeyBlockSize // chunks start here
	ChunkSize      = 1 << 16                   // plaintext bytes per chunk
	WindowChunks   = 1 << 10                   // chunks per window key (64 MiB)
	TagSize        = 16
	KeySize        = 32
	SaltSize       = 32
	NonceSize      = 12
	WrappedKeySize = NonceSize + KeySize + TagSize // 60
	MaxPlaintext   = int64(1) << 40
)

const (
	suiteAES256GCMHKDFSHA384 = 1
	chunkLog2                = 16
	windowLog2               = 10
	sealedChunkSize          = ChunkSize + TagSize
	paramsSize               = 16 // header[0:16], bound into every window key
	windowLabel              = "MVOB v1 window"
)

// ErrAuth is the one error for ciphertext that does not open: a bad tag,
// a header a v1 reader refuses, a size that does not match the plaintext
// length, a truncated or extended object, the wrong key or context. A
// caller cannot tell these apart, by design. Caller errors and source
// errors other than a short read are not ErrAuth.
var ErrAuth = errors.New("vault: authentication failed")

// Context binds an object's ciphertext to its place in the catalog.
// Blobs are immutable, so the blob id and kind are all it needs.
type Context struct {
	BlobID string // 1..255 bytes of printable ASCII (0x21..0x7e)
	Kind   string // 1..255 bytes of printable ASCII (0x21..0x7e)
}

// Validate reports whether both fields are 1..255 bytes of printable
// ASCII without spaces.
func (c Context) Validate() error {
	if !validLabel(c.BlobID) {
		return errors.New("vault: blob id must be 1..255 printable ASCII bytes")
	}
	if !validLabel(c.Kind) {
		return errors.New("vault: kind must be 1..255 printable ASCII bytes")
	}
	return nil
}

// bytes is lp(blob id) || lp(kind).
func (c Context) bytes() []byte {
	b := make([]byte, 0, 2+len(c.BlobID)+len(c.Kind))
	b = appendLP(b, c.BlobID)
	return appendLP(b, c.Kind)
}

func validLabel(s string) bool {
	if len(s) < 1 || len(s) > 255 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// appendLP appends a one-byte length and s; s is at most 255 bytes.
func appendLP(b []byte, s string) []byte {
	b = append(b, byte(len(s)))
	return append(b, s...)
}

// params is header[0:16] for suite 1.
func params() [paramsSize]byte {
	return [paramsSize]byte{'M', 'V', 'O', 'B', FormatVersion, 0, suiteAES256GCMHKDFSHA384, chunkLog2, windowLog2}
}

func headerBytes(salt [SaltSize]byte) []byte {
	p := params()
	h := make([]byte, 0, HeaderSize)
	h = append(h, p[:]...)
	return append(h, salt[:]...)
}

// parseHeader refuses anything but suite 1 of version 1 with zero
// reserved bytes; the parameters are also bound into the window keys, so
// a reader that skipped this check would still fail to open a chunk.
func parseHeader(h []byte) ([SaltSize]byte, bool) {
	var salt [SaltSize]byte
	p := params()
	if len(h) < HeaderSize || !bytes.Equal(h[:paramsSize], p[:]) {
		return salt, false
	}
	copy(salt[:], h[paramsSize:HeaderSize])
	return salt, true
}

// KeyBlock is bytes 48..127 of an object: what a recovery tool needs to
// find the object's DEK without the catalog. Normal reads take the DEK
// from the catalog and never read it. It is not covered by the chunks'
// tags; the wrapped DEK's own tag and AD cover all three fields.
type KeyBlock struct {
	LibraryID     [16]byte // the library's UUID, raw
	KEKGeneration uint32
	WrappedDEK    [WrappedKeySize]byte
}

func (kb KeyBlock) bytes() []byte {
	b := make([]byte, 0, KeyBlockSize)
	b = append(b, kb.LibraryID[:]...)
	b = binary.BigEndian.AppendUint32(b, kb.KEKGeneration)
	return append(b, kb.WrappedDEK[:]...)
}

// ParseKeyBlock reads the key block from an object's first 128 bytes
// (or more). It checks the header too, so that a file that is not an
// MVOB v1 object is refused rather than misread; the header error is
// ErrAuth like every other.
func ParseKeyBlock(preamble []byte) (KeyBlock, error) {
	var kb KeyBlock
	if len(preamble) < PreambleSize {
		return kb, ErrAuth
	}
	if _, ok := parseHeader(preamble); !ok {
		return kb, ErrAuth
	}
	b := preamble[HeaderSize:PreambleSize]
	copy(kb.LibraryID[:], b[0:16])
	kb.KEKGeneration = binary.BigEndian.Uint32(b[16:20])
	copy(kb.WrappedDEK[:], b[20:80])
	return kb, nil
}

// windowKey is HKDF-SHA384(dek, salt, "MVOB v1 window" || 0x00 ||
// header[0:16] || ctx || u64be(w), 32).
func windowKey(dek Key, salt [SaltSize]byte, ctx []byte, w uint64) (Key, error) {
	p := params()
	info := make([]byte, 0, len(windowLabel)+1+paramsSize+len(ctx)+8)
	info = append(info, windowLabel...)
	info = append(info, 0)
	info = append(info, p[:]...)
	info = append(info, ctx...)
	info = binary.BigEndian.AppendUint64(info, w)
	if !dek.valid() {
		return Key{}, errNoKey
	}
	b, err := hkdf.Key(sha512.New384, dek.raw()[:], salt[:], string(info), KeySize)
	if err != nil {
		return Key{}, fmt.Errorf("vault: window key: %w", err)
	}
	k := newKeyBytes()
	copy(k.raw()[:], b)
	clear(b)
	return k, nil
}

func newGCM(k Key) (cipher.AEAD, error) {
	if !k.valid() {
		return nil, errNoKey
	}
	block, err := aes.NewCipher(k.raw()[:])
	if err != nil {
		return nil, fmt.Errorf("vault: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("vault: %w", err)
	}
	return aead, nil
}

func windowAEAD(dek Key, salt [SaltSize]byte, ctx []byte, w uint64) (cipher.AEAD, error) {
	k, err := windowKey(dek, salt, ctx, w)
	if err != nil {
		return nil, err
	}
	defer k.Zero()
	return newGCM(k)
}

// chunkNonce is 00 00 00 || u64be(i) || final flag.
func chunkNonce(i int64, final bool) [NonceSize]byte {
	var n [NonceSize]byte
	binary.BigEndian.PutUint64(n[3:11], uint64(i))
	if final {
		n[11] = 1
	}
	return n
}

// chunkCount is n = max(1, ceil(L / ChunkSize)).
func chunkCount(plaintextLen int64) int64 {
	if plaintextLen == 0 {
		return 1
	}
	return (plaintextLen + ChunkSize - 1) / ChunkSize
}

// sealedLen is the size of chunk i of an object of plaintextLen bytes.
func sealedLen(plaintextLen, i int64) int64 {
	return min(ChunkSize, plaintextLen-i*ChunkSize) + TagSize
}

func checkPlaintextLen(plaintextLen int64) error {
	if plaintextLen < 0 || plaintextLen > MaxPlaintext {
		return fmt.Errorf("vault: plaintext length %d outside 0..2^40", plaintextLen)
	}
	return nil
}

// CiphertextSize is the object size for plaintextLen bytes:
// 128 + L + 16 * max(1, ceil(L / 65536)).
func CiphertextSize(plaintextLen int64) (int64, error) {
	if err := checkPlaintextLen(plaintextLen); err != nil {
		return 0, err
	}
	return PreambleSize + plaintextLen + TagSize*chunkCount(plaintextLen), nil
}

// PlaintextSize inverts CiphertextSize. It refuses a size no object can
// have: one whose last chunk would be shorter than a tag, or an empty
// final chunk after another chunk. A reader still takes the length from
// the catalog; this is for tools that have only the object.
func PlaintextSize(ciphertextLen int64) (int64, error) {
	body := ciphertextLen - PreambleSize
	if body < TagSize {
		return 0, fmt.Errorf("vault: %d bytes is no object size", ciphertextLen)
	}
	n := (body + sealedChunkSize - 1) / sealedChunkSize
	last := body - (n-1)*sealedChunkSize
	if n > 1 && last <= TagSize {
		return 0, fmt.Errorf("vault: %d bytes is no object size", ciphertextLen)
	}
	l := body - TagSize*n
	if l > MaxPlaintext {
		return 0, fmt.Errorf("vault: %d bytes is no object size", ciphertextLen)
	}
	return l, nil
}

// Span is the ciphertext to fetch for a plaintext range: chunks
// FirstChunk..LastChunk, which are bytes [CipherOff, CipherOff+CipherLen)
// of the object.
type Span struct {
	FirstChunk, LastChunk int64
	CipherOff, CipherLen  int64
}

// SpanOf maps plaintext bytes [off, off+n) of an object of plaintextLen
// bytes to the whole chunks that hold them. n must be at least 1.
func SpanOf(plaintextLen, off, n int64) (Span, error) {
	if err := checkPlaintextLen(plaintextLen); err != nil {
		return Span{}, err
	}
	if off < 0 || n < 1 || off >= plaintextLen || n > plaintextLen-off {
		return Span{}, fmt.Errorf("vault: range %d+%d outside a %d-byte plaintext", off, n, plaintextLen)
	}
	first := off / ChunkSize
	last := (off + n - 1) / ChunkSize
	start := PreambleSize + first*sealedChunkSize
	end := PreambleSize + last*sealedChunkSize + sealedLen(plaintextLen, last)
	return Span{FirstChunk: first, LastChunk: last, CipherOff: start, CipherLen: end - start}, nil
}
