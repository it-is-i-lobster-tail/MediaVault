package mediaworker

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

// HLS repackaging jobs.
//
// A job is one rendition (a copied video stream, or a copied or converted
// audio stream) of one file, cut at the segment start times MediaVault
// planned. It owns the opened input file, a private scratch directory and
// at most one ffmpeg (a "run") at a time. A run starts lazily at the first
// request, at the requested segment, and writes one fragmented MP4 file per
// segment; the worker moves each finished file into the job's store, keeps
// its ftyp+moov as the job's init segment and serves the rest as the media
// segment. A request far from what the run is producing restarts it there.
//
// Timeline. The segment muxer measures its cut times from the run's first
// output packet, so before each run a short probe run with the same input
// options prints that packet. A run that seeks starts either exactly at its
// first segment (video: the seek lands on that segment's keyframe) or
// earlier (audio: a deliberate preroll; video: a coarse index), in which
// case it writes one throw-away file before the first segment it owes.
// Every finished segment's first timestamp is checked against the plan.
//
// Failure. A run that fails (no progress, a child error, a segment that is
// malformed or does not start where it was planned) answers the requests
// waiting on the job with the failure and then removes the job: its ffmpeg
// is killed, its directory deleted and its slot freed. Later requests get
// job_not_found and MediaVault re-creates the job, which starts afresh.
//
// Audio that does not cover the plan. An audio job uses the video's cut
// times, and its stream may end early, start late or have gaps. The end of
// the stream is not a failure: the segments after it hold no audio, and so
// do the segments a run skips when its first packet lies past its first
// segment. A converting job fills all of that with silence in ffmpeg
// itself (see audioFillGraph), so its segments are continuous and the
// cases below are a fallback for a file of unknown duration. A copying job
// serves a fragment without samples, built by the worker at the segment's
// planned time, for a segment with no audio (the segment muxer writes an
// empty file for a span without packets, see hlsOptions.EmptySegments),
// and a segment in which the audio starts or resumes begins where the
// audio does. AVFoundation refuses a rendition holding such a fragment, so
// create refuses a copy job whose first or last segment would hold no
// audio (checkCopyCoverage); the server converts that rendition instead.
// A gap inside the audio is found only when a run reaches it.
//
// Lookahead. A run stops HLSLookahead segments past the last request, and
// at the end of its window of cut times. On a request for a segment that
// is ready, a new run is started at once if fewer than hlsRefill produced
// segments lie ahead of it, so a player fetching in order never meets a
// missing segment and the cold start of a run.
//
// Transcoding. A video job may decode the stream and encode it with
// libx264 (worker.HLSVideoH264) on a uniform plan; args_transcode.go says
// how a run lands its keyframes and cuts. Such a job differs from a copying
// one in four ways: it runs no first-packet probe (every keyframe is a
// planned start, and a segment's time is read from its own tfdt); its
// lookahead is hlsTranscodeLookahead segments, so that an encoder never
// races far ahead of the player, and a run that has filled it is stopped
// (killed, not paused: a paused encoder would still hold its memory and its
// slot) and restarted once fewer than hlsTranscodeRefill produced segments
// lie ahead of a request; its output directory is polled at 5 Hz; and its
// runs need one of MaxTranscodes slots. A run takes a free slot, or the
// slot of its job's previous run, or, when every slot is taken, the slot
// of a run of another transcoding job of the same group (play session)
// that no request is waiting on, which is stopped (a player switching
// variants is not refused because of its own earlier variant). Otherwise
// the request is answered busy. A refill (a run started ahead of the
// player) only ever takes a free slot.
//
// GPU. A transcoding job asking for a hardware encoder
// (worker.HardwareEncoders: NVENC, VA-API or VideoToolbox) encodes with
// the GPU (args_hw.go says how, gpu.go when the worker offers which). Its
// runs take slots of a pool of their own, MaxGPUTranscodes, by the same
// rules inside it; a run never takes a slot of the other pool, nor stops a
// run of the other pool for one. Each run decodes on the GPU when the
// source suits it, else in software; a GPU-path run that fails before its
// first file is retried at once on the software-decoding path, which the
// job then keeps, and any failed GPU run has the GPU checked again.
//
// Scratch. Each job keeps at most HLSScratchBytes of segments and all jobs
// together at most HLSTotalScratchBytes. A segment someone is waiting for
// takes the space of other jobs' lookahead first, least recently requested
// jobs first, then of segments behind the players; a job fails busy only
// when even that is not enough. Lookahead that does not fit is paused.
//
// The worst case in the scratch dir, a tmpfs that must hold all of it:
//
//	  HLSTotalScratchBytes        segments of play sessions and copied
//	                              downloads; a hard cap (busy past it)
//	+ max(DownloadCacheBytes, F)  encoded download segments, held beside
//	                              the total, not inside it; F is what no
//	                              cache drops: per live encoded download
//	                              job (at most MaxDownloadJobs), 5
//	                              segments ahead of its newest request and
//	                              8 behind, 14 x 24 MB = 340 MB at the
//	                              high level (25 Mb/s, 6 s segments)
//	+ one segment per running ffmpeg, being written: 60 MB for 6 s of an
//	  80 Mb/s remux copied, 6 MB at a transcode's top rung, 24 MB for an
//	  encode, under 1 MB of audio
//	+ init segments and probe, image and subtitle files: a few MB.
//
// With the defaults (2 GiB, no cache) and a household's load (two 4K
// remuxes copied, two transcodes, one download encoding) that is 2 GiB +
// 340 + 120 + 12 + 24 MB, about 2.5 GiB: so the deployments give the
// tmpfs the total plus the cache plus 512 MiB, 3 GiB by default, and the
// cache may not exceed the total.

// Defaults and fixed bounds for HLS jobs.
const (
	defaultMaxHLSJobs           = 12
	defaultMaxDownloadJobs      = 6
	defaultDownloadIdleTimeout  = 5 * time.Minute
	defaultDownloadEvictAfter   = 20 * time.Second
	defaultHLSScratchBytes      = 512 << 20
	defaultHLSTotalScratchBytes = 2 << 30
	defaultHLSIdleTimeout       = 60 * time.Second
	defaultHLSLookahead         = 48
	defaultHLSSegmentWait       = 2 * time.Minute

	// hlsGroupExtra is how far above MaxHLSJobs a job whose group already
	// holds a job is still admitted.
	hlsGroupExtra = 8
	// hlsRefill: a request served from a ready segment starts the next run
	// when fewer than this many produced segments lie ahead of it.
	hlsRefill = 8

	// maxHLSCreateBytes caps a create request body: MaxHLSSegments start
	// times as JSON numbers.
	maxHLSCreateBytes = 4 << 20
	// hlsWindow is how many segments one run is given cut times for. A
	// run that gets past them is stopped and a later request restarts
	// it; the bound keeps the argument vector small whatever the plan.
	hlsWindow = 64
	// hlsAhead: a request at most this many segments past the newest one
	// a run has produced waits for the run instead of restarting it.
	hlsAhead = 3
	// hlsKeepBehind: produced segments more than this many before the
	// last requested one are dropped.
	hlsKeepBehind = 4
	// hlsDownloadKeepBehind is hlsKeepBehind for a download job: a
	// downloader fetching several segments at once, or asking again for
	// one whose transfer failed, finds it still there.
	hlsDownloadKeepBehind = 8
	// hlsPreroll: an audio run seeks this far before its first segment so
	// that the segment starts at a packet boundary of a warmed-up stream.
	hlsPreroll = 1_000_000 // microseconds
	// hlsEarly is how far before its planned start a segment's first
	// sample may lie (rounding of the millisecond plan).
	hlsEarly = 1000 // microseconds
	// hlsPoll is how often a run's output directory is checked.
	hlsPoll = 20 * time.Millisecond
	// hlsFirstPacketTimeout bounds the probe run before each run.
	hlsFirstPacketTimeout = 60 * time.Second
	// maxStartMS bounds a planned start time (a week).
	maxStartMS = 1000 * 60 * 60 * 24 * 7

	// defaultMaxTranscodes caps the transcoding ffmpeg processes.
	defaultMaxTranscodes = 2
	// hlsTranscodeLookahead is a transcoding job's lookahead in segments.
	hlsTranscodeLookahead = 5
	// hlsTranscodeRefill: a request served from a ready segment of a
	// transcoding job starts the next run when fewer than this many
	// produced segments lie ahead of it. Below the lookahead, so that one
	// run produces several segments before the window is full again.
	hlsTranscodeRefill = 2
	// hlsTranscodePoll is how often a transcoding run's output directory
	// is checked: an encoder finishes a segment every few seconds at best.
	hlsTranscodePoll = 200 * time.Millisecond
	// hlsInitSlotWait bounds how long an init request of a transcoding job
	// waits for a free transcode slot, polling every hlsInitSlotPoll.
	hlsInitSlotWait = 2 * time.Second
	hlsInitSlotPoll = 50 * time.Millisecond
	// minTranscodeRate and maxTranscodeRate bound HLSVideo.BitRate and
	// MaxRate (bits per second).
	minTranscodeRate = worker.MinHLSVideoBitRate
	maxTranscodeRate = worker.MaxHLSVideoBitRate
)

// Codecs a job copies into fragmented MP4.
var (
	hlsVideoCodecs = map[string]bool{"h264": true, "hevc": true, "av1": true, "vp9": true, "mpeg4": true}
	// hlsAudioCopyFrame maps copyable audio codecs to their (largest
	// usual) frame size in samples, used as the tolerance of a cut.
	hlsAudioCopyFrame = map[string]int64{
		"aac": 1024, "ac3": 1536, "eac3": 1536, "mp3": 1152, "alac": 4096, "flac": 4608,
		// Opus is always 48 kHz; a packet holds at most 120 ms.
		"opus": 5760,
	}
)

// hlsSpec is what a job does, derived from its request and the probe.
type hlsSpec struct {
	formats    []string
	startUS    int64 // the container's start time on its own timeline
	video      bool
	tag        string
	unofficial bool
	// unpack splits packed B-frames (DivX/Xvid in AVI) of MPEG-4 Part 2
	// video, which MP4 cannot carry.
	unpack    bool
	encoder   string
	channels  int
	bitRate   int
	rate      int    // output sample rate of a converting mode
	sampleFmt string // encoder input format of a lossless mode
	primingUS int64
	// frameUS is one video frame or one audio frame: how far after its
	// planned start a segment's first sample may lie.
	frameUS int64
	// endUS is the container's duration (0 if unknown): where a converting
	// job's silence fill ends, on the protocol timeline.
	endUS int64
	// timescale is the output track's timescale as the MP4 muxer sets it
	// for audio (the sample rate), for fragments the worker writes before
	// it has seen an init segment.
	timescale uint32
	// transcode is set for a transcoding video job.
	transcode *transcodeSpec
}

// transcodeSpec is what a transcoding job's runs encode.
type transcodeSpec struct {
	decoder     string // forced decoder, or "" for ffmpeg's choice
	rotation    int
	deinterlace bool
	matrix      string // the matrix the output is flagged with (outputMatrix)
	width       int
	height      int
	bitRate     int
	maxRate     int
	bufSize     int
	level       string
	// hw: the job encodes with this hardware encoder (a
	// worker.HardwareEncoders name), its runs taking GPU transcode slots;
	// "" for libx264.
	hw string
	// hwDecode (with hw): the source suits the GPU path (hwDecodeSuits)
	// and this worker has it; hwDecoder is the decoder that path forces.
	hwDecode  bool
	hwDecoder string
	// source identifies the source stream for the manager's memory of
	// GPU decode refusals (hlsManager.nvdecRefused).
	source nvdecKey
	// encode is set for an encoded download job (worker.HLSVideoHEVC).
	encode *encodeOptions
	// preset is the encoder preset of an encoded download job.
	preset string
}

// nvdecKey is what NVDEC's refusal of a stream is remembered by: the
// properties the hardware's limits are about (a codec profile or depth it
// lacks shows in the pixel format, a size limit in the dimensions).
type nvdecKey struct {
	codec, pixFmt string
	width, height int
}

// nvdecRefusedMax bounds the memory of NVDEC refusals.
const nvdecRefusedMax = 256

type hlsManager struct {
	s  *Server
	mu sync.Mutex
	// closed is set by close; no job is registered after it.
	closed bool
	jobs   map[string]*hlsJob
	stop   chan struct{}
	done   chan struct{}
	// total is the bytes of segments all jobs keep (the sum of their
	// bytes fields), for HLSTotalScratchBytes.
	total atomic.Int64
	// transcodes counts the transcode slots taken (held by runs, or by a
	// job as its spare), for MaxTranscodes; gpuTranscodes those of NVENC
	// jobs (and of GPU checks), for MaxGPUTranscodes. A job only ever takes
	// slots of its own encoder's pool.
	transcodes    atomic.Int32
	gpuTranscodes atomic.Int32
	// encodes counts the slots of encoded download runs, for
	// MaxDownloadEncodes; encodeJobs the live encoded download jobs, among
	// which the download cache is shared; cache the bytes of their stored
	// segments, for DownloadCacheBytes (they do not count in total).
	encodes    atomic.Int32
	encodeJobs atomic.Int32
	cache      atomic.Int64
	// encQueue holds the requests waiting for an encode slot, first come
	// first served (waitEncodeSlot); each is woken through its channel
	// when it may try. encKick wakes the resumer. encQueue is under encMu,
	// which is taken under no other lock but a job's.
	encMu    sync.Mutex
	encQueue []chan struct{}
	encKick  chan struct{}
	encDone  chan struct{}
	// encRetryPause is the pause before a failed encode run is retried
	// (encodeRetryPause; tests shorten it).
	encRetryPause time.Duration

	// nvdecRefused holds the sources on which a GPU-path run failed before
	// its first file while the hybrid retry then worked: NVDEC does not
	// take them, so for the worker's life a later job of the same source
	// starts on the hybrid path instead of failing a run first. Bounded by
	// nvdecRefusedMax; guarded by nvdecMu, which is taken under no other
	// lock but a job's.
	nvdecMu      sync.Mutex
	nvdecRefused map[nvdecKey]bool
}

