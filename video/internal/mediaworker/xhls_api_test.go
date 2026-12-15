package mediaworker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// TestXJobIDForms: only canonical UUIDs name a job, however they arrive in
// the URL; nothing else reaches the manager or a filesystem path.
func TestXJobIDForms(t *testing.T) {
	e := newEnv(t, nil)
	good := testJobID(1)
	bad := []string{
		"",
		"x",
		strings.Repeat("0", 36),
		"00000000-0000-4000-8000-0000000000011",
		"00000000-0000-4000-8000-00000000001",
		"00000000_0000_4000_8000_000000000001",
		"{00000000-0000-4000-8000-000000000001}",
		"urn:uuid:00000000-0000-4000-8000-000000000001",
		"00000000-0000-4000-8000-000000000001 ",
		" 00000000-0000-4000-8000-000000000001",
		"０００００００００-0000-4000-8000-000000000001", // full-width digits
		"00000000-0000-4000-8000-00000000000١",
		"..",
		"%2e%2e",
		"..%2f..%2fetc%2fpasswd",
		"00000000-0000-4000-8000-000000000001%00",
		"00000000-0000-4000-8000-000000000001/..",
		"00000000-0000-4000-8000-000000000001;x",
	}
	for _, id := range bad {
		for _, c := range []struct{ method, suffix string }{
			{"DELETE", ""}, {"GET", "/init.mp4"}, {"GET", "/segments/0"}, {"PUT", ""},
		} {
			var body []byte
			if c.method == "PUT" {
				body = []byte(`{"root":"films","path":"a.mkv","kind":"video","stream":0,"segment_starts_ms":[0]}`)
			}
			target := worker.PathHLSJobs + "/" + id + c.suffix
			req, err := http.NewRequest(c.method, "http://worker"+strings.ReplaceAll(target, " ", "%20"), bytes.NewReader(body))
			if err != nil {
				continue // not even a request
			}
			rec := httptest.NewRecorder()
			e.srv.ServeHTTP(rec, req)
			if rec.Code/100 == 2 {
				t.Errorf("%s %q: %d", c.method, target, rec.Code)
			}
			if rec.Code == 500 {
				t.Errorf("%s %q: 500 %s", c.method, target, rec.Body)
			}
			assertNoLeak(t, target, rec.Body.Bytes())
		}
	}
	e.assertScratchEmpty()
	// The good form works (an unknown job, not a bad id).
	wantCode(t, "good id", e.initSeg(good), 404, worker.CodeJobNotFound)
}

// TestXUpperAndLowerCaseAreOneJob: job ids are UUIDs, which compare
// case-insensitively; two spellings must not make two jobs (two ffmpegs,
// two scratch dirs, two cap slots) for one id.
func TestXUpperAndLowerCaseAreOneJob(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, nil)
	lower := "0000000a-bcde-4f00-8000-00000000abcd"
	upper := strings.ToUpper(lower)
	wantCode(t, "lower", e.createJob(lower, fx.video()), 200, "")
	other := fx.audio(worker.HLSAudioCopy)
	r := e.createJob(upper, other)
	if r.Code != 409 {
		t.Errorf("same UUID in upper case with a different request: %d %.100s, want a conflict (it is the same job id)", r.Code, r.Body)
	}
	e.do("DELETE", jobPath(lower), "", nil)
	e.do("DELETE", jobPath(upper), "", nil)
	e.assertScratchEmpty()
}

