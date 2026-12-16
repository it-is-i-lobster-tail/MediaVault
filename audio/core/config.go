package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/audio/pgstore"
)

// AdminAddress is omitted for a shared listener. Reject empty or null
// settings rather than silently reverting to public operator access.
type AdminAddress string

func (a *AdminAddress) UnmarshalJSON(raw []byte) error {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	addr, err := netip.ParseAddrPort(value)
	if err != nil || addr.Port() == 0 || (!addr.Addr().IsLoopback() && !addr.Addr().IsPrivate()) {
		return errors.New("admin_listen requires a loopback or private IP and port")
	}
	*a = AdminAddress(addr.String())
	return nil
}

// Config is the whole API configuration file. Module sections that need
// cross-cutting validation (overlap with service storage) are validated here.
type Config struct {
	Storage       pgstore.Config    `json:"storage,omitzero"`
	Podcasts      *PodcastConfig    `json:"podcasts"`
	Transcode     *TranscodeConfig  `json:"transcode,omitempty"`
	Listen        string            `json:"listen"`
	AdminListen   AdminAddress      `json:"admin_listen,omitempty"`
	ServerName    string            `json:"server_name"`
	StateDir      string            `json:"state_dir"`
	BackupDir     string            `json:"backup_dir"`
	ExchangeDir   string            `json:"exchange_dir"`
	TLSDir        string            `json:"tls_dir"`
	ScratchDir    string            `json:"scratch_dir"`
	BootstrapFile string            `json:"bootstrap_file"`
	Libraries     map[string]string `json:"libraries"`
	LibraryKinds  map[string]string `json:"library_kinds,omitempty"`
	// LibraryRoots adds roots of another media kind to a library, which stays
	// one authorization boundary: {"main": {"music": "/srv/media/main-music"}}.
	// Only a music root can be added, to a library whose primary root is not music.
	LibraryRoots map[string]map[string]string `json:"library_roots,omitempty"`
	// FFmpeg is the absolute path of the local ffmpeg used for artwork
	// (default /usr/bin/ffmpeg); a missing binary only disables artwork.
	FFmpeg                string            `json:"ffmpeg,omitempty"`
	BackupIntervalSeconds int               `json:"backup_interval_seconds"`
	Enrollment            *EnrollmentConfig `json:"enrollment,omitempty"`
	// MaxConnections and MaxNewConnectionsPerSecond bound the main
	// listener's accept loop (defaults 128 and 32). Scripted clients that
	// open a connection per request should reuse connections or raise the
	// rate; the cap exists to blunt handshake floods.
	MaxConnections             int `json:"max_connections,omitempty"`
	MaxNewConnectionsPerSecond int `json:"max_new_connections_per_second,omitempty"`
	// Front serves the listener API behind the front door with access
	// tokens from the account directory (docs/central-auth.md).
	Front *FrontConfig `json:"front,omitempty"`
}

// FrontConfig is the listener API behind the front door: plain HTTP on a
// private address, every request carrying an access token the account
// directory (the video server's token check) accepts.
type FrontConfig struct {
	// Listen is the private host:port the front door forwards to.
	Listen string `json:"listen"`
	// IntrospectURL is the token check's base URL (scheme and host).
	IntrospectURL string `json:"introspect_url"`
	// SecretFile holds the token check's shared secret (32 bytes or more).
	SecretFile string `json:"secret_file"`
	// TrustedProxies are the front door's addresses or prefixes: only a
	// connection from one of them may name the client's address in
	// X-Forwarded-For.
	TrustedProxies []string `json:"trusted_proxies"`
}

func (c *Config) validateFront() error {
	f := c.Front
	if f == nil {
		return nil
	}
	if _, _, e := net.SplitHostPort(f.Listen); e != nil || f.Listen == c.Listen || f.Listen == string(c.AdminListen) || (c.Enrollment != nil && f.Listen == c.Enrollment.Listen) {
		return errors.New("front.listen must be a host:port of its own")
	}
	if u, e := url.Parse(f.IntrospectURL); e != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
		return errors.New("front.introspect_url must be an http or https base URL")
	}
	if !filepath.IsAbs(f.SecretFile) || filepath.Clean(f.SecretFile) != f.SecretFile {
		return errors.New("front.secret_file must be an absolute path")
	}
	if len(f.TrustedProxies) == 0 {
		return errors.New("front.trusted_proxies must name the front door")
	}
	for _, p := range f.TrustedProxies {
		if _, e := parseProxy(p); e != nil {
			return fmt.Errorf("front.trusted_proxies: %w", e)
		}
	}
	return nil
}

