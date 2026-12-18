package edgenode

import (
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

// The settings `mediavault edge` reads. Every other MEDIAVAULT_* variable
// is refused: the edge holds no key, token, database or origin setting, so
// one that is set is a deployment mistake that would put a secret on a
// disposable machine.
const (
	envCoreURL   = "MEDIAVAULT_EDGE_CORE_URL"
	envCoreAddr  = "MEDIAVAULT_EDGE_CORE_ADDR"
	envCoreCA    = "MEDIAVAULT_EDGE_CORE_CA_FILE"
	envCodeFile  = "MEDIAVAULT_EDGE_ENROLMENT_CODE_FILE"
	envDataDir   = "MEDIAVAULT_DATA_DIR"
	envHotDir    = "MEDIAVAULT_EDGE_HOT_DIR"
	envHotMax    = "MEDIAVAULT_EDGE_HOT_MAX_BYTES"
	envStore     = "MEDIAVAULT_STORE"
	envStoreDir  = "MEDIAVAULT_STORE_DIR"
	envS3URL     = "MEDIAVAULT_S3_ENDPOINT"
	envS3Region  = "MEDIAVAULT_S3_REGION"
	envS3Bucket  = "MEDIAVAULT_S3_BUCKET"
	envS3Access  = "MEDIAVAULT_S3_ACCESS_KEY_FILE"
	envS3Secret  = "MEDIAVAULT_S3_SECRET_KEY_FILE"
	envListen    = "MEDIAVAULT_LISTEN"
	envProxies   = "MEDIAVAULT_TRUSTED_PROXIES"
	envLogLevel  = "MEDIAVAULT_LOG_LEVEL"
	envLogFormat = "MEDIAVAULT_LOG_FORMAT"
)

var edgeSettings = []string{
	envCoreURL, envCoreAddr, envCoreCA, envCodeFile, envDataDir, envHotDir, envHotMax,
	envStore, envStoreDir, envS3URL, envS3Region, envS3Bucket, envS3Access, envS3Secret,
	envListen, envProxies, envLogLevel, envLogFormat,
}

// Settings is the edge's configuration.
type Settings struct {
	// CoreURL is the core's https origin; its host is the name the link's
	// TLS certificate must carry.
	CoreURL  string
	CoreName string
	// CoreAddr is where the link dials: DNS for the core's name points at
	// the edge itself.
	CoreAddr string
	CoreCAs  *x509.CertPool // nil: the system's roots
	// CodeFile holds the one-time enrolment code, read only on the first
	// start.
	CodeFile    string
	DataDir     string
	HotDir      string
	HotMaxBytes int64
	// Cold is the edge's own bucket (or, for tests and development, a
	// directory).
	Cold           ColdSettings
	Listen         string
	TrustedProxies []netip.Prefix
	LogLevel       slog.Level
	LogText        bool
}

// ColdSettings names the cold store under the core's setting names.
type ColdSettings struct {
	Dir    string // MEDIAVAULT_STORE=fs
	Client *objectstore.Client
	Bucket string
}

// SettingError is one problem with one variable.
type SettingError struct {
	Var string
	Msg string
}

func (e *SettingError) Error() string { return e.Var + ": " + e.Msg }

// LoadSettings reads environ (os.Environ's form). Every problem is
// reported at once, joined, each a *SettingError naming its variable.
// An empty value counts as unset.
func LoadSettings(environ []string) (Settings, error) {
	env := map[string]string{}
	for _, kv := range environ {
		k, v, _ := strings.Cut(kv, "=")
		if v = strings.TrimSpace(v); v != "" {
			env[k] = v
		}
	}
	var errs []error
	bad := func(v, format string, a ...any) {
		errs = append(errs, &SettingError{Var: v, Msg: fmt.Sprintf(format, a...)})
	}
	var others []string
	for k := range env {
		if strings.HasPrefix(k, "MEDIAVAULT_") && !slices.Contains(edgeSettings, k) {
			others = append(others, k)
		}
	}
	slices.Sort(others)
	for _, k := range others {
		bad(k, "not an edge setting; the edge holds no key, token, database or origin setting: remove it")
	}

	s := Settings{CodeFile: env[envCodeFile], Listen: env[envListen]}
	if v := env[envCoreURL]; v == "" {
		bad(envCoreURL, "required: the core's https origin, e.g. https://media.example")
	} else if u, err := url.Parse(v); err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		bad(envCoreURL, "want an https origin without a path, e.g. https://media.example")
	} else if _, err := netip.ParseAddr(u.Hostname()); err == nil {
		bad(envCoreURL, "name the core by its DNS name: the link checks its certificate for that name")
	} else {
		s.CoreURL, s.CoreName = u.Scheme+"://"+u.Host, u.Hostname()
	}
	if v := env[envCoreAddr]; v == "" {
		bad(envCoreAddr, "required: host:port the link dials (DNS for the core's name points at this edge)")
	} else if err := checkHostPort(v, false); err != nil {
		bad(envCoreAddr, "%v", err)
	} else {
		s.CoreAddr = v
	}
	if v := env[envCoreCA]; v != "" {
		b, err := readSmallFile(v)
		pool := x509.NewCertPool()
		if err != nil {
			bad(envCoreCA, "%v", err)
		} else if !pool.AppendCertsFromPEM(b) {
			bad(envCoreCA, "holds no PEM certificate")
		} else {
			s.CoreCAs = pool
		}
	}
	dir := func(v string) string {
		p := env[v]
		if p == "" {
			bad(v, "required")
		} else if !filepath.IsAbs(p) {
			bad(v, "must be an absolute path")
		} else {
			return filepath.Clean(p)
		}
		return ""
	}
	s.DataDir = dir(envDataDir)
	if env[envHotDir] == "" {
		bad(envHotDir, "required: a directory of the hot cache's own (a fresh volume's root holds lost+found, which the cache refuses: use a directory below it)")
	} else {
		s.HotDir = dir(envHotDir)
	}
	if v := env[envHotMax]; v == "" {
		bad(envHotMax, "required: the hot cache's byte limit")
	} else if n, err := strconv.ParseInt(v, 10, 64); err != nil || n <= 0 {
		bad(envHotMax, "want a positive number of bytes")
	} else {
		s.HotMaxBytes = n
	}
	s.Cold, errs = loadCold(env, errs, dir)
	dirs := map[string]string{envDataDir: s.DataDir, envHotDir: s.HotDir, envStoreDir: s.Cold.Dir}
	for _, a := range []string{envDataDir, envHotDir, envStoreDir} {
		for _, b := range []string{envDataDir, envHotDir, envStoreDir} {
			if a < b && dirs[a] != "" && dirs[b] != "" && (within(dirs[a], dirs[b]) || within(dirs[b], dirs[a])) {
				bad(a, "must not be %s or hold it, or be inside it: each is a directory of its own", b)
			}
		}
	}
	if s.Listen == "" {
		s.Listen = ":8080"
	} else if err := checkHostPort(s.Listen, true); err != nil {
		bad(envListen, "%v", err)
	}
	if v := env[envProxies]; v != "" {
		for f := range strings.FieldsFuncSeq(v, func(r rune) bool { return r == ',' || r == ' ' }) {
			p, err := netip.ParsePrefix(f)
			if err != nil {
				a, aerr := netip.ParseAddr(f)
				if aerr != nil {
					bad(envProxies, "%q is not a CIDR prefix or address", f)
					continue
				}
				p = netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen())
			}
			s.TrustedProxies = append(s.TrustedProxies, p.Masked())
		}
	}
	switch strings.ToLower(env[envLogLevel]) {
	case "", "info":
	case "debug":
		s.LogLevel = slog.LevelDebug
	case "warn", "warning":
		s.LogLevel = slog.LevelWarn
	case "error":
		s.LogLevel = slog.LevelError
	default:
		bad(envLogLevel, "want debug, info, warn or error")
	}
	switch env[envLogFormat] {
	case "", "json":
	case "text":
		s.LogText = true
	default:
		bad(envLogFormat, "want json or text")
	}
	return s, errors.Join(errs...)
}

