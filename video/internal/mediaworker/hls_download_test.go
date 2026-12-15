package mediaworker

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// TestHLSDownloadJobCap: download jobs and play sessions' jobs have caps of
// their own, so neither kind takes the other's jobs.
func TestHLSDownloadJobCap(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, func(c *Config) { c.MaxHLSJobs = 1; c.MaxDownloadJobs = 1 })
	dl := func(req worker.HLSJobRequest, group string) worker.HLSJobRequest {
		req.Download, req.Group = true, group
		return req
	}
	grant := testJobID(50)
	wantCode(t, "play job", e.createJob(testJobID(1), fx.video()), 200, "")
	wantCode(t, "second play job", e.createJob(testJobID(2), fx.video()), 503, worker.CodeBusy)
	wantCode(t, "download job with play sessions at their cap", e.createJob(testJobID(3), dl(fx.video(), grant)), 200, "")
	wantCode(t, "a second grant's job", e.createJob(testJobID(4), dl(fx.video(), testJobID(51))), 503, worker.CodeBusy)
	// The grant's other rendition is admitted above the cap.
	wantCode(t, "the grant's audio job", e.createJob(testJobID(5), dl(fx.audio(worker.HLSAudioCopy), grant)), 200, "")
	// Download jobs did not take the play session's place.
	wantCode(t, "delete play job", e.do("DELETE", jobPath(testJobID(1)), "", nil), 204, "")
	wantCode(t, "play job after a delete", e.createJob(testJobID(2), fx.video()), 200, "")
	// A request differing only in Download is another request.
	wantCode(t, "same id, not a download", e.createJob(testJobID(3), fx.video()), 409, worker.CodeConflict)
	// Download jobs copy video.
	tr := dl(fx.video(), grant)
	tr.Video = &worker.HLSVideo{Mode: worker.HLSVideoH264}
	wantCode(t, "transcoding download job", e.createJob(testJobID(6), tr), 400, worker.CodeBadRequest)
}

// TestHLSDownloadIdle: a download job outlives a play session's idle
// timeout, and goes after its own. The clock is the sweep's argument, so
// nothing depends on how fast the test runs.
func TestHLSDownloadIdle(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, func(c *Config) {
		c.HLSIdleTimeout = time.Hour
		c.DownloadIdleTimeout = 3 * time.Hour
	})
	play, down := testJobID(1), testJobID(2)
	req := fx.video()
	req.Download = true
	wantCode(t, "play job", e.createJob(play, fx.video()), 200, "")
	wantCode(t, "download job", e.createJob(down, req), 200, "")
	wantCode(t, "play segment", e.segment(play, 0), 200, "")
	wantCode(t, "download segment", e.segment(down, 0), 200, "")
	e.srv.hls.sweepIdle(time.Now().Add(2 * time.Hour))
	if _, err := e.srv.hls.get(play); err == nil {
		t.Error("the play job outlived its idle timeout")
	}
	if _, err := e.srv.hls.get(down); err != nil {
		t.Fatal("the download job went with the play session's timeout")
	}
	e.srv.hls.sweepIdle(time.Now().Add(4 * time.Hour))
	if _, err := e.srv.hls.get(down); err == nil {
		t.Error("the download job outlived its own idle timeout")
	}
	e.assertScratchEmpty()
}

// idleFor makes job id look unrequested for d and waits until its run
// has stopped (a copy run stops at the end of its short window).
func (e *env) idleFor(t *testing.T, id string, d time.Duration) {
	t.Helper()
	j, err := e.srv.hls.get(id)
	if err != nil {
		t.Fatalf("job %s: %v", id, err)
	}
	eventually(t, 30*time.Second, "the run of "+id+" to stop", func() bool {
		j.mu.Lock()
		defer j.mu.Unlock()
		return j.run == nil || j.run.ended
	})
	j.mu.Lock()
	j.lastUsed = time.Now().Add(-d)
	j.mu.Unlock()
}

