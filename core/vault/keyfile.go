package vault

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// The key file (MEDIAVAULT_KEY_FILE) is text:
//
//	mediavault-keyfile v1
//	root <base64url without padding of 32 bytes>
//	root <an older root, for opening old wraps after a rotation>
//	server <base64url without padding of 32 bytes>
//
// LF line ends (the last line too), at most 64 KiB, at least one root line
// (the first is current) and exactly one server line. A v1 reader refuses
// any other line type, so an old binary never ignores a kind of key slot a
// later version adds.
const (
	keyFileHeader  = "mediavault-keyfile v1"
	MaxKeyFileSize = 64 << 10
)

var keyB64 = base64.RawURLEncoding.Strict()

// ErrKeyFile is the error of every malformed key file. Messages name the
// line number and the rule, never the line's text, which may hold a key.
var ErrKeyFile = errors.New("key file")

func keyFileErr(line int, msg string) error {
	if line == 0 {
		return fmt.Errorf("%w: %s", ErrKeyFile, msg)
	}
	return fmt.Errorf("%w: line %d: %s", ErrKeyFile, line, msg)
}

// GenerateKeyFile returns a new key file with one fresh root key and a
// fresh server secret.
func GenerateKeyFile() []byte {
	var root, server [KeySize]byte
	_, _ = rand.Read(root[:]) // never fails: it crashes the program instead
	_, _ = rand.Read(server[:])
	defer clear(root[:])
	defer clear(server[:])
	// Appended into one buffer, never through a string, which could not
	// be cleared.
	b := make([]byte, 0, 128)
	b = append(b, keyFileHeader+"\nroot "...)
	b = keyB64.AppendEncode(b, root[:])
	b = append(b, "\nserver "...)
	b = keyB64.AppendEncode(b, server[:])
	return append(b, '\n')
}

// ParseKeyFile reads a key file's bytes into a keyring. The caller should
// clear b afterwards.
func ParseKeyFile(b []byte) (*Keyring, error) {
	if len(b) > MaxKeyFileSize {
		return nil, keyFileErr(0, "larger than 64 KiB")
	}
	if len(b) == 0 || b[len(b)-1] != '\n' {
		return nil, keyFileErr(0, "must end with a line feed")
	}
	if bytes.IndexByte(b, '\r') >= 0 {
		return nil, keyFileErr(0, "carriage return: line ends must be LF only")
	}
	lines := bytes.Split(b[:len(b)-1], []byte{'\n'})
	if string(lines[0]) != keyFileHeader {
		return nil, keyFileErr(1, `want "`+keyFileHeader+`"`)
	}
	var (
		roots  []Key
		server Key
		nsrv   int
	)
	// The root keys are only inputs: newKeyring keeps what it derives
	// from them. The server key is kept unless parsing fails.
	kept := false
	defer func() {
		for i := range roots {
			roots[i].Zero()
		}
		if !kept {
			server.Zero()
		}
	}()
	for i, l := range lines[1:] {
		n := i + 2
		typ, val, ok := bytes.Cut(l, []byte{' '})
		if !ok {
			return nil, keyFileErr(n, "want a line type, one space and a key")
		}
		switch string(typ) {
		case "root", "server":
		default:
			return nil, keyFileErr(n, "unknown line type (a v1 key file has root and server lines)")
		}
		if keyB64.DecodedLen(len(val)) != KeySize {
			return nil, keyFileErr(n, "a key is 32 bytes in base64url without padding (43 characters)")
		}
		var b [KeySize]byte
		if _, err := keyB64.Decode(b[:], val); err != nil {
			return nil, keyFileErr(n, "not base64url without padding")
		}
		k, err := KeyFromBytes(b[:])
		clear(b[:])
		if err != nil {
			return nil, keyFileErr(n, "a key of 32 zero bytes")
		}
		if string(typ) == "root" {
			roots = append(roots, k)
		} else {
			server.Zero()
			server = k
			nsrv++
		}
	}
	switch {
	case len(roots) == 0:
		return nil, keyFileErr(0, "no root line")
	case nsrv != 1:
		return nil, keyFileErr(0, "want exactly one server line")
	}
	kr, err := newKeyring(roots, server)
	kept = err == nil
	return kr, err
}

// LoadKeyFile reads and parses the key file at path. It refuses anything
// but a regular file, a file with any permission bit outside 0640 (so
// group read alone is allowed), a file owned by anyone but this process's user or root, and one
// over 64 KiB. Group read is allowed: a Kubernetes Secret is mounted
// 0440 root:fsGroup. A
// symbolic link is followed (a mounted Secret is one); callers that must
// keep the file out of some directories check the resolved path first.
func LoadKeyFile(path string) (*Keyring, error) {
	f, err := openKeyFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKeyFile, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKeyFile, err)
	}
	if err := checkKeyFileStat(st); err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxKeyFileSize+1))
	defer clear(b)
	if err != nil {
		return nil, fmt.Errorf("%w: read %s: %w", ErrKeyFile, filepath.Base(path), err)
	}
	return ParseKeyFile(b)
}

func checkKeyFileStat(st os.FileInfo) error {
	switch {
	case !st.Mode().IsRegular():
		return keyFileErr(0, "not a regular file")
	case st.Mode().Perm()&^0o640 != 0:
		return keyFileErr(0, fmt.Sprintf("mode %04o sets a bit outside 0640; want 0600, 0400, 0640 or 0440", st.Mode().Perm()))
	case st.Size() > MaxKeyFileSize:
		return keyFileErr(0, "larger than 64 KiB")
	}
	return checkKeyFileOwner(st)
}
