package mediaworker

import (
	"bytes"
	"math/rand"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// x5Children counts the ffmpeg/ffprobe processes that are children of
// this test process.
func x5Children() int {
	out, _ := exec.Command("pgrep", "-P", strconv.Itoa(os.Getpid()), "-f", "ffmpeg").Output()
	return len(strings.Fields(string(out)))
}

// x5Stored lists the stored segment indexes of a job that lie outside the
// window around its last request.
func x5Outside(e *env, id string) (bad []int, last int) {
	j, err := e.srv.hls.get(id)
	if err != nil {
		return nil, -1
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	for i := range j.segs {
		if j.outsideLocked(i, j.lastReq) {
			bad = append(bad, i)
		}
	}
	return bad, j.lastReq
}

// Far seeks back and forth, many concurrent requests, small window: each
// segment is the reference bytes (made by an undisturbed sequential job),
// nothing hangs, no segment is kept outside the window once quiet, and
// no ffmpeg outlives the job.
func TestX5FarSeekStress(t *testing.T) {
	if testing.Short() {
		t.Skip("takes several seconds")
	}
	e, fx := newHLSEnv(t, 80, 2000, func(c *Config) { c.HLSLookahead = 6 })
	e.srv.hlsWindow = 4
	segs := len(fx.starts)
	if segs < 25 {
		t.Fatalf("plan of %d segments", segs)
	}
	// Reference bytes, in order, one run.
	refID := testJobID(50)
	wantCode(t, "create ref", e.createJob(refID, fx.video()), 200, "")
	ref := make([][]byte, segs)
	for n := range segs {
		r := e.segment(refID, n)
		if r.Code != 200 {
			t.Fatalf("reference segment %d: %d %.200s", n, r.Code, r.Body)
		}
		ref[n] = r.Body
	}
	e.do("DELETE", jobPath(refID), "", nil)

	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	var stale, busy, ok atomic.Int64
	check := func(n int, r resp) {
		switch r.Code {
		case 200:
			ok.Add(1)
			if !bytes.Equal(r.Body, ref[n]) {
				stale.Add(1)
				t.Errorf("segment %d differs from the reference (%d vs %d bytes)", n, len(r.Body), len(ref[n]))
			}
		case 503:
			if r.errCode() != worker.CodeBusy {
				t.Errorf("segment %d: 503 %.200s", n, r.Body)
			}
			busy.Add(1)
		default:
			t.Errorf("segment %d: %d %.200s", n, r.Code, r.Body)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	var wg sync.WaitGroup
	for w := range 10 {
		wg.Go(func() {
			rng := rand.New(rand.NewSource(int64(w) + 11))
			for time.Now().Before(deadline) {
				switch w % 5 {
				case 0: // ping-pong between the two ends
					for _, n := range []int{segs - 1, 0, segs - 2, 1} {
						check(n, e.segment(id, n))
					}
				case 1: // a few in order, then a far jump
					s := rng.Intn(segs - 4)
					for n := s; n < s+4; n++ {
						check(n, e.segment(id, n))
					}
				case 2: // same segment from many requests, far apart in time
					n := rng.Intn(segs)
					check(n, e.segment(id, n))
				case 3: // backwards in big steps
					for n := segs - 1; n >= 0 && time.Now().Before(deadline); n -= 7 {
						check(n, e.segment(id, n))
					}
				default: // forward in big steps
					for n := 0; n < segs && time.Now().Before(deadline); n += 9 {
						check(n, e.segment(id, n))
					}
				}
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(90 * time.Second):
		t.Fatal("requests hung")
	}
	if ok.Load() == 0 {
		t.Fatal("no segment was served")
	}
	t.Logf("%d served, %d busy", ok.Load(), busy.Load())
	e.waitRunsPaused(id)
	// One more request pins lastReq; its window must hold everything stored.
	check(segs/2, e.segment(id, segs/2))
	e.waitRunsPaused(id)
	time.Sleep(300 * time.Millisecond)
	if bad, last := x5Outside(e, id); len(bad) > 0 {
		t.Errorf("segments %v kept outside the window around the last request %d", bad, last)
	}
	// And now what a stale one would do: a request just outside where the
	// old runs were must come from a fresh run with the right bytes.
	for _, n := range []int{segs - 1, 0, segs / 2, 1, segs - 2} {
		check(n, e.segment(id, n))
	}
	if b, total := e.segBytes(id); b != total || b < 0 {
		t.Errorf("job keeps %d bytes, worker total %d", b, total)
	}
	e.do("DELETE", jobPath(id), "", nil)
	eventually(t, 10*time.Second, "no ffmpeg left", func() bool { return x5Children() == 0 })
	if _, total := e.segBytes(id); total != 0 {
		t.Errorf("total %d after the job was deleted", total)
	}
	e.assertScratchEmpty()
}

// Several jobs of one worker seeking at once, deleted while requests are in
// flight: no hang, no panic, no ffmpeg or scratch left.
func TestX5SeekAndDeleteStress(t *testing.T) {
	if testing.Short() {
		t.Skip("takes several seconds")
	}
	e, fx := newHLSEnv(t, 60, 2000, func(c *Config) { c.HLSLookahead = 5 })
	e.srv.hlsWindow = 4
	segs := len(fx.starts)
	var wg sync.WaitGroup
	for j := range 3 {
		id := testJobID(10 + j)
		wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
		for w := range 3 {
			wg.Go(func() {
				rng := rand.New(rand.NewSource(int64(j*10 + w)))
				for range 12 {
					n := rng.Intn(segs)
					r := e.segment(id, n)
					if r.Code != 200 && r.Code != 503 && r.Code != 404 {
						t.Errorf("job %d segment %d: %d %.200s", j, n, r.Code, r.Body)
					}
				}
			})
		}
		wg.Go(func() {
			time.Sleep(time.Duration(800+j*500) * time.Millisecond)
			e.do("DELETE", jobPath(id), "", nil)
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(90 * time.Second):
		t.Fatal("requests hung")
	}
	for j := range 3 {
		e.do("DELETE", jobPath(testJobID(10+j)), "", nil)
	}
	eventually(t, 15*time.Second, "no ffmpeg left", func() bool { return x5Children() == 0 })
	if _, total := e.segBytes(testJobID(10)); total != 0 {
		t.Errorf("worker total %d with no jobs", total)
	}
	eventually(t, 10*time.Second, "scratch empty", func() bool {
		return len(e.hlsDirs()) == 0
	})
}
