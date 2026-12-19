package mediaworker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

// GPU transcoding: whether the worker offers it, with which encoder, and
// keeping that answer true. A worker has at most one hardware encoder
// (hwBackends): NVIDIA's NVENC, VA-API (Intel and AMD GPUs on Linux) or
// VideoToolbox (Apple silicon on macOS). Only an encode proves that a
// driver and a device exist (the component listings show what ffmpeg was
// built with, not what the machine has), so the worker runs one at
// start-up and again whenever a GPU run fails; while it fails the worker
// offers no GPU (Health says so and creates asking for it are
// CodeUnsupported), and a later pass offers it again. The first encoder
// whose check passes is the worker's for its life: sessions are pinned to
// an encoder, and a worker that changed its own would refuse them all.

// The values of Config.HWAccel.
const (
	// HWAccelNone never uses a GPU and never looks for one.
	HWAccelNone = "none"
	// HWAccelAuto uses the first of NVENC, VA-API (Linux) and VideoToolbox
	// (macOS) whose start-up check passes.
	HWAccelAuto = "auto"
	// HWAccelNVIDIA, HWAccelVAAPI and HWAccelVideoToolbox require that
	// encoder: a failed start-up check is a start-up error.
	HWAccelNVIDIA       = "nvidia"
	HWAccelVAAPI        = "vaapi"
	HWAccelVideoToolbox = "videotoolbox"
)

// hwBackend is one hardware encoder and what ffmpeg needs for it.
type hwBackend struct {
	// encoder is its worker.HardwareEncoders name; mode its HWAccel mode.
	encoder string
	mode    string
	// name is what logs call it.
	name string
	// goos, when set, is the only system it exists on.
	goos string
	// encoders are ffmpeg's encoder per output codec (only H.264 today).
	encoders map[string]string
	// filters are the filters the hybrid path needs beside the software
	// graph's (and the check's colour source).
	filters []string
	// hwaccel is the -hwaccels name of the GPU decode path, and
	// decodeFilters the filters that path needs.
	hwaccel       string
	decodeFilters []string
}

// hwBackends are the hardware encoders, in the order auto tries them.
var hwBackends = []*hwBackend{
	{encoder: worker.HLSEncoderNVENC, mode: HWAccelNVIDIA, name: "NVIDIA NVENC",
		encoders: map[string]string{"h264": "h264_nvenc"}, filters: []string{"color"},
		hwaccel: "cuda", decodeFilters: []string{"scale_cuda"}},
	{encoder: worker.HLSEncoderVAAPI, mode: HWAccelVAAPI, name: "VA-API", goos: "linux",
		encoders: map[string]string{"h264": "h264_vaapi"}, filters: []string{"color", "hwupload"},
		hwaccel: "vaapi", decodeFilters: []string{"scale_vaapi"}},
	{encoder: worker.HLSEncoderVideoToolbox, mode: HWAccelVideoToolbox, name: "VideoToolbox", goos: "darwin",
		encoders: map[string]string{"h264": "h264_videotoolbox"}, filters: []string{"color"},
		hwaccel: "videotoolbox"},
}

// Defaults and bounds of GPU transcoding.
const (
	// defaultMaxGPUTranscodes caps the GPU runs; consumer NVIDIA GPUs
	// allowed three encoder sessions for years.
	defaultMaxGPUTranscodes = 3
	// maxGPUTranscodesLimit is the highest Config.MaxGPUTranscodes.
	maxGPUTranscodesLimit = 16
	// gpuCheckTimeout bounds one encode of the functional check.
	gpuCheckTimeout = 10 * time.Second
	// gpuRecheckAfterFailure is how often at most a failed GPU run
	// re-runs the check.
	gpuRecheckAfterFailure = 30 * time.Second
	// gpuRecheckOnHealth is how often at most a health request re-runs the
	// check while the GPU is off, on a host where it has passed before. On
	// one where it never has (an ffmpeg built with GPU encoders on a
	// machine without a GPU, the common case), the gap doubles after each
	// failed health check, up to gpuRecheckOnHealthMax, so such a host
	// does not run a doomed encode every minute for its whole life.
	gpuRecheckOnHealth    = 60 * time.Second
	gpuRecheckOnHealthMax = time.Hour
)

