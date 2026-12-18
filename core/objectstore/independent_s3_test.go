package objectstore

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// stall holds a connection until the test closes it.
func stall(c net.Conn) { io.Copy(io.Discard, c) }

// rawServer answers each connection's first request by calling fn with the
// connection, so a test controls bytes on the wire (short and long bodies,
// stalls) that net/http's server would not allow.
func rawServer(t *testing.T, fn func(net.Conn, *http.Request)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		for _, c := range conns {
			c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer c.Close()
				for {
					req, err := http.ReadRequest(bufio.NewReader(c))
					if err != nil {
						return
					}
					io.Copy(io.Discard, req.Body)
					fn(c, req)
				}
			}()
		}
	}()
	return "http://" + ln.Addr().String()
}

func clientFor(t *testing.T, endpoint string) *Client {
	t.Helper()
	c, err := New(Config{
		Endpoint: endpoint, Region: fakeRegion,
		AccessKey: testSecret(fakeAccessKey), SecretKey: testSecret(fakeSecretKey),
		RequestTimeout: 400 * time.Millisecond, IdleTimeout: 300 * time.Millisecond, StreamTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	c.minPart, c.unknownPart = 1024, 1024
	c.retry.base, c.retry.max = time.Millisecond, 5*time.Millisecond
	return c
}

// A 3xx to another host is refused and nothing is sent there, credentials
// least of all, for every call.
func TestIndependentRedirectToAnotherHostNeverFollowed(t *testing.T) {
	var hits atomic.Int32
	var auth atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		auth.Store(r.Header.Get("Authorization"))
	}))
	defer other.Close()
	for _, code := range []int{301, 302, 303, 307, 308} {
		first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+r.URL.Path, code)
		}))
		c := clientFor(t, first.URL)
		ctx := t.Context()
		_, g := c.PutStream(ctx, fakeBucket, "k", strings.NewReader("hello"), 5, nil), error(nil)
		_ = g
		_, _, gerr := c.GetObject(ctx, fakeBucket, "k", 0, -1)
		_, herr := c.HeadObject(ctx, fakeBucket, "k")
		derr := c.DeleteObject(ctx, fakeBucket, "k")
		_, _, lerr := c.ListObjects(ctx, fakeBucket, "", "", 10)
		_, mpErr := c.CreateMultipartUpload(ctx, fakeBucket, "k")
		for name, err := range map[string]error{"get": gerr, "head": herr, "delete": derr, "list": lerr, "create": mpErr} {
			if err == nil {
				t.Errorf("%d %s: a redirect was taken for an answer", code, name)
			}
			if Retryable(err) {
				t.Errorf("%d %s: redirect error is retryable: %v", code, name, err)
			}
		}
		first.Close()
	}
	if hits.Load() != 0 {
		t.Fatalf("the redirect target got %d requests, Authorization %v", hits.Load(), auth.Load())
	}
}

