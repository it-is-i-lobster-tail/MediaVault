package objectstore

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

// TestAbortStaleUploadsBoundary: an upload a minute short of a day old
// survives, one a minute past it is aborted.
func TestAbortStaleUploadsBoundary(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t)
	c := f.client(t)
	s := newFakeS3Store(t, c, fakeBucket)
	under, err := c.CreateMultipartUpload(ctx, fakeBucket, "b/aa/under")
	if err != nil {
		t.Fatal(err)
	}
	over, err := c.CreateMultipartUpload(ctx, fakeBucket, "b/aa/over")
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.uploads[under].initiated = time.Now().Add(-24*time.Hour + time.Minute)
	f.uploads[over].initiated = time.Now().Add(-24*time.Hour - time.Minute)
	f.mu.Unlock()
	if n, err := s.AbortStaleUploads(ctx); err != nil || n != 1 {
		t.Fatalf("aborted %d (%v), want 1", n, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.uploads[under]; !ok {
		t.Error("an upload just under a day old was aborted")
	}
	if _, ok := f.uploads[over]; ok {
		t.Error("an upload just over a day old survived")
	}
}

// TestAbortStaleUploadsFailures: a failing list or abort is a path-free
// *HealthError, never a panic, and leaves the fresh upload alone.
func TestAbortStaleUploadsFailures(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t)
	c := f.client(t)
	s := newFakeS3Store(t, c, fakeBucket)
	id, err := c.CreateMultipartUpload(ctx, fakeBucket, "b/aa/old")
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.uploads[id].initiated = time.Now().Add(-48 * time.Hour)
	f.mu.Unlock()
	for name, hook := range map[string]func(r *http.Request) bool{
		"list":  func(r *http.Request) bool { return r.Method == http.MethodGet && r.URL.Query().Has("uploads") },
		"abort": func(r *http.Request) bool { return r.Method == http.MethodDelete },
	} {
		f.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
			if hook(r) {
				s3Error(w, http.StatusForbidden, "AccessDenied", "denied "+r.URL.Path)
				return true
			}
			return false
		})
		n, err := s.AbortStaleUploads(ctx)
		if err == nil || n != 0 {
			t.Fatalf("%s: n=%d err=%v", name, n, err)
		}
		pathFree(t, name, err, fakeBucket, "denied", "old")
	}
	f.setHook(nil)
	if n, err := s.AbortStaleUploads(ctx); err != nil || n != 1 {
		t.Fatalf("after recovery: %d %v", n, err)
	}
}

// TestReadyOneHeadPerWindow: many concurrent Ready calls send one Head;
// after the window a new one is sent.
func TestReadyOneHeadPerWindow(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t)
	s := newFakeS3Store(t, f.client(t), fakeBucket)
	if err := Check(ctx, s); err != nil {
		t.Fatal(err)
	}
	s.ready.at = time.Time{}
	f.mu.Lock()
	before := f.requests
	f.mu.Unlock()
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Ready(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	f.mu.Lock()
	got := f.requests - before
	f.mu.Unlock()
	if got != 1 {
		t.Fatalf("50 concurrent Ready calls sent %d requests", got)
	}
	time.Sleep(readyTTL + 100*time.Millisecond)
	if err := s.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	got = f.requests - before
	f.mu.Unlock()
	if got != 2 {
		t.Fatalf("after the window: %d requests, want 2", got)
	}
}

// TestReadyShowsFailureWithinThreeSeconds measures the bound the
// readiness probe promises, in both directions.
func TestReadyShowsFailureWithinThreeSeconds(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t)
	s := newFakeS3Store(t, f.client(t), fakeBucket)
	if err := Check(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := s.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	f.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		s3Error(w, http.StatusServiceUnavailable, "ServiceUnavailable", "down")
		return true
	})
	t0 := time.Now()
	for s.Ready(ctx) == nil {
		if time.Since(t0) > 3*time.Second {
			t.Fatal("still ready 3 s after the store failed")
		}
		time.Sleep(50 * time.Millisecond)
	}
	f.setHook(nil)
	t0 = time.Now()
	for s.Ready(ctx) != nil {
		if time.Since(t0) > 3*time.Second {
			t.Fatal("still failing 3 s after the store recovered")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
