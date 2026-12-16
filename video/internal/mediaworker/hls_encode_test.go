package mediaworker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// The encode pool's line, the cache's share and pause rules, and the
// resumer. Times are not waited out: a run's start is set in the past
// where a rule depends on how long it has run.

// fakeEncodeJob is an encoded job registered in m without a file, holding
// segments of size bytes each at the given indexes.
func fakeEncodeJob(m *hlsManager, id string, segments int, held []int, size int64) *hlsJob {
	ctx, cancel := context.WithCancel(context.Background())
	j := &hlsJob{m: m, id: id, ctx: ctx, cancel: cancel, changed: make(chan struct{}), gone: make(chan struct{}),
		segs: map[int]hlsSegment{}, waiting: map[int]int{}, lastReq: -1, lastUsed: time.Now(),
		req:  worker.HLSJobRequest{Download: true, SegmentStartsMS: make([]int64, segments)},
		spec: hlsSpec{transcode: &transcodeSpec{encode: &encodeOptions{Range: worker.HLSRangeSDR}}}}
	for _, i := range held {
		j.storeLocked(i, hlsSegment{data: make([]byte, 1), size: size})
	}
	m.mu.Lock()
	m.jobs[id] = j
	j.counted = true
	m.encodeJobs.Add(1)
	m.mu.Unlock()
	return j
}

func TestEncodeSlotLine(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.MaxDownloadEncodes = 1 })
	m := e.srv.hls
	if !m.tryPool(poolEncode, false) {
		t.Fatal("free slot not taken")
	}
	// Three requests queue in order; the one first in line gets the slot
	// when it comes free, and nobody jumps the line meanwhile.
	var (
		mu    sync.Mutex
		order []int
		wg    sync.WaitGroup
	)
	for i := range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if m.waitEncodeSlot(context.Background(), 10*time.Second) {
				mu.Lock()
				order = append(order, i)
				mu.Unlock()
				time.Sleep(20 * time.Millisecond)
				m.releasePool(poolEncode)
			}
		}()
		eventually(t, 2*time.Second, "request queued", func() bool {
			m.encMu.Lock()
			defer m.encMu.Unlock()
			return len(m.encQueue) == i+1
		})
	}
	if m.tryPool(poolEncode, false) {
		t.Fatal("a slot went past the line")
	}
	m.releasePool(poolEncode)
	if m.tryPool(poolEncode, false) {
		t.Error("a freed slot went to someone not in line while the line waits")
	}
	wg.Wait()
	if len(order) != 3 || order[0] != 0 || order[1] != 1 || order[2] != 2 {
		t.Errorf("slots went to %v, want first come first served", order)
	}
	if n := m.encodes.Load(); n != 0 {
		t.Errorf("%d encode slots still taken", n)
	}

	// A request that gives up leaves the line, and the slot goes on.
	if !m.tryPool(poolEncode, false) {
		t.Fatal("free slot not taken")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool)
	go func() { done <- m.waitEncodeSlot(ctx, 10*time.Second) }()
	eventually(t, 2*time.Second, "request queued", func() bool { return m.encodeWaiting() })
	cancel()
	if <-done {
		t.Error("cancelled request got a slot")
	}
	if m.encodeWaiting() {
		t.Error("cancelled request still in line")
	}
	m.releasePool(poolEncode)
	if !m.tryPool(poolEncode, false) {
		t.Error("slot not free after the line emptied")
	}
	m.releasePool(poolEncode)
	// The encode pool is not the transcode pools.
	if m.transcodes.Load() != 0 || m.gpuTranscodes.Load() != 0 {
		t.Error("an encode slot counted in a transcode pool")
	}
}