// refusedByNVDEC reports whether NVDEC refused source before.
func (m *hlsManager) refusedByNVDEC(source nvdecKey) bool {
	m.nvdecMu.Lock()
	defer m.nvdecMu.Unlock()
	return m.nvdecRefused[source]
}

// rememberNVDECRefusal records that NVDEC refused source. When full, an
// arbitrary entry makes room: forgetting one costs a job one failed run.
func (m *hlsManager) rememberNVDECRefusal(source nvdecKey) {
	m.nvdecMu.Lock()
	defer m.nvdecMu.Unlock()
	if m.nvdecRefused == nil {
		m.nvdecRefused = map[nvdecKey]bool{}
	}
	if !m.nvdecRefused[source] && len(m.nvdecRefused) >= nvdecRefusedMax {
		for k := range m.nvdecRefused {
			delete(m.nvdecRefused, k)
			break
		}
	}
	m.nvdecRefused[source] = true
}

// hlsSegment is a produced segment: a range of a file, or bytes the worker
// built itself (data, for a segment without audio).
type hlsSegment struct {
	path      string
	off, size int64
	data      []byte
	// etag is the segment's strong entity tag (download jobs), "" for one
	// the worker built (data), whose tag is computed when it is served.
	etag string
}

type hlsJob struct {
	m      *hlsManager
	id     string
	req    worker.HLSJobRequest
	spec   hlsSpec
	input  *os.File
	dir    string
	ctx    context.Context
	cancel context.CancelFunc

	// gone is closed once the job is fully removed: its ffmpeg reaped,
	// its directory deleted and the job dropped from the manager. Until
	// then a closed job stays registered (and counts against the job cap),
	// and a request for it waits for gone before it is told
	// job_not_found, so that answer always means the files are gone.
	gone chan struct{}

	mu       sync.Mutex
	changed  chan struct{}
	closed   bool
	failed   error
	init     []byte
	segs     map[int]hlsSegment
	bytes    int64
	run      *hlsRun
	lastReq  int
	lastUsed time.Time
	active   int
	// waiting counts the requests blocked on each segment, so that one
	// request does not restart a run another is about to be served by.
	waiting map[int]int
	// emptyFrom (audio jobs): every segment from this one on holds no
	// audio, as a run that reached the end of the stream found;
	// len(SegmentStartsMS) until then.
	emptyFrom int
	// misses counts segment requests that found their segment not yet
	// produced and had to wait for a run (logged when the job ends).
	misses int
	// runs counts the runs started (logged when the job ends).
	runs int
	// spare is a transcode slot a request took (see takeSlot) for the
	// next run of this job; spareAfter is the run whose slot it was, which
	// that next run waits for.
	spare      bool
	spareAfter chan struct{}
	// noNVDEC (NVENC jobs): a GPU-path run failed before producing
	// anything, so every later run of the job takes the hybrid path.
	noNVDEC bool
	// counted (encoded download jobs): the job is counted in the
	// manager's encodeJobs.
	counted bool
	// failAt and failRuns (encoded download jobs): the segment the latest
	// failed run was producing and how many runs in a row failed there
	// (produceEncode).
	failAt, failRuns int
	// shortEnds (encoded download jobs): segments that came out shorter
	// than planned, by where their pictures ended (checkEncodedSpan).
	shortEnds map[int]int64
	// maxSeg (encoded download jobs): the largest segment stored so far,
	// in bytes, from which the room the next one needs is judged.
	maxSeg int64
}

// hlsRun is one ffmpeg producing segments [start, end).
type hlsRun struct {
	start int
	end   int
	first int   // index of the first file written: start, or start-1 when it is a throw-away
	p0    int64 // the run's first packet time, microseconds on the protocol timeline
	next  int   // the next segment this run will finish
	ended bool  // no longer producing (stopped, finished or failed)
	// initOnly: the run exists to produce the init segment, which the
	// segments the player asked for (all without audio) cannot give; it
	// stops once it has one.
	initOnly bool
	// slot: the run holds a transcode slot, released when it is done
	// unless the job's next run, or another job's (takeSlot), took it over.
	slot bool
	// after, if set, is a run whose process must be gone before this one
	// starts its own: the one it took its slot from.
	after chan struct{}
	// hwDecode: a GPU run on the GPU decode path; produced: the run has
	// written a file. Both are the run goroutine's own.
	hwDecode bool
	produced bool
	// began is when the run was started: an encode gives its slot up to a
	// waiting request only after encodeQuantum.
	began  time.Time
	cancel context.CancelFunc
	done   chan struct{}
}

func newHLSManager(s *Server) *hlsManager {
	m := &hlsManager{s: s, jobs: map[string]*hlsJob{}, stop: make(chan struct{}), done: make(chan struct{}),
		encKick: make(chan struct{}, 1), encDone: make(chan struct{}), encRetryPause: encodeRetryPause}
	go m.janitor()
	go m.resumer()
	return m
}

// janitor removes jobs that have had no request for HLSIdleTimeout.
func (m *hlsManager) janitor() {
	defer close(m.done)
	every := max(min(m.s.cfg.HLSIdleTimeout, m.s.cfg.DownloadIdleTimeout)/4, 10*time.Millisecond)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-t.C:
		}
		m.sweepIdle(time.Now())
	}
}

// sweepIdle removes the jobs that have had no request for their idle
// timeout at now.
func (m *hlsManager) sweepIdle(now time.Time) {
	type idleJob struct {
		j      *hlsJob
		r      *hlsRun
		misses int
		runs   int
	}
	var idle []idleJob
	m.mu.Lock()
	for _, j := range m.jobs {
		j.mu.Lock()
		// Marked closed here, under both locks, so no request can
		// take the job between the idle check and its removal.
		if !j.closed && j.active == 0 && now.Sub(j.lastUsed) > j.idleTimeout() {
			idle = append(idle, idleJob{j: j, r: j.beginCloseLocked(), misses: j.misses, runs: j.runs})
		}
		j.mu.Unlock()
	}
	m.mu.Unlock()
	for _, x := range idle {
		m.s.log.Info("hls job idle, removed", "job", x.j.id, "segment_waits", x.misses, "runs", x.runs)
		x.j.finishClose(x.r)
	}
}

// idleTimeout is how long the job is kept without a request.
func (j *hlsJob) idleTimeout() time.Duration {
	if j.encode() && j.m.s.cfg.DownloadCacheBytes > 0 {
		// What it encoded ahead waits for its device.
		return max(j.m.s.cfg.DownloadIdleTimeout, encodeCacheIdle)
	}
	if j.req.Download {
		return j.m.s.cfg.DownloadIdleTimeout
	}
	return j.m.s.cfg.HLSIdleTimeout
}

// close stops the janitor and removes every job.
func (m *hlsManager) close() {
	select {
	case <-m.stop:
		return
	default:
	}
	close(m.stop)
	<-m.done
	<-m.encDone
	m.mu.Lock()
	m.closed = true
	jobs := m.jobs
	m.jobs = map[string]*hlsJob{}
	m.mu.Unlock()
	for _, j := range jobs {
		j.close()
	}
}

var (
	errJobNotFound   = &jobError{code: worker.CodeJobNotFound, msg: "no such HLS job"}
	errServerClosing = &jobError{code: worker.CodeBusy, msg: "worker is shutting down"}
	errJobLimit      = &jobError{code: worker.CodeBusy, msg: "worker at its HLS job limit"}
	errScratchFull   = &jobError{code: worker.CodeBusy, msg: "worker HLS scratch space full"}
	errTranscodeBusy = &jobError{code: worker.CodeBusy, msg: "worker at its transcode limit"}
	// errGPUTranscodeBusy: every GPU transcode slot is in use.
	errGPUTranscodeBusy = &jobError{code: worker.CodeBusy, msg: "worker at its GPU transcode limit"}
	// errNoGPU: an NVENC job asked of a worker that has no usable GPU now.
	errNoGPU = &jobError{code: worker.CodeUnsupported, msg: "this worker has no usable NVIDIA GPU encoder"}
	// errEncodeBusy: a request waited its turn for a download encode slot
	// as long as a segment may take.
	errEncodeBusy = &jobError{code: worker.CodeBusy, msg: "worker at its download encode limit"}
	// errEncodeStillRunning: an encoded segment not finished within the
	// segment wait.
	errEncodeStillRunning = &jobError{code: worker.CodeBusy, msg: "segment still encoding"}
	// errNoX265: an encoded download job asked of a worker that cannot
	// encode downloads.
	errNoX265 = &jobError{code: worker.CodeUnsupported, msg: "this worker cannot encode downloads (no libx265)"}
)

// underCapLocked reports whether a new job of group may be added: below
// its kind's job cap (play sessions' MaxHLSJobs, or MaxDownloadJobs for a
// download job; each kind counts only its own jobs), or, for a group that
// already holds a job, below that cap plus hlsGroupExtra. A play session
// that got its video job thus also gets its audio job when other sessions
// filled the worker in between, and downloads never take a player's jobs.
func (m *hlsManager) underCapLocked(group string, download bool) bool {
	limit := m.s.cfg.MaxHLSJobs
	if download {
		limit = m.s.cfg.MaxDownloadJobs
	}
	n, inGroup := 0, false
	for _, j := range m.jobs {
		if j.req.Download != download {
			continue
		}
		n++
		inGroup = inGroup || (group != "" && j.req.Group == group)
	}
	if n < limit {
		return true
	}
	return inGroup && n < limit+hlsGroupExtra
}

// admitLocked makes sure a new job of group may be added, or answers why
// not. m.mu is held on entry and on return, but may be released between.
//
// A download job that finds the download cap full makes room: it removes
// the least recently requested download job that is idle (no request in
// DownloadEvictAfter, none in progress, no run producing), and waits for
// download jobs already being removed. A grant that is being fetched is
// thus never refused because grants that are not hold the jobs; an idle
// job removed this way is re-created, at the segment asked for, by its
// next request (MediaVault re-creates on job_not_found). Only when every
// download job is in use is the answer busy. Play sessions' jobs are not
// evicted: their idle timeout is already short.
func (m *hlsManager) admitLocked(ctx context.Context, group string, download bool) error {
	for {
		if m.closed {
			return errServerClosing
		}
		if m.underCapLocked(group, download) {
			return nil
		}
		if !download {
			return errJobLimit
		}
		victim, r, closing := m.evictableDownloadLocked(time.Now())
		switch {
		case victim != nil:
			m.mu.Unlock()
			m.s.log.Info("hls download job evicted for an active one", "job", victim.id)
			victim.finishClose(r)
			m.mu.Lock()
		case closing != nil:
			m.mu.Unlock()
			err := waitGone(ctx, closing)
			m.mu.Lock()
			if err != nil {
				return err
			}
		default:
			return errJobLimit
		}
	}
}

// evictableDownloadLocked picks the least recently requested idle download
// job and begins its removal (marking it closed under both locks, as the
// janitor does, so no request takes it in between); the caller finishes it
// with finishClose(r). Without one it returns a download job that is
// already being removed, if any, to wait for.
func (m *hlsManager) evictableDownloadLocked(now time.Time) (victim *hlsJob, r *hlsRun, closing *hlsJob) {
	idle := func(j *hlsJob) bool {
		return !j.closed && j.failed == nil && j.active == 0 && (j.run == nil || j.run.ended) &&
			now.Sub(j.lastUsed) >= m.s.cfg.DownloadEvictAfter
	}
	for {
		victim, closing = nil, nil
		var (
			used    time.Time
			holding bool
		)
		for _, j := range m.jobs {
			if !j.req.Download {
				continue
			}
			j.mu.Lock()
			// An encoded job holding encoded segments goes last: they
			// cost an encode to make again.
			h := j.encode() && j.bytes > 0
			switch {
			case j.closed || j.failed != nil:
				closing = j
			case idle(j) && (victim == nil || !h && holding || h == holding && j.lastUsed.Before(used)):
				victim, used, holding = j, j.lastUsed, h
			}
			j.mu.Unlock()
		}
		if victim == nil {
			return nil, nil, closing
		}
		victim.mu.Lock()
		if idle(victim) {
			r = victim.beginCloseLocked()
			victim.mu.Unlock()
			return victim, r, nil
		}
		// A request took it in between: look again.
		victim.mu.Unlock()
	}
}

