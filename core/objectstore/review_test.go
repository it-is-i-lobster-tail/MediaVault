package objectstore

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"unicode"
	"unicode/utf8"
)

// secretNeedles are the forms a leaked credential would take: raw, hex
// and base64, whole and in part, for both keys and today's signing key.
func secretNeedles(c *Client) []string {
	var n []string
	sk := c.sig.signingKey(c.now().UTC())
	for _, b := range [][]byte{[]byte(fakeAccessKey), []byte(fakeSecretKey), sk} {
		n = append(n, string(b[:8]), hex.EncodeToString(b[:6]), strings.ToUpper(hex.EncodeToString(b[:6])),
			fmt.Sprintf("% x", b[:4]), fmt.Sprintf("%d %d %d", b[0], b[1], b[2]), fmt.Sprintf("%#x, %#x", b[0], b[1]))
		for _, e := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding} {
			n = append(n, e.EncodeToString(b), e.EncodeToString(b[:6]), e.EncodeToString(b[1:7]), e.EncodeToString(b[2:8]))
		}
	}
	return n
}

type exportedClient struct{ C *Client }
type unexportedClient struct{ c *Client }
type exportedSigner struct{ S signer }
type unexportedStore struct{ s *S3 }

func TestSecretsNeverPrinted(t *testing.T) {
	_, c, s := newFakeStore(t)
	needles := secretNeedles(c)
	check := func(what, out string) {
		t.Helper()
		for _, n := range needles {
			if strings.Contains(out, n) {
				t.Errorf("%s = %.200q contains %q", what, out, n)
				return
			}
		}
	}
	// Control: the needles find the secrets printed the ways a leak would.
	sk := c.sig.signingKey(c.now().UTC())
	for _, leak := range []string{
		fmt.Sprint(fakeAccessKey), fmt.Sprintf("%x", fakeSecretKey), fmt.Sprintf("%q", fakeSecretKey),
		base64.StdEncoding.EncodeToString([]byte(fakeSecretKey)), fmt.Sprint(sk), fmt.Sprintf("%x", sk), fmt.Sprintf("%#v", sk),
		base64.StdEncoding.EncodeToString(sk), fmt.Sprintf("%+v", credentials{fakeAccessKey, fakeSecretKey}),
	} {
		found := false
		for _, n := range needles {
			found = found || strings.Contains(leak, n)
		}
		if !found {
			t.Fatalf("no needle matches %q", leak)
		}
	}
	cfg := Config{Endpoint: "http://h", Region: "r", AccessKey: testSecret(fakeAccessKey), SecretKey: testSecret(fakeSecretKey)}
	values := map[string]any{
		"*Client": c, "Client": *c, "**Client": &c, "signer": c.sig, "*signer": &c.sig, "*S3": s, "S3": *s,
		"exported field": exportedClient{c}, "*exported field": &exportedClient{c},
		"unexported field": unexportedClient{c}, "*unexported field": &unexportedClient{c},
		"exported signer": exportedSigner{c.sig}, "unexported store": unexportedStore{s},
		"slice": []*Client{c}, "map": map[string]*S3{"a": s}, "any field": struct{ V any }{c},
		"Config": cfg, "*Config": &cfg,
	}
	verbs := []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "% x", "%#x", "%d", "%o", "%b", "%c", "%U", "%e", "%t", "%p", "%T", "%10v"}
	for name, v := range values {
		for _, verb := range verbs {
			if verb == "%p" && strings.Contains(name, "Config") {
				// %p on a value that is not a pointer prints it with every
				// method switched off, so a Config is as safe under %p as
				// the Secret type the caller puts in it; config.Secret, a
				// string, is not.
				continue
			}
			check(name+" "+verb, fmt.Sprintf(verb, v))
		}
		check(name+" Sprint", fmt.Sprint(v))
		var text, js bytes.Buffer
		slog.New(slog.NewTextHandler(&text, nil)).Info("m", "v", v, slog.Any("a", v))
		slog.New(slog.NewJSONHandler(&js, nil)).Info("m", "v", v, slog.Any("a", v))
		check(name+" slog text", text.String())
		check(name+" slog json", js.String())
		if j, err := json.Marshal(v); err == nil {
			check(name+" json", string(j))
		}
	}
}