// TestXCreateIdempotenceAndConflict: equal requests are equal however the
// JSON is spelled; any difference is a conflict, also while racing.
func TestXCreateIdempotenceAndConflict(t *testing.T) {
	e, fx := newHLSEnv(t, 14, 6000, nil)
	id := testJobID(1)
	plan, _ := json.Marshal(fx.starts)
	// The plan with its second cut a millisecond later (cut times follow
	// the fixture's keyframes, so they are not spelled out).
	moved, _ := json.Marshal(append([]int64{fx.starts[0], fx.starts[1] + 1}, fx.starts[2:]...))
	raw := func(s string) resp { return e.do("PUT", jobPath(id), "application/json", []byte(s)) }
	base := `{"root":"films","path":"clip.mkv","kind":"audio","stream":1,"audio":{"mode":"aac","channels":2},"segment_starts_ms":` + string(plan) + `}`
	wantCode(t, "create", raw(base), 200, "")
	// Reordered keys, extra whitespace, explicit zero values.
	wantCode(t, "reordered", raw(`{ "segment_starts_ms" : `+string(plan)+`, "stream":1, "kind":"audio", "path":"clip.mkv", "root":"films", "tag_hvc1": false, "audio":{"bit_rate":0,"channels":2,"mode":"aac"} }`), 200, "")
	for name, body := range map[string]string{
		"other channels": strings.Replace(base, `"channels":2`, `"channels":1`, 1),
		"other bitrate":  strings.Replace(base, `"channels":2`, `"channels":2,"bit_rate":96000`, 1),
		"other mode":     strings.Replace(base, `"aac"`, `"eac3"`, 1),
		"other stream":   strings.Replace(base, `"stream":1`, `"stream":2`, 1),
		"other path":     strings.Replace(base, `clip.mkv`, `clip2.mkv`, 1),
		"other root":     strings.Replace(base, `"films"`, `"tv"`, 1),
		"shorter plan":   strings.Replace(base, string(plan), `[0]`, 1),
		"moved start":    strings.Replace(base, string(plan), string(moved), 1),
	} {
		r := raw(body)
		if r.Code != 409 && r.Code != 404 {
			t.Errorf("%s: %d %.120s, want conflict", name, r.Code, r.Body)
		}
	}
	// A conflict changes nothing: still one job, still working.
	if n := len(e.hlsDirs()); n != 1 {
		t.Errorf("%d job dirs", n)
	}
	wantCode(t, "segment", e.segment(id, 0), 200, "")
	e.do("DELETE", jobPath(id), "", nil)

	// Racing creates: the same request all succeed with one job; differing
	// requests: exactly one wins.
	var wg sync.WaitGroup
	codes := make([]int, 10)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := fx.video()
			if i%2 == 1 {
				req = fx.audio(worker.HLSAudioCopy)
			}
			codes[i] = e.createJob(id, req).Code
		}()
	}
	wg.Wait()
	wins := map[int]int{}
	for _, c := range codes {
		wins[c]++
	}
	t.Logf("racing creates with two different requests: %v", wins)
	if wins[200] == 0 || wins[200]+wins[409] != len(codes) {
		t.Errorf("racing creates answered %v", wins)
	}
	// All 200s must be for the same request: those of one parity.
	var par = -1
	for i, c := range codes {
		if c == 200 {
			if par == -1 {
				par = i % 2
			} else if par != i%2 {
				t.Errorf("both request shapes got 200 for one job id: %v", codes)
			}
		}
	}
	if n := len(e.hlsDirs()); n != 1 {
		t.Errorf("%d job dirs after racing creates, want 1", n)
	}
	e.do("DELETE", jobPath(id), "", nil)
	e.assertScratchEmpty()
}

// TestXRacingSameRequestCreates: many identical creates make one job.
func TestXRacingSameRequestCreates(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, nil)
	id := testJobID(7)
	var wg sync.WaitGroup
	bad := make(chan string, 16)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r := e.createJob(id, fx.video()); r.Code != 200 {
				bad <- string(r.Body)
			}
		}()
	}
	wg.Wait()
	close(bad)
	for b := range bad {
		t.Errorf("identical create refused: %.100s", b)
	}
	if n := len(e.hlsDirs()); n != 1 {
		t.Errorf("%d job dirs after 12 identical creates", n)
	}
	e.do("DELETE", jobPath(id), "", nil)
	e.assertScratchEmpty()
}