// get returns the live job id. A job that has failed or is being removed
// is waited for until its removal is complete, then reported as
// errJobNotFound, like an unknown id.
func (m *hlsManager) get(id string) (*hlsJob, error) {
	m.mu.Lock()
	j, live := m.lookupLocked(id)
	m.mu.Unlock()
	switch {
	case j == nil:
		return nil, errJobNotFound
	case live:
		return j, nil
	}
	<-j.gone
	return nil, errJobNotFound
}

// lookupLocked returns the job registered under id and whether it is
// live. A registered job that is not live has failed or is being removed;
// it stays registered until its removal is complete (gone), so the caller
// waits for gone before treating id as free. A failed job whose removal
// has not started yet is removed by removeFailed, which its run starts.
func (m *hlsManager) lookupLocked(id string) (j *hlsJob, live bool) {
	j, ok := m.jobs[id]
	if !ok {
		return nil, false
	}
	j.mu.Lock()
	live = j.failed == nil && !j.closed
	j.mu.Unlock()
	return j, live
}

// removeFailed removes j after its run failed.
func (m *hlsManager) removeFailed(j *hlsJob) {
	j.close()
}

// remove removes job id and returns once its files are gone.
func (m *hlsManager) remove(id string) {
	m.mu.Lock()
	j, ok := m.jobs[id]
	m.mu.Unlock()
	if ok {
		j.close()
	}
}

// jobIDFrom reads and canonicalises the job id of a request: UUIDs compare
// case-insensitively, so every spelling of one names the same job.
func jobIDFrom(r *http.Request) (string, error) {
	id := r.PathValue("id")
	if !worker.ValidJobID(id) {
		return "", badRequest("job id must be a UUID")
	}
	return worker.CanonicalJobID(id), nil
}

func badRequest(msg string) error { return &jobError{code: worker.CodeBadRequest, msg: msg} }

// validateHLSRequest checks everything about a create request that does not
// need the file.
func validateHLSRequest(req *worker.HLSJobRequest) error {
	if req.Stream < 0 || req.Stream > 100_000 {
		return badRequest("stream out of range")
	}
	switch req.Kind {
	case worker.HLSKindVideo:
		if req.Audio != nil {
			return badRequest("audio must be absent for a video job")
		}
	case worker.HLSKindAudio:
		if req.Audio == nil {
			return badRequest("audio is required for an audio job")
		}
		if req.TagHVC1 {
			return badRequest("tag_hvc1 applies to video jobs only")
		}
		if req.Video != nil {
			return badRequest("video must be absent for an audio job")
		}
		a := req.Audio
		if a.Channels < 0 || a.BitRate < 0 {
			return badRequest("audio channels and bit_rate must not be negative")
		}
		switch a.Mode {
		case worker.HLSAudioCopy:
			if a.Channels != 0 || a.BitRate != 0 {
				return badRequest("channels and bit_rate must be 0 for copy")
			}
		case worker.HLSAudioAAC:
			if a.Channels > 8 {
				return badRequest("aac takes at most 8 channels")
			}
			if a.BitRate != 0 && (a.BitRate < 16_000 || a.BitRate > 512_000) {
				return badRequest("aac bit_rate must be 16000..512000")
			}
		case worker.HLSAudioFLAC:
			if a.Channels > 8 {
				return badRequest("flac takes at most 8 channels")
			}
			if a.BitRate != 0 {
				return badRequest("bit_rate must be 0 for flac")
			}
		case worker.HLSAudioEAC3:
			if a.Channels > 6 {
				return badRequest("eac3 takes at most 6 channels")
			}
			if a.BitRate != 0 && (a.BitRate < 32_000 || a.BitRate > 1_536_000) {
				return badRequest("eac3 bit_rate must be 32000..1536000")
			}
		default:
			return badRequest("audio mode must be copy, flac, eac3 or aac")
		}
	default:
		return badRequest("kind must be video or audio")
	}
	s := req.SegmentStartsMS
	if len(s) == 0 || len(s) > worker.MaxHLSSegments {
		return badRequest(fmt.Sprintf("segment_starts_ms must have 1 to %d entries", worker.MaxHLSSegments))
	}
	if s[0] != 0 {
		return badRequest("segment_starts_ms must start at 0")
	}
	for i := 1; i < len(s); i++ {
		if s[i] <= s[i-1] {
			return badRequest("segment_starts_ms must be strictly increasing")
		}
	}
	if s[len(s)-1] > maxStartMS {
		return badRequest("segment_starts_ms out of range")
	}
	if req.Group != "" && !worker.ValidJobID(req.Group) {
		return badRequest("group must be a UUID")
	}
	if req.Video != nil && req.Video.Mode == worker.HLSVideoH264 && req.Download {
		return badRequest("a download job does not transcode video to h264")
	}
	if req.Video != nil && req.Video.Mode == worker.HLSVideoHEVC && !req.Download {
		return badRequest("only a download job encodes video as hevc")
	}
	return validateHLSVideo(req)
}

// validateHLSVideo checks the video part of a video job's request.
func validateHLSVideo(req *worker.HLSJobRequest) error {
	v := req.Video
	if v == nil {
		return nil
	}
	switch v.Mode {
	case worker.HLSVideoCopy:
		if *v != (worker.HLSVideo{Mode: worker.HLSVideoCopy}) {
			return badRequest("video copy takes no other video fields")
		}
		return nil
	case worker.HLSVideoH264:
		if v.CRF != 0 || v.Range != "" || v.Preset != "" {
			return badRequest("crf, range and preset belong to hevc")
		}
	case worker.HLSVideoHEVC:
		switch {
		case v.Encoder != "" && v.Encoder != worker.HLSEncoderSoftware:
			return badRequest("hevc is encoded in software")
		case v.BitRate != 0:
			return badRequest("hevc takes max_rate, not bit_rate")
		case v.CRF < worker.MinHLSVideoCRF || v.CRF > worker.MaxHLSVideoCRF:
			return badRequest(fmt.Sprintf("video crf must be %d..%d", worker.MinHLSVideoCRF, worker.MaxHLSVideoCRF))
		case v.Range != worker.HLSRangeSDR && v.Range != worker.HLSRangePQ && v.Range != worker.HLSRangeHLG:
			return badRequest("video range must be sdr, pq or hlg")
		case !x265Presets[v.Preset]:
			return badRequest("video preset must be an x265 preset")
		}
	default:
		return badRequest("video mode must be copy, h264 or hevc")
	}
	minRate := v.BitRate
	if v.Mode == worker.HLSVideoHEVC {
		minRate = minTranscodeRate
	}
	switch {
	case req.TagHVC1:
		return badRequest("tag_hvc1 applies to copied video only")
	case v.Width < 2 || v.Width > worker.MaxHLSVideoWidth || v.Width%2 != 0 ||
		v.Height < 2 || v.Height > worker.MaxHLSVideoHeight || v.Height%2 != 0:
		return badRequest(fmt.Sprintf("video width and height must be even, 2..%d and 2..%d", worker.MaxHLSVideoWidth, worker.MaxHLSVideoHeight))
	case v.Mode == worker.HLSVideoH264 && (v.BitRate < minTranscodeRate || v.BitRate > maxTranscodeRate):
		return badRequest(fmt.Sprintf("video bit_rate must be %d..%d", minTranscodeRate, maxTranscodeRate))
	case v.MaxRate < minRate || v.MaxRate > maxTranscodeRate:
		return badRequest(fmt.Sprintf("video max_rate must be bit_rate..%d", maxTranscodeRate))
	case v.Encoder != "" && v.Encoder != worker.HLSEncoderSoftware && !worker.IsHardwareEncoder(v.Encoder):
		return badRequest("video encoder must be software, nvenc, vaapi or videotoolbox")
	}
	s := req.SegmentStartsMS
	if len(s) < 2 {
		return nil
	}
	step := s[1]
	if step < worker.MinHLSVideoStepMS || step > worker.MaxHLSVideoStepMS {
		return badRequest(fmt.Sprintf("a transcoding plan's step must be %d..%d ms", worker.MinHLSVideoStepMS, worker.MaxHLSVideoStepMS))
	}
	for i, t := range s {
		if t != int64(i)*step {
			return badRequest("a transcoding plan must be uniform")
		}
	}
	return nil
}

func sameHLSRequest(a, b *worker.HLSJobRequest) bool {
	if a.Root != b.Root || a.Path != b.Path || a.Kind != b.Kind || a.Stream != b.Stream ||
		a.TagHVC1 != b.TagHVC1 || a.Group != b.Group || (a.Audio == nil) != (b.Audio == nil) {
		return false
	}
	if a.Audio != nil && *a.Audio != *b.Audio || a.Download != b.Download {
		return false
	}
	if (a.Video == nil) != (b.Video == nil) || a.Video != nil && *a.Video != *b.Video {
		return false
	}
	return slices.Equal(a.SegmentStartsMS, b.SegmentStartsMS)
}

func jobInfo(id string, req *worker.HLSJobRequest) *worker.HLSJobInfo {
	return &worker.HLSJobInfo{ID: id, Segments: len(req.SegmentStartsMS)}
}

// existing answers a create for an id that already exists.
func existing(j *hlsJob, req *worker.HLSJobRequest) (*worker.HLSJobInfo, error) {
	if !sameHLSRequest(&j.req, req) {
		return nil, &jobError{code: worker.CodeConflict, msg: "job exists with a different request"}
	}
	j.touch()
	return jobInfo(j.id, &j.req), nil
}

// create makes job id, or confirms an equal one.
func (m *hlsManager) create(ctx context.Context, id string, req worker.HLSJobRequest) (*worker.HLSJobInfo, error) {
	if !worker.ValidJobID(id) {
		return nil, badRequest("job id must be a UUID")
	}
	id = worker.CanonicalJobID(id)
	if err := validateHLSRequest(&req); err != nil {
		return nil, err
	}
	req.SegmentStartsMS = slices.Clone(req.SegmentStartsMS)
	req.Group = worker.CanonicalJobID(req.Group)
	if req.Audio != nil {
		a := *req.Audio
		req.Audio = &a
	}
	switch {
	case req.Video == nil:
	case req.Video.Mode == worker.HLSVideoCopy:
		// The same job as no video part at all.
		req.Video = nil
	default:
		v := *req.Video
		if v.Encoder == "" {
			// The same job as software spelled out.
			v.Encoder = worker.HLSEncoderSoftware
		}
		req.Video = &v
		if v.Encoder != worker.HLSEncoderSoftware && !m.s.gpu.offers(v.Encoder) {
			// The worker obeys or refuses: never another encoder.
			return nil, errNoGPU
		}
		if v.Mode == worker.HLSVideoHEVC && !m.s.x265 {
			return nil, errNoX265
		}
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errServerClosing
	}
	for {
		j, live := m.lookupLocked(id)
		if j == nil {
			break
		}
		m.mu.Unlock()
		if live {
			return existing(j, &req)
		}
		// A failed or idle job is still being removed: the id is free
		// once it is gone.
		if err := waitGone(ctx, j); err != nil {
			return nil, err
		}
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, errServerClosing
		}
	}
	err := m.admitLocked(ctx, req.Group, req.Download)
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}

	var (
		spec  hlsSpec
		input *os.File
	)
	// A player is waiting on the start of a job: the probe takes a slot of
	// the interactive pool, not one a library scan may be holding. A
	// downloader is not a player: its jobs take the ordinary pool, so
	// they never hold up a player's start.
	runProbe := m.s.runInteractive
	if req.Download {
		runProbe = m.s.runJob
	}
	err = runProbe(ctx, m.s.cfg.ProbeTimeout, func(ctx context.Context, dir string) error {
		f, _, err := m.s.openInput(req.Root, req.Path)
		if err != nil {
			return err
		}
		p, err := m.s.ffprobe(ctx, dir, f, mediaFormats)
		if err == nil {
			spec, err = hlsSpecFor(p, &req, m.s.decoders, m.s.gpu)
		}
		if err == nil && req.Kind == worker.HLSKindAudio && spec.encoder == "" {
			err = m.checkCopyCoverage(ctx, dir, f, p, &req, spec)
		}
		if t := spec.transcode; err == nil && t != nil && t.encode != nil && t.encode.Range == worker.HLSRangePQ {
			// Read once, at create: every run of the job writes the same
			// metadata, so every run's init segment is the same.
			t.encode.HDR, err = m.s.hdrMetadata(ctx, dir, f, req.Stream)
		}
		if err != nil {
			f.Close()
			return err
		}
		input = f
		return nil
	})
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(m.s.cfg.ScratchDir, "hls-")
	if err != nil {
		input.Close()
		return nil, &jobError{code: worker.CodeInternal, msg: "scratch dir unavailable", err: err}
	}
	jctx, cancel := context.WithCancel(context.Background())
	j := &hlsJob{
		m: m, id: id, req: req, spec: spec, input: input, dir: dir, ctx: jctx, cancel: cancel, gone: make(chan struct{}),
		changed: make(chan struct{}), segs: map[int]hlsSegment{}, waiting: map[int]int{}, lastReq: -1, lastUsed: time.Now(),
		emptyFrom: len(req.SegmentStartsMS),
	}
	m.mu.Lock()
	other, live := m.lookupLocked(id)
	for other != nil && !live && !m.closed {
		// Another job under this id failed or idled out while the probe
		// ran and is still being removed.
		m.mu.Unlock()
		if err := waitGone(ctx, other); err != nil {
			j.close()
			return nil, err
		}
		m.mu.Lock()
		other, live = m.lookupLocked(id)
	}
	switch {
	case m.closed:
		// The server closed while the probe ran: the manager has already
		// removed every job and will not remove this one.
		m.mu.Unlock()
		j.close()
		return nil, errServerClosing
	case other != nil:
		m.mu.Unlock()
		j.close()
		return existing(other, &req)
	}
	if err := m.admitLocked(ctx, req.Group, req.Download); err != nil {
		m.mu.Unlock()
		j.close()
		return nil, err
	}
	if other, _ := m.lookupLocked(id); other != nil {
		// Registered while admission waited for an evicted job.
		m.mu.Unlock()
		j.close()
		return existing(other, &req)
	}
	m.jobs[id] = j
	if j.encode() {
		j.counted = true
		m.encodeJobs.Add(1)
	}
	m.mu.Unlock()
	return jobInfo(id, &req), nil
}

