package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/db"
)

// KeyFile is the generated auth key's name in the data directory.
const KeyFile = "auth.key"

// MinKeyLen is the shortest accepted auth key, in bytes.
const MinKeyLen = 32

const maxKeyFileLen = 64 << 10

// LoadOrCreateKey returns the key under which short codes (email sign-in
// codes, pairing user codes) are stored as HMACs: configured if non-empty
// (at least MinKeyLen bytes), else KeyFile in dataRoot, generated (32
// random bytes, 0600) on first use. Creation writes a temporary file and
// hard-links it into place, so the file is either absent or complete and
// racing starts all read the winner's key. An existing file that is not a
// regular file, or is short or huge, is an error, never replaced.
//
// Losing the key costs only the codes in flight (at most 10 minutes old);
// nothing long-lived depends on it.
func LoadOrCreateKey(dataRoot *os.Root, configured []byte) ([]byte, error) {
	if len(configured) > 0 {
		if len(configured) < MinKeyLen {
			return nil, fmt.Errorf("auth: configured auth key is %d bytes; at least %d are required", len(configured), MinKeyLen)
		}
		return append([]byte(nil), configured...), nil
	}
	if dataRoot == nil {
		return nil, errors.New("auth: no data directory for the auth key")
	}
	key, err := readKey(dataRoot)
	if !errors.Is(err, fs.ErrNotExist) {
		return key, err
	}
	key = make([]byte, 32)
	_, _ = rand.Read(key)
	tmp := "." + KeyFile + "." + db.NewID() + ".tmp"
	if err := writeKeyTemp(dataRoot, tmp, key); err != nil {
		_ = dataRoot.Remove(tmp)
		return nil, err
	}
	lerr := dataRoot.Link(tmp, KeyFile)
	_ = dataRoot.Remove(tmp)
	switch {
	case lerr == nil:
		return key, nil
	case errors.Is(lerr, fs.ErrExist):
		return readKey(dataRoot)
	default:
		return nil, fmt.Errorf("auth: create %s: %w", KeyFile, lerr)
	}
}

func writeKeyTemp(dataRoot *os.Root, name string, data []byte) error {
	f, err := dataRoot.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("auth: create temporary %s: %w", KeyFile, err)
	}
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Chmod(0o600)
	}
	if werr == nil {
		werr = f.Sync()
	}
	if err := errors.Join(werr, f.Close()); err != nil {
		return fmt.Errorf("auth: write temporary %s: %w", KeyFile, err)
	}
	return nil
}

func readKey(dataRoot *os.Root) ([]byte, error) {
	f, err := dataRoot.OpenFile(KeyFile, openReadFlags, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("auth: open %s: %w", KeyFile, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("auth: stat %s: %w", KeyFile, err)
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("auth: %s is not a regular file", KeyFile)
	}
	if st.Mode().Perm()&0o077 != 0 {
		if err := f.Chmod(0o600); err != nil {
			return nil, fmt.Errorf("auth: tighten %s to 0600: %w", KeyFile, err)
		}
	}
	key, err := io.ReadAll(io.LimitReader(f, maxKeyFileLen+1))
	if err != nil {
		return nil, fmt.Errorf("auth: read %s: %w", KeyFile, err)
	}
	if len(key) > maxKeyFileLen || len(key) < MinKeyLen {
		return nil, fmt.Errorf("auth: %s holds %d bytes; want %d to %d (remove it to generate a new key)", KeyFile, len(key), MinKeyLen, maxKeyFileLen)
	}
	return key, nil
}

// mac is HMAC-SHA256 under the auth key, with a purpose prefix so an email
// code and a pairing code can never stand in for each other.
func (s *Service) mac(purpose, v string) []byte {
	m := hmac.New(sha256.New, s.cfg.HMACKey)
	m.Write([]byte(purpose))
	m.Write([]byte{0})
	m.Write([]byte(v))
	return m.Sum(nil)
}