// TestXCapUnderRace: with a cap of 3, a burst of creates of distinct ids
// admits exactly 3, answers the rest busy, and leaves exactly 3 job dirs
// (no scratch dir or open file from a refused create).
func TestXCapUnderRace(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, func(c *Config) { c.MaxHLSJobs = 3; c.MaxConcurrent = 8 })
	var wg sync.WaitGroup
	var ok, busy, other atomic.Int32
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := e.createJob(testJobID(100+i), fx.video())
			switch {
			case r.Code == 200:
				ok.Add(1)
			case r.Code == 503 && r.errCode() == worker.CodeBusy:
				busy.Add(1)
			default:
				other.Add(1)
				t.Errorf("create %d: %d %.100s", i, r.Code, r.Body)
			}
		}()
	}
	wg.Wait()
	t.Logf("cap 3, 16 racing creates: %d ok, %d busy", ok.Load(), busy.Load())
	if ok.Load() != 3 || busy.Load() != 13 {
		t.Errorf("admitted %d, refused %d; want 3 and 13", ok.Load(), busy.Load())
	}
	if n := len(e.hlsDirs()); n != 3 {
		t.Errorf("%d job dirs, want 3", n)
	}
	e.srv.hls.mu.Lock()
	n := len(e.srv.hls.jobs)
	e.srv.hls.mu.Unlock()
	if n != 3 {
		t.Errorf("%d jobs registered", n)
	}
	// At the cap, the admitted jobs keep working, and a freed slot is reusable.
	for i := 0; i < 16; i++ {
		e.do("DELETE", jobPath(testJobID(100+i)), "", nil)
	}
	wantCode(t, "after deletes", e.createJob(testJobID(200), fx.video()), 200, "")
	e.do("DELETE", jobPath(testJobID(200)), "", nil)
	e.assertScratchEmpty()
}

// TestXCapAndIdleExpiry: idle jobs free their cap slot.
func TestXCapAndIdleExpiry(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, func(c *Config) { c.MaxHLSJobs = 1; c.HLSIdleTimeout = 300 * time.Millisecond })
	wantCode(t, "first", e.createJob(testJobID(1), fx.video()), 200, "")
	wantCode(t, "second at the cap", e.createJob(testJobID(2), fx.video()), 503, worker.CodeBusy)
	eventually(t, 5*time.Second, "slot freed by idle expiry", func() bool {
		return e.createJob(testJobID(2), fx.video()).Code == 200
	})
}

// TestXSegmentNumberForms: only canonical non-negative decimals name a
// segment.
func TestXSegmentNumberForms(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, nil)
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	for _, n := range []string{
		"-0", "00", "007", "+0", " 0", "0 ", "0x0", "0b1", "1_0", "0.0", "1e0", "١", "０", "٠",
		"9223372036854775807", "9223372036854775808", "-9223372036854775809", "4294967296", "18446744073709551616",
		"NaN", "inf", "", "0/1", "..",
	} {
		req, err := http.NewRequest("GET", "http://worker"+jobPath(id)+"/segments/"+n, nil)
		if err != nil {
			continue // not a request a client can send
		}
		rec := httptest.NewRecorder()
		e.srv.ServeHTTP(rec, req)
		r := resp{rec.Code, rec.Header(), rec.Body.Bytes()}
		if r.Code/100 == 2 || r.Code == 500 {
			t.Errorf("segment %q: %d %.100s", n, r.Code, r.Body)
		}
		if r.Code == 404 && r.errCode() == worker.CodeNotFound && n != "" && n != "0/1" && n != ".." {
			// A well-formed number past the end is 404; malformed ones are 400.
			if _, err := strconv.Atoi(n); err != nil || n != strconv.Itoa(mustAtoi(n)) {
				t.Errorf("segment %q: malformed number answered 404, want 400", n)
			}
		}
	}
	wantCode(t, "last", e.segment(id, len(fx.starts)-1), 200, "")
	wantCode(t, "one past", e.segment(id, len(fx.starts)), 404, worker.CodeNotFound)
	wantCode(t, "max int", e.segment(id, 1<<31-1), 404, worker.CodeNotFound)
}

