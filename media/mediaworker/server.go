// Package mediaworker is the server side of the media worker protocol: an
// http.Handler that runs ffprobe and ffmpeg on files under named,
// read-only media roots.
//
// This is the only MediaVault code that hands untrusted media to a parser. Its
// defences: requests name files by (root, relative path) resolved through
// os.Root; the resolved file is passed to the child as an inherited
// descriptor, so the child never resolves a request path; argument vectors
// are built from typed values only; inputs are restricted to the file
// protocol and an allowlist of demuxers; children run with an empty
// environment in a private per-job directory, with a thread cap, output
// caps that kill on overflow, a time limit and a process-group kill; a
// semaphore caps concurrency. Child stderr, which is derived from file
// content, is logged on the worker only and never returned to the caller.
package mediaworker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

// Config configures a Server.
type Config struct {
	// Roots maps root names to absolute directories.
	Roots map[string]string
	// ScratchDir is where the worker keeps its temporary files. The worker
	// uses only its own subdirectory scratchSubdir inside it (created 0700
	// if missing), which it empties at start-up to remove what a killed
	// worker left behind; it never touches anything else in ScratchDir.
	// Inside it each job has a directory of its own, removed when the job
	// ends. It must be a tmpfs: its segments and encodes are plaintext
	// media, which never go to a disk.
	ScratchDir string
	// ScratchOnDisk lets the worker start on a scratch dir that is not a
	// tmpfs: tests on a temporary directory, development, and macOS,
	// which has no tmpfs.
	ScratchOnDisk bool
	// FFmpegPath and FFprobePath default to "ffmpeg" and "ffprobe" looked
	// up in PATH at start-up.
	FFmpegPath  string
	FFprobePath string
	// MaxConcurrent caps simultaneous scan-time jobs (probe, image, and
	// keyframe indexing without interactive priority); default
	// max(1, NumCPU/2).
	MaxConcurrent int
	// MaxInteractive caps simultaneous jobs a player waits on, which have
	// a pool of their own so that a library scan holding every
	// MaxConcurrent slot does not make playback fail: HLS job start-up
	// probes, subtitle conversion and keyframe indexing asked for with
	// worker.PriorityInteractive; default 4.
	MaxInteractive int
	// QueueWait is how long a job waits for a slot before the worker
	// answers busy; default 5s.
	QueueWait time.Duration
	// ProbeTimeout and ImageTimeout limit each job; default 30s each.
	ProbeTimeout time.Duration
	ImageTimeout time.Duration
	// KeyframesTimeout limits a keyframe index job, which reads every
	// packet of the file; default 10 minutes.
	KeyframesTimeout time.Duration
	// SubtitleTimeout limits converting a standalone subtitle file;
	// default 30s. A text subtitle converts in well under a second; the
	// bound keeps a pathological file from holding a job slot for long.
	// Embedded subtitle streams get KeyframesTimeout instead: ffmpeg reads
	// the whole container to collect their cues.
	SubtitleTimeout time.Duration
	// MaxHLSJobs caps the HLS jobs that exist at once (one per rendition),
	// each running at most one ffmpeg; default 12. A job whose group
	// already holds a job is admitted above the cap, up to MaxHLSJobs+8.
	MaxHLSJobs int
	// MaxDownloadJobs caps the HLS jobs of download grants
	// (worker.HLSJobRequest.Download), which do not count against
	// MaxHLSJobs, nor play sessions' jobs against it; default 6, with the
	// same group allowance above it.
	MaxDownloadJobs int
	// DownloadIdleTimeout removes a download job that has had no request
	// for this long; default 5 minutes.
	DownloadIdleTimeout time.Duration
	// DownloadEvictAfter: a download job with no request for this long
	// (and none in progress, no run producing) may be removed to admit
	// another grant's job when MaxDownloadJobs is reached; default 20 s,
	// above the ~10 s after which Apple's downloader asks again, so a
	// grant being fetched keeps its jobs.
	DownloadEvictAfter time.Duration
	// HLSScratchBytes caps the produced segments one HLS job keeps in
	// the scratch dir before it stops producing ahead; default 512 MiB,
	// about 48 s of an 80 Mb/s remux.
	HLSScratchBytes int64
	// HLSTotalScratchBytes caps the produced segments all HLS jobs keep
	// in the scratch dir together; default 2 GiB, sized for memory, and
	// DownloadCacheBytes, held beside it, may not exceed it (see the
	// worst case in hls.go). Near the cap, the lookahead of the
	// least recently requested jobs is paused and dropped first; a job
	// fails busy only when even a requested segment cannot be kept.
	HLSTotalScratchBytes int64
	// HLSIdleTimeout removes an HLS job that has had no request for this
	// long; default 60s.
	HLSIdleTimeout time.Duration
	// HLSLookahead is how many segments a job produces past the last one
	// requested before it stops its ffmpeg; default 48.
	HLSLookahead int
	// HLSSegmentWait caps how long an init or segment request waits for
	// the segment, and how long a job's ffmpeg may go without finishing a
	// segment; default 2 minutes.
	HLSSegmentWait time.Duration
	// MaxTranscodes caps the transcoding ffmpeg processes (HLS video jobs
	// that re-encode) running at once; default 2. Each gets
	// NumCPU/MaxTranscodes threads, at least 1 and at most 4.
	MaxTranscodes int
	// X264Preset is the libx264 preset of transcoding jobs, one of
	// ultrafast, superfast, veryfast, faster, fast, medium, slow, slower,
	// veryslow; default veryfast.
	X264Preset string
	// HWAccel is HWAccelAuto, HWAccelNone (also when empty), or one
	// encoder's mode (HWAccelNVIDIA, HWAccelVAAPI, HWAccelVideoToolbox):
	// whether GPU transcoding is looked for, used when the start-up check
	// passes, or required (gpu.go).
	HWAccel string
	// VAAPIDevice is the DRM render node VA-API uses (/dev/dri/renderDN);
	// empty: the lowest-numbered one in DRIDir.
	VAAPIDevice string
	// DRIDir is where render nodes are looked for; default /dev/dri.
	DRIDir string

	// onTmpfs reports whether a directory lies on a tmpfs; nil means the
	// file system's own answer. Tests set it to try both answers.
	onTmpfs func(dir string) (bool, error)
	// scratchSize reports the size in bytes of the file system holding a
	// directory; nil means statfs. Tests set it to try sizes at the bound.
	scratchSize func(dir string) (int64, error)
	// goos is the system the GPU backends are chosen for; empty means
	// runtime.GOOS. Tests whose fake ffmpeg stands in for a Linux one set
	// it, so a Mac running them does not find VideoToolbox.
	goos string
	// MaxGPUTranscodes caps the GPU transcoding runs, a pool of slots
	// separate from MaxTranscodes; default 3, at most 16.
	MaxGPUTranscodes int
	// NVENCPreset is the h264_nvenc preset, p1 (fastest) to p7; default p4.
	NVENCPreset string
	// GPUEnv is added to the environment of children that use the GPU:
	// "NAME=value" entries for CUDA_VISIBLE_DEVICES, LD_LIBRARY_PATH,
	// LIBVA_DRIVER_NAME and LIBVA_DRIVERS_PATH only (every other child
	// keeps the minimal environment).
	GPUEnv []string
	// MaxDownloadEncodes caps the encoded download runs (libx265), a pool
	// of slots separate from the transcode pools; default 1, at most 16.
	MaxDownloadEncodes int
	// DownloadX265Preset is the libx265 preset an encoded download is
	// created with (MediaVault copies it into the grant); default fast.
	DownloadX265Preset string
	// DownloadCRFHigh, DownloadCRFMedium and DownloadCRFLow are the
	// constant rate factors of the high, medium and low levels, 1 to 51;
	// default 20, 19, 19.
	DownloadCRFHigh, DownloadCRFMedium, DownloadCRFLow int
	// DownloadMaxRateHigh, DownloadMaxRateMedium and DownloadMaxRateLow
	// are their bit-rate ceilings in bits per second; default 25, 10 and
	// 5 Mb/s.
	DownloadMaxRateHigh, DownloadMaxRateMedium, DownloadMaxRateLow int
	// DownloadCacheBytes is the space encoded download segments may take
	// ahead of the devices fetching them, shared fairly by the jobs; 0
	// (the default) encodes only a few segments ahead of a request.
	DownloadCacheBytes int64
	// MaxRequestBytes caps request bodies; default 64 KiB. HLS job
	// creation, which carries the segment plan, has its own fixed cap.
	MaxRequestBytes int64
	// Logger nil logs nothing.
	Logger *slog.Logger
}

