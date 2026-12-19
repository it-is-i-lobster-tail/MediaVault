package mediaworker

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

// TestHLSLookaheadRefill: a player fetching in order across several run
// windows never finds its segment missing once playback has started: a
// hit with fewer than hlsRefill produced segments ahead starts the next
// run at once.
func TestHLSLookaheadRefill(t *testing.T) {
	e, fx := newHLSEnv(t, 60, 2000, func(c *Config) { c.HLSLookahead = 12 })
	e.srv.hlsWindow = 6
	if len(fx.starts) < 25 {
		t.Fatalf("plan too short: %v", fx.starts)
	}
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	wantCode(t, "init", e.initSeg(id), 200, "")
	wantCode(t, "segment 0", e.segment(id, 0), 200, "")
	j, err := e.srv.hls.get(id)
	if err != nil {
		t.Fatal(err)
	}
	j.mu.Lock()
	warm := j.misses
	j.mu.Unlock()
	const bound = 2 * time.Second
	for n := 1; n < len(fx.starts); n++ {
		// A player at a few times real time.
		time.Sleep(150 * time.Millisecond)
		start := time.Now()
		r := e.segment(id, n)
		took := time.Since(start)
		if r.Code != 200 {
			t.Fatalf("segment %d: %d %s", n, r.Code, r.Body)
		}
		if took > bound {
			t.Errorf("segment %d took %v", n, took)
		}
	}
	j.mu.Lock()
	misses := j.misses - warm
	j.mu.Unlock()
	if misses != 0 {
		t.Errorf("%d of %d in-order requests after the first had to wait for a run", misses, len(fx.starts)-1)
	}
}

// TestInteractivePool: calls a player waits on (HLS job start, subtitles,
// interactive keyframe indexing) have their own slots, so a scan holding
// every scan slot does not make them busy, and the other way round.
func TestInteractivePool(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, func(c *Config) {
		c.MaxConcurrent, c.MaxInteractive, c.QueueWait = 1, 1, 200*time.Millisecond
	})
	e.genFile("subs.mkv", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=10:duration=4",
		"-f", "srt", "-i", e.write("in.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nhello\n\n")),
		"-map", "0", "-map", "1", "-c:v", "mpeg4", "-c:s", "srt")
	sub := worker.SubtitleRequest{Root: "films", Path: "subs.mkv", Stream: new(int)}
	*sub.Stream = 1
	kf := worker.KeyframesRequest{Root: "films", Path: fx.rel, Stream: 0}
	kfi := kf
	kfi.Priority = worker.PriorityInteractive

	// A scan holds the only scan slot.
	e.srv.sem <- struct{}{}
	wantCode(t, "probe while the scan pool is full", e.probe("films", fx.rel), 503, worker.CodeBusy)
	wantCode(t, "keyframes (scan priority)", e.jsonDo("POST", worker.PathKeyframes, kf), 503, worker.CodeBusy)
	wantCode(t, "keyframes (interactive)", e.jsonDo("POST", worker.PathKeyframes, kfi), 200, "")
	wantCode(t, "hls create", e.createJob(testJobID(1), fx.video()), 200, "")
	wantCode(t, "subtitle", e.jsonDo("POST", worker.PathSubtitle, sub), 200, "")
	wantCode(t, "subtitles", e.jsonDo("POST", worker.PathSubtitles, worker.SubtitlesRequest{Root: "films", Path: "subs.mkv", Streams: []int{1}}), 200, "")
	<-e.srv.sem

	// Players hold the only interactive slot: scans go on.
	e.srv.isem <- struct{}{}
	wantCode(t, "probe while the interactive pool is full", e.probe("films", fx.rel), 200, "")
	wantCode(t, "keyframes (scan priority) while the interactive pool is full", e.jsonDo("POST", worker.PathKeyframes, kf), 200, "")
	wantCode(t, "hls create while the interactive pool is full", e.createJob(testJobID(2), fx.video()), 503, worker.CodeBusy)
	wantCode(t, "subtitle while the interactive pool is full", e.jsonDo("POST", worker.PathSubtitle, sub), 503, worker.CodeBusy)
	<-e.srv.isem

	bad := kf
	bad.Priority = "urgent"
	wantCode(t, "unknown priority", e.jsonDo("POST", worker.PathKeyframes, bad), 400, worker.CodeBadRequest)
	// The field is optional and omitted when empty.
	if b, _ := json.Marshal(kf); string(b) != `{"root":"films","path":"clip.mkv","stream":0}` {
		t.Errorf("keyframes request without priority encodes as %s", b)
	}
}

