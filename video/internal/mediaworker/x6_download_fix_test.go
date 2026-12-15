package mediaworker

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Regression tests for an independent tester's findings on encoded
// downloads: inits that differed between runs (libx265 gives a lone
// frame a garbage decoding time), a cache that encoded and dropped the
// same segment for ever, a stopped encoder's partial segment served as
// whole, one killed encoder failing a 30-day grant, and segments of two
// encodes stitched by a resumed Range.

// elstBox is an elst box with the given version and (duration, media
// time) entries, rate 1.
func elstBox(version byte, entries ...[2]int64) []byte {
	body := []byte{version, 0, 0, 0}
	body = binary.BigEndian.AppendUint32(body, uint32(len(entries)))
	for _, e := range entries {
		if version == 1 {
			body = binary.BigEndian.AppendUint64(body, uint64(e[0]))
			body = binary.BigEndian.AppendUint64(body, uint64(e[1]))
		} else {
			body = binary.BigEndian.AppendUint32(body, uint32(e[0]))
			body = binary.BigEndian.AppendUint32(body, uint32(int32(e[1])))
		}
		body = binary.BigEndian.AppendUint32(body, 0x00010000)
	}
	return box("elst", body)
}

// initWith is an init segment whose track has the given edts children
// and sample table children.
func initWith(edts []byte, stbl ...[]byte) []byte {
	trak := [][]byte{box("tkhd", make([]byte, 84))}
	if edts != nil {
		trak = append(trak, box("edts", edts))
	}
	mdhd := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhd[12:], 15360) // the timescale
	trak = append(trak, box("mdia", box("mdhd", mdhd), box("minf", box("stbl", stbl...))))
	return append(box("ftyp", []byte("iso5\x00\x00\x02\x00")), box("moov", box("mvhd", make([]byte, 100)), box("trak", trak...))...)
}

// TestCanonicalTranscodeInit: the edit list the muxer writes from a
// garbage first decoding time (an empty edit of absurd length, version 1)
// and the one it writes normally become the same bytes, empty sdtp boxes
// go, and an edit list that would move the pictures is refused.
func TestCanonicalTranscodeInit(t *testing.T) {
	sdtp := box("sdtp", make([]byte, 4))
	stsd := box("stsd", []byte("entries"))
	good := initWith(elstBox(0, [2]int64{0, 0}), stsd)
	// The tester's bad init: an empty edit of 99279302917660478 ms.
	bad := initWith(elstBox(1, [2]int64{99279302917660478, -1}, [2]int64{0, 0}), stsd, sdtp)
	g, err := canonicalTranscodeInit(good)
	if err != nil || !bytes.Equal(g, good) {
		t.Fatalf("a canonical init changed: %v", err)
	}
	b, err := canonicalTranscodeInit(bad)
	if err != nil || !bytes.Equal(b, good) {
		t.Fatalf("the bad init is not made canonical (%v):\n%x\n%x", err, b, good)
	}
	if tr := isoTrackOf(t, b); tr.emptyEdits != 0 || tr.editStart != 0 {
		t.Errorf("canonical init: %+v", tr)
	}
	// No edit list at all is left alone.
	none := initWith(nil, stsd)
	if n, err := canonicalTranscodeInit(none); err != nil || !bytes.Equal(n, none) {
		t.Errorf("an init without edts: %v", err)
	}
	for name, in := range map[string][]byte{
		"media time 1000":     initWith(elstBox(0, [2]int64{0, 1000}), stsd),
		"a bounded edit":      initWith(elstBox(0, [2]int64{5000, 0}), stsd),
		"empty edit last":     initWith(elstBox(0, [2]int64{0, 0}, [2]int64{100, -1}), stsd),
		"two edits":           initWith(elstBox(0, [2]int64{0, 0}, [2]int64{0, 0}), stsd),
		"no entries":          initWith(elstBox(0), stsd),
		"truncated":           good[:len(good)-3],
		"elst of bad version": initWith(box("elst", []byte{2, 0, 0, 0, 0, 0, 0, 0}), stsd),
	} {
		if _, err := canonicalTranscodeInit(in); !errors.Is(err, errInitShape) {
			t.Errorf("%s: %v, want refused", name, err)
		}
	}
}

