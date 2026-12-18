// Command s3spike checks an S3-compatible store (Garage behind the front
// door, for MV-19) with two clients: MediaVault's own core/objectstore and
// aws-sdk-go-v2. It runs a functional suite of the calls ingest needs and
// a throughput test of a large presigned multipart upload. It is a test
// tool, kept out of the main module so the SDK is not a MediaVault
// dependency.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

func main() {
	var (
		endpoint = flag.String("endpoint", "", "store base URL, e.g. https://s3.test-machine.local:8443")
		caFile   = flag.String("ca", "", "PEM CA for the endpoint (empty: system roots)")
		strict   = flag.Bool("strict-tls", true, "offer only TLS 1.3 with X25519MLKEM768 (the front door's profile)")
		keysFile = flag.String("keys", "", "file with S3_ACCESS_KEY= and S3_SECRET_KEY= lines")
		region   = flag.String("region", "garage", "store region")
		bucket   = flag.String("bucket", "inbox", "bucket to test in (must exist)")
		impls    = flag.String("impl", "light,sdk,sdk-required", "clients: light, sdk (default checksums), sdk-required (checksums only when required)")
		test     = flag.String("test", "functional,upload", "functional, upload, or both")
		sizeStr  = flag.String("size", "1GiB", "upload test object size")
		partStr  = flag.String("part", "64MiB", "upload test part size")
		par      = flag.Int("parallel", 4, "parts in flight")
		mode     = flag.String("mode", "presign", "upload test: presign (client PUTs to presigned URLs) or direct (UploadPart)")
		keep     = flag.Bool("keep", false, "keep the upload test object")
	)
	flag.Parse()
	if *endpoint == "" || *keysFile == "" {
		flag.Usage()
		os.Exit(2)
	}
	ak, sk, err := readKeys(*keysFile)
	check(err)
	size, err := parseSize(*sizeStr)
	check(err)
	partSize, err := parseSize(*partStr)
	check(err)

	tlsCfg := &tls.Config{}
	if *caFile != "" {
		pem, err := os.ReadFile(*caFile)
		check(err)
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			check(errors.New("no certificates in -ca file"))
		}
		tlsCfg.RootCAs = pool
	}
	if *strict {
		tlsCfg.MinVersion = tls.VersionTLS13
		tlsCfg.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	}
	reportTLS(*endpoint, tlsCfg)
	tr := &http.Transport{
		TLSClientConfig:     tlsCfg,
		ForceAttemptHTTP2:   false,
		MaxIdleConnsPerHost: 64,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
	}
	hc := &http.Client{Transport: tr}

	ctx := context.Background()
	failed := false
	for _, impl := range strings.Split(*impls, ",") {
		var s store
		switch impl {
		case "light":
			l, err := newLight(objectstore.Config{Endpoint: *endpoint, Region: *region, AccessKey: ak, SecretKey: sk, HTTPClient: hc}, *bucket)
			check(err)
			s = l
		case "sdk":
			s = newSDK(*endpoint, *region, ak, sk, *bucket, hc, "supported")
		case "sdk-required":
			s = newSDK(*endpoint, *region, ak, sk, *bucket, hc, "required")
		default:
			check(fmt.Errorf("unknown -impl %q", impl))
		}
		fmt.Printf("\n=== %s ===\n", s.name())
		if strings.Contains(*test, "functional") {
			if !functional(ctx, s, hc, *endpoint, *region, ak, sk, *bucket) {
				failed = true
			}
		}
		if strings.Contains(*test, "upload") {
			if err := uploadTest(ctx, s, hc, size, partSize, *par, *mode, *keep); err != nil {
				fmt.Printf("FAIL upload: %v\n", err)
				failed = true
			}
		}
	}
	if failed {
		os.Exit(1)
	}
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "s3spike:", err)
		os.Exit(2)
	}
}

func readKeys(path string) (string, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	var ak, sk string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"'`)
		switch k {
		case "S3_ACCESS_KEY", "AWS_ACCESS_KEY_ID":
			ak = v
		case "S3_SECRET_KEY", "AWS_SECRET_ACCESS_KEY":
			sk = v
		}
	}
	if ak == "" || sk == "" {
		return "", "", errors.New("keys file needs S3_ACCESS_KEY= and S3_SECRET_KEY=")
	}
	return ak, sk, sc.Err()
}

