package mediaworker

import (
	"context"
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

// Encoded download jobs (worker.HLSVideoHEVC) are transcoding jobs with
// three differences, all here and in the few lines of hls.go that call
// them.
//
//   - Pool. Their runs take slots of a pool of their own
//     (MaxDownloadEncodes). A request that needs a run and finds no free
//     slot waits in line (encQueue, first come first served) rather than
//     being told busy; a slot that comes free goes to the head of the line
//     before anything else. A run that has held its slot for
//     encodeQuantum stops after its current segment once a request waits
//     in line and none waits on the run itself, so every grant being
//     fetched gets its turn, in whole quanta rather than a segment each
//     (a restart costs a seek and the encoder's warm-up).
//   - Cache. Their segments count in the download cache (cache), not the
//     play sessions' scratch: neither takes the other's space. With
//     DownloadCacheBytes 0 a job encodes hlsTranscodeLookahead segments
//     past its newest request, like a transcode. With a cache it has no
//     lookahead bound: it stops once it holds its fair share (the cache
//     divided among the live encoded jobs), and the resumer starts it
//     again, without any request, when it holds less and a slot is free;
//     a cache over its size (a new job lowered every share) drops the
//     farthest-ahead unrequested segments of the jobs most over their
//     share. A segment a request waits for is always encoded and kept.
//   - Served segments are kept until hlsDownloadKeepBehind later ones were
//     requested (dropLocked), as for any download job, so a downloader
//     that asks again for a segment whose transfer failed finds it.
//
// A worker restart loses the cache and every job; MediaVault re-creates a
// job on its next request (job_not_found), and encoding resumes from
// there.

const (
	// encodeQuantum is how long an encode keeps its slot while another
	// grant's request waits in line.
	encodeQuantum = 30 * time.Second
	// encodeCacheIdle is how long an encoded job with a download cache is
	// kept without a request: its encoded segments wait for its device.
	encodeCacheIdle = 6 * time.Hour
	// encodeQueuePoll bounds how long a waiting request sleeps between
	// looks at the line (a wake-up is never lost, but a waiter that left
	// the head without taking a slot is noticed by its successor here).
	encodeQueuePoll = time.Second
)

// encodeWaiting reports whether a request waits in line for an encode slot.
func (m *hlsManager) encodeWaiting() bool {
	m.encMu.Lock()
	defer m.encMu.Unlock()
	return len(m.encQueue) > 0
}

// wakeEncodeHead tells the request first in line to try for a slot.
func (m *hlsManager) wakeEncodeHead() {
	m.encMu.Lock()
	defer m.encMu.Unlock()
	if len(m.encQueue) > 0 {
		select {
		case m.encQueue[0] <- struct{}{}:
		default:
		}
	}
}

// kickResumer wakes the resumer.
func (m *hlsManager) kickResumer() {
	select {
	case m.encKick <- struct{}{}:
	default:
	}
}

// waitEncodeSlot queues for an encode slot and takes one when first in
// line, waiting at most wait or until ctx ends. It reports whether it got
// one (counted in encodes, which the caller owns).
func (m *hlsManager) waitEncodeSlot(ctx context.Context, wait time.Duration) bool {
	if wait <= 0 {
		return false
	}
	ch := make(chan struct{}, 1)
	m.encMu.Lock()
	m.encQueue = append(m.encQueue, ch)
	m.encMu.Unlock()
	defer func() {
		m.encMu.Lock()
		if i := slices.Index(m.encQueue, ch); i >= 0 {
			m.encQueue = slices.Delete(m.encQueue, i, i+1)
		}
		m.encMu.Unlock()
		// The next in line may find a slot this one did not take.
		m.wakeEncodeHead()
	}()
	// Runs that hold the slots give them up at their next segment once
	// their quantum is over (pauseEncodeLocked); nothing to stop here.
	timer := time.NewTimer(wait)
	defer timer.Stop()
	poll := time.NewTicker(encodeQueuePoll)
	defer poll.Stop()
	for {
		m.encMu.Lock()
		head := len(m.encQueue) > 0 && m.encQueue[0] == ch
		m.encMu.Unlock()
		if head && m.tryPool(poolEncode, true) {
			return true
		}
		select {
		case <-ch:
		case <-poll.C:
		case <-ctx.Done():
			return false
		case <-timer.C:
			return false
		case <-m.stop:
			return false
		}
	}
}

// cacheShare is one encoded job's fair share of the download cache.
func (m *hlsManager) cacheShare() int64 {
	return m.s.cfg.DownloadCacheBytes / int64(max(m.encodeJobs.Load(), 1))
}

// nextSegBytesLocked is the room the job's next segment is taken to need:
// the largest segment it has stored, plus a quarter, but not more than
// the VBV bound of its longest planned segment (worker.EncodedSegmentMaxBytes),
// and that bound before it has stored any. A guess on the large side: a
// segment that does not fit costs an encode that the cache would throw
// away at once (see trimCache).
func (j *hlsJob) nextSegBytesLocked() int64 {
	bound := j.segBoundBytes()
	if j.maxSeg <= 0 {
		return bound
	}
	return max(j.maxSeg, min(bound, j.maxSeg+j.maxSeg/4))
}

// segBoundBytes is the VBV bound of the job's longest planned segment:
// its plan's step, or one and a half steps for the last, into which a
// short tail is folded.
func (j *hlsJob) segBoundBytes() int64 {
	starts := j.req.SegmentStartsMS
	step := int64(6000)
	if len(starts) > 1 {
		step = starts[1]
	}
	t := j.spec.transcode
	if t == nil || t.maxRate <= 0 {
		return 0
	}
	fps := 0.0
	if j.spec.frameUS > 1 {
		fps = 1e6 / float64(j.spec.frameUS-1)
	}
	return worker.EncodedSegmentMaxBytes(t.maxRate, step+step/2, fps)
}

// roomLocked reports whether the cache has room for the job's next
// segment: within the job's share and within the cache's size.
func (j *hlsJob) roomLocked() bool {
	need := j.nextSegBytesLocked()
	// Subtracted, not added: a cache cap near the top of int64 would wrap.
	return need <= j.m.cacheShare()-j.bytes && need <= j.m.s.cfg.DownloadCacheBytes-j.m.cache.Load()
}

// pauseEncodeLocked reports whether encode run r, which has just finished
// a segment no request waits for, should stop: with a cache, when the
// cache has no room for the job's next segment (roomLocked) and the run
// is past the transcode lookahead of the newest request (which a fetching
// device gets whatever the cache holds, like a job without a cache); or
// when its quantum is over and another request waits in line for a slot.
// Stopping before a segment that would not fit, rather than after it, is
// what keeps an encode from producing what trimCache then drops, for ever.
func (j *hlsJob) pauseEncodeLocked(r *hlsRun) bool {
	if j.m.s.cfg.DownloadCacheBytes > 0 && r.next > j.lastReq+hlsTranscodeLookahead && !j.roomLocked() {
		return true
	}
	return time.Since(r.began) >= encodeQuantum && j.m.encodeWaiting()
}

// encodeResumeEvery is how often the resumer looks for encoded jobs to go
// on with when nothing woke it: a net only, since every change that can
// make room (a request, a run's end, a job's end, a slot coming free)
// wakes it. While nothing changes it does no work and no process runs.
const encodeResumeEvery = time.Minute

// resumer goes on with encoded jobs while the cache has room, waking when
// something that can make room happens, and every encodeResumeEvery.
func (m *hlsManager) resumer() {
	defer close(m.encDone)
	t := time.NewTicker(encodeResumeEvery)
	defer t.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-t.C:
		case <-m.encKick:
		}
		if m.s.cfg.DownloadCacheBytes <= 0 {
			continue
		}
		m.trimCache()
		m.resumeEncodes()
	}
}