func mustAtoi(s string) int { n, _ := strconv.Atoi(s); return n }

// TestXCreateBodyAbuse: oversized, malformed and odd JSON bodies are
// refused with a bad request and no side effects.
func TestXCreateBodyAbuse(t *testing.T) {
	e, _ := newHLSEnv(t, 8, 6000, nil)
	id := testJobID(1)
	huge := append([]byte(`{"root":"films","path":"clip.mkv","kind":"video","stream":0,"segment_starts_ms":[0`), bytes.Repeat([]byte(" ,1"), 3<<20)...)
	huge = append(huge, ']', '}')
	for name, body := range map[string][]byte{
		"over the cap":        huge,
		"null":                []byte("null"),
		"array":               []byte("[]"),
		"empty":               nil,
		"float start":         []byte(`{"root":"films","path":"clip.mkv","kind":"video","stream":0,"segment_starts_ms":[0,1.5]}`),
		"exponent":            []byte(`{"root":"films","path":"clip.mkv","kind":"video","stream":0,"segment_starts_ms":[0,1e3]}`),
		"huge number":         []byte(`{"root":"films","path":"clip.mkv","kind":"video","stream":0,"segment_starts_ms":[0,99999999999999999999]}`),
		"string start":        []byte(`{"root":"films","path":"clip.mkv","kind":"video","stream":0,"segment_starts_ms":["0"]}`),
		"null plan":           []byte(`{"root":"films","path":"clip.mkv","kind":"video","stream":0,"segment_starts_ms":null}`),
		"negative start":      []byte(`{"root":"films","path":"clip.mkv","kind":"video","stream":0,"segment_starts_ms":[0,-5]}`),
		"min int":             []byte(`{"root":"films","path":"clip.mkv","kind":"video","stream":0,"segment_starts_ms":[0,-9223372036854775808]}`),
		"max int":             []byte(`{"root":"films","path":"clip.mkv","kind":"video","stream":0,"segment_starts_ms":[0,9223372036854775807]}`),
		"stream as string":    []byte(`{"root":"films","path":"clip.mkv","kind":"video","stream":"0","segment_starts_ms":[0]}`),
		"stream huge":         []byte(`{"root":"films","path":"clip.mkv","kind":"video","stream":9223372036854775807,"segment_starts_ms":[0]}`),
		"audio mode empty":    []byte(`{"root":"films","path":"clip.mkv","kind":"audio","stream":1,"audio":{},"segment_starts_ms":[0]}`),
		"audio bitrate huge":  []byte(`{"root":"films","path":"clip.mkv","kind":"audio","stream":1,"audio":{"mode":"aac","bit_rate":9223372036854775807},"segment_starts_ms":[0]}`),
		"audio channels huge": []byte(`{"root":"films","path":"clip.mkv","kind":"audio","stream":1,"audio":{"mode":"aac","channels":9223372036854775807},"segment_starts_ms":[0]}`),
		"root empty":          []byte(`{"root":"","path":"clip.mkv","kind":"video","stream":0,"segment_starts_ms":[0]}`),
		"path empty":          []byte(`{"root":"films","path":"","kind":"video","stream":0,"segment_starts_ms":[0]}`),
	} {
		r := e.do("PUT", jobPath(id), "application/json", body)
		if r.Code/100 != 4 {
			t.Errorf("%s: %d %.100s", name, r.Code, r.Body)
		}
		if len(r.Body) > 600 {
			t.Errorf("%s: error body is %d bytes", name, len(r.Body))
		}
	}
	if n := len(e.hlsDirs()); n != 0 {
		t.Errorf("%d job dirs left by refused creates", n)
	}
	e.assertScratchEmpty()
}