func parseSize(s string) (int64, error) {
	mult := int64(1)
	for suf, m := range map[string]int64{"KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30} {
		if strings.HasSuffix(s, suf) {
			s, mult = strings.TrimSuffix(s, suf), m
			break
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("bad size %q", s)
	}
	return n * mult, nil
}

func reportTLS(endpoint string, cfg *tls.Config) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" {
		fmt.Println("tls: endpoint is not https; skipping handshake report")
		return
	}
	host := u.Host
	if u.Port() == "" {
		host += ":443"
	}
	c, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", host, cfg.Clone())
	if err != nil {
		fmt.Printf("tls: handshake failed: %v\n", err)
		return
	}
	st := c.ConnectionState()
	c.Close()
	fmt.Printf("tls: %s %s group=%s\n", tls.VersionName(st.Version), tls.CipherSuiteName(st.CipherSuite), st.CurveID)
}

// --- functional suite ---

type suite struct {
	ok, bad int
}

func (t *suite) run(name string, f func() error) {
	start := time.Now()
	if err := f(); err != nil {
		t.bad++
		fmt.Printf("FAIL %-34s %v\n", name, err)
		return
	}
	t.ok++
	fmt.Printf("ok   %-34s %v\n", name, time.Since(start).Round(time.Millisecond))
}