// ToolError reports that ffmpeg or ffprobe is missing, does not run, or
// lacks a component the worker needs. Tool says which, so a caller can name
// the setting that points at it.
type ToolError struct {
	Tool string // "ffmpeg" or "ffprobe"
	Path string // as configured, or the resolved absolute path
	Err  error
}

func (e *ToolError) Error() string {
	return fmt.Sprintf("mediaworker: %s %q: %v", e.Tool, e.Path, e.Err)
}

func (e *ToolError) Unwrap() error { return e.Err }

// ErrScratchNotTmpfs refuses a scratch dir that is not a tmpfs while
// ScratchOnDisk is not set.
var ErrScratchNotTmpfs = errors.New("mediaworker: scratch dir is not a tmpfs")

// ErrCacheOverScratch refuses a DownloadCacheBytes larger than
// HLSTotalScratchBytes. The cache is held beside the total, so the scratch
// tmpfs holds both; the bound keeps downloads from taking more of it than
// playback has.
var ErrCacheOverScratch = errors.New("mediaworker: download cache larger than the HLS total")

// ErrScratchTooSmall refuses a scratch file system smaller than the caps
// plus ScratchMarginBytes: the tmpfs would fill before the caps stop the
// jobs, and Compose has no render step that could catch it earlier.
var ErrScratchTooSmall = errors.New("mediaworker: scratch smaller than its caps")