// checkCopyCoverage refuses a copied audio rendition in which a whole
// planned segment at the start or the end would hold no audio. Such a
// segment can only be an empty fragment, and AVFoundation refuses to play
// a rendition with one (CoreMedia -16042/-16171 at load, or a failure once
// playback reaches it), whereas a converted rendition is filled with
// silence. The first packet comes from the probe run the job itself uses;
// the end from the stream's duration (MP4) or DURATION tag (Matroska), and
// is not checked when the file gives neither. A gap inside the stream is
// not found here: it is served as empty fragments (see the package notes).
func (m *hlsManager) checkCopyCoverage(ctx context.Context, dir string, f *os.File, p *ffProbe, req *worker.HLSJobRequest, spec hlsSpec) error {
	starts := req.SegmentStartsMS
	j := &hlsJob{m: m, req: *req, spec: spec, input: f}
	o := j.runOptions(0)
	o.EmptySegments = false
	pctx, cancel := context.WithTimeout(ctx, hlsFirstPacketTimeout)
	defer cancel()
	res, err := run(pctx, m.s.cfg.FFmpegPath, hlsFirstPacketArgs(o), runOpts{Dir: dir, Input: f})
	if err != nil {
		return m.s.childError(pctx, "ffmpeg", res, err)
	}
	refuse := &jobError{code: worker.CodeUnsupported, msg: "the audio stream does not cover the video, so a copied rendition would have segments without audio; use a converting mode"}
	p0, err := parseFirstPacket(res.Stdout)
	switch {
	case errors.Is(err, errNoPacket):
		return &jobError{code: worker.CodeUnsupported, msg: "the audio stream has no packets"}
	case err != nil:
		return &jobError{code: worker.CodeFailed, msg: "ffmpeg produced no packet", err: err}
	case len(starts) > 1 && p0 >= starts[1]*1000:
		return refuse
	}
	if end, ok := streamEndUS(p, req.Stream); ok && end-spec.startUS <= starts[len(starts)-1]*1000 {
		return refuse
	}
	return nil
}

// streamEndUS returns where stream idx ends on the file's timeline.
func streamEndUS(p *ffProbe, idx int) (int64, bool) {
	for i := range p.Streams {
		st := &p.Streams[i]
		if st.Index.str() == "" || st.Index.int() != int64(idx) {
			continue
		}
		if d, ok := st.Duration.micros(); ok && d > 0 {
			start, _ := st.StartTime.micros()
			return start + d, true
		}
		return parseClockUS(st.Tags.get("DURATION"))
	}
	return 0, false
}

// parseClockUS reads Matroska's "HH:MM:SS.fffffffff" in microseconds.
func parseClockUS(v string) (int64, bool) {
	hms := strings.Split(v, ":")
	if len(hms) != 3 {
		return 0, false
	}
	h, e1 := strconv.ParseInt(hms[0], 10, 64)
	mi, e2 := strconv.ParseInt(hms[1], 10, 64)
	sec, e3 := strconv.ParseFloat(hms[2], 64)
	if e1 != nil || e2 != nil || e3 != nil || h < 0 || h > 1000 || mi < 0 || mi > 59 || sec < 0 || sec >= 60 || math.IsNaN(sec) {
		return 0, false
	}
	us := (h*3600+mi*60)*1_000_000 + int64(math.Round(sec*1e6))
	return us, us > 0
}

// hlsSpecFor checks the requested stream against the probe and derives
// what the runs do. decoders is the server's decoder table
// (buildDecoderTable); g says which GPU paths the worker has.
func hlsSpecFor(p *ffProbe, req *worker.HLSJobRequest, decoders map[string]string, g *gpu) (hlsSpec, error) {
	sp := hlsSpec{formats: mediaFormats}
	if us, ok := p.Format.StartTime.micros(); ok {
		sp.startUS = us
	}
	if us, ok := p.Format.Duration.micros(); ok && us > 0 {
		sp.endUS = us
	}
	if d := p.Format.Duration.ms(); d > 0 && req.SegmentStartsMS[len(req.SegmentStartsMS)-1] >= d {
		return sp, badRequest("a segment starts after the end of the file")
	}
	var st *ffStream
	for i := range p.Streams {
		if p.Streams[i].Index.int() == int64(req.Stream) && p.Streams[i].Index.str() != "" {
			st = &p.Streams[i]
			break
		}
	}
	unsupported := func(msg string) error { return &jobError{code: worker.CodeUnsupported, msg: msg} }
	if st == nil {
		return sp, &jobError{code: worker.CodeNotFound, msg: "no such stream"}
	}
	switch req.Kind {
	case worker.HLSKindVideo:
		if st.CodecType.str() != "video" || st.Disposition.get("attached_pic") == "1" {
			return sp, badRequest("stream is not a video stream")
		}
		v := videoStream(*st)
		sp.video = true
		sp.frameUS = 100_000
		if v.FrameRate > 1 {
			sp.frameUS = int64(1e6/v.FrameRate) + 1
		}
		if t := req.Video; t != nil {
			dec, ok := decoders[v.Codec]
			if !ok {
				return sp, unsupported("this worker's ffmpeg cannot decode the video codec")
			}
			bufSize := worker.TranscodeBufSize(t.BitRate)
			sp.transcode = &transcodeSpec{
				decoder:     dec,
				rotation:    v.Rotation,
				deinterlace: t.Deinterlace,
				matrix:      outputMatrix(v.ColorSpace, v.Width, v.Height),
				width:       t.Width,
				height:      t.Height,
				bitRate:     t.BitRate,
				maxRate:     t.MaxRate,
				bufSize:     bufSize,
				level:       pickH264Level(t.Width, t.Height, v.FrameRate, t.MaxRate, bufSize),
			}
			if t.Mode == worker.HLSVideoHEVC {
				tc := sp.transcode
				switch {
				case v.HDR == worker.HDRDolbyVision && v.DVProfile == 5:
					return sp, unsupported("Dolby Vision profile 5 has no HDR10 or HLG base layer to encode")
				case sourceRange(v.ColorTransfer) != t.Range:
					return sp, unsupported("the requested range is not the source's")
				}
				tc.bufSize = worker.EncodeBufSize(t.MaxRate)
				tc.level = pickHEVCLevel(t.Width, t.Height, v.FrameRate, t.MaxRate, tc.bufSize)
				tc.encode = &encodeOptions{CRF: t.CRF, Range: t.Range}
				tc.preset = t.Preset
				break
			}
			if worker.IsHardwareEncoder(t.Encoder) {
				tc := sp.transcode
				tc.hw = t.Encoder
				tc.hwDecoder, tc.hwDecode = hwDecodeSuits(t.Encoder, v.Codec, v.PixFmt, st.ColorRange.str(), v.Rotation, t.Deinterlace, g.av1)
				tc.hwDecode = tc.hwDecode && g.decodes(t.Encoder)
				tc.source = nvdecKey{codec: v.Codec, pixFmt: v.PixFmt, width: v.Width, height: v.Height}
			}
			break
		}
		if !hlsVideoCodecs[v.Codec] {
			return sp, unsupported("video codec cannot be copied to HLS")
		}
		sp.unpack = v.Codec == "mpeg4"
		if v.Codec == "hevc" && req.TagHVC1 {
			sp.tag = "hvc1"
			if v.DVProfile == 5 {
				// Profile 5 has no backward-compatible base layer; its
				// sample entry is dvh1.
				sp.tag = "dvh1"
			}
		}
		// The MP4 muxer writes Dolby Vision configuration boxes only as
		// an unofficial extension.
		sp.unofficial = v.DVProfile > 0
	case worker.HLSKindAudio:
		if st.CodecType.str() != "audio" {
			return sp, badRequest("stream is not an audio stream")
		}
		a := audioStream(*st)
		mode := req.Audio.Mode
		if mode == worker.HLSAudioCopy {
			frame, ok := hlsAudioCopyFrame[a.Codec]
			if !ok {
				return sp, unsupported("audio codec cannot be copied to HLS")
			}
			rate := int64(a.SampleRate)
			if rate <= 0 || rate > 1<<20 {
				rate = hlsAudioRate
			}
			sp.frameUS = frame*1_000_000/rate + 1
			sp.timescale = uint32(rate)
			break
		}
		enc := audioEncoders[mode]
		sp.encoder = mode
		sp.channels = req.Audio.Channels
		if sp.channels == 0 {
			sp.channels = a.Channels
			if sp.channels <= 0 {
				sp.channels = 2
			}
			limit := 8
			if mode == worker.HLSAudioEAC3 {
				limit = 6
			}
			sp.channels = min(sp.channels, limit)
		}
		sp.rate = hlsAudioRate
		switch mode {
		case worker.HLSAudioFLAC:
			// Lossless: no bit rate, the source's sample rate and bit
			// depth (up to 96 kHz and 24 bits).
			sp.rate = flacRate(a.SampleRate)
			sp.sampleFmt = flacSampleFormat(int(st.BitsPerRawSample.int()), st.SampleFmt.str())
		case worker.HLSAudioAAC:
			sp.bitRate = req.Audio.BitRate
			if sp.bitRate == 0 {
				sp.bitRate = min(64_000*max(sp.channels, 2), 512_000)
			}
		default:
			sp.bitRate = req.Audio.BitRate
			if sp.bitRate == 0 {
				sp.bitRate = min(96_000*sp.channels+64_000, 1_536_000)
			}
		}
		sp.timescale = uint32(sp.rate)
		sp.primingUS = enc.priming * 1_000_000 / int64(sp.rate)
		sp.frameUS = enc.frame*1_000_000/int64(sp.rate) + 1
	}
	return sp, nil
}

// sourceRange is the encoded range a video stream's transfer function
// keeps (worker.HLSRange*).
func sourceRange(transfer string) string {
	switch transfer {
	case "smpte2084":
		return worker.HLSRangePQ
	case "arib-std-b67":
		return worker.HLSRangeHLG
	}
	return worker.HLSRangeSDR
}

// touch records a request on the job for the idle timer.
func (j *hlsJob) touch() {
	j.mu.Lock()
	j.lastUsed = time.Now()
	j.mu.Unlock()
}

// broadcastLocked wakes everyone waiting on the job's state.
func (j *hlsJob) broadcastLocked() {
	close(j.changed)
	j.changed = make(chan struct{})
}

// close stops the job's ffmpeg, removes its files and then drops it from
// the manager. A second caller waits until the first has finished.
func (j *hlsJob) close() {
	j.mu.Lock()
	if j.closed {
		j.mu.Unlock()
		if j.gone != nil {
			<-j.gone
		}
		return
	}
	r := j.beginCloseLocked()
	j.mu.Unlock()
	j.finishClose(r)
}

// beginCloseLocked marks the job closed, so it is no longer live and no
// run stores into it, releases its scratch accounting and wakes its
// waiters. It returns the newest run, which finishClose waits for. The
// caller holds j.mu and must call finishClose.
func (j *hlsJob) beginCloseLocked() *hlsRun {
	j.closed = true
	j.counter().Add(-j.bytes)
	j.bytes = 0
	if j.counted {
		j.counted = false
		j.m.encodeJobs.Add(-1)
		j.m.kickResumer()
	}
	// The files go with the directory; forgetting them here keeps a later
	// eviction from accounting them a second time.
	clear(j.segs)
	j.broadcastLocked()
	return j.run
}

// finishClose completes close: it stops the job's runs, removes its
// directory and only then drops the job from the manager and closes gone,
// so a job that can no longer be found has no files left.
func (j *hlsJob) finishClose(r *hlsRun) {
	j.cancel()
	if r != nil {
		// Runs are chained (each waits for the previous one to be
		// reaped), so the newest one being done means all are.
		<-r.done
	}
	j.input.Close()
	if err := os.RemoveAll(j.dir); err != nil {
		j.m.s.log.Error("removing hls job dir", "job", j.id, "error", logging.Pathless(err))
	}
	j.m.mu.Lock()
	if j.m.jobs[j.id] == j {
		delete(j.m.jobs, j.id)
	}
	j.m.mu.Unlock()
	if j.gone != nil {
		close(j.gone)
	}
}

