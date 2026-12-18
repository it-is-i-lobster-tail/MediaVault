package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestXClientDoesNotFollowRedirects: the worker answers; it never sends
// the client elsewhere. A redirect from a worker that parses hostile media
// must not make MediaVault connect to another host (the trust boundary says
// the worker is the only outbound target) or accept that host's bytes as
// an init or media segment.
func TestXClientDoesNotFollowRedirects(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Length", "11")
		w.Write([]byte("EVIL-SEGMENT"[:11]))
	}))
	defer target.Close()
	ctx := context.Background()
	for _, status := range []int{301, 302, 307, 308} {
		w := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/pwn", status)
		}))
		cl := NewClient(w.URL, nil) // the default client, as MediaVault uses it
		if b, err := cl.HLSInit(ctx, testID); err == nil {
			t.Errorf("%d: init followed the redirect and returned %q", status, b)
		}
		if body, _, err := cl.HLSSegment(ctx, testID, 0); err == nil {
			body.Close()
			t.Errorf("%d: segment followed the redirect", status)
		}
		if _, err := cl.HLSCreate(ctx, testID, HLSJobRequest{SegmentStartsMS: []int64{0}}); err == nil {
			t.Errorf("%d: create (PUT with a body) followed the redirect", status)
		}
		if _, err := cl.Keyframes(ctx, KeyframesRequest{}); err == nil {
			t.Errorf("%d: keyframes followed the redirect", status)
		}
		w.Close()
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("the client connected to the redirect target %d times", n)
	}
}

