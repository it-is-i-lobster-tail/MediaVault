package objectstore

import (
	"bytes"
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

func newFakeStore(t *testing.T) (*fakeS3, *Client, *S3) {
	t.Helper()
	f := newFakeS3(t)
	c := f.client(t)
	s, err := NewS3(c, fakeBucket, "")
	if err != nil {
		t.Fatal(err)
	}
	return f, c, s
}

func TestS3Store(t *testing.T) {
	f, _, s := newFakeStore(t)
	testStore(t, s, 3000)
	if n := f.pendingUploads(); n != 0 {
		t.Errorf("%d multipart uploads left behind", n)
	}
}

func TestS3StoreWithPrefix(t *testing.T) {
	f, c, _ := newFakeStore(t)
	s, err := NewS3(c, fakeBucket, "edge/")
	if err != nil {
		t.Fatal(err)
	}
	testStore(t, s, 3000)
	ctx := t.Context()
	if err := s.Put(ctx, "k", strings.NewReader("x"), 1, nil); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	_, ok := f.objects["edge/k"]
	f.mu.Unlock()
	if !ok {
		t.Error("object not stored under the prefix")
	}
	for _, p := range []string{"edge", "/edge/", "../", "Edge/"} {
		if _, err := NewS3(c, fakeBucket, p); err == nil {
			t.Errorf("prefix %q accepted", p)
		}
	}
}

// A request whose signature does not verify is refused by the fake, so
// every passing test above is also a signature test; this one checks
// the fake does refuse.
func TestFakeRefusesBadSignature(t *testing.T) {
	f := newFakeS3(t)
	c, err := New(Config{Endpoint: f.srv.URL, Region: fakeRegion, AccessKey: testSecret(fakeAccessKey), SecretKey: testSecret("wrong")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.HeadObject(t.Context(), fakeBucket, "k")
	var e *Error
	if !errors.As(err, &e) || e.Status != http.StatusForbidden {
		t.Fatalf("HEAD with a wrong secret: %v", err)
	}
}

func TestMultipartChecksumsAndParts(t *testing.T) {
	f, c, _ := newFakeStore(t)
	var parts, puts atomic.Int32
	f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if r.Method == http.MethodPut {
			puts.Add(1)
			if r.URL.Query().Has("partNumber") {
				parts.Add(1)
			}
			if r.Header.Get("X-Amz-Checksum-Sha256") != checksum(body) {
				t.Errorf("PUT without the body's checksum")
			}
		}
		return false
	})
	b := bytes.Repeat([]byte("0123456789"), 350) // 3500 bytes: 4 parts of 1 KiB
	if err := c.PutStream(t.Context(), fakeBucket, "mp", bytes.NewReader(b), int64(len(b)), nil); err != nil {
		t.Fatal(err)
	}
	if parts.Load() != 4 || puts.Load() != 4 {
		t.Errorf("%d part PUTs of %d PUTs, want 4 of 4", parts.Load(), puts.Load())
	}
	// Unknown size ending on a part boundary.
	parts.Store(0)
	if err := c.PutStream(t.Context(), fakeBucket, "mp2", bytes.NewReader(b[:2048]), -1, nil); err != nil {
		t.Fatal(err)
	}
	if parts.Load() != 2 {
		t.Errorf("%d parts for 2 KiB of unknown size, want 2", parts.Load())
	}
	rc, size, err := c.GetObject(t.Context(), fakeBucket, "mp2", 0, -1)
	if err != nil || size != 2048 {
		t.Fatalf("GetObject = %d, %v", size, err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || !bytes.Equal(got, b[:2048]) {
		t.Errorf("read back %d bytes, %v", len(got), err)
	}
}

func TestPartSize(t *testing.T) {
	c := &Client{minPart: minPartSize, unknownPart: unknownPartSize}
	for _, tc := range []struct{ size, want int64 }{
		{-1, unknownPartSize},
		{0, minPartSize},
		{100 << 30, 12 * mib}, // ceil(100 GiB / 9000) is under 16 MiB
		{500 << 30, 57 * mib},
	} {
		if tc.want < minPartSize {
			tc.want = minPartSize
		}
		got, err := c.partSize(tc.size)
		if err != nil || got != tc.want {
			t.Errorf("partSize(%d) = %d, %v; want %d", tc.size, got, err, tc.want)
		}
		if tc.size > 0 && (tc.size+got-1)/got > maxParts {
			t.Errorf("partSize(%d) needs over 10,000 parts", tc.size)
		}
	}
	if _, err := c.partSize(-2); err == nil {
		t.Error("size -2 accepted")
	}
	if _, err := c.partSize(10 << 40); err == nil {
		t.Error("10 TiB accepted")
	}
}

// Throttling and 5xx answers are retried with backoff; the call succeeds
// once the store recovers.
func TestRetriesThrottlingAndServerErrors(t *testing.T) {
	f, c, _ := newFakeStore(t)
	var fails atomic.Int32
	f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if r.URL.Query().Get("partNumber") == "2" && fails.Add(1) <= 2 {
			if fails.Load() == 1 {
				s3Error(w, http.StatusServiceUnavailable, "SlowDown", "slow down")
			} else {
				s3Error(w, http.StatusInternalServerError, "InternalError", "oops")
			}
			return true
		}
		if r.Method == http.MethodHead && fails.Add(1) <= 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			return true
		}
		return false
	})
	b := bytes.Repeat([]byte("x"), 3000)
	if err := c.PutStream(t.Context(), fakeBucket, "k", bytes.NewReader(b), 3000, nil); err != nil {
		t.Fatalf("PutStream through throttling: %v", err)
	}
	if info, err := c.HeadObject(t.Context(), fakeBucket, "k"); err != nil || info.Size != 3000 {
		t.Fatalf("HeadObject through throttling = %v, %v", info, err)
	}
}