// A 200 answer to a ranged request, and answers whose bodies do not match
// their headers.
func TestIndependentGetRejectsWrongAnswers(t *testing.T) {

	write := func(c net.Conn, s string) { io.WriteString(c, strings.ReplaceAll(s, "\n", "\r\n")) }
	cases := []struct {
		name     string
		off, n   int64
		answer   string
		wantErr  bool
		wantBody string
	}{
		{"200 to a range", 2, 3, "HTTP/1.1 200 OK\nContent-Length: 10\n\n0123456789", true, ""},
		{"206 whole object range", 2, 3, "HTTP/1.1 206 Partial Content\nContent-Range: bytes 0-9/10\nContent-Length: 10\n\n0123456789", true, ""},
		{"206 other range", 2, 3, "HTTP/1.1 206 Partial Content\nContent-Range: bytes 3-5/10\nContent-Length: 3\n\n345", true, ""},
		{"206 no content-range", 2, 3, "HTTP/1.1 206 Partial Content\nContent-Length: 3\n\n234", true, ""},
		{"206 length lies", 2, 3, "HTTP/1.1 206 Partial Content\nContent-Range: bytes 2-4/10\nContent-Length: 4\n\n2345", true, ""},
		{"206 unknown total", 2, 3, "HTTP/1.1 206 Partial Content\nContent-Range: bytes 2-4/*\nContent-Length: 3\n\n234", true, ""},
		{"206 good", 2, 3, "HTTP/1.1 206 Partial Content\nContent-Range: bytes 2-4/10\nContent-Length: 3\n\n234", false, "234"},
		{"206 past end cut", 8, 100, "HTTP/1.1 206 Partial Content\nContent-Range: bytes 8-9/10\nContent-Length: 2\n\n89", false, "89"},
		{"206 past end not cut", 8, 100, "HTTP/1.1 206 Partial Content\nContent-Range: bytes 8-99/100\nContent-Length: 92\n\n89", true, ""},
		{"whole 200 without length", 0, -1, "HTTP/1.1 200 OK\nConnection: close\n\n0123456789", true, ""},
		{"whole 206", 0, -1, "HTTP/1.1 206 Partial Content\nContent-Range: bytes 0-9/10\nContent-Length: 10\n\n0123456789", true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ep := rawServer(t, func(c net.Conn, r *http.Request) { write(c, tc.answer) })
			cl := clientFor(t, ep)
			rc, _, err := cl.GetObject(t.Context(), fakeBucket, "k", tc.off, tc.n)
			if err == nil {
				b, rerr := io.ReadAll(rc)
				rc.Close()
				if rerr != nil {
					err = rerr
				}
				if err == nil && string(b) != tc.wantBody {
					t.Fatalf("read %q, want %q", b, tc.wantBody)
				}
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}

}

// Bodies cut short mid-stream, and a server that sends more than it
// announced: the reader gets exactly the announced bytes or an error.
func TestIndependentGetBodyShortOrLong(t *testing.T) {
	short := rawServer(t, func(c net.Conn, r *http.Request) {
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 10\r\n\r\n01234")
		c.Close()
	})
	rc, _, err := clientFor(t, short).GetObject(t.Context(), fakeBucket, "k", 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(rc)
	rc.Close()
	if err == nil || string(b) != "01234" {
		t.Errorf("short body: %q, %v", b, err)
	}
	if !Retryable(err) {
		t.Errorf("a body cut short should be retryable: %v", err)
	}
	long := rawServer(t, func(c net.Conn, r *http.Request) {
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\n0123456789")
		c.Close()
	})
	rc, _, err = clientFor(t, long).GetObject(t.Context(), fakeBucket, "k", 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	b, err = io.ReadAll(rc)
	rc.Close()
	if err != nil || string(b) != "01234" {
		t.Errorf("long body: %q, %v", b, err)
	}
}

// Stalls before the headers, mid-body on a Get and mid-part on a Put end
// with a retryable timeout, within the documented bounds, and without
// hanging on to the connection.
func TestIndependentStalls(t *testing.T) {
	stallForever := make(chan struct{})
	t.Cleanup(func() { close(stallForever) })
	type tc struct {
		name string
		srv  func(net.Conn, *http.Request)
		call func(*Client) error
	}
	cases := []tc{
		{"head before headers", func(c net.Conn, r *http.Request) { stall(c) }, func(c *Client) error {
			_, err := c.HeadObject(t.Context(), fakeBucket, "k")
			return err
		}},
		{"get before headers", func(c net.Conn, r *http.Request) { stall(c) }, func(c *Client) error {
			_, _, err := c.GetObject(t.Context(), fakeBucket, "k", 0, -1)
			return err
		}},
		{"list before headers", func(c net.Conn, r *http.Request) { stall(c) }, func(c *Client) error {
			_, _, err := c.ListObjects(t.Context(), fakeBucket, "", "", 10)
			return err
		}},
		{"delete before headers", func(c net.Conn, r *http.Request) { stall(c) }, func(c *Client) error {
			return c.DeleteObject(t.Context(), fakeBucket, "k")
		}},
		{"put before headers", func(c net.Conn, r *http.Request) { stall(c) }, func(c *Client) error {
			return c.PutStream(t.Context(), fakeBucket, "k", strings.NewReader("hello"), 5, nil)
		}},
		{"get mid-body", func(c net.Conn, r *http.Request) {
			io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\n0123456789")
			stall(c)
		}, func(c *Client) error {
			rc, _, err := c.GetObject(t.Context(), fakeBucket, "k", 0, -1)
			if err != nil {
				return err
			}
			defer rc.Close()
			_, err = io.ReadAll(rc)
			return err
		}},
		{"headers then no body for the list", func(c net.Conn, r *http.Request) {
			io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\n<ListBucketResult>")
			stall(c)
		}, func(c *Client) error {
			_, _, err := c.ListObjects(t.Context(), fakeBucket, "", "", 10)
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cl := clientFor(t, rawServer(t, tc.srv))
			cl.retry.attempts = 1
			start := time.Now()
			err := tc.call(cl)
			took := time.Since(start)
			if err == nil {
				t.Fatal("a stalled store gave no error")
			}
			if !Retryable(err) {
				t.Errorf("a timeout must be retryable: %v", err)
			}
			if errors.Is(err, ErrNotFound) {
				t.Errorf("a timeout reads as not found: %v", err)
			}
			if took > 3*time.Second {
				t.Errorf("took %v", took)
			}
		})
	}
	// A PUT whose server accepts the headers and then stops reading mid-part.
	t.Run("put mid-part", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					br := bufio.NewReader(c)
					http.ReadRequest(br) // headers only; the body is never read
					<-stallForever
					c.Close()
				}()
			}
		}()
		cl := clientFor(t, "http://"+ln.Addr().String())
		cl.retry.attempts = 1
		big := bytes.Repeat([]byte("x"), 64<<20)
		start := time.Now()
		err = cl.PutStream(t.Context(), fakeBucket, "k", bytes.NewReader(big), int64(len(big)), nil)
		if err == nil || !Retryable(err) {
			t.Errorf("stalled upload: %v retryable=%v", err, Retryable(err))
		}
		if time.Since(start) > 5*time.Second {
			t.Errorf("took %v", time.Since(start))
		}
	})
}