// TestXHLSCreateAnswerMustMatchTheRequest: the reply to a create names the
// job and the number of segments; an answer that disagrees with the
// request is a broken or hostile worker, and MediaVault would index a plan of
// the wrong length.
func TestXHLSCreateAnswerMustMatchTheRequest(t *testing.T) {
	ctx := context.Background()
	for name, body := range map[string]string{
		"more segments than planned": `{"id":"` + testID + `","segments":5000}`,
		"fewer segments":             `{"id":"` + testID + `","segments":1}`,
		"negative":                   `{"id":"` + testID + `","segments":-3}`,
		"another job id":             `{"id":"00000000-0000-4000-8000-000000000000","segments":3}`,
		"no id":                      `{"segments":3}`,
		"empty object":               `{}`,
		"unknown members only":       `{"x":1}`,
		"null":                       `null`,
	} {
		cl := srv(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) })
		info, err := cl.HLSCreate(ctx, testID, HLSJobRequest{SegmentStartsMS: []int64{0, 6000, 12000}})
		if err == nil {
			t.Errorf("%s: accepted %+v", name, info)
		}
	}
	good := srv(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"id":"`+testID+`","segments":3}`)
	})
	if _, err := good.HLSCreate(ctx, testID, HLSJobRequest{SegmentStartsMS: []int64{0, 6000, 12000}}); err != nil {
		t.Errorf("a matching answer refused: %v", err)
	}
}

// TestXKeyframesAnswerMustBeAPlan: the contract says times are strictly
// increasing; MediaVault's segment planner relies on it.
func TestXKeyframesAnswerMustBeAPlan(t *testing.T) {
	ctx := context.Background()
	for name, body := range map[string]string{
		"decreasing":    `{"times_ms":[0,5000,4000],"duration_ms":9000}`,
		"duplicate":     `{"times_ms":[0,5000,5000],"duration_ms":9000}`,
		"negative":      `{"times_ms":[-1,5000],"duration_ms":9000}`,
		"negative dur":  `{"times_ms":[0,5000],"duration_ms":-9000}`,
		"after the end": `{"times_ms":[0,5000,90000],"duration_ms":9000}`,
	} {
		cl := srv(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) })
		if res, err := cl.Keyframes(ctx, KeyframesRequest{}); err == nil {
			t.Errorf("%s: accepted %+v", name, res)
		}
	}
}

// TestXInitAndSegmentMustNotBeEmpty: an empty 200 is not an init segment
// or a media segment.
func TestXInitAndSegmentMustNotBeEmpty(t *testing.T) {
	ctx := context.Background()
	empty := srv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(200)
	})
	if b, err := empty.HLSInit(ctx, testID); err == nil {
		t.Errorf("empty init accepted (%d bytes)", len(b))
	}
	if body, size, err := empty.HLSSegment(ctx, testID, 0); err == nil {
		body.Close()
		t.Errorf("empty segment accepted (size %d)", size)
	}
	noContent := srv(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	if b, err := noContent.HLSInit(ctx, testID); err == nil {
		t.Errorf("204 init accepted (%d bytes)", len(b))
	}
}

// TestXSubtitleAnswerMustBeWebVTT: the contract says the subtitle is a
// complete WebVTT document.
func TestXSubtitleAnswerMustBeWebVTT(t *testing.T) {
	ctx := context.Background()
	for name, body := range map[string]string{
		"empty":     `{"vtt":""}`,
		"no header": `{"vtt":"hello\n"}`,
		"html":      `{"vtt":"<html><script>alert(1)</script>"}`,
		"missing":   `{}`,
		"null":      `{"vtt":null}`,
	} {
		cl := srv(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) })
		if res, err := cl.Subtitle(ctx, SubtitleRequest{}); err == nil {
			t.Errorf("%s: accepted %.40q", name, res.VTT)
		}
	}
}

// TestXClientAbuseOfLimits: probes of the response caps beyond the
// builder's tests.
func TestXClientAbuseOfLimits(t *testing.T) {
	ctx := context.Background()

	// A lying, huge Content-Length with a short body must not allocate or
	// wait for the length.
	cl := srv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(MaxHLSInitBytes-1))
		w.Write([]byte("short"))
	})
	if b, err := cl.HLSInit(ctx, testID); err == nil {
		t.Errorf("init shorter than its Content-Length returned %d bytes without an error", len(b))
	}

	// Error answers: a megabyte body is capped, and the message is bounded.
	cl = srv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(422)
		fmt.Fprintf(w, `{"code":"failed","message":"%s"}`, strings.Repeat("A", 1<<20))
	})
	_, err := cl.Keyframes(ctx, KeyframesRequest{})
	var we *Error
	if errors.As(err, &we) && len(we.Message) > 4096 {
		t.Errorf("a %d byte worker message is passed on whole (it ends up in scan reports and logs)", len(we.Message))
	}
	_, err = cl.Keyframes(ctx, KeyframesRequest{})
	if err == nil {
		t.Error("oversized error body accepted as success")
	}

	// A body that streams forever (never ends, no length) on init: bounded
	// by MaxHLSInitBytes, and returns.
	cl = srv(t, func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 64<<10)
		for i := 0; i < 1000; i++ {
			if _, err := w.Write(buf); err != nil {
				return
			}
		}
	})
	done := make(chan error, 1)
	go func() { _, err := cl.HLSInit(ctx, testID); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("endless init body accepted")
		}
	case <-time.After(10 * time.Second):
		t.Error("an endless init body kept the client reading")
	}

	// Keyframes and subtitle answers that stream forever are cut at their caps.
	cl = srv(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"times_ms":[`)
		buf := []byte(strings.Repeat("1,", 32<<10))
		for i := 0; i < 2000; i++ {
			if _, err := w.Write(buf); err != nil {
				return
			}
		}
	})
	if _, err := cl.Keyframes(ctx, KeyframesRequest{}); err == nil {
		t.Error("endless keyframes accepted")
	}
}

// TestXSegmentBodyCancel: cancelling the context while a segment body is
// being read unblocks the reader and the connection goroutine does not
// stay behind.
func TestXSegmentBodyCancel(t *testing.T) {
	block := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000000")
		w.WriteHeader(200)
		w.Write(make([]byte, 100))
		w.(http.Flusher).Flush()
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	defer s.Close()
	defer close(block)
	cl := NewClient(s.URL, nil)
	ctx, cancel := context.WithCancel(context.Background())
	body, size, err := cl.HLSSegment(ctx, testID, 0)
	if err != nil || size != 1000000 {
		t.Fatalf("segment: %d %v", size, err)
	}
	got := make(chan error, 1)
	go func() { _, err := io.ReadAll(body); got <- err }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-got:
		if err == nil {
			t.Error("read ended without an error after cancel")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reader still blocked 5 s after the context was cancelled")
	}
	body.Close()
}