// TestHLSDownloadEvictsIdle is the tester's scenario at the worker: idle
// download jobs of grants nobody fetches fill the download job cap; a
// grant being fetched must still get its jobs. An idle job (no request
// for DownloadEvictAfter, no run producing) makes room, the least
// recently requested first; a job in use never does, and only a cap full
// of jobs in use answers busy.
func TestHLSDownloadEvictsIdle(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, func(c *Config) {
		c.MaxDownloadJobs = 3
		c.DownloadEvictAfter = time.Hour
	})
	dl := func(req worker.HLSJobRequest, group int) worker.HLSJobRequest {
		req.Download, req.Group = true, testJobID(100+group)
		return req
	}
	// Three grants, each with one job, fill the cap.
	for g := 1; g <= 3; g++ {
		wantCode(t, "grant job", e.createJob(testJobID(g), dl(fx.video(), g)), 200, "")
		wantCode(t, "grant segment", e.segment(testJobID(g), 0), 200, "")
	}
	// All three were requested just now: a fourth grant waits its turn.
	wantCode(t, "fourth grant, cap in use", e.createJob(testJobID(4), dl(fx.video(), 4)), 503, worker.CodeBusy)
	// Grants 2 and 3 go quiet, 3 longer ago than 2.
	e.idleFor(t, testJobID(2), 2*time.Hour)
	e.idleFor(t, testJobID(3), 3*time.Hour)
	wantCode(t, "fourth grant", e.createJob(testJobID(4), dl(fx.video(), 4)), 200, "")
	if _, err := e.srv.hls.get(testJobID(3)); err == nil {
		t.Error("the least recently requested idle job was kept")
	}
	if _, err := e.srv.hls.get(testJobID(2)); err != nil {
		t.Error("an idle job was removed although one removal made room")
	}
	wantCode(t, "fourth grant's segment", e.segment(testJobID(4), 0), 200, "")
	// The evicted grant comes back: it takes grant 2's place.
	wantCode(t, "evicted job is gone", e.segment(testJobID(3), 0), 404, worker.CodeJobNotFound)
	wantCode(t, "evicted grant re-created", e.createJob(testJobID(3), dl(fx.video(), 3)), 200, "")
	wantCode(t, "evicted grant's segment", e.segment(testJobID(3), 1), 200, "")
	if _, err := e.srv.hls.get(testJobID(2)); err == nil {
		t.Error("idle grant 2 was not evicted for the returning grant")
	}
	// A job with a request in progress is not idle, whatever its clock.
	j1, err := e.srv.hls.get(testJobID(1))
	if err != nil {
		t.Fatal(err)
	}
	e.idleFor(t, testJobID(1), 2*time.Hour)
	j1.mu.Lock()
	j1.active++
	j1.mu.Unlock()
	wantCode(t, "fifth grant, only busy jobs", e.createJob(testJobID(5), dl(fx.video(), 5)), 503, worker.CodeBusy)
	j1.mu.Lock()
	j1.active--
	j1.mu.Unlock()
	wantCode(t, "fifth grant once the request ended", e.createJob(testJobID(5), dl(fx.video(), 5)), 200, "")
	// Play sessions' jobs are never evicted for downloads, nor counted.
	if n := len(e.hlsDirs()); n != 3 {
		t.Errorf("%d job directories, want 3", n)
	}
}

// TestHLSDownloadKeepBehind: a download job keeps more produced segments
// behind the newest request than a play session's.
func TestHLSDownloadKeepBehind(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, nil)
	req := fx.video()
	req.Download = true
	wantCode(t, "play job", e.createJob(testJobID(1), fx.video()), 200, "")
	wantCode(t, "download job", e.createJob(testJobID(2), req), 200, "")
	play, err := e.srv.hls.get(testJobID(1))
	if err != nil {
		t.Fatal(err)
	}
	down, err := e.srv.hls.get(testJobID(2))
	if err != nil {
		t.Fatal(err)
	}
	if play.outsideLocked(20-hlsKeepBehind, 20) || !play.outsideLocked(20-hlsKeepBehind-1, 20) {
		t.Error("play job keep-behind changed")
	}
	if down.outsideLocked(20-hlsDownloadKeepBehind, 20) || !down.outsideLocked(20-hlsDownloadKeepBehind-1, 20) {
		t.Error("download job does not keep hlsDownloadKeepBehind segments")
	}
}

// TestHLSDownloadAAC51 converts 5.1 AC-3 to AAC with six channels, as a
// download's surround mode asks, and wants a 5.1 AAC rendition.
func TestHLSDownloadAAC51(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 2000, nil)
	req := fx.audio(worker.HLSAudioAAC)
	req.Stream = 2 // the 5.1 AC-3 stream
	req.Audio.Channels = 6
	req.Download = true
	r := hlsRendition{id: testJobID(1), starts: fx.starts, durMS: 8000}
	wantCode(t, "create", e.createJob(r.id, req), 200, "")
	defer e.do("DELETE", jobPath(r.id), "", nil)
	f := e.renditionFile(t, r)
	var pr struct {
		Streams []struct {
			CodecName     string `json:"codec_name"`
			Channels      int    `json:"channels"`
			ChannelLayout string `json:"channel_layout"`
		} `json:"streams"`
	}
	out := mustOutput(t, "ffprobe", "-v", "error", "-print_format", "json", "-show_streams", f)
	if err := json.Unmarshal(out, &pr); err != nil || len(pr.Streams) != 1 {
		t.Fatalf("ffprobe: %v %s", err, out)
	}
	if s := pr.Streams[0]; s.CodecName != "aac" || s.Channels != 6 || s.ChannelLayout != "5.1" {
		t.Errorf("rendition is %s %d ch %q, want aac 6 ch 5.1", s.CodecName, s.Channels, s.ChannelLayout)
	}
}
