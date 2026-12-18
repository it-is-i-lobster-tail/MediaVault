package objectstore

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newFakeS3Store(t *testing.T, c *Client, bucket string) *S3 {
	t.Helper()
	s, err := NewS3(c, bucket, "")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestCheckLeavesOnlyReadyKey: the canary is gone after the check, and
// ReadyKey is what remains, on both adapters.
func TestCheckLeavesOnlyReadyKey(t *testing.T) {
	ctx := context.Background()
	fs, err := NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	f := newFakeS3(t)
	for name, s := range map[string]Backend{"fs": fs, "s3": newFakeS3Store(t, f.client(t), fakeBucket)} {
		if err := s.Ready(ctx); err == nil {
			t.Fatalf("%s: ready before the check", name)
		}
		if err := Check(ctx, s); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		entries, _, err := s.List(ctx, "health/", "", 0)
		if err != nil || len(entries) != 1 || entries[0].Key != ReadyKey {
			t.Fatalf("%s: health/ holds %v (%v)", name, entries, err)
		}
	}
}

// TestAbortStaleUploads: an upload unfinished for more than a day is
// aborted, one started an hour ago (a process just restarted may still
// be sending it) is left alone.
func TestAbortStaleUploads(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t)
	c := f.client(t)
	s := newFakeS3Store(t, c, fakeBucket)
	stale, err := c.CreateMultipartUpload(ctx, fakeBucket, "b/aa/stale")
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := c.CreateMultipartUpload(ctx, fakeBucket, "b/aa/fresh")
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.uploads[stale].initiated = time.Now().Add(-25 * time.Hour)
	f.uploads[fresh].initiated = time.Now().Add(-time.Hour)
	f.mu.Unlock()
	if n, err := s.AbortStaleUploads(ctx); err != nil || n != 1 {
		t.Fatalf("aborted %d (%v), want 1", n, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.uploads[stale]; ok {
		t.Error("the stale upload is still there")
	}
	if _, ok := f.uploads[fresh]; !ok {
		t.Error("the fresh upload was aborted")
	}
}

// TestCheckFaults: each wrong setting fails the check with the fault
// that names it.
func TestCheckFaults(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t)
	client := func(access, secret, region string) *Client {
		c, err := New(Config{Endpoint: f.srv.URL, Region: region, AccessKey: testSecret(access), SecretKey: testSecret(secret), RequestTimeout: 2 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		c.retry.base, c.retry.max = time.Millisecond, 5*time.Millisecond
		return c
	}
	dead := newFakeS3(t)
	dead.srv.Close()
	deadClient, err := New(Config{Endpoint: dead.srv.URL, Region: fakeRegion, AccessKey: testSecret(fakeAccessKey), SecretKey: testSecret(fakeSecretKey), RequestTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	deadClient.retry.base, deadClient.retry.max = time.Millisecond, 5*time.Millisecond
	cases := []struct {
		name string
		s    *S3
		want Fault
		code string
	}{
		{"wrong secret", newFakeS3Store(t, client(fakeAccessKey, "wrong-secret", fakeRegion), fakeBucket), FaultSecretKey, "SignatureDoesNotMatch"},
		{"unknown access key", newFakeS3Store(t, client("GKnobody", fakeSecretKey, fakeRegion), fakeBucket), FaultAccessKey, "InvalidAccessKeyId"},
		{"unknown bucket", newFakeS3Store(t, client(fakeAccessKey, fakeSecretKey, fakeRegion), "no-such-bucket"), FaultBucket, "NoSuchBucket"},
		{"store down", newFakeS3Store(t, deadClient, fakeBucket), FaultEndpoint, ""},
	}
	for _, c := range cases {
		err := Check(ctx, c.s)
		if err == nil {
			t.Fatalf("%s: the check passed", c.name)
		}
		if got, code := FaultOf(err); got != c.want || code != c.code {
			t.Fatalf("%s: fault %d %q, want %d %q (%v)", c.name, got, code, c.want, c.code, err)
		}
		pathFree(t, c.name, err, "health/", c.s.bucket, strings.TrimPrefix(f.srv.URL, "http://"), strings.TrimPrefix(dead.srv.URL, "http://"))
	}
}

// TestCheckClockSkew: a store that finds the request's time too far from
// its own is FaultClock, and its Date says by how much.
func TestCheckClockSkew(t *testing.T) {
	f := newFakeS3(t)
	c, err := New(Config{Endpoint: f.srv.URL, Region: fakeRegion, AccessKey: testSecret(fakeAccessKey), SecretKey: testSecret(fakeSecretKey),
		Now: func() time.Time { return time.Now().Add(-time.Hour) }})
	if err != nil {
		t.Fatal(err)
	}
	err = Check(context.Background(), newFakeS3Store(t, c, fakeBucket))
	if got, _ := FaultOf(err); got != FaultClock {
		t.Fatalf("fault %d (%v)", got, err)
	}
	skew, ok := ClockSkew(err, time.Now().Add(-time.Hour))
	if !ok || skew > -59*time.Minute || skew < -61*time.Minute {
		t.Fatalf("skew %v %t", skew, ok)
	}
}

// TestReadyFollowsTheStore: Ready fails within a few seconds of the store
// going away and passes again once it is back.
func TestReadyFollowsTheStore(t *testing.T) {
	ctx := context.Background()
	f := newFakeS3(t)
	s := newFakeS3Store(t, f.client(t), fakeBucket)
	if err := Check(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := s.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	// A cached answer costs no request.
	f.mu.Lock()
	before := f.requests
	f.mu.Unlock()
	if err := s.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	if f.requests != before {
		t.Fatalf("a second Ready within the cache sent %d requests", f.requests-before)
	}
	f.mu.Unlock()

	f.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		s3Error(w, http.StatusServiceUnavailable, "ServiceUnavailable", "down")
		return true
	})
	waitReady(t, s, false)
	f.setHook(nil)
	waitReady(t, s, true)
}

func waitReady(t *testing.T, s Backend, want bool) {
	t.Helper()
	start := time.Now()
	for {
		err := s.Ready(context.Background())
		if (err == nil) == want {
			if el := time.Since(start); el > 5*time.Second {
				t.Fatalf("Ready took %v to become %t", el, want)
			}
			return
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("Ready still %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestReadyWithoutReadyKey: a bucket that lost its objects is not ready,
// even though it answers.
func TestReadyWithoutReadyKey(t *testing.T) {
	ctx := context.Background()
	fs, err := NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	if err := Check(ctx, fs); err != nil {
		t.Fatal(err)
	}
	if err := fs.Delete(ctx, ReadyKey); err != nil {
		t.Fatal(err)
	}
	fs.ready.at = time.Time{}
	if err := fs.Ready(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Ready without %s: %v", ReadyKey, err)
	}
}

// pathFree fails when err's text holds any of the names, and when it is
// not a *HealthError.
func pathFree(t *testing.T, name string, err error, names ...string) {
	t.Helper()
	var he *HealthError
	if !errors.As(err, &he) {
		t.Fatalf("%s: %T is not a *HealthError", name, err)
	}
	for _, n := range names {
		if n != "" && strings.Contains(err.Error(), n) {
			t.Fatalf("%s: %q holds %q", name, err.Error(), n)
		}
	}
}

// TestHealthErrorsArePathFree: whatever fails, the text of a Check or
// Ready error says the step, the kind and the class, and never the key,
// the directory, the endpoint or the bucket, even when the store's own
// message quotes them.
func TestHealthErrorsArePathFree(t *testing.T) {
	ctx := context.Background()

	dir := t.TempDir()
	store := filepath.Join(dir, "objects")
	fs, err := NewFS(store)
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	if err := os.Chmod(store, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := Check(ctx, fs); err == nil {
		if os.Geteuid() != 0 {
			t.Fatal("the check passed in a read-only directory")
		}
	} else {
		pathFree(t, "fs check", err, "health/", dir)
		if !strings.Contains(err.Error(), "fs store") || !strings.Contains(err.Error(), "errno") {
			t.Fatalf("fs check: %q", err.Error())
		}
	}
	if err := os.Chmod(store, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := fs.Delete(ctx, ReadyKey); err != nil {
		t.Fatal(err)
	}
	fs.ready.at = time.Time{}
	err = fs.Ready(ctx)
	pathFree(t, "fs ready", err, "health/", dir)

	f := newFakeS3(t)
	s := newFakeS3Store(t, f.client(t), fakeBucket)
	host := strings.TrimPrefix(f.srv.URL, "http://")
	f.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		s3Error(w, http.StatusForbidden, "AccessDenied", "denied "+r.URL.Path+" at "+host)
		return true
	})
	err = Check(ctx, s)
	pathFree(t, "s3 check", err, "health/", fakeBucket, host, "denied")
	if !strings.Contains(err.Error(), "s3 store") || !strings.Contains(err.Error(), "HTTP 403 AccessDenied") {
		t.Fatalf("s3 check: %q", err.Error())
	}
	err = s.Ready(ctx)
	pathFree(t, "s3 ready", err, "health/", fakeBucket, host, "denied")
	_, err = s.AbortStaleUploads(ctx)
	pathFree(t, "s3 stale uploads", err, fakeBucket, host, "denied")
	f.setHook(func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		s3Error(w, http.StatusForbidden, "Bad <"+r.URL.Path+">", "x")
		return true
	})
	s.ready.at = time.Time{}
	if err := s.Ready(ctx); !strings.HasSuffix(err.Error(), "(HTTP 403)") {
		t.Fatalf("a code that is not one: %q", err.Error())
	}
}