// ScratchMarginBytes is the room beyond HLSTotalScratchBytes and
// DownloadCacheBytes the scratch must have: segments being written and
// the segments an encoded download always keeps (the worst case in
// hls.go). The chart's check in worker-configmap.yaml ($inFlight) mirrors
// it; change both together.
const ScratchMarginBytes = 512 << 20

// scratchFits reports whether size bytes hold total, cache and
// ScratchMarginBytes. It subtracts instead of adding because caps are
// operator input: a sum of huge ones would wrap and pass. total and cache
// are not negative here (New has applied its defaults).
func scratchFits(size, total, cache int64) bool {
	left := size - ScratchMarginBytes
	if left < 0 || total > left {
		return false
	}
	return cache <= left-total
}

// scratchNeed says how much scratch total, cache and the margin need, in
// words when the sum is beyond int64 rather than as a wrapped number.
func scratchNeed(total, cache int64) string {
	if total > math.MaxInt64-ScratchMarginBytes-cache {
		return fmt.Sprintf("more than %d", int64(math.MaxInt64))
	}
	return strconv.FormatInt(total+cache+ScratchMarginBytes, 10)
}

// Server is the media worker's http.Handler.
type Server struct {
	cfg       Config
	roots     map[string]*os.Root
	rootNames []string
	sem       chan struct{}
	isem      chan struct{}
	log       *slog.Logger
	mux       *http.ServeMux
	threads   int
	hls       *hlsManager
	hlsWindow int
	// transcodeThreads is the thread cap of one transcoding run while
	// NVENC is off, nvencThreads while it is on (see transcodeThreadCap);
	// runThreads picks one per run.
	transcodeThreads int
	nvencThreads     int
	// decoders maps each source codec a transcoding job takes to the
	// decoder it forces ("" for ffmpeg's own choice); a codec missing from
	// it cannot be decoded by this ffmpeg. Built by checkTools.
	decoders       map[string]string
	ffmpegVersion  string
	ffprobeVersion string
	// gpu is the NVIDIA GPU state (gpu.go).
	gpu *gpu
	// x265 is set when this ffmpeg encodes downloads: it has libx265 and
	// the start-up check encoded Main and Main 10 with it.
	x265 bool
	// scratchTmpfs is whether the scratch dir is a tmpfs; false only with
	// ScratchOnDisk.
	scratchTmpfs bool
}