// A store's error answer keeps none of the request's secrets, no control
// or line-separator characters, and a bounded length per field.
func TestStoreErrorTextCleaned(t *testing.T) {
	f, c, _ := newFakeStore(t)
	var auth string
	var mu sync.Mutex
	f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		mu.Lock()
		auth = r.Header.Get("Authorization")
		mu.Unlock()
		long := strings.Repeat("y", 5000)
		// XML refuses most C0 controls, so the ones a store can send are
		// tabs and line breaks; the format and separator characters go too.
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message><RequestId>%s</RequestId></Error>",
			"Bad"+fakeAccessKey+"\n",
			"seen "+r.Header.Get("Authorization")+" and X-Amz-Signature=deadbeef&amp;x=1\n2026-12-18 INFO forged line\u2028\u202e"+long,
			fakeSecretKey+"\r\t"+long)
		return true
	})
	// GET, not HEAD: an answer to HEAD has no body.
	_, _, err := c.GetObject(t.Context(), fakeBucket, "k", 0, -1)
	var e *Error
	if !errors.As(err, &e) || e.Message == "" {
		t.Fatalf("GET: %v", err)
	}
	mu.Lock()
	sig := auth[strings.LastIndex(auth, "Signature=")+len("Signature="):]
	mu.Unlock()
	for name, field := range map[string]struct {
		v   string
		max int
	}{"Code": {e.Code, maxCodeLen}, "Message": {e.Message, maxMessageLen}, "RequestID": {e.RequestID, maxRequestIDLen}} {
		if len(field.v) > field.max || !utf8.ValidString(field.v) {
			t.Errorf("%s is %d bytes, over %d, or not UTF-8", name, len(field.v), field.max)
		}
		for _, bad := range []string{fakeAccessKey, fakeSecretKey, sig, "AWS4-HMAC-SHA256", "deadbeef"} {
			if strings.Contains(field.v, bad) {
				t.Errorf("%s = %q holds %q", name, field.v, bad)
			}
		}
		for _, r := range field.v {
			if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
				t.Errorf("%s = %q holds %U", name, field.v, r)
			}
		}
	}
	if out := err.Error(); strings.ContainsAny(out, "\r\n") {
		t.Errorf("error text spans lines: %q", out)
	}
}

// The answer to CompleteMultipartUpload is lost after the store committed
// it; the retry meets NoSuchUpload. Put settles it by reading the key back.
func TestCompleteLostAnswer(t *testing.T) {
	for _, tc := range []struct {
		mode       string
		withDigest bool
	}{{"500", true}, {"drop", true}, {"500", false}, {"drop", false}} {
		t.Run(fmt.Sprintf("%s/digest=%v", tc.mode, tc.withDigest), func(t *testing.T) {
			f := newFakeS3(t)
			var once sync.Once
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Query().Has("uploadId") {
					first := false
					once.Do(func() { first = true })
					if first {
						body, _ := io.ReadAll(r.Body)
						r.Body = io.NopCloser(bytes.NewReader(body))
						f.serve(httptest.NewRecorder(), r) // the store commits...
						if tc.mode == "500" {
							s3Error(w, http.StatusInternalServerError, "InternalError", "lost")
						} else {
							conn, _, _ := w.(http.Hijacker).Hijack()
							conn.Close()
						}
						return
					}
				}
				f.serve(w, r)
			}))
			defer front.Close()
			c := clientFor(t, front.URL)
			c.retry.attempts = 3
			body := bytes.Repeat([]byte("q"), 3000)
			var digest []byte
			if tc.withDigest {
				sum := sha512.Sum384(body)
				digest = sum[:]
			}
			err := c.PutStream(t.Context(), fakeBucket, "k", bytes.NewReader(body), int64(len(body)), digest)
			if err != nil {
				t.Errorf("the object is stored whole, but Put = %v (not found: %v)", err, errors.Is(err, ErrNotFound))
			}
			if n := f.pendingUploads(); n != 0 {
				t.Errorf("%d uploads pending", n)
			}
		})
	}
}