// parseProxy reads an address or a prefix; a prefix wider than /8 (IPv4)
// or /32 (IPv6) would let most of the internet name its own address.
func parseProxy(s string) (netip.Prefix, error) {
	if a, e := netip.ParseAddr(s); e == nil {
		return netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()), nil
	}
	p, e := netip.ParsePrefix(s)
	if e != nil {
		return netip.Prefix{}, fmt.Errorf("%q is not an address or prefix", s)
	}
	p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()).Masked()
	if (p.Addr().Is4() && p.Bits() < 8) || (p.Addr().Is6() && p.Bits() < 32) {
		return netip.Prefix{}, fmt.Errorf("%q is too wide", s)
	}
	return p, nil
}

type PodcastSource struct {
	ID      string `json:"id"`
	Library string `json:"library"`
	Title   string `json:"title"`
	Online  bool   `json:"online,omitempty"`
}
type PodcastConfig struct {
	Staging  string          `json:"staging"`
	Reports  string          `json:"reports,omitempty"`
	Store    string          `json:"store"`
	Requests string          `json:"requests,omitempty"`
	MaxBytes int64           `json:"maxBytes"`
	Sources  []PodcastSource `json:"sources"`
}

// Media kinds of scanned library roots. Podcasts keep their own source model.
const (
	KindAudiobook = "audiobook"
	KindMusic     = "music"
	KindPodcast   = "podcast"
)

var LabelPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
var HashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func LoadConfig(path string) (Config, error) {
	var c Config
	b, e := os.Open(path)
	if e != nil {
		return c, e
	}
	defer b.Close()
	if e = Decode(b, &c, 128<<10); e != nil {
		return c, e
	}
	if e = c.Storage.Validate(); e != nil {
		return c, e
	}
	if c.Listen == "" {
		c.Listen = ":8443"
	}
	if c.BackupIntervalSeconds == 0 {
		c.BackupIntervalSeconds = 3600
	}
	if c.MaxConnections == 0 {
		c.MaxConnections = 128
	}
	if c.MaxNewConnectionsPerSecond == 0 {
		c.MaxNewConnectionsPerSecond = 32
	}
	if c.MaxConnections < 1 || c.MaxConnections > 4096 || c.MaxNewConnectionsPerSecond < 1 || c.MaxNewConnectionsPerSecond > 1024 {
		return c, errors.New("invalid connection limits")
	}
	if c.BackupIntervalSeconds < 60 || c.BackupIntervalSeconds > 86400 || c.ServerName == "" || len(c.Libraries) == 0 || len(c.Libraries) > 32 {
		return c, errors.New("invalid server, library or backup schedule")
	}
	dirs := []string{c.StateDir, c.BackupDir, c.TLSDir, c.ScratchDir}
	if c.ExchangeDir != "" || !c.PodcastOnly() {
		dirs = append(dirs, c.ExchangeDir)
	}
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
			return c, errors.New("configured directories must be absolute, clean, non-root")
		}
	}
	roots := map[string]bool{}
	for id, root := range c.Libraries {
		if root == "" && LabelPattern.MatchString(id) && c.Podcasts != nil {
			continue
		}
		if !LabelPattern.MatchString(id) || !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" || roots[root] {
			return c, errors.New("invalid library map")
		}
		roots[root] = true
		for _, d := range []string{c.StateDir, c.BackupDir, c.ExchangeDir, c.TLSDir, c.ScratchDir} {
			if d == root || strings.HasPrefix(d, root+"/") || strings.HasPrefix(root, d+"/") {
				return c, errors.New("library overlaps service storage")
			}
		}
	}
	for id, kind := range c.LibraryKinds {
		if c.Libraries[id] == "" || (kind != KindAudiobook && kind != KindMusic) {
			return c, errors.New("invalid library media kind")
		}
	}
	for id, extra := range c.LibraryRoots {
		if c.Libraries[id] == "" || len(extra) == 0 {
			return c, errors.New("invalid additional library root")
		}
		for kind, root := range extra {
			if kind != KindMusic || c.LibraryKind(id) == KindMusic || !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
				return c, errors.New("invalid additional library root")
			}
			for other := range roots {
				if other == root || strings.HasPrefix(other, root+"/") || strings.HasPrefix(root, other+"/") {
					return c, errors.New("library roots overlap")
				}
			}
			roots[root] = true
			for _, d := range []string{c.StateDir, c.BackupDir, c.ExchangeDir, c.TLSDir, c.ScratchDir} {
				if d == root || strings.HasPrefix(d, root+"/") || strings.HasPrefix(root, d+"/") {
					return c, errors.New("library overlaps service storage")
				}
			}
		}
	}
	if c.FFmpeg != "" && (!filepath.IsAbs(c.FFmpeg) || filepath.Clean(c.FFmpeg) != c.FFmpeg) {
		return c, errors.New("ffmpeg path must be absolute")
	}
	if c.StateDir == c.BackupDir || strings.HasPrefix(c.BackupDir, c.StateDir+"/") || strings.HasPrefix(c.StateDir, c.BackupDir+"/") {
		return c, errors.New("backup cannot be inside state")
	}
	if e = c.ValidatePodcasts(); e != nil {
		return c, e
	}
	if e = c.ValidateTranscode(); e != nil {
		return c, e
	}
	if e = c.validateEnrollment(); e != nil {
		return c, e
	}
	if e = c.validateFront(); e != nil {
		return c, e
	}
	if addr := string(c.AdminListen); addr != "" && (addr == c.Listen || (c.Enrollment != nil && (addr == c.Enrollment.Listen || addr == c.Enrollment.APIAddress || addr == c.Enrollment.EnrollAddress))) {
		return c, errors.New("admin_listen must be separate from public and enrollment addresses")
	}
	return c, nil
}