// encodeJobsSnapshot lists the live encoded jobs.
func (m *hlsManager) encodeJobsSnapshot() []*hlsJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*hlsJob
	for _, j := range m.jobs {
		if j.encode() {
			out = append(out, j)
		}
	}
	return out
}

// jobBytes reads each job's stored bytes.
func jobBytes(jobs []*hlsJob) map[*hlsJob]int64 {
	b := make(map[*hlsJob]int64, len(jobs))
	for _, j := range jobs {
		j.mu.Lock()
		b[j] = j.bytes
		j.mu.Unlock()
	}
	return b
}

// resumeEncodes starts a run for each encoded job that resumableLocked
// allows, those holding least first, while slots are free and no request
// waits in line.
func (m *hlsManager) resumeEncodes() {
	jobs := m.encodeJobsSnapshot()
	b := jobBytes(jobs)
	sort.Slice(jobs, func(x, y int) bool { return b[jobs[x]] < b[jobs[y]] })
	for _, j := range jobs {
		if m.encodeWaiting() {
			return
		}
		j.mu.Lock()
		next, ok := j.resumableLocked()
		if !ok {
			j.mu.Unlock()
			continue
		}
		started := j.startRunLocked(next, false)
		j.mu.Unlock()
		if !started {
			return // no free slot
		}
	}
}