// initShape is one of the tester's failing sources (scaled down where
// that keeps the shape) and the level picture it was fetched at.
type initShape struct {
	name   string
	args   []string
	w, h   int
	rate   int
	secs   int
	slow   bool
	frames int // per second
}

// initShapes are the tester's four sources whose encoded grants failed
// with "init segment differs between runs", 5 of 18 combinations: a
// 1080p25 H.264 Matroska file whose video starts at 0.04 s and a 59.94 fps
// 720p one, both at low (1280x720); PAL 720x576 with SAR 16:15 at low
// (768x576); 2160p30 at high.
func initShapes() []initShape {
	noise := func(size, rate, secs string, extra ...string) []string {
		// Heavy noise: with less, libx265 here gives the lone frame a
		// sane decoding time and the tester's failure does not show.
		a := append(x3Lavfi(size, rate, secs), "-vf", "noise=alls=20:allf=t")
		return append(a, append([]string{"-pix_fmt", "yuv420p", "-c:v", "libx264", "-preset", "ultrafast", "-g", "50"}, extra...)...)
	}
	return []initShape{
		{name: "start004.mkv", args: noise("1920x1080", "25", "13", "-output_ts_offset", "0.04"), w: 1280, h: 720, rate: 5_000_000, secs: 13, frames: 25},
		{name: "fps5994.mkv", args: noise("1280x720", "60000/1001", "13"), w: 1280, h: 720, rate: 5_000_000, secs: 13, frames: 60},
		{name: "pal43.mkv", args: append(noise("720x576", "25", "13"), "-bsf:v", "h264_metadata=sample_aspect_ratio=16/15"), w: 768, h: 576, rate: 5_000_000, secs: 13, frames: 25},
		{name: "uhd30.mkv", args: noise("3840x2160", "30", "7"), w: 3840, h: 2160, rate: 25_000_000, secs: 7, slow: true, frames: 30},
	}
}

// oneFrameInit runs the one-frame init run of job id (the run a
// transcoding job's init request without a run starts) by itself and
// returns its init, as the job would keep it.
func (e *env) oneFrameInit(id string) []byte {
	e.t.Helper()
	j := e.srv.hls.liveJob(id)
	if j == nil {
		e.t.Fatal("no job")
	}
	o := j.transcodeOptions(&hlsRun{initOnly: true})
	f, err := os.Open(filepath.Join(e.root, j.req.Path))
	if err != nil {
		e.t.Fatal(err)
	}
	defer f.Close()
	dir := e.t.TempDir()
	args := transcodeArgs(o)
	if _, err := run(context.Background(), e.srv.cfg.FFmpegPath, args, runOpts{Dir: dir, Input: f}); err != nil {
		e.t.Fatalf("one-frame run: %v", err)
	}
	init, _, err := splitSegmentFile(filepath.Join(dir, "seg-1.m4s"))
	if err != nil {
		e.t.Fatal(err)
	}
	return init
}

// TestEncodeInitStableReal: for each of the tester's failing shapes the
// init of an encoded job is the same bytes whether it is asked for first
// (the run that writes it starts at the first segment) or after a run that
// started at the last segment, and is what a one-frame run's init becomes
// once canonical; the whole rendition decodes with continuous times read
// from the boxes; and the encode keeps its B-frames.
func TestEncodeInitStableReal(t *testing.T) {
	e := encodeEnv(t, nil)
	for i, c := range initShapes() {
		t.Run(c.name, func(t *testing.T) {
			if c.slow && testing.Short() {
				t.Skip("-short: a 4K encode")
			}
			e.t = t
			e.genFile(c.name, c.args...)
			file := filepath.Join(e.root, c.name)
			starts := uniformPlan(int64(c.secs)*1000, 6000)
			req := encodeRequest(c.name, starts, c.w, c.h, c.rate, 19, worker.HLSRangeSDR)
			// Job a: the init first, then the segments.
			a := testJobID(700 + 2*i)
			wantCode(t, "create a", e.createJob(a, req), 200, "")
			ia := e.initSeg(a)
			wantCode(t, "init first", ia, 200, "")
			fa := e.fetchTranscode(a, req, nil)
			if !bytes.Equal(fa.init, ia.Body) {
				t.Error("the init changed during the job")
			}
			// Job b: the last segment first, then the rest from the start.
			b := testJobID(701 + 2*i)
			fb := e.fetchTranscode(b, req, []int{len(starts) - 1})
			if !bytes.Equal(fa.init, fb.init) {
				t.Errorf("init of a run from the start (%d bytes) and of one from segment %d (%d bytes) differ", len(fa.init), len(starts)-1, len(fb.init))
			}
			// A one-frame run, as live transcodes use for their init:
			// whatever its edit list, the canonical init is the same.
			raw := e.oneFrameInit(a)
			if tr := isoTrackOf(t, raw); tr.emptyEdits != 0 {
				t.Logf("the one-frame run wrote an empty edit (the libx265 garbage decoding time)")
			}
			one, err := canonicalTranscodeInit(raw)
			if err != nil || !bytes.Equal(one, fa.init) {
				t.Errorf("a one-frame run's canonical init differs from the job's (%v)", err)
			}
			frameMS := 1000 / float64(c.frames)
			checkEncodeOutput(t, fa, req, sourceFrames(t, file), frameMS+1, float64(c.frames))
			if !hasBFrames(t, fa) {
				t.Error("no B-frames in the encode")
			}
			for _, id := range []string{a, b} {
				e.do("DELETE", jobPath(id), "", nil)
			}
		})
	}
}