// A part the store refuses fails the Put and aborts the upload; nothing
// is left under the key or in the store's unfinished uploads. Retries
// stop at the policy's attempts.
func TestFailingPartAborts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		code     string
		attempts int32
	}{
		{"refused", http.StatusBadRequest, "InvalidPart", 1},
		{"always 500", http.StatusInternalServerError, "InternalError", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, s := newFakeStore(t)
			var tries atomic.Int32
			f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
				if r.URL.Query().Get("partNumber") == "2" {
					tries.Add(1)
					s3Error(w, tc.status, tc.code, "no")
					return true
				}
				return false
			})
			b := bytes.Repeat([]byte("x"), 3000)
			err := s.Put(t.Context(), "k", bytes.NewReader(b), -1, nil)
			var e *Error
			if !errors.As(err, &e) || e.Code != tc.code {
				t.Fatalf("Put = %v, want the store's %s", err, tc.code)
			}
			if tries.Load() != tc.attempts {
				t.Errorf("part 2 sent %d times, want %d", tries.Load(), tc.attempts)
			}
			if n := f.pendingUploads(); n != 0 {
				t.Errorf("%d uploads left unaborted", n)
			}
			if _, err := s.Head(t.Context(), "k"); !errors.Is(err, ErrNotFound) {
				t.Errorf("Head after a failed Put: %v", err)
			}
		})
	}
}

// A cancelled Put still aborts its upload.
func TestCancelledPutAborts(t *testing.T) {
	f, c, _ := newFakeStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if r.URL.Query().Get("partNumber") == "2" {
			cancel()
		}
		return false
	})
	b := bytes.Repeat([]byte("x"), 5000)
	if err := c.PutStream(ctx, fakeBucket, "k", bytes.NewReader(b), int64(len(b)), nil); err == nil {
		t.Fatal("cancelled Put succeeded")
	}
	if n := f.pendingUploads(); n != 0 {
		t.Errorf("%d uploads left unaborted", n)
	}
}

func TestGetChecksTheAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(w http.ResponseWriter)
		off, n int64
	}{
		{"wrong Content-Range", func(w http.ResponseWriter) {
			w.Header().Set("Content-Range", "bytes 1-4/10")
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte("1234"))
		}, 0, 4},
		{"wrong total", func(w http.ResponseWriter) {
			w.Header().Set("Content-Range", "bytes 0-3/3")
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte("0123"))
		}, 0, 4},
		{"unknown total", func(w http.ResponseWriter) {
			w.Header().Set("Content-Range", "bytes 0-3/*")
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte("0123"))
		}, 0, 4},
		{"range ignored", func(w http.ResponseWriter) {
			w.Write([]byte("0123456789"))
		}, 2, 4},
		{"length disagrees", func(w http.ResponseWriter) {
			w.Header().Set("Content-Range", "bytes 2-5/10")
			w.Header().Set("Content-Length", "3")
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte("234"))
		}, 2, 4},
		{"partial for a whole read", func(w http.ResponseWriter) {
			w.Header().Set("Content-Range", "bytes 0-3/10")
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte("0123"))
		}, 0, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c, _ := newFakeStore(t)
			f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
				tc.answer(w)
				return true
			})
			rc, _, err := c.GetObject(t.Context(), fakeBucket, "k", tc.off, tc.n)
			if err == nil {
				rc.Close()
				t.Fatal("GetObject accepted the answer")
			}
		})
	}
}

func TestGetTruncatedBody(t *testing.T) {
	f, c, _ := newFakeStore(t)
	f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		w.Header().Set("Content-Range", "bytes 0-9/100")
		w.Header().Set("Content-Length", "10")
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte("01234"))
		return true // the handler returns: the connection closes short
	})
	rc, size, err := c.GetObject(t.Context(), fakeBucket, "k", 0, 10)
	if err != nil || size != 100 {
		t.Fatalf("GetObject = %d, %v", size, err)
	}
	defer rc.Close()
	if _, err := io.ReadAll(rc); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("reading a truncated body: %v", err)
	}
}

// A store that stops sending mid-body fails the read within the idle
// timeout, while a reader that is merely slow is not cut off.
func TestGetStalled(t *testing.T) {
	f, c, _ := newFakeStore(t)
	release := make(chan struct{})
	defer close(release)
	f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("0123456789"))
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-release:
		}
		return true
	})
	rc, _, err := c.GetObject(t.Context(), fakeBucket, "k", 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	buf := make([]byte, 10)
	if _, err := io.ReadFull(rc, buf); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * c.idleTO) // a slow consumer: not a stall
	start := time.Now()
	_, err = rc.Read(buf)
	if err == nil || !Retryable(err) {
		t.Fatalf("read from a stalled store: %v", err)
	}
	if d := time.Since(start); d > c.idleTO+2*time.Second {
		t.Fatalf("stalled read took %v", d)
	}
}

// A store that never answers a request fails it within the request
// timeout, every attempt.
func TestStalledHeadTimesOut(t *testing.T) {
	f, c, _ := newFakeStore(t)
	c.reqTO = 200 * time.Millisecond
	c.hc.Transport.(*http.Transport).ResponseHeaderTimeout = time.Hour
	release := make(chan struct{})
	defer close(release)
	f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		select {
		case <-r.Context().Done():
		case <-release:
		}
		return true
	})
	start := time.Now()
	_, err := c.HeadObject(t.Context(), fakeBucket, "k")
	if err == nil || !errors.Is(err, errTimeout) {
		t.Fatalf("HEAD to a silent store: %v", err)
	}
	if d := time.Since(start); d > 4*c.reqTO+2*time.Second {
		t.Fatalf("took %v", d)
	}
}

