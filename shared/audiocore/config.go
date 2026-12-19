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
	StateDir    string            `json:"state_dir"`
	ExchangeDir string            `json:"exchange_dir"`
	ScratchDir  string            `json:"scratch_dir"`
	MediaRoots  map[string]string `json:"media_roots"`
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
	ids := make([]string, 0, len(c.MediaRoots))
	for id := range c.MediaRoots {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if root := c.MediaRoots[id]; root != "" {
			dirs = append(dirs, cold("media_roots "+id, root, true))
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
	if len(c.MediaRoots) == 0 && c.Podcasts == nil || len(c.MediaRoots) > 32 {
		return c, errors.New("invalid media roots")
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
	for id, root := range c.MediaRoots {
		if !LabelPattern.MatchString(id) || !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" || roots[root] {
			return c, errors.New("invalid media roots")
		}
		for other := range roots {
			if strings.HasPrefix(other, root+"/") || strings.HasPrefix(root, other+"/") {
				return c, errors.New("overlapping media roots")
			}
		}
		roots[root] = true
		for _, d := range []string{c.StateDir, c.ExchangeDir, c.ScratchDir} {
			if d == root || strings.HasPrefix(d, root+"/") || strings.HasPrefix(root, d+"/") {
				return c, errors.New("library overlaps service storage")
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
	for _, d := range c.MediaRoots {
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
	for _, r := range c.MediaRoots {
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
	for _, d := range c.MediaRoots {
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
		ok := LabelPattern.MatchString(s.Library)
		if s.Online != mode || !ok || !LabelPattern.MatchString(s.ID) || seen[s.ID] || strings.TrimSpace(s.Title) == "" || len(s.Title) > 200 || (s.Online && p.Requests == "") {
			return errors.New("invalid podcast source")
		}
		seen[s.ID] = true
	}
	return nil
}