func functional(ctx context.Context, s store, hc *http.Client, endpoint, region, ak, sk, bucket string) bool {
	t := &suite{}
	pfx := fmt.Sprintf("s3spike/%s/%d/", s.name(), time.Now().UnixNano())
	small := []byte("hello from s3spike\n")

	t.run("put/head/range/delete", func() error {
		k := pfx + "small.txt"
		if err := s.put(ctx, k, small); err != nil {
			return err
		}
		n, err := s.head(ctx, k)
		if err != nil || n != int64(len(small)) {
			return fmt.Errorf("head size %d err %v", n, err)
		}
		got, err := readAll(s.get(ctx, k, 6, 4))
		if err != nil || string(got) != "from" {
			return fmt.Errorf("range read %q err %v", got, err)
		}
		if err := s.del(ctx, k); err != nil {
			return err
		}
		if _, err := s.head(ctx, k); err == nil {
			return errors.New("object still there after delete")
		}
		return nil
	})

	t.run("odd key round trip", func() error {
		k := pfx + "dir with space/ü+%?#&=.mkv"
		if err := s.put(ctx, k, small); err != nil {
			return err
		}
		defer s.del(ctx, k)
		keys, _, err := s.list(ctx, pfx+"dir with space/", "", 10)
		if err != nil || len(keys) != 1 || keys[0] != k {
			return fmt.Errorf("list %q err %v", keys, err)
		}
		return nil
	})

	t.run("list pagination", func() error {
		p := pfx + "page/"
		for i := range 5 {
			if err := s.put(ctx, p+strconv.Itoa(i), small); err != nil {
				return err
			}
			defer s.del(ctx, p+strconv.Itoa(i))
		}
		seen, cont := 0, ""
		for range 10 {
			keys, next, err := s.list(ctx, p, cont, 2)
			if err != nil {
				return err
			}
			seen += len(keys)
			if next == "" {
				break
			}
			cont = next
		}
		if seen != 5 {
			return fmt.Errorf("saw %d keys, want 5", seen)
		}
		return nil
	})

	t.run("missing key is an error", func() error {
		if _, err := s.head(ctx, pfx+"nope"); err == nil {
			return errors.New("head of a missing key succeeded")
		}
		return nil
	})

	t.run("presigned multipart (3 parts)", func() error {
		k := pfx + "multi.bin"
		up, err := s.create(ctx, k)
		if err != nil {
			return err
		}
		sizes := []int{5 << 20, 5 << 20, 123457}
		var parts []objectstore.Part
		var all []byte
		for i, n := range sizes {
			b := partData(uint64(i+1), n)
			all = append(all, b...)
			u, err := s.presignPart(ctx, k, up, i+1, time.Hour)
			var note *signedHeadersNote
			var extra http.Header
			if errors.As(err, &note) {
				fmt.Printf("     note: %v\n", note)
				extra = note.h
			} else if err != nil {
				return err
			}
			etag, err := putPresigned(ctx, hc, u, extra, b)
			if err != nil {
				s.abort(ctx, k, up)
				return fmt.Errorf("part %d: %w", i+1, err)
			}
			parts = append(parts, objectstore.Part{PartNumber: i + 1, ETag: etag})
		}
		if n, err := s.listParts(ctx, k, up); err != nil || n != 3 {
			return fmt.Errorf("list parts %d err %v", n, err)
		}
		if err := s.complete(ctx, k, up, parts); err != nil {
			return err
		}
		defer s.del(ctx, k)
		n, err := s.head(ctx, k)
		if err != nil || n != int64(len(all)) {
			return fmt.Errorf("size %d err %v", n, err)
		}
		// A read across the first part boundary.
		got, err := readAll(s.get(ctx, k, 5<<20-10, 20))
		if err != nil || string(got) != string(all[5<<20-10:5<<20+10]) {
			return fmt.Errorf("boundary read wrong (err %v)", err)
		}
		return nil
	})

	t.run("list and abort an upload", func() error {
		k := pfx + "aborted.bin"
		up, err := s.create(ctx, k)
		if err != nil {
			return err
		}
		if _, err := s.uploadPart(ctx, k, up, 1, partData(9, 1<<20)); err != nil {
			s.abort(ctx, k, up)
			return fmt.Errorf("direct part: %w", err)
		}
		ids, err := s.listUploads(ctx, pfx)
		if err != nil || !contains(ids, up) {
			return fmt.Errorf("upload not listed (%d listed, err %v)", len(ids), err)
		}
		if err := s.abort(ctx, k, up); err != nil {
			return err
		}
		ids, err = s.listUploads(ctx, pfx)
		if err != nil || contains(ids, up) {
			return fmt.Errorf("upload still listed after abort (err %v)", err)
		}
		return nil
	})

	t.run("complete with a wrong ETag fails", func() error {
		k := pfx + "badetag.bin"
		up, err := s.create(ctx, k)
		if err != nil {
			return err
		}
		defer s.abort(ctx, k, up)
		if _, err := s.uploadPart(ctx, k, up, 1, partData(3, 1000)); err != nil {
			return err
		}
		if err := s.complete(ctx, k, up, []objectstore.Part{{PartNumber: 1, ETag: `"00000000000000000000000000000000"`}}); err == nil {
			s.del(ctx, k)
			return errors.New("store accepted a wrong ETag")
		}
		return nil
	})

	t.run("presigned URL bound to its part", func() error {
		k := pfx + "tamper.bin"
		up, err := s.create(ctx, k)
		if err != nil {
			return err
		}
		defer s.abort(ctx, k, up)
		u, err := s.presignPart(ctx, k, up, 1, time.Hour)
		var note *signedHeadersNote
		if err != nil && !errors.As(err, &note) {
			return err
		}
		tampered := strings.Replace(u, "partNumber=1", "partNumber=2", 1)
		if tampered == u {
			return errors.New("could not find partNumber in URL")
		}
		if _, err := putPresigned(ctx, hc, tampered, nil, partData(4, 100)); err == nil {
			return errors.New("tampered URL accepted")
		}
		return nil
	})

	t.run("bucket lifecycle (abort after 1 day)", func() error { return s.lifecycle(ctx, 1) })

	// These two use the light client whatever is under test: they check the
	// store, not the client.
	t.run("store: expired presigned URL refused", func() error {
		past := func() time.Time { return time.Now().Add(-2 * time.Hour) }
		lc, err := objectstore.New(objectstore.Config{Endpoint: endpoint, Region: region, AccessKey: ak, SecretKey: sk, HTTPClient: hc, Now: past})
		if err != nil {
			return err
		}
		k := pfx + "expired.bin"
		up, err := s.create(ctx, k)
		if err != nil {
			return err
		}
		defer s.abort(ctx, k, up)
		u, err := lc.PresignUploadPart(bucket, k, up, 1, time.Minute)
		if err != nil {
			return err
		}
		if _, err := putPresigned(ctx, hc, u, nil, partData(5, 100)); err == nil {
			return errors.New("expired URL accepted")
		}
		return nil
	})
	t.run("store: wrong secret refused", func() error {
		lc, err := objectstore.New(objectstore.Config{Endpoint: endpoint, Region: region, AccessKey: ak, SecretKey: sk + "x", HTTPClient: hc})
		if err != nil {
			return err
		}
		_, err = lc.ListObjects(ctx, bucket, pfx, "", 1)
		var se *objectstore.Error
		if !errors.As(err, &se) || se.Status != http.StatusForbidden {
			return fmt.Errorf("want 403, got %v", err)
		}
		return nil
	})

	fmt.Printf("%s: %d ok, %d failed\n", s.name(), t.ok, t.bad)
	return t.bad == 0
}