// TestHLSGroupAdmission: at the job cap, a job whose group already holds a
// job is still admitted, up to the cap plus hlsGroupExtra; others are busy.
func TestHLSGroupAdmission(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, func(c *Config) { c.MaxHLSJobs = 1 })
	const g, h = "abcdef01-2222-4333-8444-555555555555", "AAAAAAAA-2222-4333-8444-555555555555"
	req := func(group string) worker.HLSJobRequest {
		r := fx.audio(worker.HLSAudioCopy)
		r.Group = group
		return r
	}
	wantCode(t, "first job of g", e.createJob(testJobID(1), req(g)), 200, "")
	wantCode(t, "job without a group at the cap", e.createJob(testJobID(2), req("")), 503, worker.CodeBusy)
	wantCode(t, "job of another group at the cap", e.createJob(testJobID(3), req(h)), 503, worker.CodeBusy)
	for i := 0; i < hlsGroupExtra; i++ {
		// Upper case spells the same group.
		grp := g
		if i%2 == 1 {
			grp = strings.ToUpper(g)
		}
		wantCode(t, fmt.Sprintf("job %d of g above the cap", i+2), e.createJob(testJobID(10+i), req(grp)), 200, "")
	}
	wantCode(t, "job of g past the hard ceiling", e.createJob(testJobID(30), req(g)), 503, worker.CodeBusy)
	// An existing job is confirmed whatever the count; a different group
	// is a different request.
	wantCode(t, "re-create", e.createJob(testJobID(1), req(g)), 200, "")
	wantCode(t, "re-create with another group", e.createJob(testJobID(1), req(h)), 409, worker.CodeConflict)
	wantCode(t, "invalid group", e.createJob(testJobID(31), req("session-1")), 400, worker.CodeBadRequest)
	e.do("DELETE", jobPath(testJobID(1)), "", nil)
	for i := 0; i < hlsGroupExtra; i++ {
		e.do("DELETE", jobPath(testJobID(10+i)), "", nil)
	}
	wantCode(t, "job without a group below the cap", e.createJob(testJobID(2), req("")), 200, "")
}

// waitRunsPaused waits until no job of ids is running ffmpeg.
func (e *env) waitRunsPaused(ids ...string) {
	e.t.Helper()
	eventually(e.t, 10*time.Second, "the runs to pause", func() bool {
		for _, id := range ids {
			j, err := e.srv.hls.get(id)
			if err != nil {
				continue
			}
			j.mu.Lock()
			busy := j.run != nil && !j.run.ended
			j.mu.Unlock()
			if busy {
				return false
			}
		}
		return true
	})
}

// segBytes returns the bytes job id keeps, and the worker's total.
func (e *env) segBytes(id string) (job, total int64) {
	j, err := e.srv.hls.get(id)
	if err == nil {
		j.mu.Lock()
		job = j.bytes
		j.mu.Unlock()
	}
	return job, e.srv.hls.total.Load()
}

// TestHLSTotalScratchCap: lookahead stops at the worker's total cap; a
// requested segment of another job takes the room of the least recently
// requested job's lookahead; a job fails busy only when even its requested
// segment cannot be kept.
func TestHLSTotalScratchCap(t *testing.T) {
	e, fx := newHLSEnv(t, 40, 2000, func(c *Config) { c.HLSLookahead = 30 })
	a, b := testJobID(1), testJobID(2)
	wantCode(t, "create a", e.createJob(a, fx.video()), 200, "")
	wantCode(t, "create b", e.createJob(b, fx.video()), 200, "")
	// The size of a segment, to set the cap from.
	r0 := e.segment(a, 0)
	if r0.Code != 200 {
		t.Fatalf("segment 0: %d %s", r0.Code, r0.Body)
	}
	ja, _ := e.srv.hls.get(a)
	eventually(t, 10*time.Second, "a's lookahead", func() bool {
		ja.mu.Lock()
		defer ja.mu.Unlock()
		return ja.run != nil && ja.run.ended
	})
	full, _ := e.segBytes(a)
	if full <= 0 {
		t.Fatal("job a keeps nothing")
	}
	e.do("DELETE", jobPath(a), "", nil)
	if _, total := e.segBytes(a); total != 0 {
		t.Fatalf("total %d after the only job holding segments went", total)
	}
	segment := int64(len(r0.Body))
	if n := full / segment; n < 10 {
		t.Fatalf("lookahead kept only %d segments", n)
	}

	// A cap of about five segments.
	e.srv.cfg.HLSTotalScratchBytes = 5*segment + segment/2
	a = testJobID(3)
	wantCode(t, "create a again", e.createJob(a, fx.video()), 200, "")
	wantCode(t, "a: segment 0", e.segment(a, 0), 200, "")
	ja, _ = e.srv.hls.get(a)
	eventually(t, 10*time.Second, "a's lookahead to pause at the cap", func() bool {
		ja.mu.Lock()
		defer ja.mu.Unlock()
		return ja.run != nil && ja.run.ended
	})
	aBytes, total := e.segBytes(a)
	if total > e.srv.cfg.HLSTotalScratchBytes {
		t.Errorf("total %d over the cap %d", total, e.srv.cfg.HLSTotalScratchBytes)
	}
	if aBytes < 3*segment {
		t.Errorf("a kept %d bytes, under three segments of %d", aBytes, segment)
	}
	// A request on b, more recent than a's, is served with room taken
	// from a's lookahead.
	time.Sleep(10 * time.Millisecond)
	for n := 0; n < 3; n++ {
		wantCode(t, "b: segment "+strconv.Itoa(n), e.segment(b, n), 200, "")
	}
	e.waitRunsPaused(a, b)
	aAfter, total := e.segBytes(a)
	bBytes, _ := e.segBytes(b)
	if total > e.srv.cfg.HLSTotalScratchBytes {
		t.Errorf("total %d over the cap %d", total, e.srv.cfg.HLSTotalScratchBytes)
	}
	if aAfter >= aBytes || bBytes == 0 {
		t.Errorf("a kept %d of %d bytes, b %d: b's requests did not take a's lookahead", aAfter, aBytes, bBytes)
	}
	if total != aAfter+bBytes {
		t.Errorf("total %d is not the sum of the jobs' %d + %d", total, aAfter, bBytes)
	}
	// a still plays.
	wantCode(t, "a: segment 1", e.segment(a, 1), 200, "")

	// A cap smaller than one segment: a requested segment cannot be kept,
	// and the job fails busy (and is gone).
	e.do("DELETE", jobPath(a), "", nil)
	e.do("DELETE", jobPath(b), "", nil)
	e.srv.cfg.HLSTotalScratchBytes = segment / 4
	c := testJobID(4)
	wantCode(t, "create c", e.createJob(c, fx.video()), 200, "")
	wantCode(t, "c: segment 5 with no room", e.segment(c, 5), 503, worker.CodeBusy)
	eventually(t, 5*time.Second, "the failed job to go", func() bool { _, err := e.srv.hls.get(c); return err != nil })
	if _, total := e.segBytes(c); total != 0 {
		t.Errorf("total %d after every job went", total)
	}
}