// New validates cfg, opens the roots and checks that ffmpeg and ffprobe run
// and have the components the worker needs.
func New(ctx context.Context, cfg Config) (*Server, error) {
	if fdInputPath == "" {
		return nil, errors.New("mediaworker: unsupported platform (needs Unix descriptor passing)")
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = max(1, runtime.NumCPU()/2)
	}
	if cfg.MaxInteractive <= 0 {
		cfg.MaxInteractive = defaultMaxInteractive
	}
	if cfg.QueueWait <= 0 {
		cfg.QueueWait = 5 * time.Second
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = 30 * time.Second
	}
	if cfg.ImageTimeout <= 0 {
		cfg.ImageTimeout = 30 * time.Second
	}
	if cfg.MaxRequestBytes <= 0 {
		cfg.MaxRequestBytes = 64 << 10
	}
	if cfg.KeyframesTimeout <= 0 {
		cfg.KeyframesTimeout = 10 * time.Minute
	}
	if cfg.SubtitleTimeout <= 0 {
		cfg.SubtitleTimeout = defaultSubtitleTimeout
	}
	if cfg.MaxHLSJobs <= 0 {
		cfg.MaxHLSJobs = defaultMaxHLSJobs
	}
	if cfg.MaxDownloadJobs <= 0 {
		cfg.MaxDownloadJobs = defaultMaxDownloadJobs
	}
	if cfg.DownloadIdleTimeout <= 0 {
		cfg.DownloadIdleTimeout = defaultDownloadIdleTimeout
	}
	if cfg.DownloadEvictAfter <= 0 {
		cfg.DownloadEvictAfter = defaultDownloadEvictAfter
	}
	if cfg.HLSScratchBytes <= 0 {
		cfg.HLSScratchBytes = defaultHLSScratchBytes
	}
	if cfg.HLSTotalScratchBytes <= 0 {
		cfg.HLSTotalScratchBytes = defaultHLSTotalScratchBytes
	}
	if cfg.HLSIdleTimeout <= 0 {
		cfg.HLSIdleTimeout = defaultHLSIdleTimeout
	}
	if cfg.HLSLookahead <= 0 {
		cfg.HLSLookahead = defaultHLSLookahead
	}
	if cfg.HLSSegmentWait <= 0 {
		cfg.HLSSegmentWait = defaultHLSSegmentWait
	}
	if cfg.MaxTranscodes <= 0 {
		cfg.MaxTranscodes = defaultMaxTranscodes
	}
	if cfg.X264Preset == "" {
		cfg.X264Preset = defaultX264Preset
	}
	if !x264Presets[cfg.X264Preset] {
		return nil, fmt.Errorf("mediaworker: x264 preset %q is not one the worker allows", cfg.X264Preset)
	}
	switch cfg.HWAccel {
	case "":
		cfg.HWAccel = HWAccelNone
	case HWAccelNone, HWAccelAuto, HWAccelNVIDIA, HWAccelVAAPI, HWAccelVideoToolbox:
	default:
		return nil, fmt.Errorf("mediaworker: hwaccel %q is not one of none, auto, nvidia, vaapi, videotoolbox", cfg.HWAccel)
	}
	if cfg.VAAPIDevice != "" && !validVAAPIDevice(cfg.VAAPIDevice) {
		return nil, fmt.Errorf("mediaworker: VA-API device %q is not a /dev/dri/renderDN path", cfg.VAAPIDevice)
	}
	if cfg.goos == "" {
		cfg.goos = runtime.GOOS
	}
	if cfg.DRIDir == "" {
		cfg.DRIDir = "/dev/dri"
	}
	if cfg.MaxGPUTranscodes <= 0 {
		cfg.MaxGPUTranscodes = defaultMaxGPUTranscodes
	}
	if cfg.MaxGPUTranscodes > maxGPUTranscodesLimit {
		return nil, fmt.Errorf("mediaworker: at most %d GPU transcodes", maxGPUTranscodesLimit)
	}
	if cfg.NVENCPreset == "" {
		cfg.NVENCPreset = defaultNVENCPreset
	}
	if !nvencPresets[cfg.NVENCPreset] {
		return nil, fmt.Errorf("mediaworker: NVENC preset %q is not one the worker allows", cfg.NVENCPreset)
	}
	if err := validGPUEnv(cfg.GPUEnv); err != nil {
		return nil, err
	}
	if err := downloadDefaults(&cfg); err != nil {
		return nil, err
	}
	if cfg.DownloadCacheBytes > cfg.HLSTotalScratchBytes {
		return nil, fmt.Errorf("%w: %d bytes of cache, %d of HLS total", ErrCacheOverScratch, cfg.DownloadCacheBytes, cfg.HLSTotalScratchBytes)
	}
	if cfg.Logger == nil {
		cfg.Logger = logging.Discard()
	}
	if cfg.ScratchDir == "" {
		return nil, errors.New("mediaworker: scratch dir not set")
	}
	scratch, err := prepareScratch(cfg.ScratchDir)
	if err != nil {
		return nil, err
	}
	cfg.ScratchDir = scratch
	if cfg.onTmpfs == nil {
		cfg.onTmpfs = onTmpfs
	}
	// Checked on the worker's own subdirectory, where the files go, so a
	// tmpfs mounted on it counts as well as one mounted above it.
	scratchTmpfs, err := cfg.onTmpfs(scratch)
	if err != nil {
		return nil, err
	}
	if !scratchTmpfs && !cfg.ScratchOnDisk {
		return nil, ErrScratchNotTmpfs
	}
	if cfg.scratchSize == nil {
		cfg.scratchSize = fsSize
	}
	// With the override too: a disk can be smaller than the caps as well.
	size, err := cfg.scratchSize(scratch)
	if err != nil {
		return nil, err
	}
	if !scratchFits(size, cfg.HLSTotalScratchBytes, cfg.DownloadCacheBytes) {
		return nil, fmt.Errorf("%w: %d bytes of scratch, %s needed", ErrScratchTooSmall, size, scratchNeed(cfg.HLSTotalScratchBytes, cfg.DownloadCacheBytes))
	}

	var toolErrs []error
	for _, t := range []struct {
		name string
		path *string
	}{{"ffmpeg", &cfg.FFmpegPath}, {"ffprobe", &cfg.FFprobePath}} {
		if *t.path == "" {
			*t.path = t.name
		}
		abs, err := exec.LookPath(*t.path)
		if err == nil {
			abs, err = filepath.Abs(abs)
		}
		if err != nil {
			toolErrs = append(toolErrs, &ToolError{Tool: t.name, Path: *t.path, Err: fmt.Errorf("not found or not executable: %w", err)})
			continue
		}
		*t.path = abs
	}
	if len(toolErrs) > 0 {
		return nil, errors.Join(toolErrs...)
	}

	s := &Server{
		cfg:              cfg,
		roots:            make(map[string]*os.Root, len(cfg.Roots)),
		sem:              make(chan struct{}, cfg.MaxConcurrent),
		isem:             make(chan struct{}, cfg.MaxInteractive),
		log:              cfg.Logger,
		threads:          min(runtime.NumCPU(), maxThreads),
		hlsWindow:        hlsWindow,
		transcodeThreads: transcodeThreadCap(runtime.NumCPU(), cfg.MaxTranscodes, cfg.MaxGPUTranscodes, false),
		nvencThreads:     transcodeThreadCap(runtime.NumCPU(), cfg.MaxTranscodes, cfg.MaxGPUTranscodes, true),
		scratchTmpfs:     scratchTmpfs,
	}
	s.gpu = newGPU(s)
	if len(cfg.Roots) == 0 {
		return nil, errors.New("mediaworker: no media roots configured")
	}
	for name, dir := range cfg.Roots {
		if name == "" || !filepath.IsAbs(dir) {
			s.Close()
			return nil, fmt.Errorf("mediaworker: root %q: name must be set and directory %q absolute", name, dir)
		}
		r, err := os.OpenRoot(dir)
		if err != nil {
			s.Close()
			return nil, fmt.Errorf("mediaworker: root %q: %w", name, err)
		}
		s.roots[name] = r
		s.rootNames = append(s.rootNames, name)
	}
	sort.Strings(s.rootNames)

	if err := s.checkTools(ctx); err != nil {
		s.Close()
		return nil, err
	}

	s.mux = http.NewServeMux()
	s.mux.HandleFunc("POST "+worker.PathProbe, s.handleProbe)
	s.mux.HandleFunc("POST "+worker.PathImage, s.handleImage)
	s.mux.HandleFunc("GET "+worker.PathHealth, s.handleHealth)
	s.mux.HandleFunc("POST "+worker.PathKeyframes, s.handleKeyframes)
	s.mux.HandleFunc("POST "+worker.PathSubtitle, s.handleSubtitle)
	s.mux.HandleFunc("POST "+worker.PathSubtitles, s.handleSubtitles)
	s.mux.HandleFunc("POST "+worker.PathSubtitleImage, s.handleSubtitleImage)
	hlsJob := worker.PathHLSJobs + "/{id}"
	s.mux.HandleFunc("PUT "+hlsJob, s.handleHLSCreate)
	s.mux.HandleFunc("DELETE "+hlsJob, s.handleHLSDelete)
	s.mux.HandleFunc("GET "+hlsJob, s.handleHLSStatus)
	s.mux.HandleFunc("GET "+hlsJob+"/init.mp4", s.handleHLSInit)
	s.mux.HandleFunc("GET "+hlsJob+"/segments/{n}", s.handleHLSSegment)
	// A method-less pattern per known path answers every other method with
	// 405. Without these the catch-all below would shadow ServeMux's own
	// 405 handling and answer 404.
	for path, allow := range map[string]string{
		worker.PathProbe:         "POST",
		worker.PathImage:         "POST",
		worker.PathHealth:        "GET, HEAD",
		worker.PathKeyframes:     "POST",
		worker.PathSubtitle:      "POST",
		worker.PathSubtitles:     "POST",
		hlsJob:                   "GET, HEAD, PUT, DELETE",
		hlsJob + "/init.mp4":     "GET, HEAD",
		hlsJob + "/segments/{n}": "GET, HEAD",
	} {
		s.mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Allow", allow)
			writeError(w, &jobError{code: worker.CodeMethodNotAllowed, msg: "method not allowed; use " + allow})
		})
	}
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, &jobError{code: worker.CodeNotFound, msg: "no such route"})
	})
	s.hls = newHLSManager(s)
	return s, nil
}

