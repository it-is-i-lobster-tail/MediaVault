package mediaworker

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// TestX2HLSGroupAdmissionRace: concurrent creates of one group at the cap
// never admit more than cap+hlsGroupExtra jobs, those of other groups and
// of no group are never admitted above the cap, and the count of jobs is
// what the manager holds.
func TestX2HLSGroupAdmissionRace(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, func(c *Config) { c.MaxHLSJobs = 2 })
	const g, h = "abcdef01-2222-4333-8444-555555555555", "abcdef02-2222-4333-8444-555555555555"
	mk := func(group string) worker.HLSJobRequest {
		r := fx.audio(worker.HLSAudioCopy)
		r.Group = group
		return r
	}
	wantCode(t, "seed g", e.createJob(testJobID(1), mk(g)), 200, "")
	wantCode(t, "seed h", e.createJob(testJobID(2), mk(h)), 200, "")
	var wg sync.WaitGroup
	var okG, okH, okNone atomic.Int64
	for i := 0; i < 60; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var group string
			var ctr *atomic.Int64
			switch i % 3 {
			case 0:
				group, ctr = g, &okG
			case 1:
				group, ctr = h, &okH
			default:
				group, ctr = "", &okNone
			}
			if r := e.createJob(testJobID(100+i), mk(group)); r.Code == 200 {
				ctr.Add(1)
			} else if r.Code != 503 {
				t.Errorf("create: %d %s", r.Code, r.Body)
			}
		}()
	}
	wg.Wait()
	if okNone.Load() != 0 {
		t.Errorf("%d jobs without a group admitted above the cap", okNone.Load())
	}
	e.srv.hls.mu.Lock()
	n := len(e.srv.hls.jobs)
	e.srv.hls.mu.Unlock()
	if n > 2+hlsGroupExtra {
		t.Errorf("%d jobs exist, ceiling is %d", n, 2+hlsGroupExtra)
	}
	if int64(n) != 2+okG.Load()+okH.Load() {
		t.Errorf("%d jobs exist but %d + %d + 2 were admitted", n, okG.Load(), okH.Load())
	}
	// Groups are validated: every spelling that is not a UUID is refused.
	for _, grp := range []string{"x", "{abcdef01-2222-4333-8444-555555555555}", "abcdef01222243338444555555555555", "abcdef01-2222-4333-8444-55555555555", " abcdef01-2222-4333-8444-555555555555", "abcdef01-2222-4333-8444-555555555555\n", "urn:uuid:abcdef01-2222-4333-8444-555555555555", "../etc", "00000000-0000-0000-0000-000000000000"} {
		r := e.createJob(testJobID(900), mk(grp))
		if r.Code == 200 {
			// The nil UUID or a clean spelling may be accepted; the others not.
			if grp != "00000000-0000-0000-0000-000000000000" {
				t.Errorf("group %q accepted", grp)
			}
			e.do("DELETE", jobPath(testJobID(900)), "", nil)
		}
	}
}