// hasBFrames reports whether a fetched rendition has a picture presented
// before one decoded ahead of it.
func hasBFrames(t *testing.T, f tcFetched) bool {
	t.Helper()
	tr := isoTrackOf(t, f.init)
	for _, seg := range f.segs {
		ss := isoSamples(t, tr, seg)
		for i := 1; i < len(ss); i++ {
			if ss[i].pts < ss[i-1].pts {
				return true
			}
		}
	}
	return false
}

// TestTranscodeInitStableReal: the same shapes through a live libx264
// transcode: the one-frame init run's init equals that of a run started
// mid-file. libx264 does not show libx265's garbage decoding time, but the
// worker holds every transcoding job's init to the canonical form all the
// same, so neither could make a job's runs disagree.
func TestTranscodeInitStableReal(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil)
	for i, c := range initShapes() {
		if c.slow {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			e.t = t
			e.genFile(c.name, c.args...)
			starts := uniformPlan(int64(c.secs)*1000, 6000)
			req := transcodeRequest(c.name, starts, c.w, c.h, 3_000_000, false)
			a, b := testJobID(720+2*i), testJobID(721+2*i)
			for _, id := range []string{a, b} {
				wantCode(t, "create", e.createJob(id, req), 200, "")
			}
			ia := e.initSeg(a) // the one-frame run
			wantCode(t, "init alone", ia, 200, "")
			wantCode(t, "a segment", e.segment(a, len(starts)-1), 200, "")
			wantCode(t, "far segment of b", e.segment(b, len(starts)-1), 200, "")
			ib := e.initSeg(b)
			if !bytes.Equal(ia.Body, ib.Body) {
				t.Error("the one-frame run's init differs from a mid-file run's")
			}
			if tr := isoTrackOf(t, ia.Body); tr.emptyEdits != 0 || tr.editStart != 0 {
				t.Errorf("edit list %+v", tr)
			}
			for _, id := range []string{a, b} {
				e.do("DELETE", jobPath(id), "", nil)
			}
		})
	}
}

// retryJob is an encoded job with run r as its current run, for
// produceEncode with a stand-in producer.
func retryJob(t *testing.T, e *env, id string) (*hlsJob, *hlsRun) {
	t.Helper()
	j := fakeEncodeJob(e.srv.hls, id, 10, nil, 0)
	t.Cleanup(func() {
		// No process stands behind these runs: nothing to wait for.
		j.mu.Lock()
		j.run = nil
		j.mu.Unlock()
		j.close()
	})
	r := &hlsRun{start: 0, next: 0, end: 10, cancel: func() {}, done: make(chan struct{})}
	j.mu.Lock()
	j.run = r
	j.mu.Unlock()
	return j, r
}

