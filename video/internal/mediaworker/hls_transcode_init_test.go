package mediaworker

import (
	"bytes"
	"context"
	"testing"
	"time"
)

// TestHLSTranscodeInitFirst: the init segment of a fresh transcoding job
// comes from a one-frame run that leaves nothing else behind, equals the
// init of a run started in the middle of the file, and a following request
// for a far segment starts exactly one run.
func TestHLSTranscodeInitFirst(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil)
	starts := e.tcClip("c.mkv", 120, "640x360", 6000)
	a, b := testJobID(1), testJobID(2)
	for _, id := range []string{a, b} {
		wantCode(t, "create", e.createJob(id, transcodeRequest("c.mkv", starts, 640, 360, 800_000, false)), 200, "")
	}
	runs := func(id string) (n int, stored int) {
		t.Helper()
		j := e.srv.hls.liveJob(id)
		j.mu.Lock()
		defer j.mu.Unlock()
		return j.runs, len(j.segs)
	}

	t0 := time.Now()
	r := e.initSeg(a)
	wantCode(t, "init first", r, 200, "")
	took := time.Since(t0)
	if n, stored := runs(a); n != 1 || stored != 0 {
		t.Errorf("init first: %d runs, %d segments stored; want one run and none", n, stored)
	}
	xNoChildren(t, "after the init")
	// The init is answered as soon as the run has written it; the run's
	// slot comes back once its ffmpeg is reaped (a slot never outlives
	// the count of running encoders, so it cannot be released earlier),
	// a moment after the answer.
	eventually(t, 5*time.Second, "the init run's slot released after its reap", func() bool {
		return e.srv.hls.transcodes.Load() == 0
	})

	// A run from the middle of the file, on its own job: same init.
	t1 := time.Now()
	wantCode(t, "far segment of b", e.segment(b, 15), 200, "")
	far := time.Since(t1)
	rb := e.initSeg(b)
	wantCode(t, "init of b", rb, 200, "")
	if !bytes.Equal(r.Body, rb.Body) {
		t.Errorf("the init-only run's init (%d bytes) differs from a mid-file run's (%d bytes)", len(r.Body), len(rb.Body))
	}
	// One frame is far less work than a segment and its lookahead; the
	// run and segment counts above are the assertion, the times a record.
	t.Logf("init alone %v, a far segment %v", took, far)

	// The far request on a: one run more, and the init it writes matches.
	wantCode(t, "far segment of a", e.segment(a, 15), 200, "")
	if n, _ := runs(a); n != 2 {
		t.Errorf("init then a far segment started %d runs, want 2 (one for the init, one at the segment)", n)
	}
	// Later inits need no run.
	wantCode(t, "init again", e.initSeg(a), 200, "")
	if n, _ := runs(a); n != 2 {
		t.Errorf("a later init started a run (%d runs)", n)
	}
	for _, id := range []string{a, b} {
		e.do("DELETE", jobPath(id), "", nil)
	}
	xNoChildren(t, "after delete")
}

// TestHLSTranscodeInitLeavesSiblings: with every slot taken by a variant
// the player uses, the init of another variant of the same play session
// does not stop it: it waits a little for a slot and is told busy.
func TestHLSTranscodeInitLeavesSiblings(t *testing.T) {
	needEncoders(t, "libx264")
	mod := hangingTranscodes(t)
	e := newEnv(t, func(c *Config) { mod(c); c.MaxTranscodes = 1 })
	starts := e.tcClip("c.mkv", 30, "320x180", 6000)
	group := testJobID(900)
	hi, lo := testJobID(1), testJobID(2)
	for _, id := range []string{hi, lo} {
		req := transcodeRequest("c.mkv", starts, 320, 180, 400_000, false)
		req.Group = group
		wantCode(t, "create", e.createJob(id, req), 200, "")
	}
	e.startAndLeave(hi)
	run, _ := e.runOf(hi)
	wantCode(t, "init of the other variant", e.initSeg(lo), 503, "busy")
	if _, live := e.runOf(hi); !live {
		t.Error("the init of a sibling stopped the variant in use")
	}
	select {
	case <-run.done:
		t.Error("the variant in use was stopped")
	default:
	}
	for _, id := range []string{hi, lo} {
		e.do("DELETE", jobPath(id), "", nil)
	}
	xNoChildren(t, "after delete")
}

// TestHLSTranscodeSpareWaitsForReap: a slot taken over from another job's
// run and then not used is given back only once that run is reaped, so no
// more than MaxTranscodes encoders ever run.
func TestHLSTranscodeSpareWaitsForReap(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, func(c *Config) { c.MaxTranscodes = 1 })
	starts := e.tcClip("c.mkv", 12, "160x90", 6000)
	group := testJobID(900)
	a, b := testJobID(1), testJobID(2)
	for _, id := range []string{a, b} {
		req := transcodeRequest("c.mkv", starts, 160, 90, 200_000, false)
		req.Group = group
		wantCode(t, "create", e.createJob(id, req), 200, "")
	}
	ja, jb := e.srv.hls.liveJob(a), e.srv.hls.liveJob(b)
	m := e.srv.hls
	// a holds the one slot with a run that is slow to be reaped.
	reaped := make(chan struct{})
	if !m.trySlot() {
		t.Fatal("no free slot")
	}
	ja.mu.Lock()
	ja.run = &hlsRun{slot: true, cancel: func() {}, done: reaped}
	ja.mu.Unlock()

	jb.mu.Lock()
	if !jb.slotForLocked(context.Background(), time.Second) || !jb.spare {
		jb.mu.Unlock()
		t.Fatal("b got no spare from a's idle run")
	}
	jb.dropSpareLocked()
	jb.mu.Unlock()
	if m.trySlot() {
		m.releaseSlot()
		t.Fatal("a slot was free while the run it was taken from still ran")
	}
	close(reaped)
	eventually(t, 5*time.Second, "slot released after the reap", func() bool { return m.transcodes.Load() == 0 })

	ja.mu.Lock()
	ja.run = nil
	ja.mu.Unlock()
	for _, id := range []string{a, b} {
		e.do("DELETE", jobPath(id), "", nil)
	}
}

// startAndLeave has a request start a run on job id and gives up waiting
// for it; the run goes on, holding its slot, with nobody waiting.
func (e *env) startAndLeave(id string) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	e.doCtx(ctx, "GET", jobPath(id)+"/segments/1", "", nil)
	if _, live := e.runOf(id); !live {
		e.t.Fatalf("%s: no live run", id)
	}
}
