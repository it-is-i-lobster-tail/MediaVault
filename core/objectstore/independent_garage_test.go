package objectstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// garageStore returns an S3 store on a fresh prefix of the bucket named by
// the same MEDIAVAULT_TEST_S3_* variables as TestRealS3, with S3's smallest
// part size so modest objects go multipart.
func garageStore(t *testing.T) (*Client, *S3, string) {
	t.Helper()
	env := func(k string) string { return os.Getenv("MEDIAVAULT_TEST_S3_" + k) }
	if env("ENDPOINT") == "" {
		t.Skip("MEDIAVAULT_TEST_S3_ENDPOINT is not set")
	}
	c, err := New(Config{
		Endpoint: env("ENDPOINT"), Region: env("REGION"),
		AccessKey: testSecret(env("ACCESS_KEY")), SecretKey: testSecret(env("SECRET_KEY")),
	})
	if err != nil {
		t.Fatal(err)
	}
	c.minPart, c.unknownPart = 5*mib, 5*mib
	bucket := env("BUCKET")
	prefix := "indep-" + strings.ToLower(rand.Text()[:12]) + "/"
	if p := os.Getenv(crashPrefixEnv); p != "" {
		prefix = p // the child of the kill test works in its parent's prefix
	}
	s, err := NewS3(c, bucket, prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// t.Context is already cancelled here.
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for {
			objs, more, err := c.ListObjects(ctx, bucket, prefix, "", 1000)
			if err != nil {
				return
			}
			for _, o := range objs {
				c.DeleteObject(ctx, bucket, o.Key)
			}
			if !more {
				break
			}
		}
		c.AbortStaleUploads(ctx, bucket, prefix, time.Now().Add(time.Hour))
	})
	return c, s, bucket
}

type outcome struct {
	data string
	err  string
}

func classify(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, ErrNotFound):
		return "notfound"
	case errors.Is(err, ErrInvalidRange):
		return "invalidrange"
	case errors.Is(err, ErrInvalidKey):
		return "invalidkey"
	case errors.Is(err, ErrDigestMismatch):
		return "digest"
	}
	return "other: " + err.Error()
}

// Ranged Gets at every edge must answer the same on the filesystem and on
// the real store.
func TestIndependentRangesAgreeFSAndGarage(t *testing.T) {
	_, g, _ := garageStore(t)
	f := newTestFS(t, t.TempDir())
	ctx := t.Context()
	objs := map[string][]byte{"empty": {}, "one": {'x'}, "ten": []byte("0123456789")}
	for k, v := range objs {
		for _, s := range []Store{f, g} {
			if err := s.Put(ctx, k, bytes.NewReader(v), int64(len(v)), nil); err != nil {
				t.Fatalf("Put %s: %v", k, err)
			}
		}
	}
	type rg struct{ off, n int64 }
	ranges := []rg{{0, -1}, {0, 1}, {0, 0}, {0, 5}, {0, 10}, {0, 11}, {0, 1 << 40}, {1, -1}, {1, 1}, {1, 0}, {9, -1}, {9, 1}, {9, 2}, {9, 100},
		{10, -1}, {10, 1}, {10, 0}, {11, -1}, {11, 5}, {1 << 40, -1}, {1<<63 - 1, -1}, {5, 1<<63 - 1}, {1<<63 - 5, 100}, {-1, -1}, {0, -2}, {-1, 1}}
	for _, k := range []string{"empty", "one", "ten", "missing"} {
		for _, r := range ranges {
			var res [2]outcome
			for i, s := range []Store{f, g} {
				rc, err := s.Get(ctx, k, r.off, r.n)
				res[i].err = classify(err)
				if err == nil {
					b, rerr := io.ReadAll(rc)
					rc.Close()
					if rerr != nil {
						res[i].err = "read: " + rerr.Error()
					}
					res[i].data = string(b)
				}
			}
			if res[0] != res[1] {
				t.Errorf("Get(%s, off=%d, n=%d): fs=%+v garage=%+v", k, r.off, r.n, res[0], res[1])
			}
		}
		var hs [2]string
		for i, s := range []Store{f, g} {
			n, err := s.Head(ctx, k)
			hs[i] = fmt.Sprint(n, classify(err))
		}
		if hs[0] != hs[1] {
			t.Errorf("Head(%s): fs=%v garage=%v", k, hs[0], hs[1])
		}
	}
}

