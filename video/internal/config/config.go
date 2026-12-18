// Package config reads the configuration of the MediaVault binaries from
// MEDIAVAULT_* environment variables. Every loader takes a getenv function so
// tests never touch the process environment. Secrets are read from the file
// named by <VAR>_FILE, never from the variable itself, and are never printed:
// log a config through its LogValue.
package config

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
	"github.com/it-is-i-lobster-tail/mediavault/shared/warmcache"
)

// Secret holds a secret read from a <VAR>_FILE. Every way of printing or
// encoding it (fmt verbs including %#v and %p, encoding/json,
// encoding.TextMarshaler, slog) yields "[redacted]" or an address; only
// Reveal returns the value. The zero Secret is unset.
//
// The value sits two pointers from the Secret: %p on a non-pointer, and
// any verb wrong for a pointer, print the operand again with methods
// off, following one pointer, and a Secret in an unexported field gets
// no methods at all, so a String method alone is not enough.
type Secret struct {
	p **string
}

const redacted = "[redacted]"

// NewSecret holds s; an empty s is the unset Secret.
func NewSecret(s string) Secret {
	if s == "" {
		return Secret{}
	}
	p := &s
	return Secret{&p}
}

// Reveal returns the secret itself, for handing to the code that uses it;
// "" when unset.
func (s Secret) Reveal() string {
	if s.p == nil || *s.p == nil {
		return ""
	}
	return **s.p
}

// IsSet reports whether the secret was given.
func (s Secret) IsSet() bool { return s.Reveal() != "" }

// Equal compares two secrets' values in constant time: == on Secrets
// compares where they are held, not what they hold.
func (s Secret) Equal(o Secret) bool {
	return subtle.ConstantTimeCompare([]byte(s.Reveal()), []byte(o.Reveal())) == 1
}

// String implements fmt.Stringer.
func (Secret) String() string { return redacted }

// GoString implements fmt.GoStringer (%#v).
func (Secret) GoString() string { return redacted }

// Format implements fmt.Formatter, so no verb (%x, %q, %d...) bypasses
// String.
func (Secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redacted) }