// waitGone waits until job j is fully removed, or ctx ends.
func waitGone(ctx context.Context, j *hlsJob) error {
	select {
	case <-j.gone:
		return nil
	case <-ctx.Done():
		return &jobError{code: worker.CodeBusy, msg: "request cancelled", err: ctx.Err()}
	}
}

// covers reports whether the current run will produce segment n soon.
func (j *hlsJob) coversLocked(n int) bool {
	r := j.run
	return r != nil && !r.ended && n >= r.next && n <= r.next+hlsAhead && n < r.end
}

// servingOtherLocked reports whether the current run is about to
// produce a segment some request other than one for n is waiting on.
// Restarting it then would let concurrent requests for segments far apart
// (a player fetching ahead while seeking) cancel each other's runs for
// ever; the request for n waits its turn instead.
func (j *hlsJob) servingOtherLocked(n int) bool {
	for m, c := range j.waiting {
		if m != n && c > 0 && j.coversLocked(m) {
			return true
		}
	}
	return false
}

// startRunLocked replaces the current run (if any) with one starting at
// segment k. For a transcoding job the new run needs a transcode slot: the
// current run's, the job's spare, or a free one. Without one it starts
// nothing and reports false (the current run, if any, goes on).
func (j *hlsJob) startRunLocked(k int, initOnly bool) bool {
	var (
		slot  bool
		after chan struct{}
	)
	if j.spec.transcode != nil {
		switch r := j.run; {
		case r != nil && r.slot:
			// Taken over: the new run waits for this one to be reaped
			// anyway, so the processes never overlap.
			r.slot, slot = false, true
		case j.spare:
			j.spare, slot, after = false, true, j.spareAfter
			j.spareAfter = nil
		case j.m.tryPool(j.slotPool(), false):
			slot = true
		default:
			return false
		}
	}
	var prev chan struct{}
	if r := j.run; r != nil {
		r.ended = true
		r.cancel()
		prev = r.done
	}
	ctx, cancel := context.WithCancel(j.ctx)
	r := &hlsRun{
		start: k, first: k, next: k, began: time.Now(),
		end:      min(k+j.m.s.hlsWindow, len(j.req.SegmentStartsMS)),
		initOnly: initOnly,
		slot:     slot, after: after,
		cancel: cancel, done: make(chan struct{}),
	}
	if t := j.spec.transcode; t != nil && t.hw != "" {
		// The path is decided per run from the job and the source alone:
		// the GPU path when the source suits it, unless a GPU-path run of
		// this job, or of an earlier job of the same source, has already
		// failed before producing anything.
		r.hwDecode = t.hwDecode && !j.noNVDEC && !j.m.refusedByNVDEC(t.source)
	}
	j.run = r
	j.runs++
	go j.runLoop(ctx, r, prev)
	return true
}

// lookahead is how many segments past the last request the job produces.
// An encoded download job with a download cache has no such bound: its
// share of the cache bounds it (advanceLocked).
func (j *hlsJob) lookahead() int {
	if j.encode() && j.m.s.cfg.DownloadCacheBytes > 0 {
		return worker.MaxHLSSegments
	}
	if j.spec.transcode != nil {
		return min(j.m.s.cfg.HLSLookahead, hlsTranscodeLookahead)
	}
	return j.m.s.cfg.HLSLookahead
}

// gpu reports whether the job's runs take GPU transcode slots.
func (j *hlsJob) gpu() bool { return j.spec.transcode != nil && j.spec.transcode.hw != "" }

// encode reports whether the job is an encoded download's (HLSVideoHEVC).
func (j *hlsJob) encode() bool { return j.spec.transcode != nil && j.spec.transcode.encode != nil }

// counter is the scratch counter the job's stored segments count in: the
// download cache for an encoded download job, the total scratch else.
func (j *hlsJob) counter() *atomic.Int64 {
	if j.encode() {
		return &j.m.cache
	}
	return &j.m.total
}

// busy is the answer to a request that needs a run and gets no slot.
func (j *hlsJob) busy() error {
	switch {
	case j.encode():
		return errEncodeBusy
	case j.gpu():
		return errGPUTranscodeBusy
	}
	return errTranscodeBusy
}

// slotPool is a pool of transcode slots.
type slotPool int

const (
	poolSoftware slotPool = iota
	poolGPU
	// poolEncode: encoded download runs (MaxDownloadEncodes).
	poolEncode
)

// poolFor is the GPU or the software pool.
func poolFor(gpu bool) slotPool {
	if gpu {
		return poolGPU
	}
	return poolSoftware
}

// slotPool is the pool the job's runs take slots of.
func (j *hlsJob) slotPool() slotPool {
	switch {
	case j.encode():
		return poolEncode
	case j.gpu():
		return poolGPU
	}
	return poolSoftware
}

// counterOf is the counter and the cap of a pool.
func (m *hlsManager) counterOf(p slotPool) (*atomic.Int32, int) {
	switch p {
	case poolEncode:
		return &m.encodes, m.s.cfg.MaxDownloadEncodes
	case poolGPU:
		return &m.gpuTranscodes, m.s.cfg.MaxGPUTranscodes
	}
	return &m.transcodes, m.s.cfg.MaxTranscodes
}

// trySlot takes a free software transcode slot.
func (m *hlsManager) trySlot() bool { return m.trySlotFor(false) }

// releaseSlot gives a software transcode slot back.
func (m *hlsManager) releaseSlot() { m.releaseSlotFor(false) }

// trySlotFor takes a free slot of the GPU or the software pool.
func (m *hlsManager) trySlotFor(gpu bool) bool { return m.tryPool(poolFor(gpu), false) }

// releaseSlotFor gives a slot of the GPU or the software pool back.
func (m *hlsManager) releaseSlotFor(gpu bool) { m.releasePool(poolFor(gpu)) }

