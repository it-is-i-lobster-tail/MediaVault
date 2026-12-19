package audiocore

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
	"github.com/it-is-i-lobster-tail/mediavault/shared/storagelayout"
	"github.com/it-is-i-lobster-tail/mediavault/shared/warmcache"
)

// Config is the configuration file of music, audiobooks and podcasts.
// Module sections that need cross-cutting validation (overlap with service
// storage) are validated here.
type Config struct {
	Podcasts  *PodcastConfig   `json:"podcasts"`
	Transcode *TranscodeConfig `json:"transcode,omitempty"`
	// StateDir holds the lock that keeps a second server off the same
	// libraries; ExchangeDir is where the indexer publishes manifests;
	// ScratchDir takes short-lived temporary files.
	StateDir     string            `json:"state_dir"`
	ExchangeDir  string            `json:"exchange_dir"`
	ScratchDir   string            `json:"scratch_dir"`
	Libraries    map[string]string `json:"libraries"`
	LibraryKinds map[string]string `json:"library_kinds,omitempty"`
	// LibraryRoots adds roots of another media kind to a library, which stays
	// one authorization boundary: {"main": {"music": "/srv/media/main-music"}}.
	// Only a music root can be added, to a library whose primary root is not music.
	LibraryRoots map[string]map[string]string `json:"library_roots,omitempty"`
	// FFmpeg is the absolute path of the local ffmpeg used for artwork
	// (default /usr/bin/ffmpeg); a missing binary only disables artwork.
	FFmpeg string `json:"ffmpeg,omitempty"`
	// ArtworkWarmBytes is the byte budget of the warm-up that reads the
	// grid sizes of artwork (96 and 300) once after start-up, so the page
	// cache holds them; absent is warmcache.DefaultBudget (2 GiB), 0 turns
	// it off.
	ArtworkWarmBytes *int64 `json:"artwork_warm_bytes,omitempty"`
	// SyncCursorKey authenticates /v1/sync cursors. It is not in the file:
	// the server sets it from the key file (vault.Keyring.SyncCursorKey),
	// and Open refuses the zero Key.
	SyncCursorKey vault.Key `json:"-"`
}

// MaxArtworkWarmBytes bounds artwork_warm_bytes: more than any server's
// RAM, so a typo with too many digits is caught.
const MaxArtworkWarmBytes = 1 << 40

// ArtworkWarmBudget is the configured or default warm-up budget.
func (c Config) ArtworkWarmBudget() int64 {
	if c.ArtworkWarmBytes == nil {
		return warmcache.DefaultBudget
	}
	return *c.ArtworkWarmBytes
}

// LayoutDirs are the audio side's configured directories and the storage
// tier each belongs on (core/docs/storage-layout.md). Library roots are
// media; the podcast collector's directories and store are cold but not
// read by players, so they are not media roots.
func (c Config) LayoutDirs() []storagelayout.Dir {
	fast := func(setting, path string) storagelayout.Dir {
		return storagelayout.Dir{Setting: setting, Path: path, Tier: storagelayout.Fast}
	}
	cold := func(setting, path string, media bool) storagelayout.Dir {
		return storagelayout.Dir{Setting: setting, Path: path, Tier: storagelayout.Cold, Media: media}
	}
	dirs := []storagelayout.Dir{fast("state_dir", c.StateDir), fast("exchange_dir", c.ExchangeDir), fast("scratch_dir", c.ScratchDir)}
	if c.Transcode != nil {
		dirs = append(dirs, fast("transcode.cache_dir", c.Transcode.CacheDir))
	}
	ids := make([]string, 0, len(c.Libraries))
	for id := range c.Libraries {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if root := c.Libraries[id]; root != "" {
			dirs = append(dirs, cold("libraries "+id, root, true))
		}
		for kind, root := range c.LibraryRoots[id] {
			dirs = append(dirs, cold("library_roots "+id+"."+kind, root, true))
		}
	}
	if p := c.Podcasts; p != nil {
		dirs = append(dirs, cold("podcasts.store", p.Store, false), cold("podcasts.staging", p.Staging, false))
		if p.Reports != "" {
			dirs = append(dirs, cold("podcasts.reports", p.Reports, false))
		}
		if p.Requests != "" {
			dirs = append(dirs, cold("podcasts.requests", p.Requests, false))
		}
	}
	return dirs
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
	if len(c.Libraries) == 0 || len(c.Libraries) > 32 {
		return c, errors.New("invalid library map")
	}
	dirs := []string{c.StateDir, c.ScratchDir}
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
		for _, d := range []string{c.StateDir, c.ExchangeDir, c.ScratchDir} {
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
			for _, d := range []string{c.StateDir, c.ExchangeDir, c.ScratchDir} {
				if d == root || strings.HasPrefix(d, root+"/") || strings.HasPrefix(root, d+"/") {
					return c, errors.New("library overlaps service storage")
				}
			}
		}
	}
	if c.FFmpeg != "" && (!filepath.IsAbs(c.FFmpeg) || filepath.Clean(c.FFmpeg) != c.FFmpeg) {
		return c, errors.New("ffmpeg path must be absolute")
	}
	if w := c.ArtworkWarmBytes; w != nil && (*w < 0 || *w > MaxArtworkWarmBytes) {
		return c, errors.New("artwork_warm_bytes must be from 0 (off) to 1099511627776")
	}
	if e = c.ValidatePodcasts(); e != nil {
		return c, e
	}
	if e = c.ValidateTranscode(); e != nil {
		return c, e
	}
	return c, nil
}

// TranscodeConfig enables transcoded representations and downloads. Without
// it only "original" is offered. Zero values take the defaults documented in
// media/audiotranscode/docs/transcoding.md; media/audiotranscode applies them.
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
	other := []string{c.StateDir, c.ExchangeDir, c.ScratchDir}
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
	other := []string{c.StateDir, c.ExchangeDir, c.ScratchDir}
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