// TestHLSJobScratchCap: a copy job's lookahead stops at its own share of
// the scratch and resumes as the player moves on, never answering busy.
func TestHLSJobScratchCap(t *testing.T) {
	e, fx := newHLSEnv(t, 40, 2000, func(c *Config) { c.HLSLookahead = 30 })
	m := testJobID(1)
	wantCode(t, "create", e.createJob(m, fx.video()), 200, "")
	r0 := e.segment(m, 0)
	if r0.Code != 200 {
		t.Fatalf("segment 0: %d %s", r0.Code, r0.Body)
	}
	e.do("DELETE", jobPath(m), "", nil)
	segment := int64(len(r0.Body))

	// A share of three and a half segments, far under the lookahead.
	e.srv.cfg.HLSScratchBytes = 3*segment + segment/2
	a := testJobID(2)
	wantCode(t, "create a", e.createJob(a, fx.video()), 200, "")
	wantCode(t, "a: segment 0", e.segment(a, 0), 200, "")
	e.waitRunsPaused(a)
	ja, _ := e.srv.hls.get(a)
	ja.mu.Lock()
	kept, bytes := len(ja.segs), ja.bytes
	ja.mu.Unlock()
	if kept >= 30 || bytes > e.srv.cfg.HLSScratchBytes+2*segment {
		t.Errorf("lookahead kept %d segments, %d bytes, past the share of %d", kept, bytes, e.srv.cfg.HLSScratchBytes)
	}
	if kept < 3 {
		t.Errorf("lookahead kept only %d segments under a share of three and a half", kept)
	}
	// The player moves past the paused lookahead: every segment is served.
	for n := 1; n < 2*kept+2 && n < len(fx.starts); n++ {
		wantCode(t, "a: segment "+strconv.Itoa(n), e.segment(a, n), 200, "")
	}
}

// TestHLSScratchAccounting: the worker's total is the sum of what its jobs
// keep, through production, drops, idle removal and close.
func TestHLSScratchAccounting(t *testing.T) {
	e, fx := newHLSEnv(t, 20, 2000, func(c *Config) { c.HLSLookahead = 4; c.HLSIdleTimeout = 400 * time.Millisecond })
	ids := []string{testJobID(1), testJobID(2)}
	for _, id := range ids {
		wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for n := 0; n < len(fx.starts); n += 3 {
		for _, id := range ids {
			wantCode(t, "segment", e.doCtx(ctx, "GET", jobPath(id)+"/segments/"+strconv.Itoa(n), "", nil), 200, "")
		}
		// Compared once the runs have paused, so that nothing changes
		// between the reads.
		e.waitRunsPaused(ids...)
		var sum int64
		for _, id := range ids {
			b, _ := e.segBytes(id)
			sum += b
		}
		if total := e.srv.hls.total.Load(); total != sum {
			t.Errorf("after segment %d: total %d, jobs keep %d", n, total, sum)
		}
	}
	eventually(t, 10*time.Second, "idle jobs to go", func() bool { return e.srv.hls.total.Load() == 0 })
}