// Close stops every HLS job and GPU check and releases the media roots.
func (s *Server) Close() error {
	s.gpu.close()
	if s.hls != nil {
		s.hls.close()
	}
	for _, r := range s.roots {
		r.Close()
	}
	return nil
}

// scratchSubdir is the worker's own directory inside the configured
// scratch dir. Only it is emptied at start-up, so a scratch dir shared with
// anything else (or misconfigured as a directory holding data) loses
// nothing but the worker's own leftovers.
const scratchSubdir = "mediavault-media"

// prepareScratch creates the worker's subdirectory of dir (0700), removes
// everything inside it and returns its absolute path. A subdirectory that is
// a symbolic link or not a directory is refused, so the clean-up cannot
// reach outside it.
func prepareScratch(dir string) (string, error) {
	base, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("mediaworker: scratch dir: %w", err)
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", fmt.Errorf("mediaworker: scratch dir: %w", err)
	}
	sub := filepath.Join(base, scratchSubdir)
	if err := os.Mkdir(sub, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("mediaworker: scratch dir: %w", err)
	}
	fi, err := os.Lstat(sub)
	if err != nil {
		return "", fmt.Errorf("mediaworker: scratch dir: %w", err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("mediaworker: scratch dir: %s is not a directory", sub)
	}
	if err := os.Chmod(sub, 0o700); err != nil {
		return "", fmt.Errorf("mediaworker: scratch dir: %w", err)
	}
	root, err := os.OpenRoot(sub)
	if err != nil {
		return "", fmt.Errorf("mediaworker: scratch dir: %w", err)
	}
	defer root.Close()
	d, err := root.Open(".")
	if err != nil {
		return "", fmt.Errorf("mediaworker: scratch dir: %w", err)
	}
	ents, err := d.ReadDir(-1)
	d.Close()
	if err != nil {
		return "", fmt.Errorf("mediaworker: scratch dir: %w", err)
	}
	for _, e := range ents {
		if err := root.RemoveAll(e.Name()); err != nil {
			return "", fmt.Errorf("mediaworker: scratch dir: removing leftovers: %w", err)
		}
	}
	return sub, nil
}

// FFmpegVersion and FFprobeVersion report the versions found at start-up.
func (s *Server) FFmpegVersion() string { return s.ffmpegVersion }

// FFprobeVersion reports the ffprobe version found at start-up.
func (s *Server) FFprobeVersion() string { return s.ffprobeVersion }

