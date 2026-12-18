package objectstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// backend is a store reachable through an intercepting front, so a test can
// make the store drop an upload or lose an answer at an exact request.
type backend struct {
	direct *Client // talks to the store itself
	front  *Client // talks through the interceptor
	bucket string
	prefix string
	part   int64
	hook   atomic.Value // func(w, r) bool
	// early lets the store answer before the request body is in, as a
	// real store may; by default the front reads the body first.
	early bool
}

func (b *backend) setHook(h func(w http.ResponseWriter, r *http.Request, forward func(http.ResponseWriter)) bool) {
	b.hook.Store(h)
}

func newBackend(t *testing.T, garage bool) *backend {
	t.Helper()
	b := &backend{}
	var upstream http.Handler
	var endpoint string
	if garage {
		env := func(k string) string { return os.Getenv("MEDIAVAULT_TEST_S3_" + k) }
		if env("ENDPOINT") == "" {
			t.Skip("MEDIAVAULT_TEST_S3_ENDPOINT is not set")
		}
		u, _ := url.Parse(env("ENDPOINT"))
		upstream = httputil.NewSingleHostReverseProxy(u) // keeps the client's Host, which is what was signed
		endpoint = env("ENDPOINT")
		b.bucket = env("BUCKET")
		b.part = 5 * mib
		b.prefix = "verify-" + strings.ToLower(rand.Text()[:10]) + "/"
		mk := func(ep string) *Client {
			c, err := New(Config{Endpoint: ep, Region: env("REGION"), AccessKey: testSecret(env("ACCESS_KEY")), SecretKey: testSecret(env("SECRET_KEY")),
				RequestTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			c.minPart, c.unknownPart = b.part, b.part
			return c
		}
		front := httptest.NewServer(http.HandlerFunc(b.serve(upstream)))
		t.Cleanup(front.Close)
		b.direct, b.front = mk(endpoint), mk(front.URL)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			objs, _, _ := b.direct.ListObjects(ctx, b.bucket, b.prefix, "", 1000)
			for _, o := range objs {
				b.direct.DeleteObject(ctx, b.bucket, o.Key)
			}
			b.direct.AbortStaleUploads(ctx, b.bucket, b.prefix, time.Now().Add(time.Hour))
		})
		return b
	}
	f := newFakeS3(t)
	upstream = http.HandlerFunc(f.serve)
	b.bucket, b.part = fakeBucket, 1024
	front := httptest.NewServer(http.HandlerFunc(b.serve(upstream)))
	t.Cleanup(front.Close)
	b.direct, b.front = f.client(t), clientFor(t, front.URL)
	b.front.idleTO, b.front.reqTO = 10*time.Second, 10*time.Second
	return b
}

func (b *backend) serve(upstream http.Handler) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		if !b.early && r.Body != nil {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		forward := func(w http.ResponseWriter) { upstream.ServeHTTP(w, r) }
		if h, _ := b.hook.Load().(func(http.ResponseWriter, *http.Request, func(http.ResponseWriter)) bool); h != nil && h(w, r, forward) {
			return
		}
		forward(w)
	}
}

func (b *backend) pending(t *testing.T) int {
	t.Helper()
	ups, err := b.direct.ListMultipartUploads(context.Background(), b.bucket, b.prefix)
	if err != nil {
		t.Fatal(err)
	}
	return len(ups)
}