// TestEncodeRetryRules: a failed encode run is retried at the segment it
// failed at; only encodeVerdictTries failures in a row at one segment make
// a verdict, and failures with an outside cause never do.
func TestEncodeRetryRules(t *testing.T) {
	e := newEnv(t, nil)
	e.srv.hls.encRetryPause = time.Millisecond
	ctx := context.Background()
	verdict := &jobError{code: worker.CodeFailed, msg: "ffmpeg failed"}
	killed := &jobError{code: worker.CodeInternal, msg: "ffmpeg was killed by a signal", transient: true}

	// The same verdict at one segment: given up after encodeVerdictTries.
	j, r := retryJob(t, e, testJobID(730))
	calls, startsSeen := 0, []int{}
	err := j.produceEncode(ctx, r, func(_ context.Context, r *hlsRun) error {
		calls++
		startsSeen = append(startsSeen, r.start)
		r.next = 3 // it got to segment 3 every time
		return verdict
	})
	if asJobError(err).code != worker.CodeFailed || calls != encodeVerdictTries {
		t.Errorf("verdict: %v after %d runs, want CodeFailed after %d", err, calls, encodeVerdictTries)
	}
	if fmt.Sprint(startsSeen) != "[0 3 3]" {
		t.Errorf("runs started at %v, want the first at 0 and the retries at the failed segment", startsSeen)
	}

	// Progress between failures starts the count again.
	j, r = retryJob(t, e, testJobID(731))
	calls = 0
	err = j.produceEncode(ctx, r, func(_ context.Context, r *hlsRun) error {
		calls++
		if calls == 6 {
			return nil
		}
		r.next = r.start + 1 // one segment further each time
		return verdict
	})
	if err != nil || calls != 6 {
		t.Errorf("failures at different segments: %v after %d runs, want success after 6", err, calls)
	}

	// An outside cause, again and again: never a verdict.
	j, r = retryJob(t, e, testJobID(732))
	calls = 0
	err = j.produceEncode(ctx, r, func(_ context.Context, r *hlsRun) error {
		calls++
		r.next = 2
		return killed
	})
	if je := asJobError(err); je.code != worker.CodeInternal || calls != encodeTransientTries || worker.IsFileError(&worker.Error{Code: je.code}) {
		t.Errorf("killed every time: %v after %d runs, want CodeInternal after %d", err, calls, encodeTransientTries)
	}

	// Killed once (the OOM killer), then fine: no failure at all.
	j, r = retryJob(t, e, testJobID(733))
	calls = 0
	err = j.produceEncode(ctx, r, func(_ context.Context, r *hlsRun) error {
		calls++
		if calls == 1 {
			return killed
		}
		return nil
	})
	if err != nil || calls != 2 {
		t.Errorf("killed once: %v after %d runs", err, calls)
	}

	// A run superseded meanwhile is not retried.
	j, r = retryJob(t, e, testJobID(734))
	calls = 0
	_ = j.produceEncode(ctx, r, func(_ context.Context, r *hlsRun) error {
		calls++
		j.mu.Lock()
		j.run = &hlsRun{}
		j.mu.Unlock()
		return verdict
	})
	if calls != 1 {
		t.Errorf("a superseded run was retried (%d runs)", calls)
	}
}

// TestExitHelper ends the process as CUEMARKD_TEST_EXIT says, for
// TestOutsideFailure; it does nothing in an ordinary run.
func TestExitHelper(t *testing.T) {
	switch how := os.Getenv("CUEMARKD_TEST_EXIT"); how {
	case "":
	case "kill":
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		select {}
	default:
		n, _ := strconv.Atoi(how)
		os.Exit(n)
	}
}

// TestOutsideFailure: how a failed ffmpeg's exit is read.
func TestOutsideFailure(t *testing.T) {
	// The test binary itself, made to end as asked (no shell).
	exitErr := func(how string) error {
		cmd := exec.Command(os.Args[0], "-test.run=^TestExitHelper$")
		cmd.Env = append(os.Environ(), "CUEMARKD_TEST_EXIT="+how)
		err := cmd.Run()
		if err == nil {
			t.Fatalf("%s did not fail", how)
		}
		return err
	}
	for _, c := range []struct {
		name   string
		err    error
		stderr string
		want   bool
	}{
		{"SIGKILL (the OOM killer)", exitErr("kill"), "", true},
		{"SIGTERM, ffmpeg's exit 255 without a word", exitErr("255"), "", true},
		{"exit 255 with an error", exitErr("255"), "Error while decoding stream", false},
		{"disk full", exitErr("1"), "av_interleaved_write_frame(): No space left on device", true},
		{"out of memory", exitErr("1"), "Cannot allocate memory", true},
		{"a decoding error", exitErr("1"), "Invalid data found when processing input", false},
		{"not an exit", errors.New("no such file"), "", false},
	} {
		if got := outsideFailure(c.err, []byte(c.stderr)) != ""; got != c.want {
			t.Errorf("%s: outside %v, want %v", c.name, got, c.want)
		}
	}
}

