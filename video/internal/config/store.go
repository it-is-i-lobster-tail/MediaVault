package config

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

// Store kinds (MEDIAVAULT_STORE).
const (
	StoreFS = "fs"
	StoreS3 = "s3"
)

// Store says where the object store is: a directory (fs) or an S3
// bucket (s3). Kind is empty when MEDIAVAULT_STORE is unset, which only
// the admin subcommands that never touch the store accept.
type Store struct {
	Kind string
	// Dir is MEDIAVAULT_STORE_DIR (fs).
	Dir string
	// Endpoint, Region and Bucket are MEDIAVAULT_S3_ENDPOINT, _REGION
	// and _BUCKET (s3).
	Endpoint string
	Region   string
	Bucket   string
	// AccessKey and SecretKey come from MEDIAVAULT_S3_ACCESS_KEY_FILE and
	// MEDIAVAULT_S3_SECRET_KEY_FILE.
	AccessKey Secret
	SecretKey Secret
	// RetireGrace is MEDIAVAULT_BLOB_RETIRE_GRACE: how long a retired
	// blob (a replaced file, a deleted library's) stays readable before
	// the sweep removes it.
	RetireGrace time.Duration
}

// Retire grace default and bounds. Under a minute, a client that has
// just resolved a replaced blob could lose it mid-request; over 30 days,
// deleted libraries would hold the store's space for a month.
const (
	DefaultBlobRetireGrace = 24 * time.Hour
	MinBlobRetireGrace     = time.Minute
	MaxBlobRetireGrace     = 30 * 24 * time.Hour
)

// LogValue prints the store settings without the keys, the endpoint or
// the bucket: a log line never says where the objects are reachable.
func (s Store) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("kind", s.Kind),
		slog.String("dir", s.Dir),
		slog.String("s3_region", s.Region),
		slog.Bool("s3_access_key_set", s.AccessKey.IsSet()),
		slog.Bool("s3_secret_key_set", s.SecretKey.IsSet()),
		slog.String("retire_grace", s.RetireGrace.String()),
	)
}

var (
	fsStoreVars = []string{"MEDIAVAULT_STORE_DIR"}
	s3StoreVars = []string{"MEDIAVAULT_S3_ENDPOINT", "MEDIAVAULT_S3_REGION", "MEDIAVAULT_S3_BUCKET", "MEDIAVAULT_S3_ACCESS_KEY_FILE", "MEDIAVAULT_S3_SECRET_KEY_FILE"}
)

// loadStore reads the MEDIAVAULT_STORE settings, reporting each problem
// to add. dataDir is the checked data directory ("" when it is not).
func loadStore(get, getenv func(string) string, dataDir string, add func(error)) Store {
	s := Store{RetireGrace: DefaultBlobRetireGrace}
	if v := get("MEDIAVAULT_BLOB_RETIRE_GRACE"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < MinBlobRetireGrace || d > MaxBlobRetireGrace {
			add(errf("MEDIAVAULT_BLOB_RETIRE_GRACE", "want a duration from %s to %s, such as 24h, got %q", MinBlobRetireGrace, MaxBlobRetireGrace, v))
		} else {
			s.RetireGrace = d
		}
	}
	for _, v := range []string{"MEDIAVAULT_S3_ACCESS_KEY", "MEDIAVAULT_S3_SECRET_KEY"} {
		if getenv(v) != "" {
			add(errf(v, "not supported: put the key in a file and set %s_FILE", v))
		}
	}
	unused := func(kind string, vars []string) {
		for _, v := range vars {
			if get(v) != "" {
				add(errf(v, "set, but MEDIAVAULT_STORE is not %s", kind))
			}
		}
	}
	switch k := strings.ToLower(get("MEDIAVAULT_STORE")); k {
	case "":
		unused(StoreFS, fsStoreVars)
		unused(StoreS3, s3StoreVars)
	case StoreFS:
		s.Kind = StoreFS
		unused(StoreS3, s3StoreVars)
		s.Dir = get("MEDIAVAULT_STORE_DIR")
		if err := checkStoreDir(s.Dir, dataDir); err != nil {
			add(errf("MEDIAVAULT_STORE_DIR", "%v", err))
		}
	case StoreS3:
		s.Kind = StoreS3
		unused(StoreFS, fsStoreVars)
		s.Endpoint, s.Region, s.Bucket = get("MEDIAVAULT_S3_ENDPOINT"), get("MEDIAVAULT_S3_REGION"), get("MEDIAVAULT_S3_BUCKET")
		if err := checkEndpoint(s.Endpoint); err != nil {
			add(errf("MEDIAVAULT_S3_ENDPOINT", "%v", err))
		}
		if s.Region == "" {
			add(errf("MEDIAVAULT_S3_REGION", "required with MEDIAVAULT_STORE=s3 (Garage's s3_region)"))
		}
		if !objectstore.ValidBucket(s.Bucket) {
			add(errf("MEDIAVAULT_S3_BUCKET", "want a bucket name of 3 to 63 lower-case letters, digits, '.' and '-'"))
		}
		s.AccessKey = loadStoreSecret(get, "MEDIAVAULT_S3_ACCESS_KEY_FILE", add)
		s.SecretKey = loadStoreSecret(get, "MEDIAVAULT_S3_SECRET_KEY_FILE", add)
	default:
		add(errf("MEDIAVAULT_STORE", "want fs or s3, got %q", k))
	}
	return s
}

func loadStoreSecret(get func(string) string, v string, add func(error)) Secret {
	f := get(v)
	if f == "" {
		add(errf(v, "required with MEDIAVAULT_STORE=s3"))
		return Secret{}
	}
	sec, err := readSecret(f)
	if err != nil {
		add(errf(v, "%v", err))
		return Secret{}
	}
	return NewSecret(sec)
}

// checkEndpoint accepts what objectstore.New does: an http(s) base URL
// without credentials, query or fragment. Plain http is allowed: only
// ciphertext crosses the link and SigV4 never sends the secret key.
func checkEndpoint(v string) error {
	if v == "" {
		return errors.New("required with MEDIAVAULT_STORE=s3")
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("want an http or https base URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("want a base URL without credentials, query or fragment")
	}
	return nil
}

// checkStoreDir refuses a store directory others could write to (they
// could plant or swap objects) and one inside, or equal to, the data
// directory, whose backups and permissions are the database's. A missing
// directory is made 0700 when the store opens.
func checkStoreDir(dir, dataDir string) error {
	switch {
	case dir == "":
		return errors.New("required with MEDIAVAULT_STORE=fs")
	case !filepath.IsAbs(dir):
		return fmt.Errorf("%q is not an absolute path", dir)
	}
	if dataDir != "" && (within(filepath.Clean(dir), dataDir) || within(resolvePath(dir), resolvePath(dataDir))) {
		return fmt.Errorf("%s is or lies inside the data directory (MEDIAVAULT_DATA_DIR); give the store its own directory", dir)
	}
	st, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("%s cannot be read: %v", dir, unwrapPathErr(err))
	case !st.IsDir():
		return fmt.Errorf("%s is not a directory", dir)
	case st.Mode().Perm()&0o022 != 0:
		return fmt.Errorf("%s is writable by group or others (mode %04o); use a directory only its owner can write", dir, st.Mode().Perm())
	}
	return nil
}