// ScratchTmpfs reports whether the scratch dir is a tmpfs.
func (s *Server) ScratchTmpfs() bool { return s.scratchTmpfs }

// transcodeThreadCap is the thread cap of one transcoding run on a
// machine with cpus CPUs. Transcodes share the machine: together they use
// about every CPU, and each at most maxThreads. While a GPU is on, hybrid
// GPU runs (up to maxGPU of them; VideoToolbox runs on either path)
// decode or filter on the CPU too, so the CPUs are shared among both
// pools; a software-only worker divides by its software pool alone.
func transcodeThreadCap(cpus, maxSoftware, maxGPU int, nvenc bool) int {
	n := maxSoftware
	if nvenc {
		n += maxGPU
	}
	return min(max(cpus/max(n, 1), 1), maxThreads)
}

// runThreads is the thread cap of a transcoding run starting now.
func (s *Server) runThreads() int {
	if s.gpu.usable() {
		return s.nvencThreads
	}
	return s.transcodeThreads
}

// NVENC reports whether the worker offers NVIDIA GPU transcoding now.
func (s *Server) NVENC() bool { return s.gpu.offers(worker.HLSEncoderNVENC) }

// HWEncoder is the hardware encoder the worker offers now, or "".
func (s *Server) HWEncoder() string {
	if c := s.gpu.current(); c != nil && s.gpu.usable() {
		return c.b.encoder
	}
	return ""
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

func (s *Server) toolVersion(ctx context.Context, bin string) (string, error) {
	dir, err := os.MkdirTemp(s.cfg.ScratchDir, "start-")
	if err != nil {
		return "", fmt.Errorf("mediaworker: scratch dir: %w", err)
	}
	defer os.RemoveAll(dir)
	res, err := run(ctx, bin, versionArgs(), runOpts{Dir: dir})
	if err != nil {
		tool := "ffprobe"
		if bin == s.cfg.FFmpegPath {
			tool = "ffmpeg"
		}
		return "", &ToolError{Tool: tool, Path: bin, Err: fmt.Errorf("does not run: %w", err)}
	}
	return parseVersion(res.Stdout), nil
}

// parseVersion takes "ffmpeg version 6.1.1-3ubuntu5 Copyright ..." to
// "6.1.1-3ubuntu5".
func parseVersion(out []byte) string {
	line, _, _ := bytes.Cut(out, []byte("\n"))
	f := strings.Fields(string(line))
	if len(f) >= 3 && f[1] == "version" {
		return f[2]
	}
	return strings.TrimSpace(string(line))
}

// parseComponentList reads the output of ffmpeg -encoders/-filters/
// -demuxers/-protocols into a set of names. Lines are "<flags> <name>
// <description>"; demuxer names may be comma lists ("mov,mp4,..."), and
// -protocols prints bare names under Input:/Output: headings.
func parseComponentList(out []byte) map[string]bool {
	set := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		var name string
		switch len(f) {
		case 0:
			continue
		case 1:
			name = f[0]
		default:
			name = f[1]
		}
		for _, n := range strings.Split(name, ",") {
			set[n] = true
		}
	}
	return set
}

// jobError is a failure with a protocol error code.
type jobError struct {
	code string
	msg  string
	err  error
	// transient (encoded download runs): the failure says nothing about
	// the file (the process was killed from outside, a resource ran out,
	// the worker's own muxing went wrong), so the run is retried and the
	// job, if it gives up, fails without a verdict (see runEncode).
	transient bool
}

func (e *jobError) Error() string {
	if e.err != nil {
		return e.code + ": " + e.msg + ": " + e.err.Error()
	}
	return e.code + ": " + e.msg
}

func (e *jobError) Unwrap() error { return e.err }

func statusFor(code string) int {
	switch code {
	case worker.CodeBadRequest:
		return http.StatusBadRequest
	case worker.CodeNotFound, worker.CodeJobNotFound:
		return http.StatusNotFound
	case worker.CodeConflict:
		return http.StatusConflict
	case worker.CodeMethodNotAllowed:
		return http.StatusMethodNotAllowed
	case worker.CodeUnsupported, worker.CodeFailed:
		return http.StatusUnprocessableEntity
	case worker.CodeTimeout:
		return http.StatusGatewayTimeout
	case worker.CodeBusy:
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

// failAttrs are what a log line says of a failure: its protocol code and,
// when a tool ran, how it exited; never its message (see logRequest).
func failAttrs(err error) []any {
	a := []any{"code", asJobError(err).code}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		a = append(a, "exit_status", ee.ExitCode())
	}
	return a
}

func asJobError(err error) *jobError {
	var je *jobError
	if errors.As(err, &je) {
		return je
	}
	return &jobError{code: worker.CodeInternal, msg: "internal error", err: err}
}

func writeError(w http.ResponseWriter, err error) {
	je := asJobError(err)
	if je.code == worker.CodeBusy {
		w.Header().Set("Retry-After", "2")
	}
	writeJSON(w, statusFor(je.code), worker.ErrorBody{Code: je.code, Message: je.msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// decodeJSON reads exactly one JSON object with no unknown fields from a
// size-capped body.
func (s *Server) decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxRequestBytes)
	return s.decodeJSONLimited(r, v)
}

// decodeJSONLimited is decodeJSON for a body the caller has already capped.
func (s *Server) decodeJSONLimited(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return &jobError{code: worker.CodeBadRequest, msg: "invalid JSON body: " + truncUTF8(err.Error(), 200)}
	}
	if _, err := dec.Token(); err != io.EOF {
		return &jobError{code: worker.CodeBadRequest, msg: "trailing data after JSON body"}
	}
	return nil
}

// defaultMaxInteractive is the default size of the interactive pool.
const defaultMaxInteractive = 4

// acquire takes a slot of pool sem, waiting at most QueueWait. A request
// cancelled while waiting is answered busy: it is not a verdict on the
// file.
func (s *Server) acquire(ctx context.Context, sem chan struct{}) (release func(), err error) {
	t := time.NewTimer(s.cfg.QueueWait)
	defer t.Stop()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-t.C:
		return nil, &jobError{code: worker.CodeBusy, msg: "worker at concurrency limit"}
	case <-ctx.Done():
		return nil, &jobError{code: worker.CodeBusy, msg: "request cancelled while waiting for a job slot", err: ctx.Err()}
	}
}