func TestEncodePauseRules(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.DownloadCacheBytes = 1000 })
	m := e.srv.hls
	a := fakeEncodeJob(m, testJobID(601), 20, []int{0, 1, 2}, 100)
	b := fakeEncodeJob(m, testJobID(602), 20, nil, 100)
	defer a.close()
	defer b.close()
	if got := m.cacheShare(); got != 500 {
		t.Fatalf("share %d, want 500 (1000 among 2 jobs)", got)
	}
	if m.cache.Load() != 300 || m.total.Load() != 0 {
		t.Errorf("cache %d, total %d: encoded segments count in the cache only", m.cache.Load(), m.total.Load())
	}
	// Past the lookahead of the newest request (none yet), so only room
	// for the next segment decides.
	r := &hlsRun{began: time.Now(), next: 1 + hlsTranscodeLookahead}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pauseEncodeLocked(r) {
		t.Error("paused with room for its next segment and nobody waiting")
	}
	a.storeLocked(3, hlsSegment{data: make([]byte, 1), size: 200})
	if !a.pauseEncodeLocked(r) {
		t.Error("not paused without room for its next segment")
	}
	r.next = hlsTranscodeLookahead - 1 // the last one a device at -1 is owed
	if a.pauseEncodeLocked(r) {
		t.Error("paused inside the lookahead of the newest request")
	}
	r.next = 1 + hlsTranscodeLookahead
	a.removeSegLocked(3, a.segs[3])

	// Another request in line: a run under its quantum goes on, one past
	// it gives up its slot.
	ch := make(chan struct{}, 1)
	m.encMu.Lock()
	m.encQueue = append(m.encQueue, ch)
	m.encMu.Unlock()
	if a.pauseEncodeLocked(r) {
		t.Error("paused inside its quantum")
	}
	r.began = time.Now().Add(-encodeQuantum)
	if !a.pauseEncodeLocked(r) {
		t.Error("kept its slot past its quantum while a request waits")
	}
	m.encMu.Lock()
	m.encQueue = nil
	m.encMu.Unlock()
	if a.pauseEncodeLocked(r) {
		t.Error("paused past its quantum with nobody waiting")
	}
	if a.lookahead() != worker.MaxHLSSegments {
		t.Error("a cached encode has a lookahead bound")
	}
}

func TestEncodeLookaheadWithoutCache(t *testing.T) {
	e := newEnv(t, nil)
	m := e.srv.hls
	a := fakeEncodeJob(m, testJobID(603), 20, nil, 100)
	defer a.close()
	if a.lookahead() != hlsTranscodeLookahead {
		t.Errorf("lookahead %d, want %d", a.lookahead(), hlsTranscodeLookahead)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pauseEncodeLocked(&hlsRun{began: time.Now()}) {
		t.Error("without a cache, only the lookahead stops an encode")
	}
}

func TestEncodeTrimCache(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.DownloadCacheBytes = 1000 })
	m := e.srv.hls
	// a filled the whole cache alone; b's arrival halves every share.
	a := fakeEncodeJob(m, testJobID(611), 20, []int{2, 3, 4, 5, 6, 7, 8, 9, 10, 11}, 100)
	defer a.close()
	a.mu.Lock()
	a.lastReq = 4
	a.waiting[11] = 1 // a request waits on the farthest one
	a.mu.Unlock()
	b := fakeEncodeJob(m, testJobID(612), 20, []int{0, 1, 2}, 100)
	defer b.close()
	m.trimCache()
	// Only segment 10 may go: 0 to 9 are within the lookahead of the
	// request at 4 (the device gets them whatever the cache holds), and a
	// request waits on 11.
	if m.cache.Load() != 1200 {
		t.Fatalf("cache %d, want 1200 (segment 10 dropped)", m.cache.Load())
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, i := range []int{2, 3, 4, 5, 6, 7, 8, 9, 11} {
		if _, ok := a.segs[i]; !ok {
			t.Errorf("segment %d dropped (within the lookahead, or waited for)", i)
		}
	}
	if _, ok := a.segs[10]; ok {
		t.Error("segment 10 kept: past the lookahead and over the share, it goes")
	}
}