// List order and paging agree between the two, for keys of mixed shape and
// a prefix that is a substring of another.
func TestIndependentListAgreesFSAndGarage(t *testing.T) {
	_, g, _ := garageStore(t)
	f := newTestFS(t, t.TempDir())
	ctx := t.Context()
	keys := []string{"a", "a-b0", "a.b0", "a_b0", "a0", "a1/x", "a/b", "a/b-c", "a/b.c", "a/b_c", "a/b0", "ab/c", "a-b/c", "a.b/c", "a_b/c",
		"b/ab/abcdef", "b/ab/abcdeg", "b/aa/zz", "0", "9/9", "z0", "z/z/z/z", "ab1", "ab-1", "_0", "_/_", "-0", "-/-", "a/0", "a/-", "a/_", "a/."}
	keys = slices.DeleteFunc(keys, func(k string) bool { return !validKey(k) })
	// "a" and "a/b" cannot both exist on a filesystem: drop the file "a" for
	// the shared set and test it separately below.
	keys = slices.DeleteFunc(keys, func(k string) bool { return k == "a" })
	for _, s := range []Store{f, g} {
		for _, k := range keys {
			put := k
			if err := s.Put(ctx, put, strings.NewReader("v"+k), int64(1+len(k)), nil); err != nil {
				t.Fatalf("Put %q: %v", k, err)
			}
		}
	}
	list := func(s Store, prefix, after string, limit int) (string, error) {
		var all []string
		for {
			es, next, err := s.List(ctx, prefix, after, limit)
			if err != nil {
				return "", err
			}
			for _, e := range es {
				all = append(all, fmt.Sprintf("%s:%d", e.Key, e.Size))
			}
			if next == "" {
				return strings.Join(all, ","), nil
			}
			if len(es) == 0 || next != es[len(es)-1].Key {
				return "", fmt.Errorf("next %q is not the last key of %v", next, es)
			}
			after = next
		}
	}
	sorted := slices.Clone(keys)
	slices.Sort(sorted)
	for _, prefix := range []string{"", "a", "a/", "a/b", "a-", "a.", "a_", "ab", "b/", "b/ab/", "z", "zz", "0", "_", "-", "a/b/", "nomatch"} {
		for _, after := range []string{"", "a", "a-b", "a/b", "a0", "b/ab/abcdef", "zzz", "a/"[:1] + "/"} {
			if after != "" && !validKey(after) {
				continue
			}
			for _, limit := range []int{1, 2, 3, 7, 1000} {
				want, werr := list(f, prefix, after, limit)
				got, gerr := list(g, prefix, after, limit)
				if werr != nil || gerr != nil || want != got {
					t.Errorf("List(prefix %q after %q limit %d): fs=%q (%v)\n garage=%q (%v)", prefix, after, limit, want, werr, got, gerr)
				}
				var exp []string
				for _, k := range sorted {
					if strings.HasPrefix(k, prefix) && k > after {
						exp = append(exp, fmt.Sprintf("%s:%d", k, 1+len(k)))
					}
				}
				if want != strings.Join(exp, ",") {
					t.Errorf("fs List(prefix %q after %q limit %d) = %q, byte order wants %q", prefix, after, limit, want, strings.Join(exp, ","))
				}
			}
		}
	}
	// Does the real store let "a" and "a/b" both exist? The interface says
	// they cannot.
	if err := g.Put(ctx, "a", strings.NewReader("x"), 1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Head(ctx, "a/b"); err != nil {
		t.Fatal(err)
	}
	if err := f.Put(ctx, "a", strings.NewReader("x"), 1, nil); err == nil {
		t.Errorf("fs accepted a file at a prefix directory")
	} else {
		t.Logf("the key tree rule differs: S3 holds both \"a\" and \"a/b\"; fs: %v", err)
	}
}

// A multipart-sized Put with a wrong digest leaves no object and no pending
// upload, and an existing object stays as it was.
func TestIndependentGarageWrongDigestMultipart(t *testing.T) {
	c, g, bucket := garageStore(t)
	ctx := t.Context()
	body := make([]byte, 17*mib+123)
	rand.Read(body)
	good := sha512.Sum384(body)
	bad := good
	bad[47] ^= 1
	if err := g.Put(ctx, "keep", strings.NewReader("old"), 3, nil); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int64{int64(len(body)), -1} {
		for _, k := range []string{"keep", "fresh"} {
			err := g.Put(ctx, k, bytes.NewReader(body), size, bad[:])
			if !errors.Is(err, ErrDigestMismatch) {
				t.Fatalf("size %d key %s: %v", size, k, err)
			}
		}
		if _, err := g.Head(ctx, "fresh"); !errors.Is(err, ErrNotFound) {
			t.Errorf("size %d: Head fresh = %v", size, err)
		}
		if n, err := g.Head(ctx, "keep"); err != nil || n != 3 {
			t.Errorf("size %d: keep = %d, %v", size, n, err)
		}
		ups, err := c.ListMultipartUploads(ctx, bucket, g.prefix)
		if err != nil || len(ups) != 0 {
			t.Errorf("size %d: pending uploads %v, %v", size, ups, err)
		}
		if es, _, _ := g.List(ctx, "", "", 100); len(es) != 1 {
			t.Errorf("size %d: List = %v", size, es)
		}
	}
	// The right digest works.
	if err := g.Put(ctx, "fresh", bytes.NewReader(body), int64(len(body)), good[:]); err != nil {
		t.Fatal(err)
	}
}

const (
	crashChildEnv  = "OBJECTSTORE_TEST_CRASH_CHILD"
	crashPrefixEnv = "OBJECTSTORE_TEST_CRASH_PREFIX"
)

// A process killed in the middle of a large multipart upload leaves no
// object; the stale-upload cleanup removes the leftover parts.
func TestIndependentGarageKilledMidUpload(t *testing.T) {
	c, g, bucket := garageStore(t)
	if os.Getenv(crashChildEnv) != "" {
		// Child: upload 200 MiB from a slow, endless-looking source and wait
		// to be killed.
		src := io.LimitReader(rand.Reader, 200*mib)
		g.Put(t.Context(), os.Getenv(crashChildEnv), &slowReader{r: src}, -1, nil)
		return
	}
	ctx := t.Context()
	key := "killed"
	cmd := exec.Command(os.Args[0], "-test.run", "^TestIndependentGarageKilledMidUpload$", "-test.count=1")
	cmd.Env = append(os.Environ(), crashChildEnv+"="+key, crashPrefixEnv+"="+g.prefix)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Wait until parts exist.
	var up Upload
	for range 600 {
		ups, err := c.ListMultipartUploads(ctx, bucket, g.prefix)
		if err == nil && len(ups) == 1 {
			ps, err := c.ListParts(ctx, bucket, ups[0].Key, ups[0].UploadID)
			if err == nil && len(ps) >= 2 {
				up = ups[0]
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if up.UploadID == "" {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatal("the child never got two parts up")
	}
	cmd.Process.Kill()
	cmd.Wait()
	if _, err := g.Head(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Errorf("Head after kill = %v, want ErrNotFound", err)
	}
	if es, _, _ := g.List(ctx, "", "", 10); len(es) != 0 {
		t.Errorf("List after kill = %v", es)
	}
	ups, _ := c.ListMultipartUploads(ctx, bucket, g.prefix)
	if len(ups) != 1 {
		t.Fatalf("leftover uploads = %v", ups)
	}
	if n, err := c.AbortStaleUploads(ctx, bucket, g.prefix, time.Now().Add(-time.Hour)); err != nil || n != 0 {
		t.Errorf("a fresh upload was aborted: %d, %v", n, err)
	}
	if n, err := c.AbortStaleUploads(ctx, bucket, g.prefix, time.Now().Add(time.Minute)); err != nil || n != 1 {
		t.Errorf("AbortStaleUploads = %d, %v; want 1", n, err)
	}
	if ps, err := c.ListParts(ctx, bucket, up.Key, up.UploadID); err == nil && len(ps) != 0 {
		t.Errorf("parts remain after abort: %d", len(ps))
	} else if err != nil && !IsNotFound(err) {
		t.Errorf("ListParts after abort: %v", err)
	}
	if ups, _ := c.ListMultipartUploads(ctx, bucket, g.prefix); len(ups) != 0 {
		t.Errorf("uploads remain: %v", ups)
	}
}

// slowReader gives a few MiB a second so the parent can catch the upload
// in the middle.
type slowReader struct{ r io.Reader }

func (s *slowReader) Read(p []byte) (int, error) {
	time.Sleep(20 * time.Millisecond)
	return s.r.Read(p[:min(len(p), 256<<10)])
}

// Delete of a key that was never there, and Delete during a Get in flight,
// on the real store.
func TestIndependentGarageDeleteSemantics(t *testing.T) {
	_, g, _ := garageStore(t)
	ctx := t.Context()
	if err := g.Delete(ctx, "never/was"); err != nil {
		t.Errorf("Delete of a missing key = %v", err)
	}
	body := bytes.Repeat([]byte("d"), 30*mib)
	if err := g.Put(ctx, "k", bytes.NewReader(body), int64(len(body)), nil); err != nil {
		t.Fatal(err)
	}
	rc, err := g.Get(ctx, "k", 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	first := make([]byte, 1024)
	if _, err := io.ReadFull(rc, first); err != nil {
		t.Fatal(err)
	}
	if err := g.Delete(ctx, "k"); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(rc)
	t.Logf("a Get open during Delete read %d of %d bytes, err=%v", len(first)+len(rest), len(body), err)
	if err == nil && len(first)+len(rest) != len(body) {
		t.Errorf("silent short read: %d of %d bytes", len(first)+len(rest), len(body))
	}
	if _, err := g.Head(ctx, "k"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Head after Delete = %v", err)
	}
}

// What a second CompleteMultipartUpload of an upload already completed
// answers on the real store (the retry after a lost answer meets this).
func TestIndependentGarageCompleteTwice(t *testing.T) {
	c, _, bucket := garageStore(t)
	ctx := t.Context()
	key := "indep-complete-twice-" + strings.ToLower(rand.Text()[:8])
	t.Cleanup(func() { c.DeleteObject(context.Background(), bucket, key) })
	id, err := c.createMultipart(ctx, bucket, key, true)
	if err != nil {
		t.Fatal(err)
	}
	body := make([]byte, 5*mib)
	rand.Read(body)
	p, err := c.uploadPart(ctx, bucket, key, id, 1, body)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteMultipartUpload(ctx, bucket, key, id, []Part{p}); err != nil {
		t.Fatal(err)
	}
	err = c.CompleteMultipartUpload(ctx, bucket, key, id, []Part{p})
	var se *Error
	t.Logf("second Complete: %v (is *Error %v)", err, errors.As(err, &se))
	if err == nil {
		t.Log("the store accepts a second Complete: a retry after a lost answer is safe")
	}
}
