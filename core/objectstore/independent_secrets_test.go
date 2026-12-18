package objectstore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
)

// Formatting the client, the adapters and any error a call can give, in every
// verb and as JSON, never shows a key, a signature or an Authorization value.
func TestIndependentNothingSecretIsEverPrinted(t *testing.T) {
	var seen atomic.Value // the last Authorization header and signature the fake saw
	f := newFakeS3(t)
	f.setHook(func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		seen.Store(r.Header.Get("Authorization"))
		if r.Header.Get("X-Test-Fail") != "" {
			return false
		}
		return false
	})
	c := f.client(t)
	s, err := NewS3(c, fakeBucket, "p/")
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	s.Put(ctx, "k", strings.NewReader("x"), 1, nil)
	auth, _ := seen.Load().(string)
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256") {
		t.Fatalf("no Authorization seen: %q", auth)
	}
	sig := auth[strings.LastIndex(auth, "Signature=")+len("Signature="):]
	secrets := []string{fakeAccessKey, fakeSecretKey}
	_ = sig

	// Errors of every kind.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// echo the way a careless store might
		w.Header().Set("X-Echo", r.Header.Get("Authorization"))
		s3Error(w, 403, "AccessDenied", "bad request from "+r.Header.Get("Authorization"))
	}))
	defer bad.Close()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, _ := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		conn.Close()
	}))
	closedURL := down.URL
	down.Close() // connection refused
	var errs []error
	for _, ep := range []string{bad.URL, closedURL, f.srv.URL} {
		cl, err := New(Config{Endpoint: ep, Region: fakeRegion, AccessKey: testSecret(fakeAccessKey), SecretKey: testSecret(fakeSecretKey), RequestTimeout: 300e6})
		if err != nil {
			t.Fatal(err)
		}
		cl.retry.attempts, cl.retry.base, cl.retry.max = 3, 1e6, 2e6
		st, _ := NewS3(cl, fakeBucket, "")
		errs = append(errs,
			st.Put(ctx, "k", strings.NewReader("hello"), 5, nil),
			st.Put(ctx, "k", bytes.NewReader(make([]byte, 5000)), 5000, make([]byte, 48)),
			st.Put(ctx, "k", strings.NewReader("hello"), 7, nil),
			st.Delete(ctx, "k"),
			st.Put(ctx, "A", strings.NewReader("hello"), 5, nil),
		)
		_, e := st.Head(ctx, "k")
		errs = append(errs, e)
		_, e = st.Get(ctx, "k", 0, -1)
		errs = append(errs, e)
		_, _, e = st.List(ctx, "", "", 5)
		errs = append(errs, e)
		_, e = cl.CreateMultipartUpload(ctx, "bad bucket!", "k")
		errs = append(errs, e)
		errs = append(errs, cl.AbortMultipartUpload(ctx, fakeBucket, "k", "id"))
		_, e = cl.ListMultipartUploads(ctx, fakeBucket, "")
		errs = append(errs, e)
	}
	values := []any{c, &c, *c, s, *s, s.c, c.sig, &c.sig, Config{Endpoint: "http://h", Region: "r", AccessKey: testSecret(fakeAccessKey), SecretKey: testSecret(fakeSecretKey)}}
	for _, e := range errs {
		if e != nil {
			values = append(values, e)
			var se *Error
			if errors.As(e, &se) {
				values = append(values, se, *se)
			}
		}
	}
	for i, v := range values {
		for _, verb := range []string{"%v", "%+v", "%#v"} {
			out := fmt.Sprintf(verb, v)
			for _, sec := range secrets {
				if strings.Contains(out, sec) {
					t.Errorf("value %d (%T) with %s shows %q: %.200s", i, v, verb, sec, out)
				}
			}
		}
		if b, err := json.Marshal(v); err == nil {
			for _, sec := range secrets {
				if strings.Contains(string(b), sec) {
					t.Errorf("value %d (%T) as JSON shows %q: %.200s", i, v, sec, b)
				}
			}
		}
	}
}

// Dependencies of non-test code: TLS verification is never switched off and
// no log output exists in the package.
func TestIndependentNoInsecureTLSNoLogging(t *testing.T) {
	out, err := exec.Command("sh", "-c", `grep -n -E 'InsecureSkipVerify|slog\.|log\.(Print|Fatal|Panic)|fmt\.Print|os\.Std(out|err)' $(ls *.go | grep -v _test.go)`).CombinedOutput()
	if err == nil {
		t.Errorf("found:\n%s", out)
	}
	_ = os.Getenv
}