// The store drops a put's upload while another put of the key completed
// (Garage drops the other uploads of a key then). With the same bytes the
// put succeeds, digest given or not; with other bytes, even of the same
// size, it fails as an unknown outcome, never as "not found" and never
// retryable.
func TestDroppedUploadSettles(t *testing.T) {
	for _, tc := range []struct {
		name   string
		winner []byte
		digest bool
		ok     bool
	}{
		{"same bytes", bytes.Repeat([]byte("s"), 3000), true, true},
		{"same bytes, no digest", bytes.Repeat([]byte("s"), 3000), false, true},
		// A put never succeeds on the size alone.
		{"other bytes of the same size, no digest", bytes.Repeat([]byte("t"), 3000), false, false},
		{"other bytes", bytes.Repeat([]byte("t"), 3000), true, false},
		{"other size", bytes.Repeat([]byte("s"), 2000), false, false},
		{"nothing there", nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, at := range []string{"2", "complete"} {
				f, c, _ := newFakeStore(t)
				f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
					q := r.URL.Query()
					if q.Get("partNumber") == at || (at == "complete" && r.Method == http.MethodPost && q.Has("uploadId")) {
						f.mu.Lock()
						delete(f.uploads, q.Get("uploadId"))
						if tc.winner != nil {
							f.objects["k"] = tc.winner
						}
						f.mu.Unlock()
						s3Error(w, http.StatusNotFound, "NoSuchUpload", "gone")
						return true
					}
					return false
				})
				body := bytes.Repeat([]byte("s"), 3000)
				var digest []byte
				if tc.digest {
					sum := sha512.Sum384(body)
					digest = sum[:]
				}
				err := c.PutStream(t.Context(), fakeBucket, "k", bytes.NewReader(body), -1, digest)
				if tc.ok && err != nil {
					t.Errorf("dropped at %s: Put = %v", at, err)
				}
				if !tc.ok && (err == nil || errors.Is(err, ErrNotFound) || Retryable(err) || !errors.Is(err, errOutcomeUnknown)) {
					t.Errorf("dropped at %s: Put = %v, want the unknown-outcome error", at, err)
				}
				if n := f.pendingUploads(); n != 0 {
					t.Errorf("%d uploads pending", n)
				}
			}
		})
	}
}

// Put never reports "not found", whatever the store answers.
func TestPutNeverNotFound(t *testing.T) {
	f, _, s := newFakeStore(t)
	f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		s3Error(w, http.StatusNotFound, "NoSuchUpload", "gone")
		return true
	})
	for _, n := range []int{10, 3000} {
		if err := s.Put(t.Context(), "k", bytes.NewReader(make([]byte, n)), int64(n), nil); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("Put of %d bytes = %v", n, err)
		}
	}
}

// A store that does not know the bucket is a broken setup, not a missing
// object: no call may report "not found" for it, and a Delete there must
// not report success.
func TestMissingBucketIsNotAMissingObject(t *testing.T) {
	f := newFakeS3(t)
	c := f.client(t)
	s, err := NewS3(c, "no-such-bucket", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if rc, err := s.Get(ctx, "k", 0, -1); errors.Is(err, ErrNotFound) || Retryable(err) {
		t.Errorf("Get in a missing bucket: %v", err)
	} else if rc != nil {
		rc.Close()
	}
	if err := s.Delete(ctx, "k"); err == nil || Retryable(err) {
		t.Errorf("Delete in a missing bucket: %v", err)
	}
	if _, _, err := s.List(ctx, "", "", 10); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("List in a missing bucket: %v", err)
	}
	if err := s.Put(ctx, "k", strings.NewReader("x"), 1, nil); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Put in a missing bucket: %v", err)
	}
	// A 404 without a body to a HEAD cannot tell a missing bucket from a
	// missing key; it reads as the key (documented on Error.Is).
	if _, err := s.Head(ctx, "k"); !errors.Is(err, ErrNotFound) {
		t.Errorf("bodiless HEAD 404: %v", err)
	}
	// A bodiless 404 to a DELETE is the bucket.
	f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		w.WriteHeader(http.StatusNotFound)
		return true
	})
	if err := c.DeleteObject(ctx, fakeBucket, "k"); err == nil {
		t.Error("bodiless DELETE 404 reads as success")
	}
}

// A Put of unknown size holds what the source gave, not a whole part.
func TestUnknownSizePutMemory(t *testing.T) {
	_, c, _ := newFakeStore(t)
	c.unknownPart = unknownPartSize
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if err := c.PutStream(t.Context(), fakeBucket, "small", strings.NewReader("ten bytes!"), -1, nil); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > 8*mib {
		t.Errorf("a 10-byte Put of unknown size allocated %d bytes", got)
	}
}

// A listing with a negative size is a broken answer.
func TestListNegativeSize(t *testing.T) {
	f, c, _ := newFakeStore(t)
	f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		io.WriteString(w, "<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>a</Key><Size>-1</Size></Contents></ListBucketResult>")
		return true
	})
	if _, _, err := c.ListObjects(t.Context(), fakeBucket, "", "", 10); err == nil {
		t.Error("a negative size was accepted")
	}
}