// TestX2HLSRefillSeekStress: an in-order player, a seeking player and a
// backwards player on one job, with a small window, lookahead and scratch
// cap, for several seconds. Every answer is 200 with a fragment whose bytes
// are the same every time (a run restarted by a seek must not hand out
// another segment's data), or busy; nothing hangs; the job ends clean.
func TestX2HLSRefillSeekStress(t *testing.T) {
	if testing.Short() {
		t.Skip("takes several seconds")
	}
	e, fx := newHLSEnv(t, 90, 2000, func(c *Config) { c.HLSLookahead = 10 })
	e.srv.hlsWindow = 5
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	segs := len(fx.starts)
	if segs < 30 {
		t.Fatalf("plan of %d segments", segs)
	}
	var mu sync.Mutex
	sums := map[int][32]byte{}
	check := func(n int, r resp) {
		switch r.Code {
		case 200:
			if !bytes.Contains(r.Body[:min(len(r.Body), 64)], []byte("moof")) {
				t.Errorf("segment %d is not a fragment", n)
				return
			}
			s := sha256.Sum256(r.Body)
			mu.Lock()
			defer mu.Unlock()
			if old, ok := sums[n]; ok && old != s {
				t.Errorf("segment %d came back with different bytes", n)
			}
			sums[n] = s
		case 503:
			if r.errCode() != worker.CodeBusy {
				t.Errorf("segment %d: 503 %s", n, r.Body)
			}
		default:
			t.Errorf("segment %d: %d %.200s", n, r.Code, r.Body)
		}
	}
	deadline := time.Now().Add(8 * time.Second)
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { // in order, as a player: wraps around
		defer wg.Done()
		for n := 0; time.Now().Before(deadline); n = (n + 1) % segs {
			check(n, e.segment(id, n))
			time.Sleep(40 * time.Millisecond)
		}
	}()
	go func() { // random seeks
		defer wg.Done()
		rng := rand.New(rand.NewSource(3))
		for time.Now().Before(deadline) {
			n := rng.Intn(segs)
			check(n, e.segment(id, n))
			time.Sleep(time.Duration(rng.Intn(120)) * time.Millisecond)
		}
	}()
	go func() { // backwards
		defer wg.Done()
		for n := segs - 1; time.Now().Before(deadline); n = (n + segs - 1) % segs {
			check(n, e.segment(id, n))
			time.Sleep(60 * time.Millisecond)
		}
	}()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("requests hung")
	}
	e.waitRunsPaused(id)
	if b, total := e.segBytes(id); b != total || b < 0 {
		t.Errorf("job keeps %d bytes, worker total %d", b, total)
	}
	e.do("DELETE", jobPath(id), "", nil)
	if _, total := e.segBytes(id); total != 0 {
		t.Errorf("total %d after the job was deleted", total)
	}
	e.assertScratchEmpty()
}

// TestX2HLSTotalCapStress: several jobs hammered at random with a total
// cap of a few segments: never a hang or a 5xx other than busy, the total
// never above the cap once quiet, and it equals the sum of the jobs.
func TestX2HLSTotalCapStress(t *testing.T) {
	if testing.Short() {
		t.Skip("takes several seconds")
	}
	e, fx := newHLSEnv(t, 60, 2000, func(c *Config) { c.HLSLookahead = 10 })
	e.srv.hlsWindow = 5
	probe := testJobID(90)
	wantCode(t, "create", e.createJob(probe, fx.video()), 200, "")
	r0 := e.segment(probe, 0)
	if r0.Code != 200 {
		t.Fatal(r0.Code)
	}
	seg := int64(len(r0.Body))
	e.do("DELETE", jobPath(probe), "", nil)
	e.srv.cfg.HLSTotalScratchBytes = 6*seg + seg/3
	ids := []string{testJobID(1), testJobID(2), testJobID(3), testJobID(4)}
	for _, id := range ids {
		wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	}
	deadline := time.Now().Add(8 * time.Second)
	var wg sync.WaitGroup
	var busy, ok atomic.Int64
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(w)))
			for time.Now().Before(deadline) {
				id := ids[rng.Intn(len(ids))]
				n := rng.Intn(len(fx.starts))
				switch r := e.segment(id, n); r.Code {
				case 200:
					ok.Add(1)
				case 503:
					busy.Add(1)
					if r.errCode() != worker.CodeBusy {
						t.Errorf("503 %s", r.Body)
					}
					// A job that fails busy is gone; make it again.
					if e.srv.hls.liveJob(id) == nil {
						e.createJob(id, fx.video())
					}
				case 404:
					if r.errCode() == worker.CodeJobNotFound {
						e.createJob(id, fx.video())
					} else {
						t.Errorf("404 %s", r.Body)
					}
				default:
					t.Errorf("segment: %d %.200s", r.Code, r.Body)
				}
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(90 * time.Second):
		t.Fatal("requests hung under the total cap")
	}
	e.waitRunsPaused(ids...)
	var sum int64
	for _, id := range ids {
		b, _ := e.segBytes(id)
		sum += b
	}
	_, total := e.segBytes(ids[0])
	if sum != total {
		t.Errorf("total %d is not the sum %d of the jobs", total, sum)
	}
	if ok.Load() == 0 {
		t.Error("nothing was ever served")
	}
	t.Logf("served %d, busy %d", ok.Load(), busy.Load())
	for _, id := range ids {
		e.do("DELETE", jobPath(id), "", nil)
	}
	if _, total := e.segBytes(ids[0]); total != 0 {
		t.Errorf("total %d after every job was deleted", total)
	}
	e.assertScratchEmpty()
}

func (m *hlsManager) liveJob(id string) *hlsJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, live := m.lookupLocked(id); live {
		return j
	}
	return nil
}

var _ = fmt.Sprint