// TestEncodeShortSpan: an encoded segment whose pictures end short of the
// next planned start is refused once, to be encoded again, and accepted
// when the new encode ends at the same time (the source has a gap there);
// a different end is refused again.
func TestEncodeShortSpan(t *testing.T) {
	e := newEnv(t, nil)
	j := fakeEncodeJob(e.srv.hls, testJobID(740), 5, nil, 0)
	defer j.close()
	j.req.SegmentStartsMS = []int64{0, 6000, 12000, 18000, 24000}
	j.spec.frameUS = 40_001
	if err := j.checkEncodedSpan(1, 12_000_000-40_000); err != nil {
		t.Errorf("a segment a frame short of its end: %v", err)
	}
	if err := j.checkEncodedSpan(1, 8_560_000); !isTransientShort(err) {
		t.Fatalf("a truncated segment: %v, want refused as transient", err)
	}
	if err := j.checkEncodedSpan(1, 9_000_000); !isTransientShort(err) {
		t.Errorf("another end: %v, want refused", err)
	}
	if err := j.checkEncodedSpan(1, 9_000_400); err != nil {
		t.Errorf("the same end twice (a gap in the source): %v", err)
	}
}

func isTransientShort(err error) bool {
	var je *jobError
	return errors.As(err, &je) && je.transient && strings.Contains(je.msg, "shorter than planned")
}

// encodeChildPIDs lists the PIDs of the test process's ffmpeg children
// that encode with libx265.
func encodeChildPIDs(t *testing.T) []int {
	t.Helper()
	var pids []int
	for _, c := range xChildren(t) {
		pid, cmd, _ := strings.Cut(c, " ")
		if !strings.Contains(cmd, "libx265") {
			continue
		}
		n, err := strconv.Atoi(pid)
		if err == nil {
			pids = append(pids, n)
		}
	}
	return pids
}

// TestEncodeStoppedRunReal: an encoder stopped in the middle of a segment
// (SIGTERM, after which ffmpeg flushes and lists the partial file; SIGKILL,
// as the OOM killer sends) neither has its partial segment served nor
// fails the job: the run is retried at that segment and the request gets
// the whole segment.
func TestEncodeStoppedRunReal(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: slow encodes")
	}
	e := encodeEnv(t, nil)
	e.srv.hls.encRetryPause = 10 * time.Millisecond
	encodeSource(e, "stop.mp4", "1280x720", "13")
	starts := uniformPlan(13_000, 6000)
	for i, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		t.Run(sig.String(), func(t *testing.T) {
			e.t = t
			req := encodeRequest("stop.mp4", starts, 1280, 720, 5_000_000, 19, worker.HLSRangeSDR)
			// Slow enough that the signal lands inside the first segment.
			req.Video.Preset = "slower"
			id := testJobID(750 + i)
			wantCode(t, "create", e.createJob(id, req), 200, "")
			got := make(chan resp, 1)
			go func() {
				// The segment wait is longer than the encode and its retry.
				got <- e.do("GET", jobPath(id)+"/segments/0", "", nil)
			}()
			var pids []int
			eventually(t, 30*time.Second, "an encoder running", func() bool {
				pids = encodeChildPIDs(t)
				return len(pids) > 0
			})
			time.Sleep(1500 * time.Millisecond)
			for _, pid := range pids {
				if err := syscall.Kill(pid, sig); err != nil {
					t.Fatal(err)
				}
			}
			var r resp
			select {
			case r = <-got:
			case <-time.After(5 * time.Minute):
				t.Fatal("no answer")
			}
			if r.Code != 200 {
				t.Fatalf("segment after %s: %d %s", sig, r.Code, r.Body)
			}
			init := e.initSeg(id)
			wantCode(t, "init", init, 200, "")
			ss := isoSamples(t, isoTrackOf(t, init.Body), r.Body)
			if len(ss) != 150 {
				t.Errorf("segment 0 holds %d frames, want 150 (6 s at 25 fps)", len(ss))
			}
			j := e.srv.hls.liveJob(id)
			if j == nil {
				t.Fatal("the job failed")
			}
			j.mu.Lock()
			runs := j.runs
			j.mu.Unlock()
			if runs != 1 {
				// The retry goes on in the same run object.
				t.Logf("%d runs", runs)
			}
			e.do("DELETE", jobPath(id), "", nil)
		})
	}
	xNoChildren(t, "after the jobs")
}