// TranscodeConfig enables transcoded representations and downloads. Without
// it only "original" is offered. Zero values take the defaults documented in
// docs/transcoding.md; internal/transcode applies them.
type TranscodeConfig struct {
	CacheDir             string  `json:"cache_dir"`       // transcode_cache_dir: content-addressed cache, never backed up
	CacheMaxBytes        int64   `json:"cache_max_bytes"` // LRU cap
	FFmpeg               string  `json:"ffmpeg,omitempty"`
	FFprobe              string  `json:"ffprobe,omitempty"`
	Codec                string  `json:"codec,omitempty"`    // lossy row: opus-mp4 (default), aac, opus-ogg, opus-caf
	Lossless             string  `json:"lossless,omitempty"` // lossless row: flac-mp4 (default), flac
	Workers              int     `json:"workers,omitempty"`
	LiveStreams          int     `json:"live_streams,omitempty"`
	MaxQueuedPerAccount  int     `json:"max_queued_per_account,omitempty"`
	MaxRunningPerAccount int     `json:"max_running_per_account,omitempty"`
	JobTimeoutFactor     float64 `json:"job_timeout_factor,omitempty"`
	UncachedOriginalOnly bool    `json:"uncached_original_only,omitempty"`
}

// ValidateTranscode checks the transcode section's paths and bounds.
func (c Config) ValidateTranscode() error {
	t := c.Transcode
	if t == nil {
		return nil
	}
	valid := func(x string) bool { return filepath.IsAbs(x) && filepath.Clean(x) == x && x != "/" }
	overlap := func(x, y string) bool { return x == y || strings.HasPrefix(x, y+"/") || strings.HasPrefix(y, x+"/") }
	if !valid(t.CacheDir) || t.CacheMaxBytes < 1<<20 || t.CacheMaxBytes > 1<<50 || t.Workers < 0 || t.Workers > 256 || t.LiveStreams < 0 || t.LiveStreams > 256 ||
		t.MaxQueuedPerAccount < 0 || t.MaxRunningPerAccount < 0 || t.JobTimeoutFactor < 0 || t.JobTimeoutFactor > 10 {
		return errors.New("invalid transcode cache or limits")
	}
	for _, b := range []string{t.FFmpeg, t.FFprobe} {
		if b != "" && !valid(b) {
			return errors.New("transcode binaries must be absolute paths")
		}
	}
	switch t.Codec {
	case "", "opus-mp4", "aac", "opus-ogg", "opus-caf":
	default:
		return errors.New("invalid transcode codec")
	}
	if t.Lossless != "" && t.Lossless != "flac-mp4" && t.Lossless != "flac" {
		return errors.New("invalid transcode lossless row")
	}
	other := []string{c.StateDir, c.BackupDir, c.ExchangeDir, c.TLSDir, c.ScratchDir}
	for _, d := range c.Libraries {
		other = append(other, d)
	}
	if p := c.Podcasts; p != nil {
		other = append(other, p.Staging, p.Reports, p.Store, p.Requests)
	}
	for _, o := range other {
		if o != "" && overlap(t.CacheDir, o) {
			return errors.New("transcode cache overlaps service storage")
		}
	}
	return nil
}