// tryPool takes a free slot of pool p. A free encode slot goes to the
// request first in line (head, see waitEncodeSlot) while any waits: a run
// that would start without a request, or a request that came later, gets
// none.
func (m *hlsManager) tryPool(p slotPool, head bool) bool {
	if p == poolEncode && !head && m.encodeWaiting() {
		return false
	}
	c, limit := m.counterOf(p)
	for {
		n := c.Load()
		if int(n) >= limit {
			return false
		}
		if c.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// releasePool gives a slot of pool p back; an encode slot is offered to
// the request first in line, else to the resumer.
func (m *hlsManager) releasePool(p slotPool) {
	c, _ := m.counterOf(p)
	c.Add(-1)
	if p == poolEncode {
		m.wakeEncodeHead()
		m.kickResumer()
	}
}

// releasePoolAfter gives back a slot of the pool taken over from a stopped
// run (after is its done channel, nil for a free slot) once that run is
// reaped: until then its encoder still runs, and freeing the slot earlier
// would let one more than the pool's cap run.
func (m *hlsManager) releasePoolAfter(p slotPool, after chan struct{}) {
	if after == nil {
		m.releasePool(p)
		return
	}
	select {
	case <-after:
		m.releasePool(p)
	default:
		go func() {
			<-after
			m.releasePool(p)
		}()
	}
}

// takeSlot gets a transcode slot for job j when trySlot found none free:
// it stops a run of another transcoding job of j's group on which no
// request is waiting and takes over that run's slot. It returns the
// stopped run's done channel, which j's next run waits for, and whether it
// got a slot. The caller holds no job lock.
func (m *hlsManager) takeSlot(j *hlsJob) (after chan struct{}, ok bool) {
	if m.trySlotFor(j.gpu()) {
		return nil, true
	}
	if j.req.Group == "" {
		return nil, false
	}
	m.mu.Lock()
	var others []*hlsJob
	for _, o := range m.jobs {
		// Only a run of the same pool: a GPU slot is never taken for a
		// software run, nor the other way round.
		if o != j && o.req.Group == j.req.Group && o.spec.transcode != nil && o.slotPool() == j.slotPool() {
			others = append(others, o)
		}
	}
	m.mu.Unlock()
	for _, o := range others {
		o.mu.Lock()
		r := o.run
		if r != nil && r.slot && o.active == 0 && !o.closed {
			r.slot = false
			r.ended = true
			r.cancel()
			o.broadcastLocked()
			o.mu.Unlock()
			m.s.log.Info("hls transcode stopped for another rendition of its group", "job", o.id, "for", j.id)
			return r.done, true
		}
		o.mu.Unlock()
	}
	return nil, false
}

// slotForLocked is called by a request on transcoding job j that needs a
// run started when startRunLocked found no slot. It drops j.mu, takes a
// slot as takeSlot does and keeps it as the job's spare, and takes j.mu
// again; the caller then re-evaluates its state. False means none could be
// had: the request is answered busy.
func (j *hlsJob) slotForLocked(ctx context.Context, wait time.Duration) bool {
	j.mu.Unlock()
	var (
		after chan struct{}
		ok    bool
	)
	if j.encode() {
		// An encoded download's request waits in line for a slot instead
		// of being told busy: the downloader asks again only after a
		// while, and requests that wait their turn share the pool fairly.
		ok = j.m.waitEncodeSlot(ctx, wait)
	} else {
		after, ok = j.m.takeSlot(j)
	}
	j.mu.Lock()
	if !ok {
		return false
	}
	if j.spare || j.closed {
		// Another request got one meanwhile, or the job is gone (which
		// the caller finds when it looks again).
		j.m.releasePoolAfter(j.slotPool(), after)
		return true
	}
	j.spare, j.spareAfter = true, after
	return true
}

// dropSpareLocked gives back a spare slot that no run took.
func (j *hlsJob) dropSpareLocked() {
	if j.spare {
		after := j.spareAfter
		j.spare, j.spareAfter = false, nil
		j.m.releasePoolAfter(j.slotPool(), after)
	}
}

// dropLocked removes stored segments the player is unlikely to ask for:
// well behind n, or far ahead of it (left over from before a seek back).
func (j *hlsJob) dropLocked(n int) {
	for i, sg := range j.segs {
		if j.outsideLocked(i, n) {
			j.removeSegLocked(i, sg)
		}
	}
}

// outsideLocked reports whether segment i is outside the window kept
// around request n (dropLocked's rule).
func (j *hlsJob) outsideLocked(i, n int) bool {
	behind := hlsKeepBehind
	if j.req.Download {
		behind = hlsDownloadKeepBehind
	}
	return i < n-behind || i > n+j.lookahead()+hlsAhead
}

// removeSegLocked forgets stored segment i.
func (j *hlsJob) removeSegLocked(i int, sg hlsSegment) {
	if sg.path != "" {
		os.Remove(sg.path)
	}
	j.addBytesLocked(-(sg.size + sg.off))
	delete(j.segs, i)
}

// addBytesLocked accounts d bytes of stored segments to the job and to the
// worker's total (or its download cache).
func (j *hlsJob) addBytesLocked(d int64) {
	j.bytes += d
	j.counter().Add(d)
}

// storeLocked keeps sg as segment i unless one is already stored.
func (j *hlsJob) storeLocked(i int, sg hlsSegment) bool {
	if _, ok := j.segs[i]; ok {
		return false
	}
	j.segs[i] = sg
	j.addBytesLocked(sg.off + sg.size)
	j.maxSeg = max(j.maxSeg, sg.off+sg.size)
	return true
}

// timescaleLocked is the track timescale for fragments the worker builds:
// the init segment's when there is one, else the muxer's known choice.
func (j *hlsJob) timescaleLocked() (trackID, timescale uint32) {
	if j.init != nil {
		if id, ts, ok := initTrack(j.init); ok {
			return id, ts
		}
	}
	// The MP4 muxer numbers its one track 1.
	return 1, j.spec.timescale
}

// emptySegmentLocked builds segment n of an audio job as a fragment without
// samples at its planned start.
func (j *hlsJob) emptySegmentLocked(n int) hlsSegment {
	id, ts := j.timescaleLocked()
	tfdt := uint64(j.req.SegmentStartsMS[n]) * uint64(ts) / 1000
	b := emptyFragment(uint32(n+1), id, tfdt)
	return hlsSegment{data: b, size: int64(len(b))}
}

// markEmptyFromLocked records that segments from n on hold no audio, and
// drops what a run may have stored there.
func (j *hlsJob) markEmptyFromLocked(n int) {
	if n >= j.emptyFrom {
		return
	}
	j.emptyFrom = n
	for i, sg := range j.segs {
		if i >= n {
			j.removeSegLocked(i, sg)
		}
	}
}

// refillLocked starts the next run right away when a request for segment
// n was served from a ready segment, no run is producing, fewer than
// hlsRefill produced segments lie ahead of n and the plan has more, so that
// a player fetching in order never waits for a run's cold start. Paused
// lookahead (a scratch cap reached) stays paused.
func (j *hlsJob) refillLocked(n int) {
	if r := j.run; r != nil && !r.ended {
		return
	}
	limit := min(len(j.req.SegmentStartsMS), j.emptyFrom)
	next := n + 1
	for next < limit {
		if _, ok := j.segs[next]; !ok {
			break
		}
		next++
	}
	cfg := &j.m.s.cfg
	refill := min(hlsRefill, j.lookahead())
	if j.spec.transcode != nil {
		refill = hlsTranscodeRefill
	}
	if next >= limit || next-(n+1) >= refill ||
		j.bytes >= cfg.HLSScratchBytes || j.m.total.Load() >= cfg.HLSTotalScratchBytes {
		return
	}
	// A transcode refill never stops another job's run: it takes the slot
	// of this job's own ended run if that is not yet reaped (the new run
	// waits for it), the job's spare, or a free slot; without one the
	// request that needs the segment will start the run (or be told busy).
	j.startRunLocked(next, false)
}

// wait blocks until the init segment (n < 0) or segment n exists, starting
// or restarting a run as needed. For a segment it returns the opened file.
func (j *hlsJob) wait(ctx context.Context, n int) (init []byte, f *os.File, sg hlsSegment, err error) {
	j.mu.Lock()
	j.active++
	j.lastUsed = time.Now()
	if n >= 0 {
		j.lastReq = n
		j.dropLocked(n)
		j.waiting[n]++
	}
	j.mu.Unlock()
	if j.encode() {
		// A request moves the job's window and may have dropped segments
		// behind it: the cache may have room now.
		j.m.kickResumer()
	}
	defer func() {
		j.mu.Lock()
		if n >= 0 {
			if j.waiting[n]--; j.waiting[n] <= 0 {
				delete(j.waiting, n)
			}
			// A request deferring to this one may now restart the run.
			j.broadcastLocked()
		}
		j.dropSpareLocked()
		j.active--
		j.lastUsed = time.Now()
		j.mu.Unlock()
	}()
	timer := time.NewTimer(j.m.s.cfg.HLSSegmentWait)
	defer timer.Stop()
	begun := time.Now()
	missed := false
	for {
		j.mu.Lock()
		// The failure first: a failed job is closed right after it fails,
		// and the requests it woke must still learn why.
		switch {
		case j.failed != nil:
			err := j.failed
			j.mu.Unlock()
			return nil, nil, hlsSegment{}, err
		case j.closed:
			j.mu.Unlock()
			if err := waitGone(ctx, j); err != nil {
				return nil, nil, hlsSegment{}, err
			}
			return nil, nil, hlsSegment{}, errJobNotFound
		}
		if n < 0 && j.init != nil {
			init := j.init
			j.mu.Unlock()
			return init, nil, hlsSegment{}, nil
		}
		if n >= 0 {
			if sg, ok := j.segs[n]; ok {
				j.refillLocked(n)
				if sg.data != nil {
					j.mu.Unlock()
					return nil, nil, sg, nil
				}
				// Opened under the lock so that a concurrent drop cannot
				// remove the file first; once open it stays readable.
				f, err := os.Open(sg.path)
				j.mu.Unlock()
				if err != nil {
					return nil, nil, hlsSegment{}, &jobError{code: worker.CodeInternal, msg: "segment file unavailable", err: err}
				}
				return nil, f, sg, nil
			}
			if n >= j.emptyFrom {
				sg := j.emptySegmentLocked(n)
				j.mu.Unlock()
				return nil, nil, sg, nil
			}
		}
		if n >= 0 && !missed {
			missed = true
			j.misses++
		}
		switch {
		case n >= 0 && !j.coversLocked(n) && !j.servingOtherLocked(n):
			if !j.startRunLocked(n, false) {
				if !j.slotForLocked(ctx, j.m.s.cfg.HLSSegmentWait-time.Since(begun)) {
					j.mu.Unlock()
					return nil, nil, hlsSegment{}, j.busy()
				}
				j.mu.Unlock()
				continue
			}
		case n < 0 && j.spec.transcode != nil && (j.run == nil || j.run.ended):
			// The init alone: a one-frame run, which takes a free slot (or
			// the job's own) and never stops another job's run, so a
			// player fetching the init of a variant it may switch to
			// disturbs neither the variant it plays nor where this job's
			// next run starts. Without a slot it waits a little, then is
			// told busy.
			//
			// Not for an encoded download: its init comes from a real run,
			// at the segment the downloader is at (its next request is for
			// a segment anyway), so the init a downloader keeps for a
			// month is always one written alongside segments, never a
			// one-frame encode's (libx265 gives a lone frame a garbage
			// decoding time; see canonicalTranscodeInit).
			k, initOnly := 0, true
			if j.encode() {
				k, initOnly = max(j.lastReq, 0), false
			}
			if !j.startRunLocked(k, initOnly) {
				if j.encode() {
					// In line, like a segment request.
					if !j.slotForLocked(ctx, j.m.s.cfg.HLSSegmentWait-time.Since(begun)) {
						j.mu.Unlock()
						return nil, nil, hlsSegment{}, j.busy()
					}
					j.mu.Unlock()
					continue
				}
				j.mu.Unlock()
				if time.Since(begun) >= hlsInitSlotWait {
					return nil, nil, hlsSegment{}, j.busy()
				}
				select {
				case <-time.After(hlsInitSlotPoll):
				case <-ctx.Done():
					return nil, nil, hlsSegment{}, &jobError{code: worker.CodeBusy, msg: "request cancelled", err: ctx.Err()}
				}
				continue
			}
		case n < 0 && (j.run == nil || j.run.ended):
			k, initOnly := max(j.lastReq, 0), false
			if k >= j.emptyFrom {
				// No audio from there on, so no run there writes an init
				// segment: take it from the first audio of the file.
				if j.emptyFrom == 0 {
					j.mu.Unlock()
					return nil, nil, hlsSegment{}, &jobError{code: worker.CodeUnsupported, msg: "the audio stream has no packets"}
				}
				k, initOnly = 0, true
			}
			if !j.startRunLocked(k, initOnly) {
				if !j.slotForLocked(ctx, j.m.s.cfg.HLSSegmentWait-time.Since(begun)) {
					j.mu.Unlock()
					return nil, nil, hlsSegment{}, j.busy()
				}
				j.mu.Unlock()
				continue
			}
		}
		ch := j.changed
		j.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, nil, hlsSegment{}, &jobError{code: worker.CodeBusy, msg: "request cancelled", err: ctx.Err()}
		case <-timer.C:
			if j.encode() {
				// An encode is slow by nature (a 4K segment can take
				// minutes): the segment is on its way, the worker is up,
				// and the downloader is held and asks again, so busy, not
				// a verdict.
				return nil, nil, hlsSegment{}, errEncodeStillRunning
			}
			return nil, nil, hlsSegment{}, &jobError{code: worker.CodeTimeout, msg: "segment not ready in time"}
		}
	}
}

// runLoop runs one run to its end. On a failure it records the failure on
// the job, which wakes the requests waiting on it, and removes the job.
func (j *hlsJob) runLoop(ctx context.Context, r *hlsRun, prev chan struct{}) {
	defer close(r.done)
	defer r.cancel()
	if prev != nil {
		// One child at a time per input: the previous one must be reaped
		// before this one shares the descriptor.
		<-prev
	}
	if r.after != nil {
		// The run whose transcode slot this one took must be gone first.
		<-r.after
	}
	var err error
	if j.encode() {
		err = j.produceEncode(ctx, r, j.produce)
	} else {
		err = j.produce(ctx, r)
	}
	nvencFailed := err != nil && ctx.Err() == nil && j.gpu()
	if nvencFailed && r.hwDecode && !r.produced {
		// A GPU-path run that failed before its first file: NVDEC may not
		// take this stream (a codec profile, a size or a depth the
		// hardware lacks). The run is retried once, at once and with its
		// slot, on the hybrid path, which every later run of the job takes
		// too; its encoder options, and so its init segment, are the same.
		j.mu.Lock()
		retry := !j.closed && j.failed == nil
		if retry {
			j.noNVDEC, r.hwDecode = true, false
		}
		j.mu.Unlock()
		if retry {
			j.m.s.log.Warn("hls GPU decode failed, retrying with software decoding", append([]any{"job", j.id, "segment", r.start}, failAttrs(err)...)...)
			j.m.s.gpu.runFailed()
			err = j.produce(ctx, r)
			nvencFailed = err != nil && ctx.Err() == nil
			if r.produced {
				// Software decoding worked where NVDEC did not: the
				// source, not the GPU, was the problem.
				j.m.rememberNVDECRefusal(j.spec.transcode.source)
			}
		}
	}
	j.mu.Lock()
	if r.slot {
		r.slot = false
		j.m.releasePool(j.slotPool())
	}
	r.ended = true
	failed := err != nil && ctx.Err() == nil && !j.closed && j.failed == nil
	if failed {
		je := asJobError(err)
		j.failed = je
		j.m.s.log.Warn("hls job failed, removed", append([]any{"job", j.id, "root", j.req.Root, "segment", r.next}, failAttrs(err)...)...)
	}
	j.broadcastLocked()
	j.mu.Unlock()
	if nvencFailed {
		// The GPU may be gone: check it (outside every lock, after the
		// slot is back).
		j.m.s.gpu.runFailed()
	}
	if failed {
		// close waits for this run to be done, so it cannot run here.
		go j.m.removeFailed(j)
	}
}

// runOptions builds the input options of a run starting at segment k. The
// cuts, and whether a throw-away file comes first, follow from the probe.
func (j *hlsJob) runOptions(k int) hlsOptions {
	sp := j.spec
	o := hlsOptions{
		Input:          inputURL,
		Formats:        sp.formats,
		Threads:        j.m.s.threads,
		Stream:         j.req.Stream,
		OffsetUS:       -sp.startUS,
		Video:          sp.video,
		VideoTag:       sp.tag,
		UnpackBFrames:  sp.unpack,
		Unofficial:     sp.unofficial,
		AudioEncoder:   sp.encoder,
		AudioChannels:  sp.channels,
		AudioBitRate:   sp.bitRate,
		AudioRate:      sp.rate,
		AudioSampleFmt: sp.sampleFmt,
		DeltaUS:        1,
	}
	startUS := j.req.SegmentStartsMS[k] * 1000
	var seekUS int64 // protocol timeline
	switch {
	case k == 0:
	case sp.video:
		// Keyframe times are whole milliseconds rounded down, so the
		// keyframe lies in [start, start+1ms): seeking to just below the
		// next millisecond lands on it.
		seekUS = startUS + 999
	default:
		seekUS = startUS - hlsPreroll
	}
	if seekUS > 0 {
		o.Seek, o.SeekUS = true, sp.startUS+seekUS
	}
	if sp.video {
		// A keyframe planned at t (rounded down) is in [t, t+1ms).
		o.DeltaUS = 1000
	}
	if sp.encoder != "" {
		o.TrimUS = sp.startUS + max(seekUS, sp.primingUS)
		if sp.endUS > 0 {
			o.FillEndUS = sp.startUS + sp.endUS
		}
	}
	o.EmptySegments = !sp.video
	return o
}

// transcodeOptions builds the vector inputs of transcoding run r.
func (j *hlsJob) transcodeOptions(r *hlsRun) transcodeOptions {
	sp, t := j.spec, j.spec.transcode
	starts := j.req.SegmentStartsMS
	k := r.start
	o := transcodeOptions{
		Input:       inputURL,
		Formats:     sp.formats,
		Threads:     j.m.s.runThreads(),
		Stream:      j.req.Stream,
		OffsetUS:    -sp.startUS,
		Decoder:     t.decoder,
		Rotation:    t.rotation,
		Deinterlace: t.deinterlace,
		Matrix:      t.matrix,
		Width:       t.width,
		Height:      t.height,
		BitRate:     t.bitRate,
		MaxRate:     t.maxRate,
		BufSize:     t.bufSize,
		Preset:      j.m.s.cfg.X264Preset,
		Level:       t.level,
		StartNumber: k + 1,
	}
	if t.hw != "" {
		o.HW = t.hw
		if t.hw == worker.HLSEncoderNVENC {
			o.Preset = j.m.s.cfg.NVENCPreset
		}
		if c := j.m.s.gpu.current(); c != nil && c.b.encoder == t.hw {
			o.VAAPIDevice, o.LowPower = c.device, c.lowPower
		}
		if r.hwDecode {
			o.HWDecode, o.Decoder = true, t.hwDecoder
			if hwDecodeOnGPUFilters[t.hw] {
				// The GPU decodes and filters: one CPU thread feeds
				// it, and the filters need none of their own.
				o.Threads = 1
			}
		}
	}
	if t.encode != nil {
		e := *t.encode
		o.Encode, o.Preset = &e, t.preset
	}
	if r.initOnly {
		// One frame from the start of the file is enough for the init
		// segment, which no frame's content reaches.
		o.StartNumber, o.Frames = 1, 1
		return o
	}
	if k > 0 {
		o.TrimStartUS = starts[k] * 1000
		if seek := o.TrimStartUS - transcodePreroll; seek > 0 {
			o.Seek, o.SeekUS = true, sp.startUS+seek
		}
	}
	if r.end < len(starts) {
		o.TrimEndUS = starts[r.end] * 1000
	}
	for i := k + 1; i < r.end; i++ {
		o.KeyframesUS = append(o.KeyframesUS, starts[i]*1000)
	}
	return o
}

// produce runs ffmpeg for r until it is stopped, finishes or fails.
func (j *hlsJob) produce(ctx context.Context, r *hlsRun) error {
	s := j.m.s
	dir, err := os.MkdirTemp(j.dir, "run-")
	if err != nil {
		return &jobError{code: worker.CodeInternal, msg: "scratch dir unavailable", err: err}
	}
	defer os.RemoveAll(dir)

	if j.spec.transcode != nil {
		// No probe: the run's first file is segment r.start, and each
		// file's start is read from its own fragment.
		var env []string
		if j.gpu() {
			env = s.cfg.GPUEnv
		}
		p, err := startEnv(ctx, s.cfg.FFmpegPath, transcodeArgs(j.transcodeOptions(r)), dir, j.input, env)
		if err != nil {
			return &jobError{code: worker.CodeInternal, msg: "ffmpeg could not be run", err: err}
		}
		defer p.stop()
		if j.encode() {
			// Download encodes yield the CPU to live transcodes, which a
			// player is waiting on in real time.
			if err := lowerGroupPriority(p.cmd.Process.Pid, encodeNice); err != nil {
				s.log.Warn("hls encode priority not lowered", "job", j.id, "error", err)
			}
		}
		return j.supervise(ctx, r, p, dir)
	}

	k := r.start
	starts := j.req.SegmentStartsMS
	o := j.runOptions(k)
	p0, err := j.firstPacket(ctx, dir, o)
	if errors.Is(err, errNoPacket) && !j.spec.video {
		// The audio has ended before this segment: nothing from here on
		// holds any.
		j.mu.Lock()
		j.markEmptyFromLocked(k)
		j.mu.Unlock()
		return nil
	}
	if err != nil {
		return err
	}
	// A run whose first packet lies before its first segment writes a
	// throw-away file first. That is how an audio run discards its
	// preroll, and at the start of the file the packets before zero
	// (AAC priming, which MP4 fragments cannot place before zero). A video
	// run at the start of the file keeps whatever comes first: its first
	// cut can only be a keyframe.
	first := k
	planned := starts[k] * 1000
	switch {
	case p0 < planned-hlsEarly && (k > 0 || !j.spec.video):
		first = k - 1
	case j.spec.video && k > 0 && p0 > planned+j.spec.frameUS:
		return &jobError{code: worker.CodeFailed, msg: "stream has no data at the segment start"}
	case !j.spec.video && p0 > planned+j.spec.frameUS:
		// The audio starts later or has a gap here: the segments before
		// the one holding the first packet have none, and the run starts
		// at that one.
		m := k
		for m+1 < len(starts) && starts[m+1]*1000 <= p0+hlsEarly {
			m++
		}
		if !j.skipEmpty(r, k, m) {
			return nil
		}
		first = m
	}
	cutTo := len(starts)
	if r.end < len(starts) {
		cutTo = r.end + 1 // the file after the window marks its end
	}
	// File i (numbered from first) begins at the cut for segment i, so a
	// throw-away first file ends at the cut for segment k.
	var cuts []int64
	for i := first + 1; i < cutTo; i++ {
		cuts = append(cuts, starts[i]*1000-p0)
	}
	// Files are numbered from 1 (segment i is file i+1), so that a
	// throw-away file before segment 0 has a number too.
	o.CutsUS, o.StartNumber = cuts, first+1
	j.mu.Lock()
	r.first, r.p0 = first, p0
	j.mu.Unlock()

	p, err := start(ctx, s.cfg.FFmpegPath, hlsArgs(o), dir, j.input)
	if err != nil {
		return &jobError{code: worker.CodeInternal, msg: "ffmpeg could not be run", err: err}
	}
	defer p.stop()
	return j.supervise(ctx, r, p, dir)
}

// skipEmpty stores segments [k, m) of run r, which hold no audio, as
// fragments without samples and moves the run to start at m. It reports
// whether the run should go on producing from m: not when m lies beyond
// the lookahead and nobody waits for it, nor when the job is closed.
func (j *hlsJob) skipEmpty(r *hlsRun, k, m int) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return false
	}
	for i := k; i < m; i++ {
		j.storeLocked(i, j.emptySegmentLocked(i))
	}
	r.start, r.first, r.next = m, m, m
	r.end = min(m+j.m.s.hlsWindow, len(j.req.SegmentStartsMS))
	goOn := m <= j.lastReq+j.lookahead() || j.waitedFromLocked(m) || (r.initOnly && j.init == nil)
	if !goOn {
		r.ended = true
	}
	j.broadcastLocked()
	return goOn
}