func TestFSCancelledContextActsNot(t *testing.T) {
	s := newTestFS(t, t.TempDir())
	if err := s.Put(t.Context(), "k", strings.NewReader("x"), 1, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.Delete(ctx, "k"); !errors.Is(err, context.Canceled) {
		t.Errorf("Delete with a cancelled context: %v", err)
	}
	if _, err := s.Head(ctx, "k"); !errors.Is(err, context.Canceled) {
		t.Errorf("Head with a cancelled context: %v", err)
	}
	if _, err := s.Get(ctx, "k", 0, -1); !errors.Is(err, context.Canceled) {
		t.Errorf("Get with a cancelled context: %v", err)
	}
	if n, err := s.Head(t.Context(), "k"); err != nil || n != 1 {
		t.Errorf("the cancelled Delete removed the object: %d, %v", n, err)
	}
}

// A link inside the root is not an object, wherever it points, as List
// already treats it.
func TestFSLinksInsideRootAreNotObjects(t *testing.T) {
	dir := t.TempDir()
	s := newTestFS(t, dir)
	ctx := t.Context()
	if err := s.Put(ctx, "real/obj", strings.NewReader("data"), 4, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real/obj", filepath.Join(dir, "filelink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(dir, "dirlink")); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"filelink", "dirlink/obj"} {
		if _, err := s.Head(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Errorf("Head %s: %v, want ErrNotFound", k, err)
		}
		if rc, err := s.Get(ctx, k, 0, -1); !errors.Is(err, ErrNotFound) {
			t.Errorf("Get %s: %v, want ErrNotFound", k, err)
			if rc != nil {
				rc.Close()
			}
		}
		if err := s.Delete(ctx, k); err != nil {
			t.Errorf("Delete %s: %v", k, err)
		}
	}
	if n, err := s.Head(ctx, "real/obj"); err != nil || n != 4 {
		t.Errorf("Delete through a link removed the target: %d, %v", n, err)
	}
}

func TestFSKeyConflictTyped(t *testing.T) {
	s := newTestFS(t, t.TempDir())
	ctx := t.Context()
	for _, kv := range [][2]string{{"a", "a/b"}, {"c/d", "c"}} {
		if err := s.Put(ctx, kv[0], strings.NewReader("x"), 1, nil); err != nil {
			t.Fatal(err)
		}
		if err := s.Put(ctx, kv[1], strings.NewReader("y"), 1, nil); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("Put %s while %s exists: %v, want ErrInvalidKey", kv[1], kv[0], err)
		}
	}
}

// A store may answer a part before it has read the body (here a 404 for
// an upload it dropped). The put then refills its part buffer at once;
// the transport, which may still be writing the old body, must be done
// with it first. Run under -race: without the wait for the body's Close
// the detector reports the transport's read and the refill.
func TestEarlyAnswerDoesNotRaceThePartBuffer(t *testing.T) {
	for _, holds := range []bool{true, false} {
		b := newBackend(t, false)
		b.early = true
		b.front.minPart, b.front.unknownPart = 4*mib, 4*mib
		body := bytes.Repeat([]byte("e"), 3*4*mib+17)
		ctx := t.Context()
		var once sync.Once
		b.setHook(func(w http.ResponseWriter, r *http.Request, fwd func(http.ResponseWriter)) bool {
			if !isPart(r, "2") {
				if !b.early || r.Body == nil {
					return false
				}
				// Other requests reach the store with their bodies read.
				data, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(data))
				return false
			}
			once.Do(func() {
				if holds {
					// A competing put of the same bytes won.
					if err := b.direct.PutStream(ctx, b.bucket, "k", bytes.NewReader(body), int64(len(body)), nil); err != nil {
						t.Error(err)
					}
				}
			})
			s3Error(w, http.StatusNotFound, "NoSuchUpload", "dropped") // before reading the body
			return true
		})
		err := b.front.PutStream(ctx, b.bucket, "k", bytes.NewReader(body), -1, nil)
		if holds && err != nil {
			t.Errorf("the key holds this put's bytes, but Put = %v", err)
		}
		if !holds && (err == nil || errors.Is(err, ErrNotFound) || !errors.Is(err, errOutcomeUnknown)) {
			t.Errorf("dropped with nothing at the key: Put = %v", err)
		}
	}
}