// LibraryKind is the media kind of a library's scanned root: audiobook unless
// configured otherwise, or "" for a library without a scanned root.
func (c Config) LibraryKind(id string) string {
	if c.Libraries[id] == "" {
		return ""
	}
	if k := c.LibraryKinds[id]; k != "" {
		return k
	}
	return KindAudiobook
}

// LibraryRoot is the root of a library's scanned media of kind: the primary
// root when kind is its LibraryKind, else an additional root, else "".
func (c Config) LibraryRoot(id, kind string) string {
	if k := c.LibraryKind(id); k != "" && k == kind {
		return c.Libraries[id]
	}
	return c.LibraryRoots[id][kind]
}

// RootKinds lists the media kinds scanned for a library, primary first.
func (c Config) RootKinds(id string) []string {
	k := c.LibraryKind(id)
	if k == "" {
		return nil
	}
	out := []string{k}
	if c.LibraryRoots[id][KindMusic] != "" {
		out = append(out, KindMusic)
	}
	return out
}

// ScanKey names a scan root for failure tracking: the library ID for the
// primary root, "ID.KIND" for an additional root.
func (c Config) ScanKey(id, kind string) string {
	if kind == c.LibraryKind(id) {
		return id
	}
	return id + "." + kind
}

// FFmpegPath is the configured or default ffmpeg path.
func (c Config) FFmpegPath() string {
	if c.FFmpeg != "" {
		return c.FFmpeg
	}
	return "/usr/bin/ffmpeg"
}

// PodcastOnly reports whether every configured library is a podcast-only library.
func (c Config) PodcastOnly() bool {
	if c.Podcasts == nil {
		return false
	}
	for _, r := range c.Libraries {
		if r != "" {
			return false
		}
	}
	return true
}
func (c Config) ValidatePodcasts() error {
	p := c.Podcasts
	if p == nil {
		return nil
	}
	if p.Reports == "" {
		p.Reports = filepath.Join(p.Staging, "reports")
	}
	valid := func(x string) bool { return filepath.IsAbs(x) && filepath.Clean(x) == x && x != "/" }
	overlap := func(x, y string) bool { return x == y || strings.HasPrefix(x, y+"/") || strings.HasPrefix(y, x+"/") }
	if !valid(p.Staging) || !valid(p.Reports) || !valid(p.Store) || overlap(p.Staging, p.Store) || overlap(p.Reports, p.Store) || p.Reports == p.Staging || p.MaxBytes < 512<<20 || p.MaxBytes > 1<<50 || len(p.Sources) == 0 || len(p.Sources) > 100 {
		return errors.New("invalid podcast paths, capacity or sources")
	}
	paths := []string{p.Staging, p.Reports, p.Store}
	if p.Requests != "" {
		if !valid(p.Requests) {
			return errors.New("invalid request directory")
		}
		for _, d := range paths {
			if overlap(d, p.Requests) {
				return errors.New("request directory overlaps media")
			}
		}
		paths = append(paths, p.Requests)
	}
	other := []string{c.StateDir, c.BackupDir, c.ExchangeDir, c.TLSDir, c.ScratchDir}
	for _, d := range c.Libraries {
		other = append(other, d)
	}
	for _, d := range paths {
		for _, o := range other {
			if o != "" && overlap(d, o) {
				return errors.New("podcast mount overlaps service storage")
			}
		}
	}
	seen := map[string]bool{}
	mode := p.Sources[0].Online
	for _, s := range p.Sources {
		_, ok := c.Libraries[s.Library]
		if s.Online != mode || !ok || !LabelPattern.MatchString(s.ID) || seen[s.ID] || strings.TrimSpace(s.Title) == "" || len(s.Title) > 200 || (s.Online && p.Requests == "") {
			return errors.New("invalid podcast source")
		}
		seen[s.ID] = true
	}
	return nil
}
