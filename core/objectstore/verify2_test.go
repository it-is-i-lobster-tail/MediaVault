package objectstore

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// earlyServer answers every request as soon as its headers are in, never
// reading the body, then runs after(conn) (stall, reset, or nothing).
func earlyServer(t *testing.T, answer func(*http.Request) string, after func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { c.Close() })
			go func() {
				defer c.Close()
				req, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return
				}
				io.WriteString(c, answer(req))
				after(c)
			}()
		}
	}()
	return "http://" + ln.Addr().String()
}

func xmlAnswer(status, code string) string {
	b := "<Error><Code>" + code + "</Code><Message>m</Message></Error>"
	return fmt.Sprintf("HTTP/1.1 %s\r\nContent-Length: %d\r\n\r\n%s", status, len(b), b)
}

// A store that answers before it has read the body, then never reads, resets
// or stalls: every call returns within its bounds, and the refilled part
// buffer is never read by a leftover request (run with -race).
func TestVerifyEarlyAnswerNeverHangsNorRaces(t *testing.T) {
	big := bytes.Repeat([]byte("z"), 40<<20) // several parts at 4 MiB, well past socket buffers
	afters := map[string]func(net.Conn){
		"never reads": func(c net.Conn) { io.Copy(io.Discard, io.LimitReader(zerosBlock{}, 0)); time.Sleep(30 * time.Second) },
		"resets":      func(c net.Conn) { c.(*net.TCPConn).SetLinger(0); c.Close() },
		"stalls open": func(c net.Conn) { io.Copy(io.Discard, c) },
	}
	answers := map[string]func(*http.Request) string{
		"create ok, part 404": func(r *http.Request) string {
			if r.Method == "POST" && r.URL.Query().Has("uploads") {
				b := "<InitiateMultipartUploadResult><UploadId>u</UploadId></InitiateMultipartUploadResult>"
				return fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(b), b)
			}
			return xmlAnswer("404 Not Found", "NoSuchUpload")
		},
		"500": func(*http.Request) string { return xmlAnswer("500 Internal Server Error", "InternalError") },
		"200 etag": func(*http.Request) string {
			return "HTTP/1.1 200 OK\r\nETag: \"e\"\r\nContent-Length: 0\r\n\r\n"
		},
	}
	for an, answer := range answers {
		for af, after := range afters {
			t.Run(an+"/"+af, func(t *testing.T) {
				for _, size := range []int64{int64(len(big)), -1} {
					cl := clientFor(t, earlyServer(t, answer, after))
					cl.minPart, cl.unknownPart = 4*mib, 4*mib
					cl.retry.attempts = 2
					cl.reqTO, cl.idleTO, cl.totalTO = 2*time.Second, 2*time.Second, 20*time.Second
					start := time.Now()
					err := cl.PutStream(t.Context(), fakeBucket, "k", bytes.NewReader(big), size, nil)
					if err == nil {
						t.Errorf("size %d: Put succeeded", size)
					}
					if took := time.Since(start); took > 60*time.Second {
						t.Errorf("size %d: took %v (load?)", size, took)
					}
				}
			})
		}
	}
}

type zerosBlock struct{}

func (zerosBlock) Read([]byte) (int, error) { return 0, io.EOF }

// Cancelled contexts at each stage return promptly.
func TestVerifyCancelAtEachStage(t *testing.T) {
	stall := rawServer(t, func(c net.Conn, r *http.Request) { stall(c) })
	big := bytes.Repeat([]byte("c"), 20<<20)
	for _, delay := range []time.Duration{0, 5 * time.Millisecond, 50 * time.Millisecond, 300 * time.Millisecond} {
		cl := clientFor(t, stall)
		cl.minPart = 4 * mib
		cl.reqTO, cl.idleTO, cl.totalTO = 5*time.Second, 5*time.Second, 30*time.Second
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(delay, cancel)
		start := time.Now()
		err := cl.PutStream(ctx, fakeBucket, "k", bytes.NewReader(big), int64(len(big)), nil)
		if err == nil || time.Since(start) > 30*time.Second {
			t.Errorf("cancel after %v: %v after %v", delay, err, time.Since(start))
		}
		cancel()
		ctx2, cancel2 := context.WithCancel(t.Context())
		time.AfterFunc(delay, cancel2)
		start = time.Now()
		_, _, err = cl.GetObject(ctx2, fakeBucket, "k", 0, -1)
		if err == nil || time.Since(start) > 30*time.Second {
			t.Errorf("get cancel after %v: %v after %v", delay, err, time.Since(start))
		}
		cancel2()
	}
}