// MarshalJSON implements json.Marshaler.
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"` + redacted + `"`), nil }

// MarshalText implements encoding.TextMarshaler.
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// LogValue implements slog.LogValuer.
func (Secret) LogValue() slog.Value { return slog.StringValue(redacted) }

// Root is a named media root: a library folder is addressed as (root name,
// relative path), so absolute paths are configuration only.
type Root struct {
	Name string
	Path string // absolute and clean
}

// OIDC configures MediaVault as an OIDC client of one issuer.
type OIDC struct {
	// Issuer is the issuer URL; empty disables OIDC sign-in.
	Issuer   string
	ClientID string
	// ClientSecret comes from MEDIAVAULT_OIDC_CLIENT_SECRET_FILE. Never log it.
	ClientSecret  Secret
	Scopes        []string
	Redirects     []string
	AdminGroup    string
	GroupsClaim   string
	AutoProvision bool
}

// Server is the configuration of `mediavault-video serve`.
type Server struct {
	Listen  string
	DataDir string
	// Roots are the media roots in the order given.
	Roots []Root
	// PublicURL is the externally visible base URL, without a trailing
	// slash, e.g. https://media.example.com or https://example.com/mediavault.
	PublicURL      string
	ServerName     string
	OIDC           OIDC
	WorkerURL      string
	TrustedProxies []netip.Prefix
	LogLevel       slog.Level
	LogFormat      string // json | text
	// URLSigningKey signs play-session media URLs; it comes from
	// MEDIAVAULT_URL_SIGNING_KEY_FILE. Like every secret file, that file is
	// read as text with surrounding whitespace trimmed, so it must hold a
	// text key (for example base64 or hex of at least 32 random bytes,
	// `openssl rand -base64 48`), not raw binary bytes, which trimming could
	// alter. The trimmed text must be at least MinURLSigningKey bytes. Empty
	// means the server generates one and keeps it in the data directory.
	URLSigningKey Secret

	// KeyFile is MEDIAVAULT_KEY_FILE, made by `mediavault keys init`;
	// Keyring holds its keys, nil while the setting is empty.
	KeyFile string
	Keyring *vault.Keyring

	// Watch configures the file watcher and scheduled scans
	// (MEDIAVAULT_VIDEO_WATCH*, MEDIAVAULT_VIDEO_SCAN_INTERVAL).
	Watch Watch

	// SignIn configures email codes, passkeys' app association and the
	// auth key (MEDIAVAULT_AUTH_KEY_FILE, MEDIAVAULT_SMTP_*,
	// MEDIAVAULT_APPLE_APP_IDS).
	SignIn SignIn

	// Database is SQLite in the data directory or an external Postgres
	// (MEDIAVAULT_DATABASE, MEDIAVAULT_POSTGRES_URL_FILE).
	Database Database

	// Downloads configures download grants (MEDIAVAULT_VIDEO_DOWNLOADS*).
	Downloads Downloads

	// ArtworkWarm configures the artwork warm-up after start-up
	// (MEDIAVAULT_VIDEO_ARTWORK_WARM_BYTES).
	ArtworkWarm ArtworkWarm
}

// ArtworkWarm configures the warm-up that reads the small and medium
// artwork sizes once after start-up, so the page cache holds them.
type ArtworkWarm struct {
	// Bytes is its budget (MEDIAVAULT_VIDEO_ARTWORK_WARM_BYTES); 0 turns it off.
	Bytes int64
}

// String prints the warm-up settings on one line.
func (w ArtworkWarm) String() string { return "bytes=" + strconv.FormatInt(w.Bytes, 10) }

// MaxArtworkWarmBytes bounds MEDIAVAULT_VIDEO_ARTWORK_WARM_BYTES: more than any
// server's RAM, so a typo with too many digits is caught.
const MaxArtworkWarmBytes = 1 << 40

// MinURLSigningKey is the shortest accepted URL signing key, in bytes.
const MinURLSigningKey = 32

// DBPath is the SQLite database file below the data directory (unused
// with Postgres).
func (c Server) DBPath() string { return filepath.Join(c.DataDir, "mediavault.db") }

// CallbackURL is MediaVault's OIDC redirect URI as registered with the issuer.
func (c Server) CallbackURL() string { return c.PublicURL + "/core/v1/auth/oidc/callback" }

// RootMap returns the roots by name.
func (c Server) RootMap() map[string]string { return rootMap(c.Roots) }

// DefaultRedirect is the loopback redirect the CLI uses; it matches any port.
const DefaultRedirect = "http://127.0.0.1/callback"

// Error is a configuration error naming the variable at fault.
type Error struct {
	Var string
	Msg string
}

func (e *Error) Error() string { return e.Var + ": " + e.Msg }

func errf(v, format string, a ...any) error { return &Error{Var: v, Msg: fmt.Sprintf(format, a...)} }

// LoadServer reads the server configuration. Every problem found is
// reported, joined, each naming its variable.
func LoadServer(getenv func(string) string) (Server, error) {
	var errs []error
	add := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	get := func(k string) string { return strings.TrimSpace(getenv(k)) }
	c := Server{
		Listen:     get("MEDIAVAULT_LISTEN"),
		ServerName: get("MEDIAVAULT_SERVER_NAME"),
		WorkerURL:  get("MEDIAVAULT_MEDIA_URL"),
		LogFormat:  strings.ToLower(get("MEDIAVAULT_LOG_FORMAT")),
	}
	if c.Listen == "" {
		c.Listen = ":8080"
	} else if err := checkListen(c.Listen); err != nil {
		add(errf("MEDIAVAULT_LISTEN", "%v", err))
	}
	if c.ServerName == "" {
		c.ServerName = "MediaVault"
	} else if len(c.ServerName) > 100 {
		add(errf("MEDIAVAULT_SERVER_NAME", "longer than 100 bytes"))
	}

	switch d := get("MEDIAVAULT_DATA_DIR"); {
	case d == "":
		add(errf("MEDIAVAULT_DATA_DIR", "required"))
	case !filepath.IsAbs(d):
		add(errf("MEDIAVAULT_DATA_DIR", "%q is not an absolute path", d))
	default:
		c.DataDir = filepath.Clean(d)
	}

	if v := get("MEDIAVAULT_MEDIA_ROOTS"); v != "" {
		roots, err := ParseRoots(v)
		if err != nil {
			add(errf("MEDIAVAULT_MEDIA_ROOTS", "%v", err))
		}
		c.Roots = roots
	}

	if f := get("MEDIAVAULT_KEY_FILE"); f != "" {
		c.KeyFile = f
		if err := CheckKeyFilePlace(f, c.DataDir, c.Roots); err != nil {
			add(errf("MEDIAVAULT_KEY_FILE", "%v", err))
		} else if c.Keyring, err = vault.LoadKeyFile(f); err != nil {
			add(errf("MEDIAVAULT_KEY_FILE", "%v", err))
		}
	}

	publicURLSet := false
	if v := get("MEDIAVAULT_PUBLIC_URL"); v != "" {
		publicURLSet = true
		u, err := parsePublicURL(v)
		if err != nil {
			add(errf("MEDIAVAULT_PUBLIC_URL", "%v", err))
		}
		c.PublicURL = u
	}

	// OIDC.
	o := &c.OIDC
	o.Issuer = strings.TrimRight(get("MEDIAVAULT_OIDC_ISSUER"), "/")
	o.ClientID = get("MEDIAVAULT_OIDC_CLIENT_ID")
	o.AdminGroup = get("MEDIAVAULT_OIDC_ADMIN_GROUP")
	o.GroupsClaim = get("MEDIAVAULT_OIDC_GROUPS_CLAIM")
	if o.GroupsClaim == "" {
		o.GroupsClaim = "groups"
	}
	o.Scopes = splitList(get("MEDIAVAULT_OIDC_SCOPES"), ", ")
	if getenv("MEDIAVAULT_OIDC_CLIENT_SECRET") != "" {
		add(errf("MEDIAVAULT_OIDC_CLIENT_SECRET", "not supported: put the secret in a file and set MEDIAVAULT_OIDC_CLIENT_SECRET_FILE"))
	}
	if f := get("MEDIAVAULT_OIDC_CLIENT_SECRET_FILE"); f != "" {
		sec, err := readSecret(f)
		if err != nil {
			add(errf("MEDIAVAULT_OIDC_CLIENT_SECRET_FILE", "%v", err))
		}
		o.ClientSecret = NewSecret(sec)
	}
	o.AutoProvision = true
	if v := get("MEDIAVAULT_OIDC_AUTO_PROVISION"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			add(errf("MEDIAVAULT_OIDC_AUTO_PROVISION", "want true or false, got %q", v))
		}
		o.AutoProvision = b
	}
	o.Redirects = []string{DefaultRedirect}
	if v := get("MEDIAVAULT_OIDC_REDIRECTS"); v != "" {
		o.Redirects = splitList(v, ",")
		for _, r := range o.Redirects {
			if err := checkRedirect(r); err != nil {
				add(errf("MEDIAVAULT_OIDC_REDIRECTS", "%q: %v", r, err))
			}
		}
	}
	if o.Issuer != "" {
		if err := checkHTTPURL(o.Issuer, true); err != nil {
			add(errf("MEDIAVAULT_OIDC_ISSUER", "%v", err))
		}
		if o.ClientID == "" {
			add(errf("MEDIAVAULT_OIDC_CLIENT_ID", "required when MEDIAVAULT_OIDC_ISSUER is set"))
		}
		if !publicURLSet {
			add(errf("MEDIAVAULT_PUBLIC_URL", "required when MEDIAVAULT_OIDC_ISSUER is set (the OIDC callback is <public url>/core/v1/auth/oidc/callback)"))
		}
	}

	c.SignIn = loadSignIn(get, getenv, add)

	if c.WorkerURL == "" {
		c.WorkerURL = "http://127.0.0.1:8081"
	} else if err := checkHTTPURL(c.WorkerURL, false); err != nil {
		add(errf("MEDIAVAULT_MEDIA_URL", "%v", err))
	}
	c.WorkerURL = strings.TrimRight(c.WorkerURL, "/")

	if v := get("MEDIAVAULT_TRUSTED_PROXIES"); v != "" {
		ps, err := parsePrefixes(v)
		if err != nil {
			add(errf("MEDIAVAULT_TRUSTED_PROXIES", "%v", err))
		}
		c.TrustedProxies = ps
	}

	if getenv("MEDIAVAULT_URL_SIGNING_KEY") != "" {
		add(errf("MEDIAVAULT_URL_SIGNING_KEY", "not supported: put the key in a file and set MEDIAVAULT_URL_SIGNING_KEY_FILE"))
	}
	if f := get("MEDIAVAULT_URL_SIGNING_KEY_FILE"); f != "" {
		sec, err := readSecret(f)
		switch {
		case err != nil:
			add(errf("MEDIAVAULT_URL_SIGNING_KEY_FILE", "%v", err))
		case len(sec) < MinURLSigningKey:
			add(errf("MEDIAVAULT_URL_SIGNING_KEY_FILE", "the key must be at least %d bytes", MinURLSigningKey))
		default:
			c.URLSigningKey = NewSecret(sec)
		}
	}

	lvl, err := parseLevel(get("MEDIAVAULT_LOG_LEVEL"))
	add(err)
	c.LogLevel = lvl
	switch c.LogFormat {
	case "":
		c.LogFormat = "json"
	case "json", "text":
	default:
		add(errf("MEDIAVAULT_LOG_FORMAT", "want json or text, got %q", c.LogFormat))
	}

	c.Watch = loadWatch(get, add)
	c.Database = loadDatabase(get, getenv, add)
	c.Downloads = loadDownloads(get, add)

	c.ArtworkWarm.Bytes = warmcache.DefaultBudget
	if v := get("MEDIAVAULT_VIDEO_ARTWORK_WARM_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 || n > MaxArtworkWarmBytes {
			add(errf("MEDIAVAULT_VIDEO_ARTWORK_WARM_BYTES", "want a byte count from 0 (off) to %d, got %q", int64(MaxArtworkWarmBytes), v))
		} else {
			c.ArtworkWarm.Bytes = n
		}
	}

	return c, errors.Join(errs...)
}

// LogValue prints the configuration without secrets.
func (c Server) LogValue() slog.Value {
	names := make([]string, len(c.Roots))
	for i, r := range c.Roots {
		names[i] = r.Name + "=" + r.Path
	}
	proxies := make([]string, len(c.TrustedProxies))
	for i, p := range c.TrustedProxies {
		proxies[i] = p.String()
	}
	return slog.GroupValue(
		slog.String("listen", c.Listen),
		slog.String("data_dir", c.DataDir),
		slog.Any("media_roots", names),
		slog.String("public_url", c.PublicURL),
		slog.String("server_name", c.ServerName),
		slog.Any("oidc", c.OIDC),
		slog.Any("sign_in", c.SignIn),
		slog.String("worker_url", c.WorkerURL),
		slog.Any("trusted_proxies", proxies),
		slog.String("log_level", c.LogLevel.String()),
		slog.String("log_format", c.LogFormat),
		slog.Bool("url_signing_key_set", c.URLSigningKey.IsSet()),
		slog.String("key_file", c.KeyFile),
		slog.Any("watch", c.Watch),
		slog.Any("database", c.Database),
		slog.Any("downloads", c.Downloads),
		slog.Int64("artwork_warm_bytes", c.ArtworkWarm.Bytes),
	)
}

// Redacted returns a copy safe to print with %v or %+v.
func (c Server) Redacted() Server {
	for _, sec := range []*Secret{&c.OIDC.ClientSecret, &c.URLSigningKey, &c.Database.PostgresURL, &c.SignIn.AuthKey, &c.SignIn.SMTP.Password} {
		if sec.IsSet() {
			*sec = NewSecret(redacted)
		}
	}
	return c
}

// LogValue prints the OIDC settings; the client secret only as set/unset.
func (o OIDC) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("issuer", o.Issuer),
		slog.String("client_id", o.ClientID),
		slog.Bool("client_secret_set", o.ClientSecret.IsSet()),
		slog.Any("scopes", o.Scopes),
		slog.Any("redirects", o.Redirects),
		slog.String("admin_group", o.AdminGroup),
		slog.String("groups_claim", o.GroupsClaim),
		slog.Bool("auto_provision", o.AutoProvision),
	)
}

// String keeps the secret out of fmt output.
func (o OIDC) String() string {
	o.ClientSecret = Secret{}
	type plain OIDC // no String method: no recursion
	return fmt.Sprintf("%+v", plain(o))
}

// Worker is the configuration of mediavault-media.
type Worker struct {
	Listen        string
	Roots         []Root
	ScratchDir    string
	MaxConcurrent int // 0 = the worker's default
	FFmpeg        string
	FFprobe       string
	// MaxInteractive caps the worker's separate pool of job slots for calls
	// a player waits on: HLS job start-up probes, subtitle conversion and
	// keyframe indexing asked for with interactive priority
	// (MEDIAVAULT_MEDIA_MAX_INTERACTIVE); 0 = the worker's default.
	MaxInteractive int
	// MaxHLSJobs caps concurrent HLS repackaging jobs of play sessions
	// (MEDIAVAULT_MEDIA_MAX_HLS_JOBS); 0 = the worker's default.
	MaxHLSJobs int
	// MaxDownloadJobs caps concurrent HLS jobs of download grants, a cap
	// of their own so that downloads never take play sessions' jobs
	// (MEDIAVAULT_MEDIA_DOWNLOAD_MAX_JOBS); 0 = the worker's default (6).
	MaxDownloadJobs int
	// HLSScratchBytes caps the segments one HLS job keeps in the scratch
	// directory (MEDIAVAULT_MEDIA_HLS_SCRATCH_BYTES); 0 = the worker's default.
	HLSScratchBytes int64
	// HLSTotalScratchBytes caps the segments all HLS jobs together keep in
	// the scratch directory (MEDIAVAULT_MEDIA_HLS_TOTAL_SCRATCH_BYTES); 0 =
	// the worker's default.
	HLSTotalScratchBytes int64
	// MaxTranscodes caps the transcoding ffmpeg processes running at once
	// (MEDIAVAULT_MEDIA_MAX_TRANSCODES); 0 = the worker's default (2).
	MaxTranscodes int
	// X264Preset is the libx264 preset of transcoding jobs
	// (MEDIAVAULT_MEDIA_X264_PRESET), one of X264Presets; "" = the worker's
	// default (veryfast).
	X264Preset string
	// HWAccel is MEDIAVAULT_MEDIA_HWACCEL, one of HWAccelModes: auto (the
	// default) uses the first GPU encoder (NVIDIA, then VA-API on Linux,
	// then VideoToolbox on macOS) whose start-up check passes; nvidia,
	// vaapi (Intel and AMD GPUs) and videotoolbox (Apple silicon) require
	// that one, a failed check being a start-up error; none never looks.
	HWAccel string
	// VAAPIDevice is MEDIAVAULT_MEDIA_VAAPI_DEVICE, the DRM render node
	// VA-API uses (/dev/dri/renderDN); "" = the lowest-numbered one.
	VAAPIDevice string
	// MaxGPUTranscodes caps the GPU transcoding runs, a pool beside
	// MaxTranscodes (MEDIAVAULT_MEDIA_MAX_GPU_TRANSCODES, 1 to
	// MaxGPUTranscodesLimit); 0 = the worker's default (3).
	MaxGPUTranscodes int
	// NVENCPreset is the h264_nvenc preset (MEDIAVAULT_MEDIA_NVENC_PRESET),
	// one of NVENCPresets; "" = the worker's default (p4).
	NVENCPreset string
	// GPUEnv holds the worker's own CUDA_VISIBLE_DEVICES,
	// LD_LIBRARY_PATH, LIBVA_DRIVER_NAME and LIBVA_DRIVERS_PATH, when set
	// (to anything, empty included), as "NAME=value": the worker passes
	// them to the ffmpeg children that use the GPU (device selection, the
	// VA-API driver, and the driver libraries where a container runtime
	// mounts them outside the linker's path). Every other child gets a
	// minimal environment.
	GPUEnv []string
	// MaxDownloadEncodes caps the libx265 runs that encode download grants'
	// levels, a pool of its own beside MaxTranscodes
	// (MEDIAVAULT_MEDIA_DOWNLOAD_MAX_ENCODES, 1 to MaxDownloadEncodesLimit);
	// 0 = the worker's default (1).
	MaxDownloadEncodes int
	// DownloadX265Preset is the libx265 preset of download encodes
	// (MEDIAVAULT_MEDIA_DOWNLOAD_X265_PRESET), one of X264Presets (x265 has
	// the same names); "" = the worker's default (fast).
	DownloadX265Preset string
	// DownloadCRFHigh, DownloadCRFMedium and DownloadCRFLow are the CRF of
	// the high, medium and low levels (MEDIAVAULT_MEDIA_DOWNLOAD_CRF_HIGH and
	// so on, 1 to 51); 0 = the worker's defaults (20, 19, 19).
	DownloadCRFHigh, DownloadCRFMedium, DownloadCRFLow int
	// DownloadMaxRateHigh, DownloadMaxRateMedium and DownloadMaxRateLow are
	// the VBV ceilings of the levels in bits per second
	// (MEDIAVAULT_MEDIA_DOWNLOAD_MAXRATE_HIGH and so on, 1 Mb/s to
	// MaxDownloadMaxRate); 0 = the worker's defaults (25, 10, 5 Mb/s).
	DownloadMaxRateHigh, DownloadMaxRateMedium, DownloadMaxRateLow int
	// DownloadCacheBytes is the scratch space encoded download segments may
	// fill ahead of the downloader (MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES);
	// 0 = no cache: an encode runs only a few segments ahead of requests.
	DownloadCacheBytes int64
}

// HWAccelModes are the values MEDIAVAULT_MEDIA_HWACCEL accepts.
var HWAccelModes = []string{"auto", "none", "nvidia", "vaapi", "videotoolbox"}

// NVENCPresets are the values MEDIAVAULT_MEDIA_NVENC_PRESET accepts, fastest
// first.
var NVENCPresets = []string{"p1", "p2", "p3", "p4", "p5", "p6", "p7"}

// gpuEnvNames are the variables copied into Worker.GPUEnv.
var gpuEnvNames = []string{"CUDA_VISIBLE_DEVICES", "LD_LIBRARY_PATH", "LIBVA_DRIVER_NAME", "LIBVA_DRIVERS_PATH"}

// vaapiDevicePattern is what MEDIAVAULT_MEDIA_VAAPI_DEVICE may be: a DRM
// render node.
var vaapiDevicePattern = regexp.MustCompile(`^/dev/dri/renderD[0-9]{1,4}$`)

// X264Presets are the values MEDIAVAULT_MEDIA_X264_PRESET accepts, fastest
// first.
var X264Presets = []string{"ultrafast", "superfast", "veryfast", "faster", "fast", "medium", "slow", "slower", "veryslow"}

// Bounds of the worker's HLS and pool settings.
const (
	MaxHLSJobsLimit     = 1024
	MinHLSScratchBytes  = 64 << 20
	MaxInteractiveLimit = 64
	MaxTranscodesLimit  = 64
	// MaxGPUTranscodesLimit bounds MEDIAVAULT_MEDIA_MAX_GPU_TRANSCODES.
	MaxGPUTranscodesLimit = 16
	// MaxDownloadEncodesLimit bounds MEDIAVAULT_MEDIA_DOWNLOAD_MAX_ENCODES.
	MaxDownloadEncodesLimit = 16
	// MaxDownloadMaxRate bounds MEDIAVAULT_MEDIA_DOWNLOAD_MAXRATE_*: the
	// worker's own ceiling for any encode's peak rate.
	MaxDownloadMaxRate = 240_000_000
)

// RootMap returns the roots by name.
func (w Worker) RootMap() map[string]string { return rootMap(w.Roots) }

// LoadWorker reads MEDIAVAULT_MEDIA_* and MEDIAVAULT_MEDIA_FFMPEG / MEDIAVAULT_MEDIA_FFPROBE,
// and the GPU variables (gpuEnvNames). lookup is os.LookupEnv's shape: a
// GPU variable set to the empty string is passed on as set (an empty
// CUDA_VISIBLE_DEVICES hides every GPU, which is not what leaving it unset
// does).
func LoadWorker(lookup func(string) (string, bool)) (Worker, error) {
	getenv := func(k string) string {
		v, _ := lookup(k)
		return v
	}
	var errs []error
	get := func(k string) string { return strings.TrimSpace(getenv(k)) }
	w := Worker{
		Listen:     get("MEDIAVAULT_MEDIA_LISTEN"),
		ScratchDir: get("MEDIAVAULT_MEDIA_SCRATCH"),
		FFmpeg:     get("MEDIAVAULT_MEDIA_FFMPEG"),
		FFprobe:    get("MEDIAVAULT_MEDIA_FFPROBE"),
	}
	if w.Listen == "" {
		w.Listen = ":8081"
	} else if err := checkListen(w.Listen); err != nil {
		errs = append(errs, errf("MEDIAVAULT_MEDIA_LISTEN", "%v", err))
	}
	if w.ScratchDir == "" {
		w.ScratchDir = os.TempDir()
	}
	if v := get("MEDIAVAULT_MEDIA_MAX_CONCURRENT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			errs = append(errs, errf("MEDIAVAULT_MEDIA_MAX_CONCURRENT", "want a positive integer, got %q", v))
		}
		w.MaxConcurrent = n
	}
	if v := get("MEDIAVAULT_MEDIA_MAX_HLS_JOBS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > MaxHLSJobsLimit {
			errs = append(errs, errf("MEDIAVAULT_MEDIA_MAX_HLS_JOBS", "want an integer from 1 to %d, got %q", MaxHLSJobsLimit, v))
		} else {
			w.MaxHLSJobs = n
		}
	}
	if v := get("MEDIAVAULT_MEDIA_DOWNLOAD_MAX_JOBS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > MaxHLSJobsLimit {
			errs = append(errs, errf("MEDIAVAULT_MEDIA_DOWNLOAD_MAX_JOBS", "want an integer from 1 to %d, got %q", MaxHLSJobsLimit, v))
		} else {
			w.MaxDownloadJobs = n
		}
	}
	if v := get("MEDIAVAULT_MEDIA_HLS_SCRATCH_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < MinHLSScratchBytes {
			errs = append(errs, errf("MEDIAVAULT_MEDIA_HLS_SCRATCH_BYTES", "want a byte count of at least %d, got %q", MinHLSScratchBytes, v))
		} else {
			w.HLSScratchBytes = n
		}
	}
	if v := get("MEDIAVAULT_MEDIA_HLS_TOTAL_SCRATCH_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < MinHLSScratchBytes {
			errs = append(errs, errf("MEDIAVAULT_MEDIA_HLS_TOTAL_SCRATCH_BYTES", "want a byte count of at least %d, got %q", MinHLSScratchBytes, v))
		} else {
			w.HLSTotalScratchBytes = n
		}
	}
	if v := get("MEDIAVAULT_MEDIA_MAX_INTERACTIVE"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > MaxInteractiveLimit {
			errs = append(errs, errf("MEDIAVAULT_MEDIA_MAX_INTERACTIVE", "want an integer from 1 to %d, got %q", MaxInteractiveLimit, v))
		} else {
			w.MaxInteractive = n
		}
	}
	if v := get("MEDIAVAULT_MEDIA_MAX_TRANSCODES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > MaxTranscodesLimit {
			errs = append(errs, errf("MEDIAVAULT_MEDIA_MAX_TRANSCODES", "want an integer from 1 to %d, got %q", MaxTranscodesLimit, v))
		} else {
			w.MaxTranscodes = n
		}
	}
	if v := get("MEDIAVAULT_MEDIA_X264_PRESET"); v != "" {
		if slices.Contains(X264Presets, v) {
			w.X264Preset = v
		} else {
			errs = append(errs, errf("MEDIAVAULT_MEDIA_X264_PRESET", "want one of %s, got %q", strings.Join(X264Presets, ", "), v))
		}
	}
	w.HWAccel = "auto"
	if v := get("MEDIAVAULT_MEDIA_HWACCEL"); v != "" {
		if slices.Contains(HWAccelModes, v) {
			w.HWAccel = v
		} else {
			errs = append(errs, errf("MEDIAVAULT_MEDIA_HWACCEL", "want one of %s, got %q", strings.Join(HWAccelModes, ", "), v))
		}
	}
	if v := get("MEDIAVAULT_MEDIA_MAX_GPU_TRANSCODES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > MaxGPUTranscodesLimit {
			errs = append(errs, errf("MEDIAVAULT_MEDIA_MAX_GPU_TRANSCODES", "want an integer from 1 to %d, got %q", MaxGPUTranscodesLimit, v))
		} else {
			w.MaxGPUTranscodes = n
		}
	}
	if v := get("MEDIAVAULT_MEDIA_NVENC_PRESET"); v != "" {
		if slices.Contains(NVENCPresets, v) {
			w.NVENCPreset = v
		} else {
			errs = append(errs, errf("MEDIAVAULT_MEDIA_NVENC_PRESET", "want one of %s, got %q", strings.Join(NVENCPresets, ", "), v))
		}
	}
	if v := get("MEDIAVAULT_MEDIA_VAAPI_DEVICE"); v != "" {
		if vaapiDevicePattern.MatchString(v) {
			w.VAAPIDevice = v
		} else {
			errs = append(errs, errf("MEDIAVAULT_MEDIA_VAAPI_DEVICE", "want a render node such as /dev/dri/renderD128, got %q", v))
		}
	}
	if v := get("MEDIAVAULT_MEDIA_DOWNLOAD_MAX_ENCODES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > MaxDownloadEncodesLimit {
			errs = append(errs, errf("MEDIAVAULT_MEDIA_DOWNLOAD_MAX_ENCODES", "want an integer from 1 to %d, got %q", MaxDownloadEncodesLimit, v))
		} else {
			w.MaxDownloadEncodes = n
		}
	}
	if v := get("MEDIAVAULT_MEDIA_DOWNLOAD_X265_PRESET"); v != "" {
		if slices.Contains(X264Presets, v) {
			w.DownloadX265Preset = v
		} else {
			errs = append(errs, errf("MEDIAVAULT_MEDIA_DOWNLOAD_X265_PRESET", "want one of %s, got %q", strings.Join(X264Presets, ", "), v))
		}
	}
	for _, c := range []struct {
		name string
		dst  *int
	}{{"HIGH", &w.DownloadCRFHigh}, {"MEDIUM", &w.DownloadCRFMedium}, {"LOW", &w.DownloadCRFLow}} {
		k := "MEDIAVAULT_MEDIA_DOWNLOAD_CRF_" + c.name
		if v := get(k); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 51 {
				errs = append(errs, errf(k, "want an integer from 1 to 51, got %q", v))
			} else {
				*c.dst = n
			}
		}
	}
	for _, c := range []struct {
		name string
		dst  *int
	}{{"HIGH", &w.DownloadMaxRateHigh}, {"MEDIUM", &w.DownloadMaxRateMedium}, {"LOW", &w.DownloadMaxRateLow}} {
		k := "MEDIAVAULT_MEDIA_DOWNLOAD_MAXRATE_" + c.name
		if v := get(k); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1_000_000 || n > MaxDownloadMaxRate {
				errs = append(errs, errf(k, "want bits per second from 1000000 to %d, got %q", MaxDownloadMaxRate, v))
			} else {
				*c.dst = n
			}
		}
	}
	if v := get("MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 || (n > 0 && n < MinHLSScratchBytes) {
			errs = append(errs, errf("MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES", "want 0 or a byte count of at least %d, got %q", MinHLSScratchBytes, v))
		} else {
			w.DownloadCacheBytes = n
		}
	}
	for _, k := range gpuEnvNames {
		// Not trimmed, and passed on when set at all, empty included: as
		// the operator set it.
		if v, ok := lookup(k); ok {
			w.GPUEnv = append(w.GPUEnv, k+"="+v)
		}
	}
	switch v := get("MEDIAVAULT_MEDIA_ROOTS"); v {
	case "":
		errs = append(errs, errf("MEDIAVAULT_MEDIA_ROOTS", "required"))
	default:
		roots, err := ParseRoots(v)
		if err != nil {
			errs = append(errs, errf("MEDIAVAULT_MEDIA_ROOTS", "%v", err))
		}
		w.Roots = roots
	}
	return w, errors.Join(errs...)
}

var rootName = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

// ParseRoots parses "name=/abs/path,name2=/abs/path2". Names are
// [a-z0-9_-]{1,32}; paths must be absolute and clean; neither may repeat.
func ParseRoots(s string) ([]Root, error) {
	var roots []Root
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, dir, ok := strings.Cut(part, "=")
		name, dir = strings.TrimSpace(name), strings.TrimSpace(dir)
		switch {
		case !ok || name == "" || dir == "":
			return nil, fmt.Errorf("entry %q: want name=/abs/path", part)
		case !rootName.MatchString(name):
			return nil, fmt.Errorf("root name %q: want 1-32 of a-z, 0-9, _ and -", name)
		case !filepath.IsAbs(dir):
			return nil, fmt.Errorf("root %q: %q is not an absolute path", name, dir)
		case filepath.Clean(dir) != dir:
			return nil, fmt.Errorf("root %q: %q is not a clean path (want %q)", name, dir, filepath.Clean(dir))
		}
		for _, r := range roots {
			if r.Name == name {
				return nil, fmt.Errorf("root %q given twice", name)
			}
			if r.Path == dir {
				return nil, fmt.Errorf("roots %q and %q have the same path", r.Name, name)
			}
		}
		roots = append(roots, Root{Name: name, Path: dir})
	}
	if len(roots) == 0 {
		return nil, errors.New("no roots")
	}
	return roots, nil
}

func rootMap(rs []Root) map[string]string {
	m := make(map[string]string, len(rs))
	for _, r := range rs {
		m[r.Name] = r.Path
	}
	return m
}

func splitList(s, seps string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return strings.ContainsRune(seps, r) }) {
		if f = strings.TrimSpace(f); f != "" && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	a, err := netip.ParseAddr(h)
	return err == nil && a.IsLoopback()
}

// parsePublicURL accepts https://host[:port][/prefix]; plain http only for
// a loopback host (local development).
func parsePublicURL(v string) (string, error) {
	u, err := url.Parse(v)
	switch {
	case err != nil:
		return "", fmt.Errorf("%q is not a URL", v)
	case u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "":
		return "", fmt.Errorf("%q: want https://host[/prefix] without user, query or fragment", v)
	case u.Scheme == "http" && !isLoopbackHost(u.Hostname()):
		return "", fmt.Errorf("%q: must be https (http only for localhost)", v)
	case u.Scheme != "https" && u.Scheme != "http":
		return "", fmt.Errorf("%q: must be https", v)
	}
	if port := u.Port(); port != "" || strings.HasSuffix(u.Host, ":") {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return "", fmt.Errorf("%q: port must be a number from 1 to 65535", v)
		}
	}
	p := strings.TrimRight(u.EscapedPath(), "/")
	if p != "" && path.Clean(p) != p {
		return "", fmt.Errorf("%q: path prefix is not clean", v)
	}
	return u.Scheme + "://" + u.Host + p, nil
}

func checkHTTPURL(v string, httpsUnlessLoopback bool) error {
	u, err := url.Parse(v)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%q: want an http(s) URL without user, query or fragment", v)
	}
	if httpsUnlessLoopback && u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return fmt.Errorf("%q: must be https (http only for localhost)", v)
	}
	return nil
}

func checkRedirect(r string) error {
	u, err := url.Parse(r)
	if err != nil || u.Scheme == "" || strings.Contains(r, "#") || u.ForceQuery || u.User != nil ||
		(u.Host == "" && u.Opaque == "" && u.Path == "") {
		return errors.New("want an absolute URI without fragment, empty query or userinfo")
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return errors.New("plain http is allowed only for loopback addresses")
	}
	return nil
}

// Shortest trusted-proxy prefixes accepted. A wider prefix (0.0.0.0/0,
// ::/0 and the like) would let almost any client pick the address it is
// rate limited and logged as.
const (
	minProxyBits4 = 8
	minProxyBits6 = 16
)

func parsePrefixes(v string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, f := range splitList(v, ", ") {
		var p netip.Prefix
		if pp, err := netip.ParsePrefix(f); err == nil {
			p = pp.Masked()
			if a := p.Addr(); a.Is4In6() && p.Bits() >= 96 {
				p = netip.PrefixFrom(a.Unmap(), p.Bits()-96)
			}
		} else {
			a, err := netip.ParseAddr(f)
			if err != nil {
				return nil, fmt.Errorf("%q is not a CIDR prefix or address", f)
			}
			a = a.Unmap()
			p = netip.PrefixFrom(a, a.BitLen())
		}
		if (p.Addr().Is4() && p.Bits() < minProxyBits4) || (!p.Addr().Is4() && p.Bits() < minProxyBits6) {
			return nil, fmt.Errorf("%q is too wide to trust (want at least /%d for IPv4, /%d for IPv6)", f, minProxyBits4, minProxyBits6)
		}
		out = append(out, p)
	}
	return out, nil
}

// checkListen accepts host:port with a numeric port. The host may be empty
// (all interfaces), an IP address or a host name. Port 0 asks the system
// for a free port (tests and ad-hoc runs).
func checkListen(v string) error {
	host, port, err := net.SplitHostPort(v)
	if err != nil {
		return fmt.Errorf("%q: want host:port, e.g. :8080 or 127.0.0.1:8080", v)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 0 || n > 65535 || strconv.Itoa(n) != port {
		return fmt.Errorf("%q: port must be a number from 1 to 65535 (or 0 for any free port)", v)
	}
	if host != "" {
		if _, err := netip.ParseAddr(host); err != nil && !hostName.MatchString(host) {
			return fmt.Errorf("%q: %q is not an IP address or host name", v, host)
		}
	}
	return nil
}

var hostName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

// CheckRoots verifies at start-up that every root exists and is a
// directory, naming the variable and the root in the error.
func CheckRoots(variable string, roots []Root) error {
	var errs []error
	for _, r := range roots {
		st, err := os.Stat(r.Path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			errs = append(errs, errf(variable, "root %q: %s does not exist", r.Name, r.Path))
		case err != nil:
			errs = append(errs, errf(variable, "root %q: %s cannot be read: %v", r.Name, r.Path, unwrapPathErr(err)))
		case !st.IsDir():
			errs = append(errs, errf(variable, "root %q: %s is not a directory", r.Name, r.Path))
		}
	}
	return errors.Join(errs...)
}

// CheckKeyFilePlace refuses a key file path that is not absolute or
// that lies, once symbolic links are resolved, inside the data directory
// or a media root: those are backed up, copied or readable by the
// worker, and the key file must travel apart from the data it opens.
func CheckKeyFilePlace(path, dataDir string, roots []Root) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%q is not an absolute path", path)
	}
	type place struct{ dir, what string }
	places := []place{{dataDir, "the data directory (MEDIAVAULT_DATA_DIR)"}}
	for _, r := range roots {
		places = append(places, place{r.Path, fmt.Sprintf("media root %q (MEDIAVAULT_MEDIA_ROOTS)", r.Name)})
	}
	raw, real := filepath.Clean(path), resolvePath(path)
	for _, pl := range places {
		if pl.dir == "" {
			continue
		}
		if within(raw, filepath.Clean(pl.dir)) || within(real, resolvePath(pl.dir)) {
			return fmt.Errorf("%s lies inside %s; keep the key file apart from the data", path, pl.what)
		}
	}
	return nil
}

// resolvePath resolves symbolic links in p as far as p exists, so that a
// file not created yet, or in a directory not created yet, is still
// compared by where it would land.
func resolvePath(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	parent := filepath.Dir(p)
	if parent == p {
		return p
	}
	return filepath.Join(resolvePath(parent), filepath.Base(p))
}

// within reports whether p is dir or below it.
func within(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

func unwrapPathErr(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// Lines flattens a configuration error into one line per problem, for
// printing at start-up.
func Lines(err error) []string {
	if err == nil {
		return nil
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		var out []string
		for _, e := range j.Unwrap() {
			out = append(out, Lines(e)...)
		}
		return out
	}
	return []string{strings.ReplaceAll(err.Error(), "\n", " ")}
}

func parseLevel(v string) (slog.Level, error) {
	switch strings.ToLower(v) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return slog.LevelInfo, errf("MEDIAVAULT_LOG_LEVEL", "want debug, info, warn or error, got %q", v)
}

// maxSecretFile bounds a secret file: a misconfigured path to a large file
// must not be read into memory.
const maxSecretFile = 64 << 10

func readSecret(name string) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", fmt.Errorf("read secret: %w", err)
	}
	defer f.Close()
	buf, err := io.ReadAll(io.LimitReader(f, maxSecretFile+1))
	if err != nil {
		return "", fmt.Errorf("read secret %s: %w", name, err)
	}
	if len(buf) > maxSecretFile {
		return "", fmt.Errorf("secret file %s is larger than 64 KiB", name)
	}
	s := strings.TrimSpace(string(buf))
	if s == "" {
		return "", fmt.Errorf("secret file %s is empty", name)
	}
	return s, nil
}