// TestXDensePlan: a plan with absurdly many tiny segments (a cuemarkd bug,
// or a hostile caller) is handled in bounded time without a leak.
func TestXDensePlan(t *testing.T) {
	e, _ := newHLSEnv(t, 20, 6000, func(c *Config) { c.HLSSegmentWait = 15 * time.Second })
	dense := make([]int64, 0, 2000)
	for i := int64(0); i < 2000; i++ {
		dense = append(dense, i*5)
	}
	id := testJobID(1)
	r := e.createJob(id, worker.HLSJobRequest{Root: "films", Path: "clip.mkv", Kind: worker.HLSKindAudio, Stream: 1,
		Audio: &worker.HLSAudio{Mode: worker.HLSAudioCopy}, SegmentStartsMS: dense})
	wantCode(t, "dense create", r, 200, "")
	for _, n := range []int{0, 1, 500, 1999} {
		t0 := time.Now()
		s := e.segment(id, n)
		t.Logf("dense plan (5 ms segments) segment %d: %d in %v (%d bytes)", n, s.Code, time.Since(t0), len(s.Body))
		if s.Code == 500 || s.Code == 504 {
			t.Errorf("segment %d: %d %.100s", n, s.Code, s.Body)
		}
	}
	e.do("DELETE", jobPath(id), "", nil)
	xNoChildren(t, "dense plan")
	e.assertScratchEmpty()
}

// TestXFileChangesUnderAJob: the job holds the file it opened. Replacing,
// unlinking or truncating the path afterwards never serves another file,
// and truncation is a clean verdict, not a 500 or a hang.
func TestXFileChangesUnderAJob(t *testing.T) {
	e, fx := newHLSEnv(t, 30, 2000, func(c *Config) { c.HLSSegmentWait = 10 * time.Second })
	src := filepath.Join(e.root, "clip.mkv")
	orig, _ := os.ReadFile(src)

	// Replaced by a symlink to an outside file after the job was created.
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	os.Remove(src)
	os.Symlink(filepath.Join(e.outside, "secret.txt"), src)
	r := e.segment(id, 2)
	assertNoLeak(t, "segment after symlink swap", r.Body)
	if r.Code != 200 {
		t.Errorf("job on an unlinked-and-replaced file: %d %.100s (the job holds the original file)", r.Code, r.Body)
	}
	e.do("DELETE", jobPath(id), "", nil)

	// Truncated in place after create.
	os.Remove(src)
	os.WriteFile(src, orig, 0o644)
	id = testJobID(2)
	wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	if err := os.Truncate(src, int64(len(orig))/4); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	r = e.segment(id, len(fx.starts)-1)
	t.Logf("last segment of a truncated file: %d %.100s in %v", r.Code, r.Body, time.Since(t0))
	if r.Code != 422 && r.Code != 200 {
		t.Errorf("truncated under a job: %d %.100s", r.Code, r.Body)
	}
	if r.Code != 200 {
		xCheckErrorBody(t, e, "truncated", r, map[string]bool{})
	}
	e.do("DELETE", jobPath(id), "", nil)
	xNoChildren(t, "file changes")
	e.assertScratchEmpty()
}

// TestXHeadRequests: HEAD on init and segments answers headers with the
// real length and no body, over a real server.
func TestXHeadRequests(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 2000, nil)
	ts := httptest.NewServer(e.srv)
	defer ts.Close()
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	getLen := func(path string) (int, []byte) {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	for _, p := range []string{jobPath(id) + "/init.mp4", jobPath(id) + "/segments/1"} {
		code, body := getLen(p)
		if code != 200 {
			t.Fatalf("GET %s: %d", p, code)
		}
		resp, err := http.Head(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		hb, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || len(hb) != 0 || resp.ContentLength != int64(len(body)) {
			t.Errorf("HEAD %s: %d, %d body bytes, Content-Length %d, want 200, 0, %d", p, resp.StatusCode, len(hb), resp.ContentLength, len(body))
		}
	}
	// A HEAD for an unknown job is an error answer with no body.
	resp, err := http.Head(ts.URL + jobPath(testJobID(9)) + "/segments/0")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("HEAD unknown job: %d", resp.StatusCode)
	}
}