// waitedFromLocked reports whether a request waits for segment n or a later
// one.
func (j *hlsJob) waitedFromLocked(n int) bool {
	for i, c := range j.waiting {
		if i >= n && c > 0 {
			return true
		}
	}
	return false
}

// firstPacket runs the probe that prints the run's first output packet and
// returns its time on the protocol timeline.
func (j *hlsJob) firstPacket(ctx context.Context, dir string, o hlsOptions) (int64, error) {
	s := j.m.s
	ctx, cancel := context.WithTimeout(ctx, hlsFirstPacketTimeout)
	defer cancel()
	res, err := run(ctx, s.cfg.FFmpegPath, hlsFirstPacketArgs(o), runOpts{Dir: dir, Input: j.input})
	if err != nil {
		return 0, s.childError(ctx, "ffmpeg", res, err)
	}
	us, err := parseFirstPacket(res.Stdout)
	if err != nil {
		return 0, &jobError{code: worker.CodeFailed, msg: "ffmpeg produced no packet", err: err}
	}
	return us, nil
}

// errNoPacket: the first-packet probe ran to the end of the input without
// a packet of the stream after the seek.
var errNoPacket = errors.New("no packet")

// parseFirstPacket reads the first packet's presentation time from
// framecrc output, in microseconds.
func parseFirstPacket(out []byte) (int64, error) {
	var num, den int64
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if tb, ok := strings.CutPrefix(line, "#tb 0:"); ok {
			n, d, ok := strings.Cut(strings.TrimSpace(tb), "/")
			if !ok {
				return 0, errors.New("bad time base")
			}
			num, _ = strconv.ParseInt(n, 10, 64)
			den, _ = strconv.ParseInt(d, 10, 64)
			continue
		}
		if line == "" || line[0] == '#' {
			continue
		}
		f := strings.Split(line, ",")
		if len(f) < 3 {
			return 0, errors.New("bad packet line")
		}
		if num <= 0 || den <= 0 || num > 1<<31 || den > 1<<31 {
			return 0, errors.New("no time base")
		}
		ts, err := strconv.ParseInt(strings.TrimSpace(f[2]), 10, 64)
		if err != nil || ts == -1<<63 {
			// No presentation time: fall back to the decoding time.
			ts, err = strconv.ParseInt(strings.TrimSpace(f[1]), 10, 64)
			if err != nil || ts == -1<<63 {
				return 0, errors.New("packet has no timestamp")
			}
		}
		return rescaleMicros(ts, num, den), nil
	}
	return 0, errNoPacket
}

// rescaleMicros converts ts in units of num/den seconds to microseconds,
// rounding to nearest, without overflow.
func rescaleMicros(ts, num, den int64) int64 {
	v := new(big.Int).Mul(big.NewInt(ts), big.NewInt(num*1_000_000))
	d := big.NewInt(den)
	half := new(big.Int).Quo(d, big.NewInt(2))
	if v.Sign() < 0 {
		v.Sub(v, half)
	} else {
		v.Add(v, half)
	}
	v.Quo(v, d)
	if !v.IsInt64() {
		return 0
	}
	return v.Int64()
}

// listEntry is one line of the segment muxer's CSV list.
type listEntry struct {
	idx     int
	startUS int64
}

// readSegmentList returns the complete entries of the list at path.
func readSegmentList(path string) ([]listEntry, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []listEntry
	for len(b) > 0 {
		nl := bytes.IndexByte(b, '\n')
		if nl < 0 {
			break // a line still being written
		}
		line := strings.TrimSpace(string(b[:nl]))
		b = b[nl+1:]
		if line == "" {
			continue
		}
		f := strings.Split(line, ",")
		if len(f) < 3 {
			return nil, fmt.Errorf("bad segment list line %q", truncUTF8(line, 80))
		}
		name := strings.TrimPrefix(f[0], "file:")
		num, ok := strings.CutPrefix(name, "seg-")
		num, ok2 := strings.CutSuffix(num, ".m4s")
		idx, err := strconv.Atoi(num)
		if !ok || !ok2 || err != nil || idx < 0 {
			return nil, fmt.Errorf("bad segment list name %q", truncUTF8(name, 80))
		}
		us, ok := flex(f[1]).micros()
		if !ok {
			return nil, fmt.Errorf("bad segment list time %q", truncUTF8(f[1], 40))
		}
		// File numbers are segment numbers plus one.
		out = append(out, listEntry{idx: idx - 1, startUS: us})
	}
	return out, nil
}

// segName is the file a run writes segment i to (see produce).
func segName(dir string, i int) string { return filepath.Join(dir, "seg-"+itoa(i+1)+".m4s") }