func readAll(rc io.ReadCloser, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// partData is part n's bytes: a seeded stream, so the expected object can
// be recomputed without storing it.
func partData(n uint64, size int) []byte {
	var seed [32]byte
	binary.LittleEndian.PutUint64(seed[:], n)
	b := make([]byte, size)
	rand.NewChaCha8(seed).Read(b)
	return b
}

// --- upload test ---

func uploadTest(ctx context.Context, s store, hc *http.Client, size, partSize int64, par int, mode string, keep bool) error {
	nparts := int((size + partSize - 1) / partSize)
	if nparts > 10000 {
		return fmt.Errorf("%d parts; raise -part", nparts)
	}
	k := fmt.Sprintf("s3spike/%s/upload-%d.bin", s.name(), time.Now().UnixNano())
	fmt.Printf("upload: %d MiB in %d parts of %d MiB, %d in flight, mode %s\n", size>>20, nparts, partSize>>20, par, mode)
	up, err := s.create(ctx, k)
	if err != nil {
		return err
	}
	parts := make([]objectstore.Part, nparts)
	errs := make(chan error, nparts)
	sem := make(chan struct{}, par)
	var wg sync.WaitGroup
	start := time.Now()
	for i := range nparts {
		n := partSize
		if i == nparts-1 {
			n = size - int64(i)*partSize
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, n int64) {
			defer wg.Done()
			defer func() { <-sem }()
			b := partData(uint64(i+1), int(n))
			var etag string
			var err error
			if mode == "direct" {
				etag, err = s.uploadPart(ctx, k, up, i+1, b)
			} else {
				var u string
				u, err = s.presignPart(ctx, k, up, i+1, time.Hour)
				var note *signedHeadersNote
				var extra http.Header
				if errors.As(err, &note) {
					extra, err = note.h, nil
				}
				if err == nil {
					etag, err = putPresigned(ctx, hc, u, extra, b)
				}
			}
			if err != nil {
				errs <- fmt.Errorf("part %d: %w", i+1, err)
				return
			}
			parts[i] = objectstore.Part{PartNumber: i + 1, ETag: etag}
		}(i, n)
	}
	wg.Wait()
	close(errs)
	if err := <-errs; err != nil {
		s.abort(ctx, k, up)
		return err
	}
	if err := s.complete(ctx, k, up, parts); err != nil {
		s.abort(ctx, k, up)
		return fmt.Errorf("complete: %w", err)
	}
	upDur := time.Since(start)
	fmt.Printf("upload: %.1f MiB/s (%v, complete included)\n", float64(size)/(1<<20)/upDur.Seconds(), upDur.Round(time.Millisecond))
	if !keep {
		defer s.del(ctx, k)
	}

	// Expected hash, recomputed from the seeds in order.
	want := sha256.New()
	for i := range nparts {
		n := partSize
		if i == nparts-1 {
			n = size - int64(i)*partSize
		}
		want.Write(partData(uint64(i+1), int(n)))
	}
	start = time.Now()
	rc, err := s.get(ctx, k, 0, 0)
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	got := sha256.New()
	n, err := io.Copy(got, rc)
	rc.Close()
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	dDur := time.Since(start)
	fmt.Printf("download: %.1f MiB/s (%v)\n", float64(n)/(1<<20)/dDur.Seconds(), dDur.Round(time.Millisecond))
	if n != size || hex.EncodeToString(got.Sum(nil)) != hex.EncodeToString(want.Sum(nil)) {
		return fmt.Errorf("content mismatch: %d bytes read, sha256 differs=%v", n, hex.EncodeToString(got.Sum(nil)) != hex.EncodeToString(want.Sum(nil)))
	}
	fmt.Println("ok   upload content verified (sha256)")
	return nil
}