// A 500 and then success on every call: each is retried, and say what a
// retry did to the store.
func TestIndependentRetryAfter500(t *testing.T) {
	f := newFakeS3(t)
	c := f.client(t)
	c.retry.attempts = 3
	ctx := t.Context()
	fail := func(match func(*http.Request) bool) (hits *atomic.Int32) {
		hits = new(atomic.Int32)
		f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
			if match(r) && hits.Add(1) == 1 {
				s3Error(w, 500, "InternalError", "boom")
				return true
			}
			return false
		})
		return hits
	}
	any := func(*http.Request) bool { return true }
	body := bytes.Repeat([]byte("p"), 3000) // three parts of 1024
	check := func(name string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	fail(any)
	check("put single", c.PutStream(ctx, fakeBucket, "one", strings.NewReader("hello"), 5, nil))
	fail(any)
	_, err := c.HeadObject(ctx, fakeBucket, "one")
	check("head", err)
	fail(any)
	rc, _, err := c.GetObject(ctx, fakeBucket, "one", 0, -1)
	check("get", err)
	if rc != nil {
		b, _ := io.ReadAll(rc)
		rc.Close()
		if string(b) != "hello" {
			t.Errorf("get after 500 = %q", b)
		}
	}
	fail(any)
	_, _, err = c.ListObjects(ctx, fakeBucket, "", "", 10)
	check("list", err)
	fail(any)
	check("delete", c.DeleteObject(ctx, fakeBucket, "one"))
	if _, err := c.HeadObject(ctx, fakeBucket, "one"); !IsNotFound(err) {
		t.Errorf("delete after 500 left the object: %v", err)
	}
	// Each multipart step failing once.
	for _, step := range []struct {
		name  string
		match func(*http.Request) bool
	}{
		{"create", func(r *http.Request) bool { return r.Method == "POST" && r.URL.Query().Has("uploads") }},
		{"part 2", func(r *http.Request) bool { return r.Method == "PUT" && r.URL.Query().Get("partNumber") == "2" }},
		{"abort-free complete", func(r *http.Request) bool { return r.Method == "POST" && r.URL.Query().Has("uploadId") }},
	} {
		f.mu.Lock()
		f.uploads = map[string]*fakeUpload{}
		f.mu.Unlock()
		fail(step.match)
		err := c.PutStream(ctx, fakeBucket, "multi", bytes.NewReader(body), int64(len(body)), nil)
		check("multipart "+step.name, err)
		f.mu.Lock()
		got := f.objects["multi"]
		pending := len(f.uploads)
		delete(f.objects, "multi")
		f.mu.Unlock()
		if !bytes.Equal(got, body) {
			t.Errorf("multipart %s: stored %d bytes, want %d", step.name, len(got), len(body))
		}
		if step.name == "create" {
			// documented: a retried create may leave an unused upload.
			t.Logf("after a 500 on create, %d upload(s) pending", pending)
		} else if pending != 0 {
			t.Errorf("multipart %s: %d uploads pending", step.name, pending)
		}
	}
	f.setHook(nil)
}