// supervise follows a run's output until the run is stopped, finishes or
// fails.
func (j *hlsJob) supervise(ctx context.Context, r *hlsRun, p *proc, dir string) error {
	s := j.m.s
	listPath := filepath.Join(dir, "segments.csv")
	seen := 0
	var pending []listEntry
	lastProgress := time.Now()
	poll := hlsPoll
	if j.spec.transcode != nil {
		poll = hlsTranscodePoll
	}
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for {
		exited := false
		select {
		case <-p.done:
			exited = true
		case <-tick.C:
		}
		if ctx.Err() != nil {
			return nil
		}
		entries, err := readSegmentList(listPath)
		if err != nil {
			return &jobError{code: worker.CodeFailed, msg: "unreadable segment list", err: err}
		}
		if len(entries) > seen {
			pending = append(pending, entries[seen:]...)
			seen = len(entries)
		}
		for len(pending) > 0 {
			e := pending[0]
			// The list line may be written before the file is closed. A
			// file is complete once the muxer has moved on to the next
			// one, or once the process has exited successfully. A process
			// that exited with an error or a signal never completes the
			// file it had open: ffmpeg stopped by SIGTERM (or SIGINT)
			// flushes and lists that file, cut short, before it exits.
			if !exited || p.err != nil {
				if _, err := os.Lstat(segName(dir, e.idx+1)); err != nil {
					break
				}
			}
			pending = pending[1:]
			stop, err := j.complete(r, dir, e)
			if err != nil {
				return err
			}
			if stop {
				return nil
			}
			lastProgress = time.Now()
		}
		if exited {
			break
		}
		next := r.first
		if seen > 0 {
			next = entries[seen-1].idx + 1
		}
		if fi, err := os.Lstat(segName(dir, next)); err == nil && fi.Size() > worker.MaxHLSSegmentBytes+worker.MaxHLSInitBytes {
			return &jobError{code: worker.CodeUnsupported, msg: "media segment too large"}
		}
		if time.Since(lastProgress) > j.noProgressLimit() {
			return &jobError{code: worker.CodeTimeout, msg: "ffmpeg made no progress"}
		}
	}
	if p.err != nil {
		if ctx.Err() != nil {
			return nil
		}
		errb, _ := p.stderr.bytes()
		err := s.childError(ctx, "ffmpeg", &runResult{Stderr: errb}, p.err)
		if why := outsideFailure(p.err, errb); why != "" {
			return &jobError{code: worker.CodeInternal, msg: why, err: err, transient: true}
		}
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if r.next < r.end {
		if !j.spec.video {
			// The audio ends before the plan does.
			j.markEmptyFromLocked(r.next)
			return nil
		}
		return &jobError{code: worker.CodeFailed, msg: "stream ended before the last planned segment"}
	}
	return nil
}

// complete takes one finished file of run r into the job's store. stop
// says the run should end here (lookahead reached, window passed, scratch
// cap reached or job closed).
func (j *hlsJob) complete(r *hlsRun, dir string, e listEntry) (stop bool, err error) {
	// The decoder worked: a failure from here on is not one a GPU-path
	// retry would cure.
	r.produced = true
	src := segName(dir, e.idx)
	if e.idx < r.start {
		os.Remove(src)
		return false, nil
	}
	if e.idx >= r.end {
		// The file after the window: the run has done its part.
		os.Remove(src)
		j.mu.Lock()
		r.ended = true
		j.broadcastLocked()
		j.mu.Unlock()
		return true, nil
	}
	init, mediaSize, err := splitSegmentFile(src)
	if errors.Is(err, errNoFragment) && !j.spec.video {
		// A planned span without audio packets. The file's own init
		// part is not compared: written without a packet, it may lack
		// what the codec configuration needs one for.
		os.Remove(src)
		j.mu.Lock()
		defer j.mu.Unlock()
		if j.closed {
			return true, nil
		}
		j.storeLocked(e.idx, j.emptySegmentLocked(e.idx))
		return j.advanceLocked(r, e.idx), nil
	}
	if err != nil {
		return false, &jobError{code: worker.CodeFailed, msg: "ffmpeg wrote an unexpected segment", err: err}
	}
	// The init part's length in the file, where the media part starts;
	// canon is the init as the job keeps and compares it.
	fileInit, canon := int64(len(init)), init
	if j.spec.transcode != nil {
		// What a run writes into the edit list and the sample table
		// depends on its first packets; the job's init must not (see
		// canonicalTranscodeInit).
		if canon, err = canonicalTranscodeInit(init); err != nil {
			return false, &jobError{code: worker.CodeInternal, msg: "ffmpeg wrote an unexpected init segment", err: err, transient: true}
		}
	}
	if j.spec.transcode != nil && r.initOnly {
		// A one-frame run: only its init part is kept.
		os.Remove(src)
		j.mu.Lock()
		defer j.mu.Unlock()
		switch {
		case j.closed:
		case j.init == nil:
			j.init = canon
		case !bytes.Equal(j.init, canon):
			return false, errInitDiffers
		}
		r.ended = true
		j.broadcastLocked()
		return true, nil
	}
	if j.spec.encoder == worker.HLSAudioFLAC && !canonicalFLACInit(init) {
		return false, &jobError{code: worker.CodeFailed, msg: "ffmpeg wrote a FLAC segment without STREAMINFO"}
	}
	got := e.startUS
	switch {
	case j.spec.transcode != nil:
		// The fragment itself says where it starts; that is what the
		// player reads.
		got, err = fragmentStartUS(src, init)
		if err != nil {
			return false, &jobError{code: worker.CodeFailed, msg: "ffmpeg wrote an unexpected segment", err: err}
		}
	case e.idx == r.first:
		// The list reports 0 for a run's first file; the probe knows.
		got = r.p0
	}
	starts := j.req.SegmentStartsMS
	if e.idx > 0 {
		want := starts[e.idx] * 1000
		early, late := got < want-hlsEarly, got > want+j.spec.frameUS
		if late && !j.spec.video && (e.idx+1 == len(starts) || got < starts[e.idx+1]*1000) {
			// The audio starts or resumes inside this segment.
			late = false
		}
		if j.spec.transcode != nil {
			// The segment starts with the first frame presented at or
			// after its planned start, which is as early as it can; with
			// a variable frame rate that may be more than an average
			// frame late. A segment starting in the next one's span means
			// a keyframe was not forced where planned and the files no
			// longer match the segments.
			late = e.idx+1 < len(starts) && got >= starts[e.idx+1]*1000
		}
		if early || late {
			return false, &jobError{code: worker.CodeFailed,
				msg: "segment does not start at its planned time (not a keyframe?)",
				err: fmt.Errorf("segment %d starts at %dus, planned %dus", e.idx, got, want)}
		}
	}
	if j.encode() && e.idx+1 < len(starts) {
		end, err := fragmentsEndUS(src, init)
		if err != nil {
			return false, &jobError{code: worker.CodeFailed, msg: "ffmpeg wrote an unexpected segment", err: err}
		}
		if err := j.checkEncodedSpan(e.idx, end); err != nil {
			return false, err
		}
	}
	var etag string
	if j.req.Download {
		// A downloader may resume a segment it fetched in part with a
		// Range request; the tag says which encode the bytes are of.
		if etag, err = fileETag(src, fileInit, mediaSize); err != nil {
			return false, &jobError{code: worker.CodeInternal, msg: "scratch dir unavailable", err: err}
		}
	}
	size := fileInit + mediaSize

	j.mu.Lock()
	if j.closed {
		j.mu.Unlock()
		return true, nil
	}
	switch {
	case j.init == nil:
		j.init = canon
		if id, ts, ok := initTrack(init); !j.spec.video && (!ok || id != 1 || ts != j.spec.timescale) {
			// Fragments built before this init used track 1 and the
			// expected timescale; later ones use the init's.
			j.m.s.log.Warn("hls audio init segment not as expected", "job", j.id, "track", id, "timescale", ts, "expected_timescale", j.spec.timescale)
		}
	case !bytes.Equal(j.init, canon):
		j.mu.Unlock()
		return false, errInitDiffers
	}
	_, have := j.segs[e.idx]
	// A run superseded by a far request may still finish a segment after
	// that request dropped its neighbours; keeping it would leave a
	// segment outside the window, which a later request is served from
	// instead of starting the run it should. The job's current run, and a
	// segment a request waits for, are not affected.
	outside := r != j.run && j.lastReq >= 0 && j.waiting[e.idx] == 0 && j.outsideLocked(e.idx, j.lastReq)
	class := j.classLocked(e.idx)
	j.mu.Unlock()

	// Room under the worker's total scratch cap, taken from other jobs as
	// the segment's class allows. No job lock is held here: making room
	// locks other jobs.
	keep := !have && !outside
	if keep && !j.encode() && !j.m.fits(size) {
		switch class {
		case segWanted:
			if !j.m.makeRoom(j, size, false) {
				return false, errScratchFull
			}
		case segAhead:
			keep = j.m.makeRoom(j, size, true)
		default:
			keep = false
		}
	}

	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return true, nil
	}
	stored := false
	if keep {
		dst := filepath.Join(j.dir, "seg-"+itoa(e.idx))
		if err := os.Rename(src, dst); err != nil {
			return false, &jobError{code: worker.CodeInternal, msg: "scratch dir unavailable", err: err}
		}
		if stored = j.storeLocked(e.idx, hlsSegment{path: dst, off: fileInit, size: mediaSize, etag: etag}); !stored {
			os.Remove(dst)
		}
	}
	if !stored {
		os.Remove(src)
	}
	stop = j.advanceLocked(r, e.idx)
	if !keep && class == segAhead {
		// Lookahead that does not fit is paused; a later request
		// restarts it once there is room.
		stop = true
	}
	if stop {
		r.ended = true
	}
	return stop, nil
}

// advanceLocked records that run r has finished segment i and reports
// whether the run should stop there.
func (j *hlsJob) advanceLocked(r *hlsRun, i int) (stop bool) {
	r.next = i + 1
	cfg := &j.m.s.cfg
	stop = i >= j.lastReq+j.lookahead() ||
		(!j.encode() && j.bytes >= cfg.HLSScratchBytes && i >= j.lastReq) ||
		(r.initOnly && j.init != nil && !j.waitedFromLocked(r.next)) ||
		(j.encode() && i >= j.lastReq && !j.waitedFromLocked(r.next) && j.pauseEncodeLocked(r))
	if stop {
		r.ended = true
	}
	j.broadcastLocked()
	return stop
}

// Segment classes under the total scratch cap.
const (
	// segWanted: a request waits for it, or it is the last one requested.
	segWanted = iota
	// segAhead: lookahead, past every request.
	segAhead
	// segOther: behind the last request, or on a run's way to a waiting
	// request.
	segOther
)

func (j *hlsJob) classLocked(i int) int {
	switch {
	case j.waiting[i] > 0 || i == j.lastReq:
		return segWanted
	case i > j.lastReq && !j.waitedFromLocked(i):
		return segAhead
	}
	return segOther
}

// fits reports whether size more bytes stay within the total scratch cap.
// It subtracts so that a cap near the top of int64 cannot wrap the sum.
func (m *hlsManager) fits(size int64) bool {
	return size <= m.s.cfg.HLSTotalScratchBytes-m.total.Load()
}

// makeRoom frees scratch space for size bytes of job self. It drops the
// lookahead of jobs (pausing their runs if they are producing it), least
// recently requested first; for lookahead of self only that of jobs
// requested less recently than self (olderOnly). For a wanted segment it
// goes on with self's own lookahead, and then with segments behind the
// players' positions, again least recently requested first. It reports
// whether the bytes now fit.
func (m *hlsManager) makeRoom(self *hlsJob, size int64, olderOnly bool) bool {
	type use struct {
		j    *hlsJob
		last time.Time
	}
	m.mu.Lock()
	jobs := make([]use, 0, len(m.jobs))
	for _, j := range m.jobs {
		jobs = append(jobs, use{j: j})
	}
	m.mu.Unlock()
	for i := range jobs {
		jobs[i].j.mu.Lock()
		jobs[i].last = jobs[i].j.lastUsed
		jobs[i].j.mu.Unlock()
	}
	self.mu.Lock()
	selfLast := self.lastUsed
	self.mu.Unlock()
	sort.Slice(jobs, func(a, b int) bool { return jobs[a].last.Before(jobs[b].last) })
	evict := func(ahead bool, includeSelf bool) bool {
		for _, u := range jobs {
			if m.fits(size) {
				return true
			}
			if u.j == self && !includeSelf || olderOnly && !u.last.Before(selfLast) {
				continue
			}
			if u.j.encode() {
				// Its segments are in the download cache, not the scratch
				// total this makes room in.
				continue
			}
			u.j.mu.Lock()
			if ahead {
				u.j.evictAheadLocked()
			} else {
				u.j.evictBehindLocked()
			}
			u.j.mu.Unlock()
		}
		return m.fits(size)
	}
	if olderOnly {
		return evict(true, false)
	}
	return evict(true, true) || evict(false, true)
}

// evictAheadLocked drops the job's stored lookahead and pauses its run if
// that is what the run is producing.
func (j *hlsJob) evictAheadLocked() {
	for i, sg := range j.segs {
		if i > j.lastReq && j.waiting[i] == 0 {
			j.removeSegLocked(i, sg)
		}
	}
	if r := j.run; r != nil && !r.ended && r.next > j.lastReq && !j.waitedFromLocked(r.next) && !(r.initOnly && j.init == nil) {
		r.ended = true
		r.cancel()
		j.broadcastLocked()
	}
}

// evictBehindLocked drops the job's stored segments behind its last
// request, kept for a player that seeks back a little.
func (j *hlsJob) evictBehindLocked() {
	for i, sg := range j.segs {
		if i < j.lastReq && j.waiting[i] == 0 {
			j.removeSegLocked(i, sg)
		}
	}
}

// HTTP handlers.

func (s *Server) handleHLSCreate(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id := r.PathValue("id") // create validates and canonicalises it
	var req worker.HLSJobRequest
	info, err := func() (*worker.HLSJobInfo, error) {
		r.Body = http.MaxBytesReader(w, r.Body, maxHLSCreateBytes)
		if err := s.decodeJSONLimited(r, &req); err != nil {
			return nil, err
		}
		return s.hls.create(r.Context(), id, req)
	}()
	s.logRequest(r, start, req.Root, err, "job", logJobID(id), "kind", req.Kind, "stream", req.Stream)
	if clientGone(r, err) {
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) handleHLSDelete(w http.ResponseWriter, r *http.Request) {
	id, err := jobIDFrom(r)
	if err != nil {
		writeError(w, err)
		return
	}
	s.hls.remove(id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleHLSInit(w http.ResponseWriter, r *http.Request) {
	extendWriteDeadline(w, s.cfg.HLSSegmentWait+time.Minute)
	j, err := s.hlsJobFor(r)
	if err == nil {
		var init []byte
		init, _, _, err = j.wait(r.Context(), -1)
		if err == nil {
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", strconv.Itoa(len(init)))
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(init)
			return
		}
	}
	if clientGone(r, err) {
		return
	}
	writeError(w, err)
}

func (s *Server) handleHLSSegment(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	extendWriteDeadline(w, s.cfg.HLSSegmentWait+time.Minute)
	j, err := s.hlsJobFor(r)
	var n int
	if err == nil {
		n, err = strconv.Atoi(r.PathValue("n"))
		switch {
		case err != nil || n < 0 || r.PathValue("n") != strconv.Itoa(n):
			err = badRequest("segment number must be a non-negative decimal integer")
		case n >= len(j.req.SegmentStartsMS):
			err = &jobError{code: worker.CodeNotFound, msg: "no such segment"}
		}
	}
	var (
		f  *os.File
		sg hlsSegment
	)
	if err == nil {
		_, f, sg, err = j.wait(r.Context(), n)
	}
	if err != nil {
		if je := asJobError(err); je.code != worker.CodeJobNotFound && je.code != worker.CodeBusy {
			s.log.Warn("hls segment failed", append([]any{"job", logJobID(r.PathValue("id")), "segment", n,
				"duration_ms", time.Since(start).Milliseconds()}, failAttrs(je)...)...)
		}
		if !clientGone(r, err) {
			writeError(w, err)
		}
		return
	}
	var body io.Reader = bytes.NewReader(sg.data)
	if f != nil {
		defer f.Close()
		body = io.NewSectionReader(f, sg.off, sg.size)
	}
	// A large segment may take longer than the server's write timeout,
	// which also counted the wait.
	extendWriteDeadline(w, 10*time.Minute)
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Length", strconv.FormatInt(sg.size, 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if j.req.Download {
		etag := sg.etag
		if sg.data != nil {
			etag = dataETag(sg.data)
		}
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := io.Copy(w, body); err != nil {
		s.log.Info("hls segment not fully sent", "job", logJobID(r.PathValue("id")), "segment", n, "error", err)
	}
}

func (s *Server) hlsJobFor(r *http.Request) (*hlsJob, error) {
	id, err := jobIDFrom(r)
	if err != nil {
		return nil, err
	}
	return s.hls.get(id)
}

// logJobID keeps request text out of log lines unless it is a job id.
func logJobID(id string) string {
	if worker.ValidJobID(id) {
		return worker.CanonicalJobID(id)
	}
	return "(invalid)"
}