// TestXBlockedWorkerHonoursContext: a worker that accepts the connection
// and never answers is given up on when the context ends, for every
// phase-2 call.
func TestXBlockedWorkerHonoursContext(t *testing.T) {
	block := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-block }))
	defer s.Close()
	defer close(block)
	cl := NewClient(s.URL, &http.Client{Transport: &http.Transport{}})
	calls := map[string]func(ctx context.Context) error{
		"keyframes": func(ctx context.Context) error { _, err := cl.Keyframes(ctx, KeyframesRequest{}); return err },
		"subtitle":  func(ctx context.Context) error { _, err := cl.Subtitle(ctx, SubtitleRequest{}); return err },
		"create": func(ctx context.Context) error {
			_, err := cl.HLSCreate(ctx, testID, HLSJobRequest{SegmentStartsMS: []int64{0}})
			return err
		},
		"init": func(ctx context.Context) error { _, err := cl.HLSInit(ctx, testID); return err },
		"segment": func(ctx context.Context) error {
			b, _, err := cl.HLSSegment(ctx, testID, 3)
			if err == nil {
				b.Close()
			}
			return err
		},
		"delete": func(ctx context.Context) error { return cl.HLSDelete(ctx, testID) },
	}
	for name, call := range calls {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		t0 := time.Now()
		err := call(ctx)
		cancel()
		if err == nil {
			t.Errorf("%s: no error from a worker that never answers", name)
		} else if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: %v does not unwrap to the context deadline", name, err)
		}
		if d := time.Since(t0); d > 2*time.Second {
			t.Errorf("%s: %v to give up", name, d)
		}
	}
}

// TestXDeleteOnlyForgivesJobNotFound: HLSDelete treats "no such job" as
// success and nothing else.
func TestXDeleteOnlyForgivesJobNotFound(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		status int
		code   string
		ok     bool
	}{
		{404, CodeJobNotFound, true},
		{404, CodeNotFound, false}, // a route-level 404, not a missing job
		{500, CodeInternal, false},
		{503, CodeBusy, false},
		{400, CodeBadRequest, false},
	} {
		cl := srv(t, func(w http.ResponseWriter, r *http.Request) { writeErr(w, c.status, c.code, "x") })
		err := cl.HLSDelete(ctx, testID)
		if (err == nil) != c.ok {
			t.Errorf("%d %s: %v", c.status, c.code, err)
		}
	}
	// A plain 404 page from a proxy is an error, not "job gone".
	cl := srv(t, func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	if err := cl.HLSDelete(ctx, testID); err == nil {
		t.Error("a proxy's 404 page counted as a deleted job")
	}
	if IsJobNotFound(nil) || IsJobNotFound(errors.New("job_not_found")) || IsJobNotFound(fmt.Errorf("x: %w", &Error{Code: CodeNotFound})) {
		t.Error("IsJobNotFound matches something that is not a job_not_found error")
	}
	if !IsJobNotFound(fmt.Errorf("wrapped: %w", &Error{Code: CodeJobNotFound})) {
		t.Error("IsJobNotFound misses a wrapped error")
	}
}

// TestXErrorClassification: the new codes sort into the right classes for
// the scan (file verdict) and the retry logic.
func TestXErrorClassification(t *testing.T) {
	for _, c := range []struct {
		code string
		file bool
	}{
		{CodeJobNotFound, false},
		{CodeConflict, false},
		{CodeFailed, true},
		{CodeUnsupported, true},
		{CodeTooLarge, true},
		{CodeBusy, false},
	} {
		if got := IsFileError(&Error{Code: c.code}); got != c.file {
			t.Errorf("IsFileError(%s) = %v", c.code, got)
		}
	}
}