// resumableLocked reports whether the resumer may start encoding job j
// without a request, and at which segment: the job is live, its device
// has fetched its init (a job nobody fetched from is not encoded on a
// guess), it has no run, segments are left to encode, and the cache has
// room for the next one (roomLocked).
func (j *hlsJob) resumableLocked() (int, bool) {
	next := j.nextUnstoredLocked()
	if j.closed || j.failed != nil || j.init == nil || (j.run != nil && !j.run.ended) ||
		next >= len(j.req.SegmentStartsMS) || !j.roomLocked() {
		return 0, false
	}
	return next, true
}

// nextUnstoredLocked is the first segment from the newest request on that
// the job does not hold.
func (j *hlsJob) nextUnstoredLocked() int {
	n := max(j.lastReq, 0)
	for n < len(j.req.SegmentStartsMS) {
		if _, ok := j.segs[n]; !ok {
			break
		}
		n++
	}
	return n
}

// trimCache brings a cache over its size back under it: from the jobs
// most over their share, it drops the farthest-ahead segments that no
// request waits for and that lie past the job's transcode lookahead from
// its newest request (what a fetching device asks for next stays, as it
// would without a cache). A run only ever encodes ahead into room
// (pauseEncodeLocked, resumableLocked), so this drops only what a lowered
// share (another job came) or segments requests waited for pushed out, and
// what it drops is not encoded again before there is room for it.
func (m *hlsManager) trimCache() {
	limit := m.s.cfg.DownloadCacheBytes
	if m.cache.Load() <= limit {
		return
	}
	jobs := m.encodeJobsSnapshot()
	b := jobBytes(jobs)
	sort.Slice(jobs, func(x, y int) bool { return b[jobs[x]] > b[jobs[y]] })
	share := m.cacheShare()
	for _, j := range jobs {
		j.mu.Lock()
		var ahead []int
		for i := range j.segs {
			if i > j.lastReq+hlsTranscodeLookahead && j.waiting[i] == 0 {
				ahead = append(ahead, i)
			}
		}
		sort.Sort(sort.Reverse(sort.IntSlice(ahead)))
		for _, i := range ahead {
			if j.bytes <= share || m.cache.Load() <= limit {
				break
			}
			j.removeSegLocked(i, j.segs[i])
		}
		j.mu.Unlock()
		if m.cache.Load() <= limit {
			return
		}
	}
}

// handleHLSStatus answers GET on a job: the segments it holds now.
func (s *Server) handleHLSStatus(w http.ResponseWriter, r *http.Request) {
	j, err := s.hlsJobFor(r)
	if err != nil {
		writeError(w, err)
		return
	}
	j.mu.Lock()
	stored := make([]int, 0, len(j.segs))
	for i := range j.segs {
		stored = append(stored, i)
	}
	j.mu.Unlock()
	sort.Ints(stored)
	if len(stored) > worker.MaxHLSStatusSegments {
		stored = stored[:worker.MaxHLSStatusSegments]
	}
	writeJSON(w, http.StatusOK, worker.HLSJobStatus{ID: j.id, Segments: len(j.req.SegmentStartsMS), Stored: stored})
}

// encodeNice is the nice value of a download encode's ffmpeg (0 is
// normal, 19 the lowest priority).
const encodeNice = 10

// encodeNoProgress is how long an encode run may go without finishing a
// segment before it is taken for stuck: x265 at a slow preset on a 4K
// source can take minutes per segment on a small CPU, far beyond a
// player's segment wait.
const encodeNoProgress = 30 * time.Minute

// noProgressLimit is how long a run of j may go without finishing a
// segment.
func (j *hlsJob) noProgressLimit() time.Duration {
	if j.encode() {
		return max(j.m.s.cfg.HLSSegmentWait, encodeNoProgress)
	}
	return j.m.s.cfg.HLSSegmentWait
}
