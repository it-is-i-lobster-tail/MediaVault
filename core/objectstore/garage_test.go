package objectstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestRealS3 runs the Store contract and the client's multipart, range
// and stale-upload calls against a real S3 store (Garage v2.6 is the
// supported one). It is skipped unless these are set:
//
//	MEDIAVAULT_TEST_S3_ENDPOINT    base URL, e.g. http://127.0.0.1:39900
//	MEDIAVAULT_TEST_S3_REGION      the store's region (Garage's s3_region)
//	MEDIAVAULT_TEST_S3_BUCKET      an existing bucket the key may write
//	MEDIAVAULT_TEST_S3_ACCESS_KEY  the key id
//	MEDIAVAULT_TEST_S3_SECRET_KEY  the secret key
//	MEDIAVAULT_TEST_S3_BIG_MIB     optional: size of the unknown-length
//	                               stream test in MiB (default 40)
//
// Everything is written under a fresh random prefix and deleted at the end.
func TestRealS3(t *testing.T) {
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
	// S3's smallest part, so the contract's large objects go multipart.
	c.minPart, c.unknownPart = 5*mib, 5*mib
	bucket := env("BUCKET")
	prefix := "objectstore-test-" + strings.ToLower(rand.Text()[:12]) + "/"
	ctx := t.Context()
	t.Cleanup(func() {
		// t.Context is cancelled before cleanups run.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		for {
			objs, more, err := c.ListObjects(ctx, bucket, prefix, "", 1000)
			if err != nil {
				t.Errorf("cleanup: %v", err)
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

	s, err := NewS3(c, bucket, prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("Contract", func(t *testing.T) { testStore(t, s, 12*mib) })

	t.Run("NoUnfinishedUploads", func(t *testing.T) {
		ups, err := c.ListMultipartUploads(ctx, bucket, prefix)
		if err != nil || len(ups) != 0 {
			t.Fatalf("unfinished uploads after the contract: %v, %v", ups, err)
		}
	})

	t.Run("UnknownLengthStream", func(t *testing.T) {
		mb := 40
		if v := env("BIG_MIB"); v != "" {
			if mb, err = strconv.Atoi(v); err != nil || mb < 1 {
				t.Fatalf("MEDIAVAULT_TEST_S3_BIG_MIB=%q", v)
			}
		}
		c.unknownPart = unknownPartSize
		defer func() { c.unknownPart = 5 * mib }()
		size := int64(mb) * mib
		src := io.LimitReader(mrand.NewChaCha8([32]byte{1}), size)
		up384, up256 := sha512.New384(), sha256.New()
		start := time.Now()
		if err := s.Put(ctx, "big", io.TeeReader(src, io.MultiWriter(up384, up256)), -1, nil); err != nil {
			t.Fatal(err)
		}
		t.Logf("put %d MiB of unknown length in %v", mb, time.Since(start))
		// Again, now with the digest checked.
		src = io.LimitReader(mrand.NewChaCha8([32]byte{1}), size)
		if err := s.Put(ctx, "big", src, -1, up384.Sum(nil)); err != nil {
			t.Fatalf("Put with the right digest: %v", err)
		}
		rc, err := s.Get(ctx, "big", 0, -1)
		if err != nil {
			t.Fatal(err)
		}
		down := sha256.New()
		start = time.Now()
		n, err := io.Copy(down, rc)
		rc.Close()
		if err != nil || n != size || !bytes.Equal(down.Sum(nil), up256.Sum(nil)) {
			t.Fatalf("read back %d of %d bytes, %v; SHA-256 equal: %v", n, size, err, bytes.Equal(down.Sum(nil), up256.Sum(nil)))
		}
		t.Logf("read %d MiB back in %v", mb, time.Since(start))
	})

	t.Run("StaleUploads", func(t *testing.T) {
		if _, err := c.CreateMultipartUpload(ctx, bucket, prefix+"stale"); err != nil {
			t.Fatal(err)
		}
		if n, err := c.AbortStaleUploads(ctx, bucket, prefix, time.Now().Add(-time.Hour)); err != nil || n != 0 {
			t.Fatalf("aborted %d fresh uploads, %v", n, err)
		}
		if n, err := c.AbortStaleUploads(ctx, bucket, prefix, time.Now().Add(time.Minute)); err != nil || n != 1 {
			t.Fatalf("aborted %d stale uploads, %v; want 1", n, err)
		}
	})

	// Garage drops the other uploads of a key when one completes, so the
	// losers of competing puts meet NoSuchUpload. With the same bytes every
	// put succeeds; with different bytes a loser may fail, as an unknown
	// outcome and never as "not found", and the key holds one whole body.
	t.Run("CompetingPuts", func(t *testing.T) {
		const writers = 4
		for _, same := range []bool{true, false} {
			key := fmt.Sprintf("race-%v", same)
			bodies := make([][]byte, writers)
			for i := range bodies {
				b := byte('A' + i)
				if same {
					b = 'S'
				}
				bodies[i] = bytes.Repeat([]byte{b}, 11*mib)
			}
			errs := make(chan error, writers)
			for i := range writers {
				go func() {
					sum := sha512.Sum384(bodies[i])
					errs <- s.Put(ctx, key, bytes.NewReader(bodies[i]), -1, sum[:])
				}()
			}
			for range writers {
				err := <-errs
				if same && err != nil {
					t.Errorf("Put of the same bytes: %v", err)
				}
				if !same && err != nil && (errors.Is(err, ErrNotFound) || Retryable(err) || !errors.Is(err, errOutcomeUnknown)) {
					t.Errorf("losing Put: %v", err)
				}
			}
			rc, err := s.Get(ctx, key, 0, -1)
			if err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(rc)
			rc.Close()
			if err != nil || len(b) != 11*mib || bytes.Count(b, b[:1]) != len(b) {
				t.Errorf("final object (same bytes %v) is not one whole body: %d bytes, %v", same, len(b), err)
			}
		}
		if ups, err := c.ListMultipartUploads(ctx, bucket, prefix); err != nil || len(ups) != 0 {
			t.Errorf("pending uploads %v, %v", ups, err)
		}
	})

	t.Run("Presign", func(t *testing.T) {
		if err := s.Put(ctx, "presigned", strings.NewReader("hello"), 5, nil); err != nil {
			t.Fatal(err)
		}
		u, err := c.PresignGetObject(bucket, prefix+"presigned", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := (&http.Client{Transport: c.tr}).Get(u)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(b) != "hello" {
			t.Fatalf("presigned GET = %d %q", resp.StatusCode, b)
		}
	})

	t.Run("Lifecycle", func(t *testing.T) {
		if err := c.SetAbortIncompleteUploads(ctx, bucket, 1); err != nil {
			t.Fatal(err)
		}
	})
}