// cacheSim drives the encode-ahead rules without an encoder: a "run" of
// job j from segment next stores segments of size bytes until
// pauseEncodeLocked stops it, as advanceLocked would. It reports how many
// it encoded.
func cacheSim(j *hlsJob, next int, size int64) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	r := &hlsRun{began: time.Now(), next: next}
	n := 0
	for i := next; i < len(j.req.SegmentStartsMS); i++ {
		j.storeLocked(i, hlsSegment{data: make([]byte, 1), size: size})
		n++
		r.next = i + 1
		if i >= j.lastReq && j.pauseEncodeLocked(r) {
			break
		}
	}
	return n
}

// resumerSim is one round of the resumer (trimCache, then resumeEncodes)
// over jobs, running every job it would start with cacheSim. It reports
// how many segments it encoded.
func resumerSim(m *hlsManager, jobs []*hlsJob, size int64) int {
	m.trimCache()
	n := 0
	for _, j := range jobs {
		j.mu.Lock()
		next, ok := j.resumableLocked()
		j.mu.Unlock()
		if ok {
			n += cacheSim(j, next, size)
		}
	}
	return n
}

// cacheJob is an encoded job at 10 Mb/s (medium) of 30 six-second
// segments whose device fetched the init and segments 0 and 1 of size
// bytes, then left.
func cacheJob(m *hlsManager, id string, size int64) *hlsJob {
	j := fakeEncodeJob(m, id, 30, []int{0, 1}, size)
	j.req.SegmentStartsMS = uniformPlan(180_000, 6000)
	j.spec.transcode.maxRate = 10_000_000
	j.spec.frameUS = 40_001
	j.mu.Lock()
	j.init = []byte("init")
	j.lastReq = 1
	j.mu.Unlock()
	return j
}

// TestEncodeCacheSettles: the tester's case (a 64 MiB cache, a medium
// grant of a 1080p source with 7.5 MB segments, fetched to segment 1 and
// left) and the same with several grants and with a cache smaller than one
// segment per grant: the cache fills to what fits and then nothing is
// encoded or dropped any more, every resumer round, for ever.
func TestEncodeCacheSettles(t *testing.T) {
	const seg = 7_500_000
	for _, c := range []struct {
		name  string
		cache int64
		jobs  int
	}{
		{"one grant", 64 << 20, 1},
		{"two grants", 64 << 20, 2},
		{"three grants, a fourth arrives", 64 << 20, 3},
		{"cache under a segment a grant", 16 << 20, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, func(cfg *Config) { cfg.DownloadCacheBytes = c.cache })
			m := e.srv.hls
			var jobs []*hlsJob
			for i := range c.jobs {
				j := cacheJob(m, testJobID(760+i), seg)
				defer j.close()
				jobs = append(jobs, j)
			}
			settle := func(what string) {
				t.Helper()
				for range 3 {
					resumerSim(m, jobs, seg)
				}
				for round := range 50 {
					before := m.cache.Load()
					if n := resumerSim(m, jobs, seg); n != 0 || m.cache.Load() != before {
						t.Fatalf("%s: round %d encoded %d segments, cache %d -> %d: the cache does not settle",
							what, round, n, before, m.cache.Load())
					}
				}
			}
			settle("settling")
			for _, j := range jobs {
				j.mu.Lock()
				over := j.bytes > m.cacheShare() && len(j.segs) > 2+hlsTranscodeLookahead
				j.mu.Unlock()
				if over {
					t.Errorf("%s holds over its share beyond the fetch window", j.id)
				}
			}
			if c.jobs == 3 {
				// A new grant lowers every share: the cache is trimmed once
				// and settles again.
				j := cacheJob(m, testJobID(769), seg)
				defer j.close()
				jobs = append(jobs, j)
				settle("after a new grant")
			}
			// The device comes back for the next segment: the window moves
			// and the cache goes on, settling again.
			jobs[0].mu.Lock()
			jobs[0].lastReq = 2
			jobs[0].dropLocked(2)
			jobs[0].mu.Unlock()
			settle("after a request")
		})
	}
}