// A store that stops reading an upload fails it within the idle timeout.
func TestUploadStalled(t *testing.T) {
	hang := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-hang // never reads the body
	}))
	defer srv.Close()
	defer close(hang)
	c, err := New(Config{Endpoint: srv.URL, Region: "r", AccessKey: testSecret("k"), SecretKey: testSecret("s"), IdleTimeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	c.retry.attempts = 1
	start := time.Now()
	b := make([]byte, 64<<20) // more than the socket buffers hold
	err = c.putObject(t.Context(), fakeBucket, "k", b)
	if !errors.Is(err, errTimeout) {
		t.Fatalf("upload to a store that does not read: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
}

// S3 answers 204 to the DELETE of a missing key; a 404 there means the
// bucket is missing, which is an error, not a successful delete.
func TestDeleteMissing(t *testing.T) {
	f, c, _ := newFakeStore(t)
	if err := c.DeleteObject(t.Context(), fakeBucket, "never"); err != nil {
		t.Fatalf("DELETE of a missing key: %v", err)
	}
	f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		s3Error(w, http.StatusNotFound, "NoSuchKey", "gone")
		return true
	})
	if err := c.DeleteObject(t.Context(), fakeBucket, "k"); err == nil || IsNotFound(err) || Retryable(err) {
		t.Fatalf("DELETE answered 404: %v", err)
	}
}

// Credentials never appear in an error or in a printed client or config,
// even when the store quotes them.
func TestCredentialsNeverPrinted(t *testing.T) {
	f, c, _ := newFakeStore(t)
	f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		s3Error(w, http.StatusForbidden, "InvalidAccessKeyId", "No such key: "+fakeAccessKey+" / "+fakeSecretKey)
		return true
	})
	_, err := c.HeadObject(t.Context(), fakeBucket, "k")
	_, _, gerr := c.GetObject(t.Context(), fakeBucket, "k", 0, -1)
	cfg := Config{Endpoint: f.srv.URL, Region: fakeRegion, AccessKey: testSecret(fakeAccessKey), SecretKey: testSecret(fakeSecretKey)}
	for _, s := range []string{
		fmt.Sprint(err), fmt.Sprint(gerr),
		fmt.Sprintf("%v %+v %#v", c, c, *c),
		fmt.Sprintf("%v %+v %#v", cfg, cfg, cfg),
	} {
		if strings.Contains(s, fakeAccessKey) || strings.Contains(s, fakeSecretKey) {
			t.Errorf("credential printed: %s", s)
		}
	}
}

func TestRedirectRefused(t *testing.T) {
	var followed atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { followed.Store(true) }))
	defer other.Close()
	f, c, _ := newFakeStore(t)
	f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
		return true
	})
	if _, err := c.HeadObject(t.Context(), fakeBucket, "k"); err == nil {
		t.Error("redirected HEAD succeeded")
	}
	if followed.Load() {
		t.Error("redirect followed")
	}
}

func TestListAndAbortStaleUploads(t *testing.T) {
	f, c, _ := newFakeStore(t)
	f.uploadsPage = 2
	ctx := t.Context()
	for i := range 5 {
		if _, err := c.CreateMultipartUpload(ctx, fakeBucket, fmt.Sprintf("in/%d", i%3)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.CreateMultipartUpload(ctx, fakeBucket, "other/x"); err != nil {
		t.Fatal(err)
	}
	ups, err := c.ListMultipartUploads(ctx, fakeBucket, "in/")
	if err != nil || len(ups) != 5 {
		t.Fatalf("ListMultipartUploads = %d uploads, %v; want 5 over 3 pages", len(ups), err)
	}
	if n, err := c.AbortStaleUploads(ctx, fakeBucket, "in/", time.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Fatalf("aborted %d fresh uploads, %v", n, err)
	}
	if n, err := c.AbortStaleUploads(ctx, fakeBucket, "in/", time.Now().Add(time.Minute)); err != nil || n != 5 {
		t.Fatalf("aborted %d stale uploads, %v; want 5", n, err)
	}
	if n := f.pendingUploads(); n != 1 {
		t.Errorf("%d uploads left, want the one outside the prefix", n)
	}
}

func TestRetryable(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&Error{Status: 503, Code: "SlowDown"}, true},
		{&Error{Status: 500, Code: "InternalError"}, true},
		{&Error{Status: 429}, true},
		{&Error{Status: 400, Code: "RequestTimeout"}, true},
		{&Error{Status: 200, Code: "InternalError"}, true},
		{&Error{Status: 501, Code: "NotImplemented"}, false},
		{&Error{Status: 404, Code: "NoSuchKey"}, false},
		{&Error{Status: 403, Code: "AccessDenied"}, false},
		{&Error{Status: 400, Code: "BadDigest"}, false},
		{errTimeout, true},
		{io.ErrUnexpectedEOF, true},
		{errors.New("other"), false},
		{context.Canceled, false},
		{fmt.Errorf("x: %w", errSourceBroke), false},
	} {
		if got := Retryable(tc.err); got != tc.want {
			t.Errorf("Retryable(%v) = %v", tc.err, got)
		}
	}
}