// encodeStatus reads a job's status.
func encodeStatus(t *testing.T, e *env, id string) worker.HLSJobStatus {
	t.Helper()
	r := e.do("GET", jobPath(id), "", nil)
	if r.Code != 200 {
		t.Fatalf("status: %d %s", r.Code, r.Body)
	}
	var st worker.HLSJobStatus
	if err := json.Unmarshal(r.Body, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// TestEncodeBackgroundReal: with a cache, an encode goes on without any
// request once its device fetched the init, up to the end; without one it
// stops a few segments past the last request.
func TestEncodeBackgroundReal(t *testing.T) {
	for _, c := range []struct {
		name  string
		cache int64
		want  int
	}{{"cache", 1 << 30, 9}, {"no cache", 0, 1 + hlsTranscodeLookahead}} {
		t.Run(c.name, func(t *testing.T) {
			e := encodeEnv(t, func(cfg *Config) { cfg.DownloadCacheBytes = c.cache })
			encodeSource(e, "bg.mp4", "320x180", "27")
			starts := uniformPlan(27_000, 3000)
			id := testJobID(620)
			req := encodeRequest("bg.mp4", starts, 320, 180, 1_000_000, 28, worker.HLSRangeSDR)
			wantCode(t, "create", e.createJob(id, req), 200, "")
			wantCode(t, "init", e.initSeg(id), 200, "")
			wantCode(t, "segment 0", e.segment(id, 0), 200, "")
			eventually(t, 60*time.Second, "encoded in the background", func() bool {
				return len(encodeStatus(t, e, id).Stored) >= c.want
			})
			time.Sleep(2 * time.Second)
			if got := len(encodeStatus(t, e, id).Stored); got != c.want {
				t.Errorf("%d segments held, want %d", got, c.want)
			}
			h := e.srv.downloadHealth()
			if h == nil || h.CacheMaxBytes != c.cache || h.CacheBytes <= 0 || h.MaxEncodes != 1 {
				t.Errorf("health %+v", h)
			}
			// What was encoded ahead is served without another encode.
			runs := func() int {
				j, _ := e.srv.hls.get(id)
				j.mu.Lock()
				defer j.mu.Unlock()
				return j.runs
			}
			before := runs()
			for n := 1; n < c.want; n++ {
				wantCode(t, "segment", e.segment(id, n), 200, "")
			}
			if after := runs(); after != before && c.cache > 0 {
				t.Errorf("%d more runs to serve segments already encoded", after-before)
			}
		})
	}
}

// TestEncodeFairnessReal: two grants fetched at once through one encode
// slot both complete, each request waiting its turn instead of being told
// busy.
func TestEncodeFairnessReal(t *testing.T) {
	e := encodeEnv(t, func(c *Config) { c.MaxDownloadEncodes = 1 })
	encodeSource(e, "fair.mp4", "320x180", "19")
	starts := uniformPlan(19_000, 3000)
	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for g := range 2 {
		id := testJobID(630 + g)
		req := encodeRequest("fair.mp4", starts, 320, 180, 1_000_000, 28, worker.HLSRangeSDR)
		req.Group = testJobID(640 + g)
		wantCode(t, "create", e.createJob(id, req), 200, "")
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r := e.initSeg(id); r.Code != 200 {
				errs <- "init: " + string(r.Body)
			}
			for n := range starts {
				if r := e.segment(id, n); r.Code != 200 {
					errs <- "segment: " + string(r.Body)
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for s := range errs {
		t.Error(s)
	}
	if n := e.srv.hls.encodes.Load(); n > 1 {
		t.Errorf("%d encode slots taken, the pool holds 1", n)
	}
}

// box builds an MP4 box.
func box(typ string, body ...[]byte) []byte {
	b := slices.Concat(body...)
	return slices.Concat(binary.BigEndian.AppendUint32(nil, uint32(8+len(b))), []byte(typ), b)
}

func TestDropEmptySdtp(t *testing.T) {
	stts := box("stts", make([]byte, 8))
	stsc := box("stsc", make([]byte, 8))
	build := func(stbl ...[]byte) []byte {
		return slices.Concat(box("ftyp", []byte("iso6")),
			box("moov", box("mvhd", make([]byte, 4)), box("trak", box("mdia", box("minf", box("stbl", stbl...))))))
	}
	with := build(stts, box("sdtp", make([]byte, 4)), stsc)
	without := build(stts, stsc)
	if got := dropEmptySdtp(with); !bytes.Equal(got, without) {
		t.Errorf("sdtp not dropped cleanly:\n%x\n%x", got, without)
	}
	if got := dropEmptySdtp(without); !bytes.Equal(got, without) {
		t.Error("an init without sdtp changed")
	}
	full := build(stts, box("sdtp", make([]byte, 6)), stsc)
	if got := dropEmptySdtp(full); !bytes.Equal(got, full) {
		t.Error("an sdtp with entries was dropped")
	}
	if got := dropEmptySdtp([]byte{0, 0, 0, 99, 'm'}); !bytes.Equal(got, []byte{0, 0, 0, 99, 'm'}) {
		t.Error("a truncated init changed")
	}
}