// TestEncodePauseNeedsRoom: an encode run past the fetch window stops
// before a segment that would not fit in its share or in the cache, not
// after it, and the resumer starts one only with that room; before any
// segment is stored, the room asked for is the VBV bound of the longest
// planned segment.
func TestEncodePauseNeedsRoom(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.DownloadCacheBytes = 1000 })
	m := e.srv.hls
	a := fakeEncodeJob(m, testJobID(780), 20, []int{0, 1, 2}, 100)
	b := fakeEncodeJob(m, testJobID(781), 20, nil, 100)
	defer a.close()
	defer b.close()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.init = []byte("init")
	r := &hlsRun{began: time.Now(), next: 3}
	if a.pauseEncodeLocked(r) {
		t.Error("paused inside the fetch window")
	}
	r.next = 6 + hlsTranscodeLookahead
	if a.pauseEncodeLocked(r) {
		t.Error("paused with room for the next segment (300 + 100 of 500)")
	}
	a.storeLocked(3, hlsSegment{data: make([]byte, 1), size: 150})
	if !a.pauseEncodeLocked(r) {
		t.Error("went on with 450 of its 500 held and 150-byte segments")
	}
	if _, ok := a.resumableLocked(); ok {
		t.Error("resumable without room")
	}
	a.removeSegLocked(3, a.segs[3])
	// b over its share (segments requests waited for): the cache as a
	// whole has no room.
	b.mu.Lock()
	for i := range 6 {
		b.storeLocked(i, hlsSegment{data: make([]byte, 1), size: 100})
	}
	b.mu.Unlock()
	if !a.pauseEncodeLocked(r) {
		t.Error("went on into a full cache")
	}
	b.mu.Lock()
	for i := range 6 {
		b.removeSegLocked(i, b.segs[i])
	}
	b.mu.Unlock()
	if _, ok := a.resumableLocked(); !ok {
		t.Error("not resumable with room")
	}

	// The estimate.
	c := fakeEncodeJob(m, testJobID(782), 20, nil, 0)
	defer c.close()
	c.req.SegmentStartsMS = uniformPlan(120_000, 6000)
	c.spec.transcode.maxRate = 5_000_000
	c.spec.frameUS = 40_001
	c.mu.Lock()
	defer c.mu.Unlock()
	bound := worker.EncodedSegmentMaxBytes(5_000_000, 9000, 25)
	if got := c.nextSegBytesLocked(); got != bound {
		t.Errorf("before any segment: %d, want the bound %d", got, bound)
	}
	c.storeLocked(0, hlsSegment{data: make([]byte, 1), size: 1_000_000})
	if got := c.nextSegBytesLocked(); got != 1_250_000 {
		t.Errorf("after a 1 MB segment: %d, want 1.25 MB", got)
	}
	c.storeLocked(1, hlsSegment{data: make([]byte, 1), size: bound + 10})
	if got := c.nextSegBytesLocked(); got != bound+10 {
		t.Errorf("after a segment over the bound: %d, want it", got)
	}
}