// loadCold reads the cold store's settings, the core's names for the
// object store, naming the edge's own bucket.
func loadCold(env map[string]string, errs []error, dir func(string) string) (ColdSettings, []error) {
	bad := func(v, msg string) { errs = append(errs, &SettingError{Var: v, Msg: msg}) }
	var c ColdSettings
	switch env[envStore] {
	case "fs":
		c.Dir = dir(envStoreDir)
		return c, errs
	case "", "s3":
	default:
		bad(envStore, "want s3 (the default) or fs")
		return c, errs
	}
	need := func(v string) string {
		if env[v] == "" {
			bad(v, "required for the cold store (the edge's own bucket)")
		}
		return env[v]
	}
	cfg := objectstore.Config{Endpoint: need(envS3URL), Region: need(envS3Region)}
	c.Bucket = need(envS3Bucket)
	for _, k := range []struct {
		v   string
		dst *objectstore.Secret
	}{{envS3Access, &cfg.AccessKey}, {envS3Secret, &cfg.SecretKey}} {
		if need(k.v) == "" {
			continue
		}
		b, err := readSmallFile(env[k.v])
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
	if cfg.Endpoint == "" || cfg.Region == "" || c.Bucket == "" || cfg.AccessKey == nil || cfg.SecretKey == nil ||
		cfg.AccessKey.Reveal() == "" || cfg.SecretKey.Reveal() == "" {
		return ColdSettings{}, errs
	}
	cl, err := objectstore.New(cfg)
	if err != nil {
		bad(envS3URL, "want an http(s) base URL without credentials or query")
		return ColdSettings{}, errs
	}
	if _, err := objectstore.NewS3(cl, c.Bucket, ""); err != nil {
		bad(envS3Bucket, "not a valid bucket name")
		return ColdSettings{}, errs
	}
	c.Client = cl
	return c, errs
}

// checkHostPort accepts host:port with a numeric port; anyHost allows an
// empty host (every interface) and port 0.
func checkHostPort(v string, anyHost bool) error {
	host, port, err := net.SplitHostPort(v)
	n, perr := strconv.Atoi(port)
	switch {
	case err != nil:
		return fmt.Errorf("%q: want host:port", v)
	case perr != nil || strconv.Itoa(n) != port || n > 65535 || n < 0 || (n == 0 && !anyHost):
		return fmt.Errorf("%q: the port must be a number from 1 to 65535", v)
	case host == "" && !anyHost:
		return fmt.Errorf("%q: a host is required", v)
	}
	return nil
}

func within(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, string(filepath.Separator))+string(filepath.Separator))
}

// maxSettingFile bounds a file a setting names: a path to a large file by
// mistake must not be read into memory.
const maxSettingFile = 64 << 10

func readSmallFile(name string) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, fmt.Errorf("cannot read the file: %w", unwrapPath(err))
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxSettingFile+1))
	if err != nil {
		return nil, fmt.Errorf("cannot read the file: %w", unwrapPath(err))
	}
	if len(b) > maxSettingFile {
		clear(b)
		return nil, errors.New("the file is larger than 64 KiB")
	}
	return b, nil
}

// unwrapPath drops the path from a file error: the message names the
// variable instead.
func unwrapPath(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// secret is a string credential (the cold store's keys) held two pointers
// from anything that prints, as section 18.11 asks: fmt follows one
// pointer on its bad-verb path.
type secret struct{ p **string }

func newSecret(s string) secret {
	p := &s
	return secret{&p}
}

// Reveal returns the value, for the object store's signer.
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
func (secret) LogValue() slog.Value         { return slog.StringValue("[redacted]") }
func (secret) MarshalText() ([]byte, error) { return []byte("[redacted]"), nil }