// runJob runs fn on a slot of the scan pool (see runJobOn).
func (s *Server) runJob(ctx context.Context, timeout time.Duration, fn func(ctx context.Context, dir string) error) error {
	return s.runJobOn(ctx, s.sem, timeout, fn)
}

// runInteractive runs fn on a slot of the interactive pool, for calls a
// player waits on (see Config.MaxInteractive).
func (s *Server) runInteractive(ctx context.Context, timeout time.Duration, fn func(ctx context.Context, dir string) error) error {
	return s.runJobOn(ctx, s.isem, timeout, fn)
}

// runJobOn takes a slot of pool sem, creates the job's private scratch
// directory (0700, the child's cwd, HOME and TMPDIR) and runs fn with a
// context bounded by timeout. The directory is removed on every exit path,
// including a panic in fn, a timeout and a cancelled request.
func (s *Server) runJobOn(ctx context.Context, sem chan struct{}, timeout time.Duration, fn func(ctx context.Context, dir string) error) error {
	release, err := s.acquire(ctx, sem)
	if err != nil {
		return err
	}
	defer release()
	dir, err := os.MkdirTemp(s.cfg.ScratchDir, "job-")
	if err != nil {
		return &jobError{code: worker.CodeInternal, msg: "scratch dir unavailable", err: err}
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			s.log.Error("removing job dir", "error", logging.Pathless(err))
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return fn(ctx, dir)
}

// extendWriteDeadline lets a handler whose job may outlast the HTTP
// server's write timeout (long keyframe, subtitle and HLS jobs) answer
// anyway. Recorders in tests do not support deadlines; that is fine.
func extendWriteDeadline(w http.ResponseWriter, d time.Duration) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(d))
}

// clientGone reports whether err comes from the caller having gone away
// mid-job; such a request gets no response at all.
func clientGone(r *http.Request, err error) bool {
	return err != nil && r.Context().Err() != nil && errors.Is(err, context.Canceled)
}