// gpuEnvNames are the variables Config.GPUEnv may pass to children that
// use the GPU: the device selection of the CUDA driver, the VA-API driver
// and where to find it, and the library path where a container runtime
// puts the driver's libraries outside the linker's default path.
var gpuEnvNames = map[string]bool{"CUDA_VISIBLE_DEVICES": true, "LD_LIBRARY_PATH": true,
	"LIBVA_DRIVER_NAME": true, "LIBVA_DRIVERS_PATH": true}

// GPUError reports that a hardware encoder was required
// (MEDIAVAULT_MEDIA_HWACCEL other than auto and none) and the start-up check
// did not pass.
type GPUError struct {
	Mode string
	Err  error
}

func (e *GPUError) Error() string { return "mediaworker: GPU (" + e.Mode + "): " + e.Err.Error() }

func (e *GPUError) Unwrap() error { return e.Err }

// hwCandidate is a backend ffmpeg has, with what the machine adds to it.
type hwCandidate struct {
	b *hwBackend
	// decode: ffmpeg has the GPU decode path's hwaccel and filters; else
	// every run of this encoder takes the hybrid path.
	decode bool
	// device is the VA-API render node (empty for the others, and when
	// none was found: the check then fails).
	device string
}

// hwChoice is the encoder the worker settled on: the first candidate
// whose check passed, with the low-power mode that check found (VA-API).
type hwChoice struct {
	hwCandidate
	lowPower bool
}

// gpu is the worker's GPU state. The candidates are fixed at start-up;
// choice is set by the first check that passes and never changes; ok
// follows the functional check.
type gpu struct {
	s *Server
	// candidates are the backends the mode allows and ffmpeg has, in
	// hwBackends order. Without any nothing is ever checked.
	candidates []hwCandidate
	// av1: ffmpeg has its native AV1 decoder (the one hardware decoders
	// work through).
	av1    bool
	choice atomic.Pointer[hwChoice]
	// ok: the last functional check passed.
	ok atomic.Bool
	// passed: a functional check has passed at some time in the worker's
	// life (see gpuRecheckOnHealth).
	passed atomic.Bool

	// recheckAfterFailure, recheckOnHealth and recheckOnHealthMax are the
	// gaps between checks (fields so that tests can shorten them).
	recheckAfterFailure time.Duration
	recheckOnHealth     time.Duration
	recheckOnHealthMax  time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	checking bool
	// lastFailure and lastHealth are the starts of the last check each
	// trigger ran (the start-up check counts for both): each trigger keeps
	// to its own gap, so frequent run failures do not keep postponing the
	// health check that would turn the GPU back on, nor the reverse.
	lastFailure time.Time
	lastHealth  time.Time
	// healthFails counts the failed health-triggered checks while no check
	// has ever passed: the health gap is recheckOnHealth doubled that many
	// times, at most recheckOnHealthMax.
	healthFails int
}

func newGPU(s *Server) *gpu {
	ctx, cancel := context.WithCancel(context.Background())
	return &gpu{s: s, ctx: ctx, cancel: cancel,
		recheckAfterFailure: gpuRecheckAfterFailure, recheckOnHealth: gpuRecheckOnHealth, recheckOnHealthMax: gpuRecheckOnHealthMax}
}

// usable reports whether GPU jobs may be created now.
func (g *gpu) usable() bool { return g.choice.Load() != nil && g.ok.Load() }

// offers reports whether jobs with encoder may be created now.
func (g *gpu) offers(encoder string) bool {
	c := g.choice.Load()
	return c != nil && c.b.encoder == encoder && g.ok.Load()
}

// current is the settled encoder, or nil before any check passed.
func (g *gpu) current() *hwChoice { return g.choice.Load() }

// decodes reports whether encoder's runs may take the GPU decode path.
func (g *gpu) decodes(encoder string) bool {
	c := g.choice.Load()
	return c != nil && c.b.encoder == encoder && c.decode
}