// The early-answer race on a fake that can speak HTTP/2 (TLS with the test
// certificate trusted by the client's transport).
func TestVerifyEarlyAnswerHTTP2(t *testing.T) {
	var parts atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Query().Has("uploads"):
			io.WriteString(w, "<InitiateMultipartUploadResult><UploadId>u</UploadId></InitiateMultipartUploadResult>")
		case r.Method == "PUT":
			parts.Add(1)
			s3Error(w, 404, "NoSuchUpload", "gone") // before reading the body
		case r.Method == "DELETE":
			w.WriteHeader(204)
		default:
			s3Error(w, 404, "NoSuchKey", "none")
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	cl := clientFor(t, srv.URL)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	cl.tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	cl.minPart, cl.unknownPart = 4*mib, 4*mib
	cl.reqTO, cl.idleTO = 5*time.Second, 5*time.Second
	big := bytes.Repeat([]byte("h"), 24<<20)
	for range 5 {
		err := cl.PutStream(t.Context(), fakeBucket, "k", bytes.NewReader(big), int64(len(big)), nil)
		if err == nil || !strings.Contains(err.Error(), "outcome") {
			t.Fatalf("Put = %v", err)
		}
	}
	if parts.Load() == 0 {
		t.Fatal("no part reached the server")
	}
}

// Every 3xx on every call the client makes is a non-retryable error, nothing
// reaches the redirect target, and no Authorization leaves for another host.
// A client that follows redirects fails this test.
func TestVerifyRedirectsOnEveryCall(t *testing.T) {
	var hits atomic.Int32
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "" {
			leaked.Add(1)
		}
		w.WriteHeader(200)
	}))
	defer other.Close()
	for _, code := range []int{301, 302, 303, 307, 308} {
		first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+r.URL.Path, code)
		}))
		cl := clientFor(t, first.URL)
		cl.reqTO, cl.idleTO = 5*time.Second, 5*time.Second
		ctx := t.Context()
		part := []byte("0123456789")
		calls := map[string]func() error{
			"put small": func() error { return cl.PutStream(ctx, fakeBucket, "k", strings.NewReader("hello"), 5, nil) },
			"put multi": func() error {
				cl.minPart = 4
				defer func() { cl.minPart = 1024 }()
				return cl.PutStream(ctx, fakeBucket, "k", bytes.NewReader(bytes.Repeat(part, 5)), 50, nil)
			},
			"part":   func() error { _, err := cl.uploadPart(ctx, fakeBucket, "k", "id", 1, part); return err },
			"get":    func() error { _, _, err := cl.GetObject(ctx, fakeBucket, "k", 0, -1); return err },
			"range":  func() error { _, _, err := cl.GetObject(ctx, fakeBucket, "k", 2, 3); return err },
			"head":   func() error { _, err := cl.HeadObject(ctx, fakeBucket, "k"); return err },
			"delete": func() error { return cl.DeleteObject(ctx, fakeBucket, "k") },
			"list":   func() error { _, _, err := cl.ListObjects(ctx, fakeBucket, "", "", 5); return err },
			"create": func() error { _, err := cl.CreateMultipartUpload(ctx, fakeBucket, "k"); return err },
			"complete": func() error {
				return cl.CompleteMultipartUpload(ctx, fakeBucket, "k", "id", []Part{{PartNumber: 1, ETag: "e"}})
			},
			"abort": func() error { return cl.AbortMultipartUpload(ctx, fakeBucket, "k", "id") },
		}
		for name, call := range calls {
			done := make(chan error, 1)
			go func() { done <- call() }()
			select {
			case err := <-done:
				if err == nil {
					t.Errorf("%d %s: a redirect counted as success", code, name)
				} else if Retryable(err) {
					t.Errorf("%d %s: retryable: %v", code, name, err)
				}
			case <-time.After(30 * time.Second):
				t.Errorf("%d %s: hung", code, name)
			}
		}
		first.Close()
	}
	if hits.Load() != 0 || leaked.Load() != 0 {
		t.Fatalf("the redirect target got %d requests, %d with Authorization", hits.Load(), leaked.Load())
	}
}

// An unknown-size stream holds a bounded number of part buffers, whatever
// its length (the SHA-384 of every put is a running hash, not a copy).
func TestVerifyUnknownSizePutMemory(t *testing.T) {
	sink := rawServer(t, func(c net.Conn, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Query().Has("uploads"):
			b := "<InitiateMultipartUploadResult><UploadId>u</UploadId></InitiateMultipartUploadResult>"
			fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(b), b)
		case r.Method == "POST":
			b := "<CompleteMultipartUploadResult><Key>k</Key></CompleteMultipartUploadResult>"
			fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(b), b)
		default:
			io.WriteString(c, "HTTP/1.1 200 OK\r\nETag: \"e\"\r\nContent-Length: 0\r\n\r\n")
		}
	})
	cl := clientFor(t, sink)
	cl.idleTO, cl.reqTO = 30*time.Second, 30*time.Second
	cl.minPart, cl.unknownPart = minPartSize, unknownPartSize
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
	n := int64(400 << 20)
	if err := cl.PutStream(t.Context(), fakeBucket, "k", io.LimitReader(zeros{}, n), -1, nil); err != nil {
		t.Fatal(err)
	}
	close(stop)
	grown := (peak.Load() - base.HeapInuse) >> 20
	t.Logf("400 MiB unknown-size Put: peak heap growth %d MiB (part %d MiB)", grown, unknownPartSize>>20)
	if grown > 3*(unknownPartSize>>20) {
		t.Errorf("peak heap grew %d MiB", grown)
	}
}