// logRequest logs a finished job. The file's path stays out of it, and so
// does the failure's text: tool stderr and path errors quote the path, and
// the path names the title. The server has both in the typed answer.
func (s *Server) logRequest(r *http.Request, start time.Time, root string, err error, attrs ...any) {
	attrs = append(attrs,
		"method", r.Method,
		"route", r.URL.Path,
		"root", root,
		"duration_ms", time.Since(start).Milliseconds(),
	)
	if err == nil {
		s.log.Info("job done", attrs...)
		return
	}
	je := asJobError(err)
	attrs = append(attrs, failAttrs(err)...)
	switch je.code {
	case worker.CodeInternal:
		s.log.Error("job failed", attrs...)
	default:
		s.log.Warn("job failed", attrs...)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	// A check this starts answers a later request, not this one: health
	// is polled with a short timeout.
	s.gpu.healthRequested()
	writeJSON(w, http.StatusOK, worker.HealthInfo{
		FFmpegVersion:  s.ffmpegVersion,
		FFprobeVersion: s.ffprobeVersion,
		Roots:          s.rootNames,
		Video:          s.gpu.health(),
		Downloads:      s.downloadHealth(),
		Scratch:        worker.HealthScratch{TotalBytes: s.cfg.HLSTotalScratchBytes, Tmpfs: s.scratchTmpfs},
	})
}

func (s *Server) handleProbe(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var req worker.ProbeRequest
	res, err := func() (*worker.ProbeResult, error) {
		if err := s.decodeJSON(w, r, &req); err != nil {
			return nil, err
		}
		var res *worker.ProbeResult
		err := s.runJob(r.Context(), s.cfg.ProbeTimeout, func(ctx context.Context, dir string) error {
			var err error
			res, err = s.probeFile(ctx, dir, req)
			return err
		})
		return res, err
	}()
	s.logRequest(r, start, req.Root, err)
	if clientGone(r, err) {
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) probeFile(ctx context.Context, dir string, req worker.ProbeRequest) (*worker.ProbeResult, error) {
	f, size, err := s.openInput(req.Root, req.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	p, err := s.ffprobe(ctx, dir, f, mediaFormats)
	if err != nil {
		return nil, err
	}
	res := toResult(p, req.Path)
	for i := range res.Video {
		if res.Video[i].Codec != "hevc" {
			continue
		}
		if res.Video[i].HEVC, err = s.hevcConfig(ctx, dir, f, res.Video[i].Index); err != nil {
			return nil, err
		}
	}
	if res.Size == 0 {
		res.Size = size
	}
	if res.Container == "mp4" || res.Container == "mov" {
		if moovFirst, ok := fastStart(f, size); ok {
			res.FastStart = &moovFirst
		}
	}
	return res, nil
}

// inputURL is how children are told to read their fd 3.
const inputURL = "file:" + fdInputPath

func (s *Server) ffprobe(ctx context.Context, dir string, f *os.File, formats []string) (*ffProbe, error) {
	args := probeArgs(probeOptions{Input: inputURL, Formats: formats, Threads: s.threads})
	res, err := run(ctx, s.cfg.FFprobePath, args, runOpts{Dir: dir, Input: f})
	if err != nil {
		return nil, s.childError(ctx, "ffprobe", res, err)
	}
	p, err := parseFFprobe(res.Stdout)
	if err != nil {
		return nil, &jobError{code: worker.CodeFailed, msg: "unreadable ffprobe output", err: err}
	}
	return p, nil
}

// Fixed messages for child failures. The caller never sees child stderr:
// it is shaped by file content and ends up in reports shown to admins.
var childFailMsg = map[string]string{
	"ffprobe": "ffprobe could not read the file",
	"ffmpeg":  "ffmpeg could not decode the file",
}

// childError maps a child failure to a protocol error and logs the
// child's (capped, sanitised) stderr on the worker.
func (s *Server) childError(ctx context.Context, tool string, res *runResult, err error) error {
	switch {
	case errors.Is(err, errOutputTooLarge):
		return &jobError{code: worker.CodeUnsupported, msg: tool + " output too large", err: err}
	case errors.Is(err, errTimeout):
		return &jobError{code: worker.CodeTimeout, msg: tool + " exceeded the time limit"}
	case errors.Is(err, context.Canceled):
		// The handler drops the response when the client has gone; busy
		// covers any other cancellation and is never a file verdict.
		return &jobError{code: worker.CodeBusy, msg: "request cancelled", err: err}
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return &jobError{code: worker.CodeInternal, msg: tool + " could not be run", err: err}
	}
	var stderr string
	if res != nil {
		stderr = string(res.Stderr)
	}
	// stderr quotes the input's path: it classifies, it is not logged.
	s.log.InfoContext(ctx, "child failed", "tool", tool, "exit_status", exitErr.ExitCode())
	code, msg := worker.CodeFailed, childFailMsg[tool]
	// stderr only classifies; its text is not passed on.
	if strings.Contains(stderr, "not on whitelist") || strings.Contains(stderr, "Invalid data found") {
		code, msg = worker.CodeUnsupported, "file format not supported"
	}
	return &jobError{code: code, msg: msg, err: err}
}

// maxLoggedStderr caps the stderr kept in a log line.
const maxLoggedStderr = 1024

// ffmpegContextAddr matches the address in ffmpeg's message prefix
// ("[h264_nvenc @ 0x5581c0a3e2c0] ..."): a heap pointer of the child,
// noise in a log and a hint at its memory layout.
var ffmpegContextAddr = regexp.MustCompile(` @ 0x[0-9a-fA-F]+\]`)

// sanitizeStderr makes child stderr safe for a log line: control and
// format characters (including bidi overrides) become spaces, runs of
// space collapse, ffmpeg's context addresses are dropped, and the result
// is capped.
func sanitizeStderr(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = ffmpegContextAddr.ReplaceAllString(s, "]")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
	return truncUTF8(strings.Join(strings.Fields(s), " "), maxLoggedStderr)
}

// itoa is shorthand used when naming scratch files.
func itoa(n int) string { return strconv.Itoa(n) }

// outsideFailure says why a failed ffmpeg's failure has an outside cause,
// or "" when it may be the file's: killed by a signal (the OOM killer,
// SIGKILL, shows only as that), stopped by SIGTERM or SIGINT (ffmpeg then
// exits 255 and, at the log level the worker runs it with, prints
// nothing), or out of disk, memory or descriptors.
func outsideFailure(err error, stderr []byte) string {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return ""
	}
	switch {
	case exitErr.ExitCode() == -1:
		return "ffmpeg was killed by a signal"
	case exitErr.ExitCode() == 255 && len(bytes.TrimSpace(stderr)) == 0:
		return "ffmpeg was stopped by a signal"
	}
	for _, s := range []string{"No space left on device", "Disk quota exceeded", "Cannot allocate memory", "Too many open files"} {
		if bytes.Contains(stderr, []byte(s)) {
			return "ffmpeg ran out of a resource"
		}
	}
	return ""
}
