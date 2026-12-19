package objectstore

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// The store settings. The core's origin store and the edge's cold store
// read the same names, each in its own process: one loader for both.
const (
	EnvStore    = "MEDIAVAULT_STORE"
	EnvStoreDir = "MEDIAVAULT_STORE_DIR"
	EnvS3URL    = "MEDIAVAULT_S3_ENDPOINT"
	EnvS3Region = "MEDIAVAULT_S3_REGION"
	EnvS3Bucket = "MEDIAVAULT_S3_BUCKET"
	EnvS3Access = "MEDIAVAULT_S3_ACCESS_KEY_FILE"
	EnvS3Secret = "MEDIAVAULT_S3_SECRET_KEY_FILE"
)

// maxKeyFile bounds a key file read into memory.
const maxKeyFile = 64 << 10

// SettingNames are every variable LoadSettings reads.
var SettingNames = []string{EnvStore, EnvStoreDir, EnvS3URL, EnvS3Region, EnvS3Bucket, EnvS3Access, EnvS3Secret}

// Settings names one store: a directory (MEDIAVAULT_STORE=fs, for tests
// and development) or a bucket. The zero value is no store.
type Settings struct {
	Dir    string
	Client *Client
	Bucket string
}

// Configured reports whether the settings name a store.
func (s Settings) Configured() bool { return s.Dir != "" || s.Client != nil }

// SettingError is one problem with one variable.
type SettingError struct {
	Var string
	Msg string
}

func (e *SettingError) Error() string { return e.Var + ": " + e.Msg }

// LoadSettings reads the store settings through getenv; an empty value
// (after trimming) is unset. def is the store when MEDIAVAULT_STORE is
// unset: "s3", or "" for none (the zero Settings). Every problem is
// reported at once, joined, each a *SettingError naming its variable.
// The S3 keys are read from the files their *_FILE variables name and
// held as secrets that print "[redacted]".
func LoadSettings(getenv func(string) string, def string) (Settings, error) {
	env := func(k string) string { return strings.TrimSpace(getenv(k)) }
	var errs []error
	bad := func(v, msg string) { errs = append(errs, &SettingError{Var: v, Msg: msg}) }
	kind := env(EnvStore)
	if kind == "" {
		kind = def
	}
	switch kind {
	case "":
		return Settings{}, nil
	case "fs":
		p := env(EnvStoreDir)
		switch {
		case p == "":
			bad(EnvStoreDir, "required with MEDIAVAULT_STORE=fs")
		case !filepath.IsAbs(p):
			bad(EnvStoreDir, "must be an absolute path")
		default:
			return Settings{Dir: filepath.Clean(p)}, nil
		}
		return Settings{}, errors.Join(errs...)
	case "s3":
	default:
		bad(EnvStore, "want s3 or fs")
		return Settings{}, errors.Join(errs...)
	}
	need := func(v string) string {
		if env(v) == "" {
			bad(v, "required for the S3 store")
		}
		return env(v)
	}
	// Each value is checked as it is read, so one bad value hides no
	// other.
	cfg := Config{Endpoint: need(EnvS3URL)}
	if _, err := parseEndpoint(cfg.Endpoint); cfg.Endpoint != "" && err != nil {
		bad(EnvS3URL, "want an http(s) base URL without credentials or query")
	}
	cfg.Region = need(EnvS3Region)
	var s Settings
	if s.Bucket = need(EnvS3Bucket); s.Bucket != "" && checkBucket(s.Bucket) != nil {
		bad(EnvS3Bucket, "not a valid bucket name")
	}
	for _, k := range []struct {
		v   string
		dst *Secret
	}{{EnvS3Access, &cfg.AccessKey}, {EnvS3Secret, &cfg.SecretKey}} {
		if need(k.v) == "" {
			continue
		}
		b, err := readKeyFile(env(k.v))
		if err != nil {
			bad(k.v, err.Error())
			continue
		}
		*k.dst = newSecret(strings.TrimSpace(string(b)))
		clear(b)
		if (*k.dst).Reveal() == "" {
			bad(k.v, "the file is empty")
		}
	}
	if len(errs) > 0 {
		return Settings{}, errors.Join(errs...)
	}
	cl, err := New(cfg)
	if err != nil {
		return Settings{}, fmt.Errorf("objectstore: %w", err)
	}
	s.Client = cl
	return s, nil
}

// Open opens the store the settings name, keys at its root. A directory
// that cannot be made or opened is a *SettingError for MEDIAVAULT_STORE_DIR.
func (s Settings) Open() (Store, error) {
	switch {
	case s.Dir != "":
		st, err := NewFS(s.Dir)
		if err != nil {
			return nil, &SettingError{Var: EnvStoreDir, Msg: pathless(err).Error()}
		}
		return st, nil
	case s.Client != nil:
		return NewS3(s.Client, s.Bucket, "")
	}
	return nil, errors.New("objectstore: no store is configured")
}

func readKeyFile(name string) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, fmt.Errorf("cannot read the file: %w", pathless(err))
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxKeyFile+1))
	if err != nil {
		return nil, fmt.Errorf("cannot read the file: %w", pathless(err))
	}
	if len(b) > maxKeyFile {
		clear(b)
		return nil, errors.New("the file is larger than 64 KiB")
	}
	return b, nil
}

// pathless drops the path from a file error: the message names the
// variable instead.
func pathless(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// secret is a key read from a settings file, held two pointers from
// anything that prints (section 18.11): fmt follows one pointer on its
// bad-verb path.
type secret struct{ p **string }

func newSecret(s string) secret {
	p := &s
	return secret{&p}
}

// Reveal returns the value, for the signer.
func (s secret) Reveal() string {
	if s.p == nil || *s.p == nil {
		return ""
	}
	return **s.p
}

func (secret) String() string               { return "[redacted]" }
func (secret) GoString() string             { return "[redacted]" }
func (secret) Format(f fmt.State, _ rune)   { _, _ = io.WriteString(f, "[redacted]") }
func (secret) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }
func (secret) MarshalText() ([]byte, error) { return []byte("[redacted]"), nil }