// Errors from the store are bounded in what they carry and never carry the
// keys, whatever the store writes into them.
func TestIndependentHugeAndHostileErrorBodies(t *testing.T) {
	huge := strings.Repeat("A", 6<<20)
	cases := map[string]string{
		"huge message": "<Error><Code>InternalError</Code><Message>" + huge + "</Message></Error>",
		"huge non-xml": huge,
		"message keys": "<Error><Code>AccessDenied</Code><Message>no such key " + fakeAccessKey + " secret " + fakeSecretKey + "</Message></Error>",
		"entities":     `<!DOCTYPE e [<!ENTITY a "AAAAAAAAAA"><!ENTITY b "&a;&a;&a;&a;&a;&a;&a;&a;&a;&a;">]><Error><Code>X</Code><Message>&b;&b;&b;&b;&b;&b;</Message></Error>`,
	}
	for name, b := range cases {
		t.Run(name, func(t *testing.T) {
			ep := rawServer(t, func(c net.Conn, r *http.Request) {
				fmt.Fprintf(c, "HTTP/1.1 403 Forbidden\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(b), b)
			})
			cl := clientFor(t, ep)
			start := time.Now()
			_, err := cl.HeadObject(t.Context(), fakeBucket, "k")
			_, _, err2 := cl.GetObject(t.Context(), fakeBucket, "k", 0, -1)
			derr := cl.DeleteObject(t.Context(), fakeBucket, "k")
			for _, e := range []error{err, err2, derr} {
				if e == nil {
					t.Fatal("403 gave no error")
				}
				for _, f := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
					s := fmt.Sprintf(f, e)
					if strings.Contains(s, fakeAccessKey) || strings.Contains(s, fakeSecretKey) {
						t.Errorf("error %s carries a key", f)
					}
					if len(s) > 4096 {
						t.Errorf("error %s is %d bytes: the store's text is not bounded", f, len(s))
					}
				}
			}
			if time.Since(start) > 5*time.Second {
				t.Errorf("took %v", time.Since(start))
			}
		})
	}
}

// A listing with a huge key count, deep nesting or entity payloads is
// refused in bounded memory.
func TestIndependentHostileListings(t *testing.T) {
	var big strings.Builder
	big.WriteString("<ListBucketResult><IsTruncated>false</IsTruncated>")
	for big.Len() < 5<<20 {
		big.WriteString("<Contents><Key>k</Key><Size>1</Size></Contents>")
	}
	big.WriteString("</ListBucketResult>")
	nest := strings.Repeat("<a>", 200000)
	cases := map[string]string{
		"5 MiB of keys":   big.String(),
		"entity bomb":     `<!DOCTYPE l [<!ENTITY a "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"><!ENTITY b "&a;&a;&a;&a;&a;&a;&a;&a;&a;&a;&a;&a;">]><ListBucketResult><Contents><Key>&b;</Key></Contents></ListBucketResult>`,
		"deep nesting":    "<ListBucketResult>" + nest,
		"truncated empty": "<ListBucketResult><IsTruncated>true</IsTruncated></ListBucketResult>",
		"more than asked": "<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>a</Key><Size>1</Size></Contents><Contents><Key>b</Key><Size>1</Size></Contents></ListBucketResult>",
		"out of order":    "<ListBucketResult><Contents><Key>b</Key><Size>1</Size></Contents><Contents><Key>a</Key><Size>1</Size></Contents></ListBucketResult>",
		"outside prefix":  "<ListBucketResult><Contents><Key>zzz</Key><Size>1</Size></Contents></ListBucketResult>",
	}
	for name, b := range cases {
		t.Run(name, func(t *testing.T) {
			ep := rawServer(t, func(c net.Conn, r *http.Request) {
				fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(b), b)
			})
			cl := clientFor(t, ep)
			s, err := NewS3(cl, fakeBucket, "")
			if err != nil {
				t.Fatal(err)
			}
			es, next, err := s.List(t.Context(), "a", "", 1)
			if err == nil {
				t.Errorf("accepted: %v %q", es, next)
			}
		})
	}
	_ = errors.New
}

// Plain http is accepted for the endpoint (Garage on the cluster network);
// nothing else about the endpoint may smuggle credentials or a query.
func TestIndependentEndpointRules(t *testing.T) {
	good := []string{"http://garage:3900", "https://s3.example.com", "http://127.0.0.1:3900/", "https://h/prefix/path"}
	bad := []string{"", "garage:3900", "ftp://h", "file:///x", "http://", "http://u:p@h", "http://h?x=1", "http://h#f", "//h", "https:///x", "http://u@h"}
	mk := func(e string) error {
		_, err := New(Config{Endpoint: e, Region: "r", AccessKey: testSecret("a"), SecretKey: testSecret("b")})
		return err
	}
	for _, e := range good {
		if err := mk(e); err != nil {
			t.Errorf("%q refused: %v", e, err)
		}
	}
	for _, e := range bad {
		err := mk(e)
		if err == nil {
			t.Errorf("%q accepted", e)
		} else if strings.Contains(err.Error(), "u:p") {
			t.Errorf("error echoes credentials: %v", err)
		}
	}
	for _, c := range []Config{
		{Endpoint: "http://h", Region: "", AccessKey: testSecret("a"), SecretKey: testSecret("b")},
		{Endpoint: "http://h", Region: "r", AccessKey: nil, SecretKey: testSecret("b")},
		{Endpoint: "http://h", Region: "r", AccessKey: testSecret("a"), SecretKey: testSecret("")},
	} {
		if _, err := New(c); err == nil {
			t.Errorf("config %+v accepted", c)
		}
	}
}