// TestEncodeCacheSettlesReal: a real encode with a cache that cannot hold
// the grant's share settles: once the fetch window is encoded no encoder
// runs again while nobody asks, instead of one encoding and dropping a
// segment every few seconds.
func TestEncodeCacheSettlesReal(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: real encodes over half a minute")
	}
	e := encodeEnv(t, func(c *Config) { c.DownloadCacheBytes = 4 << 20 })
	e.genFile("busy.mkv", append(x3Lavfi("640x360", "25", "60"), "-vf", "noise=alls=40:allf=t+u",
		"-pix_fmt", "yuv420p", "-c:v", "libx264", "-preset", "ultrafast", "-qp", "10")...)
	starts := uniformPlan(60_000, 6000)
	req := encodeRequest("busy.mkv", starts, 640, 360, 2_000_000, 1, worker.HLSRangeSDR)
	id := testJobID(790)
	wantCode(t, "create", e.createJob(id, req), 200, "")
	wantCode(t, "init", e.initSeg(id), 200, "")
	for n := range 2 {
		wantCode(t, "segment", e.segment(id, n), 200, "")
	}
	j := e.srv.hls.liveJob(id)
	runs := func() (int, bool) {
		j.mu.Lock()
		defer j.mu.Unlock()
		return j.runs, j.run != nil && !j.run.ended
	}
	eventually(t, 3*time.Minute, "the encode paused", func() bool {
		_, running := runs()
		return !running && len(encodeChildPIDs(t)) == 0
	})
	settled, _ := runs()
	cache := e.srv.hls.cache.Load()
	time.Sleep(15 * time.Second) // three of the old resumer's periods
	if n, running := runs(); n != settled || running || len(encodeChildPIDs(t)) != 0 {
		t.Errorf("runs went from %d to %d (running %v) with nobody asking: the cache thrashes", settled, n, running)
	}
	if c := e.srv.hls.cache.Load(); c != cache {
		t.Errorf("cache moved from %d to %d with nobody asking", cache, c)
	}
	e.do("DELETE", jobPath(id), "", nil)
}

// TestEncodeSegmentETagReal: a download job's segment carries a strong
// ETag, the hash of its bytes; a play session's job's does not.
func TestEncodeSegmentETagReal(t *testing.T) {
	e := encodeEnv(t, nil)
	encodeSource(e, "tag.mp4", "320x180", "7")
	starts := uniformPlan(7000, 6000)
	id := testJobID(795)
	wantCode(t, "create", e.createJob(id, encodeRequest("tag.mp4", starts, 320, 180, 1_000_000, 19, worker.HLSRangeSDR)), 200, "")
	r := e.segment(id, 0)
	wantCode(t, "segment", r, 200, "")
	if et := r.Header.Get("ETag"); !worker.ValidSegmentETag(et) || et != dataETag(r.Body) {
		t.Errorf("download segment ETag %q, want the hash of its bytes %q", et, dataETag(r.Body))
	}
	play := testJobID(796)
	wantCode(t, "create", e.createJob(play, transcodeRequest("tag.mp4", starts, 320, 180, 400_000, false)), 200, "")
	if r := e.segment(play, 0); r.Code != 200 || r.Header.Get("ETag") != "" {
		t.Errorf("play segment: %d ETag %q", r.Code, r.Header.Get("ETag"))
	}
	for _, j := range []string{id, play} {
		e.do("DELETE", jobPath(j), "", nil)
	}
}

// TestEncodedSizeBoundReal: a source as hard to encode as there is (strong
// noise) at a CRF that asks for more than the ceiling: every segment, and
// the whole video, stays within worker.EncodedMaxBytes, the bound the
// documentation promises, also when every segment is the first of its run.
func TestEncodedSizeBoundReal(t *testing.T) {
	e := encodeEnv(t, nil)
	e.genFile("hard.mkv", append(x3Lavfi("640x360", "25", "19"), "-vf", "noise=alls=60:allf=t+u",
		"-pix_fmt", "yuv420p", "-c:v", "libx264", "-preset", "ultrafast", "-qp", "5")...)
	starts := uniformPlan(19_000, 6000)
	const rate = 1_000_000
	req := encodeRequest("hard.mkv", starts, 640, 360, rate, 1, worker.HLSRangeSDR)
	// Fetched from the end backwards: every segment starts a run.
	order := make([]int, 0, len(starts))
	for n := len(starts) - 1; n >= 0; n-- {
		order = append(order, n)
	}
	f := e.fetchTranscode(testJobID(797), req, order)
	var total int64
	for n, seg := range f.segs {
		end := int64(19_000)
		if n+1 < len(starts) {
			end = starts[n+1]
		}
		if max := worker.EncodedSegmentMaxBytes(rate, end-starts[n], 25); int64(len(seg)) > max {
			t.Errorf("segment %d: %d bytes over its bound %d", n, len(seg), max)
		}
		total += int64(len(seg))
	}
	bound := worker.EncodedMaxBytes(rate, 19_000, len(starts), 25)
	ceiling := int64(rate) * 19 / 8
	t.Logf("video %d bytes; ceiling x duration %d, bound %d", total, ceiling, bound)
	if total > bound {
		t.Errorf("video %d bytes over the bound %d", total, bound)
	}
}