// close stops a check in progress and waits for it.
func (g *gpu) close() {
	g.cancel()
	g.wg.Wait()
}

// gpuCandidates reads, from ffmpeg's listings (have as checkTools read
// them, hwaccels from -hwaccels), which backends mode allows on goos and
// ffmpeg has, and whether ffmpeg has its native AV1 decoder. missing
// names, for each backend the mode asked for by name and ffmpeg lacks,
// what it lacks.
func gpuCandidates(mode, goos string, have map[string]map[string]bool, hwaccels map[string]bool) (cands []hwCandidate, av1 bool, missing []string) {
	av1 = have["decoders"][decoderNativeAV1]
	for _, b := range hwBackends {
		if mode != HWAccelAuto && mode != b.mode {
			continue
		}
		if b.goos != "" && b.goos != goos {
			missing = append(missing, b.name+" exists only on "+b.goos)
			continue
		}
		var lacks []string
		if enc := b.encoders["h264"]; !have["encoders"][enc] {
			lacks = append(lacks, "the "+enc+" encoder")
		}
		for _, f := range b.filters {
			if !have["filters"][f] {
				lacks = append(lacks, "the "+f+" filter")
			}
		}
		if len(lacks) > 0 {
			missing = append(missing, "ffmpeg lacks "+strings.Join(lacks, " and "))
			continue
		}
		c := hwCandidate{b: b, decode: hwaccels[b.hwaccel]}
		for _, f := range b.decodeFilters {
			c.decode = c.decode && have["filters"][f]
		}
		cands = append(cands, c)
	}
	return cands, av1, missing
}

// findRenderNode is the first DRM render node in dir (/dev/dri) by
// number, or "" when there is none.
func findRenderNode(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	best, bestN := "", -1
	for _, e := range entries {
		p := dir + "/" + e.Name()
		n, err := strconv.Atoi(strings.TrimPrefix(e.Name(), "renderD"))
		if err != nil || !validVAAPIDevice(p) || (bestN >= 0 && n >= bestN) {
			continue
		}
		best, bestN = p, n
	}
	return best
}

// start reads the listings and runs the first check (checkTools calls it
// once the listings are in). It returns an error only when the mode names
// an encoder.
func (g *gpu) start(ctx context.Context, dir string, have map[string]map[string]bool) error {
	mode := g.s.cfg.HWAccel
	if mode == HWAccelNone {
		return nil
	}
	required := func(err error) error {
		if mode != HWAccelAuto {
			return &GPUError{Mode: mode, Err: err}
		}
		g.s.log.Info("no GPU transcoding", "reason", logging.Pathless(err).Error())
		return nil
	}
	// The hardware decoders matter only to the GPU decode path: a listing
	// that fails or cannot be read costs that path (every GPU run then
	// decodes in software), never the encoder, which the check below
	// proves or not on its own.
	var hwaccels map[string]bool
	res, err := run(ctx, g.s.cfg.FFmpegPath, componentListArgs("hwaccels"), runOpts{Dir: dir})
	if err != nil {
		g.s.log.Warn("ffmpeg -hwaccels failed; GPU jobs, if any, decode in software", "error", err.Error())
	} else {
		hwaccels = parseComponentList(res.Stdout)
	}
	cands, av1, missing := gpuCandidates(mode, g.s.cfg.goos, have, hwaccels)
	if len(cands) == 0 {
		if len(missing) == 0 {
			missing = []string{"ffmpeg has no hardware encoder for this system"}
		}
		return required(errors.New(strings.Join(missing, "; ")))
	}
	for i := range cands {
		if cands[i].b.encoder == worker.HLSEncoderVAAPI {
			cands[i].device = g.s.cfg.VAAPIDevice
			if cands[i].device == "" {
				cands[i].device = findRenderNode(g.s.cfg.DRIDir)
			}
		}
	}
	g.candidates, g.av1 = cands, av1
	g.mu.Lock()
	g.lastFailure = time.Now()
	g.lastHealth = g.lastFailure
	g.mu.Unlock()
	if err := g.check(ctx); err != nil {
		return required(fmt.Errorf("the encoder does not work (no driver or device?): %w", err))
	}
	g.ok.Store(true)
	g.passed.Store(true)
	c := g.current()
	if !c.decode {
		g.s.log.Warn("ffmpeg lacks the GPU decoder or its scaler; GPU jobs decode in software", "encoder", c.b.encoder)
	}
	g.s.log.Info("GPU transcoding available", "encoder", c.b.encoder, "gpu", c.b.name, "device", c.device,
		"low_power", c.lowPower, "max_gpu_transcodes", g.s.cfg.MaxGPUTranscodes, "gpu_decode", c.decode)
	return nil
}