func (b *backend) content(t *testing.T, key string) ([]byte, error) {
	rc, _, err := b.direct.GetObject(context.Background(), b.bucket, b.prefix+key, 0, -1)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

type discard struct{ http.ResponseWriter }

func (discard) Write(p []byte) (int, error) { return len(p), nil }
func (discard) WriteHeader(int)             {}
func (d discard) Header() http.Header       { return http.Header{} }

func isPart(r *http.Request, n string) bool {
	return r.Method == "PUT" && r.URL.Query().Get("partNumber") == n
}
func isComplete(r *http.Request) bool {
	return r.Method == "POST" && r.URL.Query().Has("uploadId")
}

// A put whose upload the store dropped is settled by reading the key back.
func TestVerifyDroppedUploadSettlement(t *testing.T) {
	for _, c := range []struct {
		name          string
		garage, early bool
	}{{"fake", false, false}, {"garage", true, false}, {"garage-early-answers", true, true}, {"fake-early-answers", false, true}} {
		garage := c.garage
		t.Run(c.name, func(t *testing.T) {
			b := newBackend(t, garage)
			b.early = c.early
			ctx := t.Context()
			s, err := NewS3(b.front, b.bucket, b.prefix)
			if err != nil {
				t.Fatal(err)
			}
			body := make([]byte, 3*b.part+17)
			rand.Read(body)
			other := make([]byte, len(body))
			rand.Read(other)
			sum := sha512.Sum384(body)
			dropAt := func(match func(*http.Request) bool, forwardAfter bool) {
				var once sync.Once
				b.setHook(func(w http.ResponseWriter, r *http.Request, fwd func(http.ResponseWriter)) bool {
					if !match(r) {
						return false
					}
					hit := false
					once.Do(func() { hit = true })
					if !hit {
						return false
					}
					b.direct.AbortMultipartUpload(ctx, b.bucket, strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/"+b.bucket+"/"), ""), r.URL.Query().Get("uploadId"))
					return false // then the request reaches a store that no longer knows the upload
				})
			}
			reset := func(key string) {
				b.setHook(nil)
				b.direct.DeleteObject(ctx, b.bucket, b.prefix+key)
			}
			put := func(key string, data []byte, size int64, d []byte) error {
				return s.Put(ctx, key, bytes.NewReader(data), size, d)
			}
			// (a) Complete succeeded at the store, the answer was lost.
			for _, d := range [][]byte{sum[:], nil} {
				reset("a")
				var once sync.Once
				b.setHook(func(w http.ResponseWriter, r *http.Request, fwd func(http.ResponseWriter)) bool {
					if !isComplete(r) {
						return false
					}
					lost := false
					once.Do(func() { lost = true })
					if !lost {
						return false
					}
					fwd(discard{w})
					http.Error(w, "<Error><Code>InternalError</Code><Message>lost</Message></Error>", 500)
					return true
				})
				if err := put("a", body, int64(len(body)), d); err != nil {
					t.Errorf("(a) digest=%v: Put = %v, want nil", d != nil, err)
				}
				if got, err := b.content(t, "a"); err != nil || !bytes.Equal(got, body) {
					t.Errorf("(a) key holds %d bytes, %v", len(got), err)
				}
			}
			// (b) dropped, the key holds other bytes of the same size, digest given.
			for _, at := range []string{"part2", "complete"} {
				for _, size := range []int64{int64(len(body)), -1} {
					reset("b")
					if err := b.direct.PutStream(ctx, b.bucket, b.prefix+"b", bytes.NewReader(other), int64(len(other)), nil); err != nil {
						t.Fatal(err)
					}
					if at == "part2" {
						dropAt(func(r *http.Request) bool { return isPart(r, "2") }, false)
					} else {
						dropAt(isComplete, false)
					}
					err := put("b", body, size, sum[:])
					if err == nil || errors.Is(err, ErrNotFound) || Retryable(err) {
						t.Errorf("(b) %s size %d: err = %v (notfound %v, retryable %v)", at, size, err, errors.Is(err, ErrNotFound), Retryable(err))
					}
					if got, _ := b.content(t, "b"); !bytes.Equal(got, other) {
						t.Errorf("(b) %s: the other object was disturbed", at)
					}
				}
			}
			// (c) same, with no digest: what happens?
			reset("c")
			b.direct.PutStream(ctx, b.bucket, b.prefix+"c", bytes.NewReader(other), int64(len(other)), nil)
			dropAt(func(r *http.Request) bool { return isPart(r, "2") }, false)
			for _, size := range []int64{int64(len(body)), -1} {
				errC := put("c", body, size, nil)
				if errC == nil || errors.Is(errC, ErrNotFound) || Retryable(errC) || !strings.Contains(errC.Error(), "outcome") {
					t.Errorf("(c) size %d, no digest, other bytes of the same size: Put = %v", size, errC)
				}
				dropAt(func(r *http.Request) bool { return isPart(r, "2") }, false)
			}
			// (c+) the key holds this put's own bytes after a drop: success, with or without a digest.
			for _, d := range [][]byte{nil, sum[:]} {
				for _, size := range []int64{int64(len(body)), -1} {
					reset("c2")
					b.direct.PutStream(ctx, b.bucket, b.prefix+"c2", bytes.NewReader(body), int64(len(body)), nil)
					dropAt(func(r *http.Request) bool { return isPart(r, "2") }, false)
					if err := put("c2", body, size, d); err != nil {
						t.Errorf("(c+) digest=%v size %d: own bytes present after a drop: %v", d != nil, size, err)
					}
				}
			}
			// (d) dropped, key absent.
			for _, at := range []string{"part2", "complete"} {
				reset("d")
				if at == "part2" {
					dropAt(func(r *http.Request) bool { return isPart(r, "2") }, false)
				} else {
					dropAt(isComplete, false)
				}
				err := put("d", body, int64(len(body)), sum[:])
				if err == nil || errors.Is(err, ErrNotFound) || Retryable(err) || !strings.Contains(err.Error(), "outcome") {
					t.Errorf("(d) %s: %v", at, err)
				}
				if _, err := s.Head(ctx, "d"); !errors.Is(err, ErrNotFound) {
					t.Errorf("(d) %s: key exists: %v", at, err)
				}
			}
			// (e) the source fails after the drop.
			boom := errors.New("source broke")
			for _, size := range []int64{int64(len(body)), -1} {
				reset("e2")
				b.direct.PutStream(ctx, b.bucket, b.prefix+"e2", bytes.NewReader(body), int64(len(body)), nil)
				dropAt(func(r *http.Request) bool { return isPart(r, "2") }, false)
				src := io.MultiReader(bytes.NewReader(body[:2*b.part+5]), failing{boom})
				err := s.Put(ctx, "e2", src, size, sum[:])
				if !errors.Is(err, boom) {
					t.Errorf("(e) size %d: Put = %v, want the reader's error", size, err)
				}
			}
			// (f) nothing pending, and no stray objects.
			b.setHook(nil)
			if n := b.pending(t); n != 0 {
				t.Errorf("(f) %d uploads left behind", n)
			}
		})
	}
}

type failing struct{ err error }

func (f failing) Read([]byte) (int, error) { return 0, f.err }

// Hostile store answers never put control text, secrets or signature values
// into an error or its log form, and big bodies are not held.
func TestVerifyHostileErrorText(t *testing.T) {
	auth := "AWS4-HMAC-SHA256 Credential=" + fakeAccessKey + "/20261218/garage/s3/aws4_request, SignedHeaders=host, Signature=deadbeef0123456789"
	texts := []string{
		"line1\nlevel=ERROR msg=forged\r\nx", "\x1b[31mred\x1b[0m", "bidi \u202e evil \u2066 \u200f", "nul\x00byte", "sep\u2028\u2029end",
		fakeAccessKey, fakeSecretKey, "key " + fakeAccessKey + " secret " + fakeSecretKey, auth, "x-amz-signature=abcdef0123&X-Amz-Credential=" + fakeAccessKey,
		"Authorization: " + auth, strings.Repeat("é", 400), strings.Repeat("日", 200) + "\xff\xfe", "\xff\xfe invalid",
	}
	forbidden := []string{"\n", "\r", "\x1b", "\u202e", "\u2066", "\u200f", "\x00", "\u2028", "\u2029", fakeAccessKey, fakeSecretKey, "deadbeef", "abcdef0123", "AWS4-HMAC-SHA256 "}
	for i, txt := range texts {
		for _, field := range []string{"Code", "Message", "RequestId"} {
			esc := strings.NewReplacer("&", "&amp;", "<", "&lt;").Replace(txt)
			xmlBody := "<Error><Code>X</Code><Message>m</Message><RequestId>r</RequestId></Error>"
			xmlBody = strings.Replace(xmlBody, "<"+field+">"+map[string]string{"Code": "X", "Message": "m", "RequestId": "r"}[field]+"<", "<"+field+">"+esc+"<", 1)
			ep := rawServer(t, func(c net.Conn, r *http.Request) {
				fmt.Fprintf(c, "HTTP/1.1 403 Forbidden\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(xmlBody), xmlBody)
			})
			cl := clientFor(t, ep)
			_, _, err := cl.GetObject(t.Context(), fakeBucket, "k", 0, -1)
			if err == nil {
				t.Fatal("no error")
			}
			var logs bytes.Buffer
			slog.New(slog.NewTextHandler(&logs, nil)).Error("failed", "err", err)
			logLine := strings.TrimSuffix(logs.String(), "\n")
			outs := []string{err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err), logLine}
			var se *Error
			if errors.As(err, &se) {
				outs = append(outs, se.Code, se.Message, se.RequestID)
				for _, f := range []string{se.Code, se.Message, se.RequestID} {
					if !utf8.ValidString(f) {
						t.Errorf("text %d field %s: invalid UTF-8 %q", i, field, f)
					}
				}
			}
			for _, o := range outs {
				for _, bad := range forbidden {
					if strings.Contains(o, bad) {
						t.Errorf("text %d in %s: output holds %q: %.120q", i, field, bad, o)
					}
				}
			}
		}
	}
}

// A 10 MiB error body is not held.
func TestVerifyHugeErrorBodyAllocation(t *testing.T) {
	huge := "<Error><Code>X</Code><Message>" + strings.Repeat("A", 10<<20) + "</Message></Error>"
	ep := rawServer(t, func(c net.Conn, r *http.Request) {
		fmt.Fprintf(c, "HTTP/1.1 500 Boom\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(huge), huge)
	})
	cl := clientFor(t, ep)
	cl.retry.attempts = 1
	var a, z runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	_, err := cl.HeadObject(t.Context(), fakeBucket, "k")
	runtime.ReadMemStats(&z)
	if err == nil {
		t.Fatal("no error")
	}
	alloc := (z.TotalAlloc - a.TotalAlloc) >> 20
	t.Logf("a 10 MiB error body allocated %d MiB; error text %d bytes", alloc, len(err.Error()))
	if alloc > 20 {
		t.Errorf("allocated %d MiB for a 10 MiB error body", alloc)
	}
	if len(err.Error()) > 1024 {
		t.Errorf("error text is %d bytes", len(err.Error()))
	}
}

// Missing bucket on every call, on the real store.
func TestVerifyGarageMissingBucket(t *testing.T) {
	b := newBackend(t, true)
	ctx := t.Context()
	s, err := NewS3(b.direct, "no-such-bucket-xyz", "")
	if err != nil {
		t.Fatal(err)
	}
	check := func(name string, err error, wantNil bool) {
		t.Helper()
		t.Logf("%s in a missing bucket: %v (retryable %v, matches ErrNotFound %v)", name, err, Retryable(err), errors.Is(err, ErrNotFound))
		if wantNil != (err == nil) {
			t.Errorf("%s: err = %v", name, err)
		}
		// The one documented exception: Garage answers a HEAD with a
		// bodiless 404, which cannot be told from a missing key.
		if errors.Is(err, ErrNotFound) && name != "Head" {
			t.Errorf("%s matches ErrNotFound", name)
		}
	}
	rc, err := s.Get(ctx, "k", 0, -1)
	if rc != nil {
		rc.Close()
	}
	check("Get", err, false)
	_, err = s.Head(ctx, "k")
	check("Head", err, false)
	check("Put small", s.Put(ctx, "k", strings.NewReader("x"), 1, nil), false)
	check("Put multipart", s.Put(ctx, "k", bytes.NewReader(make([]byte, 6*mib)), -1, nil), false)
	check("Delete", s.Delete(ctx, "k"), false)
	_, _, err = s.List(ctx, "", "", 5)
	check("List", err, false)
	// An existing bucket: a missing key behaves as before.
	g, _ := NewS3(b.direct, b.bucket, b.prefix)
	if err := g.Delete(ctx, "never/was"); err != nil {
		t.Errorf("Delete of a missing key = %v", err)
	}
	if _, err := g.Head(ctx, "never/was"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Head of a missing key = %v", err)
	}
	if rc, err := g.Get(ctx, "never/was", 0, -1); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get of a missing key = %v", err)
	} else if rc != nil {
		rc.Close()
	}
}

// Links on a key's path are never followed, a link swapped in while a Get
// runs never lets a read out of the root.
func TestVerifyFSLinks(t *testing.T) {
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "secret"), []byte("OUTSIDE-SECRET"), 0o600)
	dir := t.TempDir()
	s := newTestFS(t, dir)
	ctx := t.Context()
	put(t, s, "real/obj", "inside")
	os.Symlink(filepath.Join(outside, "secret"), filepath.Join(dir, "filelink"))
	os.Symlink("real/obj", filepath.Join(dir, "innerfile"))
	os.Symlink("real", filepath.Join(dir, "innerdir"))
	os.Symlink(outside, filepath.Join(dir, "outdir"))
	for _, k := range []string{"filelink", "innerfile", "innerdir/obj", "outdir/secret"} {
		if _, err := s.Head(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Errorf("Head %s = %v", k, err)
		}
		if rc, err := s.Get(ctx, k, 0, -1); !errors.Is(err, ErrNotFound) {
			t.Errorf("Get %s = %v", k, err)
		} else if rc != nil {
			rc.Close()
		}
	}
	// Race: swap a directory for a link to the outside while Gets run.
	os.MkdirAll(filepath.Join(dir, "swap"), 0o700)
	put(t, s, "swap/secret", "inside-swap")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			os.Rename(filepath.Join(dir, "swap"), filepath.Join(dir, "swap.old"))
			os.Symlink(outside, filepath.Join(dir, "swap"))
			os.Remove(filepath.Join(dir, "swap"))
			os.Rename(filepath.Join(dir, "swap.old"), filepath.Join(dir, "swap"))
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	leaks := 0
	for time.Now().Before(deadline) {
		rc, err := s.Get(ctx, "swap/secret", 0, -1)
		if err != nil {
			continue
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		if strings.Contains(string(b), "OUTSIDE") {
			leaks++
		}
	}
	close(stop)
	wg.Wait()
	if leaks > 0 {
		t.Errorf("%d reads came from outside the root", leaks)
	}
}

// Peak allocation of a Put stays within about one part.
func TestVerifyPutMemory(t *testing.T) {
	f := newFakeS3(t)
	c := f.client(t)
	c.minPart, c.unknownPart = minPartSize, unknownPartSize
	measure := func(size int64, n int64) uint64 {
		var a, z runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&a)
		src := io.LimitReader(zeros{}, n)
		if err := c.PutStream(t.Context(), fakeBucket, "k", src, size, nil); err != nil {
			t.Fatal(err)
		}
		runtime.ReadMemStats(&z)
		return (z.TotalAlloc - a.TotalAlloc) >> 20
	}
	if got := measure(-1, 10); got > 2 {
		t.Errorf("10-byte unknown-size Put allocated %d MiB", got)
	}
	// The fake stores the object in memory, so measure the client alone with
	// a store that discards: use known size against a discarding server.
	sink := rawServer(t, func(c net.Conn, r *http.Request) {
		if r.URL.Query().Has("uploads") && r.Method == "POST" {
			body := "<InitiateMultipartUploadResult><UploadId>u</UploadId></InitiateMultipartUploadResult>"
			fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			return
		}
		if r.Method == "POST" {
			body := "<CompleteMultipartUploadResult><Key>k</Key></CompleteMultipartUploadResult>"
			fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
			return
		}
		fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nETag: \"e\"\r\nContent-Length: 0\r\n\r\n")
	})
	c2 := clientFor(t, sink)
	c2.idleTO, c2.reqTO = 30*time.Second, 30*time.Second
	c2.minPart, c2.unknownPart = minPartSize, unknownPartSize
	var peak atomic.Uint64
	stop := make(chan struct{})
	go func() {
		var m runtime.MemStats
		for {
			select {
			case <-stop:
				return
			default:
			}
			runtime.ReadMemStats(&m)
			if m.HeapInuse > peak.Load() {
				peak.Store(m.HeapInuse)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	n := int64(300 << 20)
	if err := c2.PutStream(t.Context(), fakeBucket, "k", io.LimitReader(zeros{}, n), n, nil); err != nil {
		t.Fatal(err)
	}
	close(stop)
	grown := (peak.Load() - base.HeapInuse) >> 20
	t.Logf("300 MiB known-size Put: peak heap growth %d MiB (part %d MiB)", grown, minPartSize>>20)
	if grown > 3*(minPartSize>>20) {
		t.Errorf("peak heap grew %d MiB for a 300 MiB Put", grown)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// Every fmt verb, on the client and its parts, stays clear of the keys
// (fmt follows a pointer for a wrong verb).
func TestVerifyKeysUnderEveryVerb(t *testing.T) {
	f := newFakeS3(t)
	c := f.client(t)
	s, _ := NewS3(c, fakeBucket, "")
	for _, v := range []any{c, *c, &c, s, *s, c.sig, &c.sig, Config{Endpoint: "http://h", Region: "r", AccessKey: testSecret(fakeAccessKey), SecretKey: testSecret(fakeSecretKey)}} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%t", "%p", "%T", "%c", "%U"} {
			if _, isCfg := v.(Config); isCfg && verb == "%p" {
				continue // accepted: only as safe as the caller's Secret type
			}
			out := fmt.Sprintf(verb, v)
			hexKeys := []string{fmt.Sprintf("%x", fakeAccessKey), fmt.Sprintf("%x", fakeSecretKey)}
			for _, sec := range append([]string{fakeAccessKey, fakeSecretKey}, hexKeys...) {
				if strings.Contains(out, sec) {
					t.Errorf("%T under %s shows a key: %.160s", v, verb, out)
				}
			}
		}
	}
}