// TestXCancelledWaitersReleaseTheJob: requests that give up while waiting
// must not leave the job counted as active (it would never idle out) nor
// leave waiters bookkeeping behind.
func TestXCancelledWaitersReleaseTheJob(t *testing.T) {
	e, fx := newHLSEnv(t, 60, 2000, nil)
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.audio(worker.HLSAudioAAC)), 200, "")
	ts := httptest.NewServer(e.srv)
	defer ts.Close()
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(2+i*7)*time.Millisecond)
			defer cancel()
			n := []int{len(fx.starts) - 1, 0, len(fx.starts) / 2}[i%3]
			req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+jobPath(id)+"/segments/"+strconv.Itoa(n), nil)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()
	j, err := e.srv.hls.get(id)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, 5*time.Second, "cancelled requests to release the job", func() bool {
		j.mu.Lock()
		defer j.mu.Unlock()
		return j.active == 0 && len(j.waiting) == 0
	})
	j.mu.Lock()
	t.Logf("active %d waiting %v", j.active, j.waiting)
	j.mu.Unlock()
}

// TestXCloseWakesWaiters: a request blocked on a segment returns promptly
// when the server closes, not after the segment wait.
func TestXCloseWakesWaiters(t *testing.T) {
	needTools(t)
	needEncoders(t, "libx264", "aac", "ac3")
	mod := xHangingRun(t)
	e := newEnv(t, func(c *Config) { mod(c); c.HLSSegmentWait = time.Minute })
	e.genAV("clip.mkv", 8)
	kf := e.keyframes("clip.mkv", 0)
	fx := hlsFixture{rel: "clip.mkv", starts: planSegments(kf.TimesMS, 2000)}
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	done := make(chan resp, 2)
	go func() { done <- e.segment(id, 1) }()
	go func() { done <- e.initSeg(id) }()
	eventually(t, 10*time.Second, "waiters to be blocked", func() bool { return len(xChildren(t)) > 0 })
	time.Sleep(200 * time.Millisecond)
	t0 := time.Now()
	e.srv.Close()
	for i := 0; i < 2; i++ {
		select {
		case r := <-done:
			if r.Code != 404 || r.errCode() != worker.CodeJobNotFound {
				t.Errorf("waiter after close: %d %.100s", r.Code, r.Body)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("a waiter was still blocked %v after Close", time.Since(t0))
		}
	}
}

// TestXMutationStorm hammers create / segment / delete on the same few ids
// from many goroutines (race detector) and then checks nothing is left.
func TestXMutationStorm(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	e, fx := newHLSEnv(t, 30, 2000, func(c *Config) {
		c.MaxHLSJobs = 3
		c.HLSSegmentWait = 10 * time.Second
		c.HLSIdleTimeout = 200 * time.Millisecond
	})
	deadline := time.Now().Add(6 * time.Second)
	var wg sync.WaitGroup
	for g := 0; g < 10; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; time.Now().Before(deadline); i++ {
				id := testJobID(1 + (g+i)%4)
				var r resp
				switch (g + i) % 5 {
				case 0, 1:
					req := fx.video()
					if (g+i)%2 == 0 {
						req = fx.audio(worker.HLSAudioCopy)
					}
					r = e.createJob(id, req)
				case 2, 3:
					r = e.segment(id, (g*3+i)%len(fx.starts))
				case 4:
					r = e.do("DELETE", jobPath(id), "", nil)
				}
				if r.Code == 500 {
					t.Errorf("500: %.150s", r.Body)
				}
				var eb worker.ErrorBody
				if json.Unmarshal(r.Body, &eb) == nil && eb.Code == worker.CodeInternal {
					t.Errorf("internal error: %.150s", r.Body)
				}
			}
		}()
	}
	wg.Wait()
	for i := 1; i <= 4; i++ {
		e.do("DELETE", jobPath(testJobID(i)), "", nil)
	}
	xNoChildren(t, "after the storm")
	e.assertScratchEmpty()
}