// check runs the functional check: the settled encoder's once one has
// passed, else each candidate's in turn until one passes, which then
// becomes the worker's. VA-API is tried in low-power mode first (the only
// H.264 encoder of Intel's recent GPUs), then in the other (AMD's only
// one).
func (g *gpu) check(ctx context.Context) error {
	if c := g.current(); c != nil {
		return g.encode(ctx, c.b.encoder, c.device, c.lowPower)
	}
	var errs []error
	for _, cand := range g.candidates {
		modes := []bool{false}
		if cand.b.encoder == worker.HLSEncoderVAAPI {
			if cand.device == "" {
				errs = append(errs, fmt.Errorf("%s: no DRM render node in %s", cand.b.name, g.s.cfg.DRIDir))
				continue
			}
			modes = []bool{true, false}
		}
		for _, lp := range modes {
			err := g.encode(ctx, cand.b.encoder, cand.device, lp)
			if err == nil {
				g.choice.Store(&hwChoice{hwCandidate: cand, lowPower: lp})
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			errs = append(errs, fmt.Errorf("%s: %w", cand.b.name, err))
		}
	}
	return errors.Join(errs...)
}

// encode runs one check encode (hwCheckArgs) in a scratch directory of its
// own.
func (g *gpu) encode(ctx context.Context, encoder, device string, lowPower bool) error {
	ctx, cancel := context.WithTimeout(ctx, gpuCheckTimeout)
	defer cancel()
	dir, err := os.MkdirTemp(g.s.cfg.ScratchDir, "gpu-")
	if err != nil {
		return fmt.Errorf("scratch dir: %w", err)
	}
	defer os.RemoveAll(dir)
	args := hwCheckArgs(hwCheckOptions(encoder, g.s.cfg.NVENCPreset, device, lowPower))
	res, err := run(ctx, g.s.cfg.FFmpegPath, args, runOpts{Dir: dir, Env: g.s.cfg.GPUEnv})
	if err != nil {
		var stderr string
		if res != nil {
			stderr = sanitizeStderr(string(res.Stderr))
		}
		if stderr != "" {
			return fmt.Errorf("%w: %s", err, stderr)
		}
		return err
	}
	return nil
}

// runFailed is called after a GPU run failed: the GPU may be gone, so
// the check is re-run, at most once per recheckAfterFailure.
func (g *gpu) runFailed() { g.recheck(false) }

// healthRequested is called on each health request: while the GPU is off,
// the check is re-run at most once per recheckOnHealth (backing off on a
// host where it never passed, see healthGapLocked), so that a GPU that
// works again is offered again.
func (g *gpu) healthRequested() {
	if !g.ok.Load() {
		g.recheck(true)
	}
}

// healthGapLocked is the gap a health-triggered check keeps from the last
// one: recheckOnHealth once a check has ever passed, else that doubled per
// failed health check, at most recheckOnHealthMax. g.mu is held.
func (g *gpu) healthGapLocked() time.Duration {
	gap := g.recheckOnHealth
	if g.passed.Load() {
		return gap
	}
	for range g.healthFails {
		if gap >= g.recheckOnHealthMax/2 {
			return g.recheckOnHealthMax
		}
		gap *= 2
	}
	return min(gap, g.recheckOnHealthMax)
}

// recheck starts a check in the background unless one is running or this
// trigger's last check started less than its gap ago (recheckAfterFailure;
// onHealth: healthGapLocked). A
// health request's check is for turning the GPU back on: its failure does
// not undo a pass that another check got meanwhile. The check needs a
// free GPU slot, as a run does: on a GPU that limits encoder sessions, a
// check beside a full pool would fail for lack of a session, not of a
// device; with every slot busy the GPU is plainly working, and the check
// waits for a later trigger. No lock is held while it runs.
func (g *gpu) recheck(onHealth bool) {
	if len(g.candidates) == 0 {
		return
	}
	g.mu.Lock()
	gap, last := g.recheckAfterFailure, g.lastFailure
	if onHealth {
		gap, last = g.healthGapLocked(), g.lastHealth
	}
	if g.checking || (!last.IsZero() && time.Since(last) < gap) || g.ctx.Err() != nil {
		g.mu.Unlock()
		return
	}
	m := g.s.hls
	if !m.trySlotFor(true) {
		g.mu.Unlock()
		return
	}
	g.checking = true
	if onHealth {
		g.lastHealth = time.Now()
	} else {
		g.lastFailure = time.Now()
	}
	g.wg.Add(1)
	g.mu.Unlock()
	go func() {
		defer g.wg.Done()
		err := g.check(g.ctx)
		m.releaseSlotFor(true)
		if g.ctx.Err() != nil {
			g.mu.Lock()
			g.checking = false
			g.mu.Unlock()
			return
		}
		g.mu.Lock()
		g.checking = false
		everPassed := g.passed.Load()
		switch {
		case err == nil:
			g.passed.Store(true)
			g.healthFails = 0
		case onHealth && !everPassed:
			g.healthFails++
		}
		g.mu.Unlock()
		was := g.ok.Load()
		if onHealth && was && err != nil {
			// Turned on by another check meanwhile.
			return
		}
		g.ok.Store(err == nil)
		switch {
		case err != nil && was:
			g.s.log.Warn("GPU encoder check failed; GPU transcoding off", "error", logging.Pathless(err))
		case err == nil && !was:
			g.s.log.Info("GPU encoder check passed; GPU transcoding on", "encoder", g.current().b.encoder)
		case err != nil && !everPassed:
			// The start-up check said so already; a host without a GPU
			// should not log it again every time.
			g.s.log.Debug("GPU encoder check still failing", "error", logging.Pathless(err))
		case err != nil:
			g.s.log.Info("GPU encoder check still failing", "error", logging.Pathless(err))
		}
	}()
}

// health is the GPU part of the health answer. One read of the choice
// and of ok for all fields, so an answer never names an encoder with no
// pool.
func (g *gpu) health() worker.HealthVideo {
	c := g.choice.Load()
	if c == nil || !g.ok.Load() {
		return worker.HealthVideo{}
	}
	slots := g.s.cfg.MaxGPUTranscodes
	free := max(slots-int(g.s.hls.gpuTranscodes.Load()), 0)
	h := worker.HealthVideo{HWEncoder: c.b.encoder, HWSlots: slots, HWFreeSlots: free}
	if c.b.encoder == worker.HLSEncoderNVENC {
		h.NVENC, h.NVENCSlots, h.NVENCFreeSlots = true, slots, free
	}
	return h
}

// freeSlots is the number of GPU transcode slots not in use.
func (g *gpu) freeSlots() int {
	if !g.usable() {
		return 0
	}
	return max(g.s.cfg.MaxGPUTranscodes-int(g.s.hls.gpuTranscodes.Load()), 0)
}

// validGPUEnv checks Config.GPUEnv: NAME=value entries naming gpuEnvNames,
// without control characters.
func validGPUEnv(env []string) error {
	for _, e := range env {
		name, _, ok := strings.Cut(e, "=")
		if !ok || !gpuEnvNames[name] || strings.ContainsAny(e, "\x00\n\r") {
			return fmt.Errorf("mediaworker: GPU environment entry %q is not one the worker passes on", name)
		}
	}
	return nil
}
