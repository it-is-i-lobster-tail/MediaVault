package objectstore

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// testStore is the contract every Store adapter passes. big is a size
// that takes the adapter's longest write path (several multipart parts
// for S3).
func testStore(t *testing.T, s Store, big int) {
	ctx := t.Context()
	data := func(n int, seed uint64) []byte {
		b := make([]byte, n)
		r := rand.NewChaCha8([32]byte{byte(seed), byte(seed >> 8)})
		r.Read(b)
		return b
	}
	put := func(t *testing.T, key string, b []byte, size int64) {
		t.Helper()
		if err := s.Put(ctx, key, bytes.NewReader(b), size, nil); err != nil {
			t.Fatalf("Put %s (%d bytes, size %d): %v", key, len(b), size, err)
		}
	}
	read := func(t *testing.T, key string, off, n int64) ([]byte, error) {
		t.Helper()
		rc, err := s.Get(ctx, key, off, n)
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		return io.ReadAll(rc)
	}
	gone := func(t *testing.T, key string) {
		t.Helper()
		if _, err := s.Head(ctx, key); !errors.Is(err, ErrNotFound) {
			t.Errorf("Head %s: %v, want ErrNotFound", key, err)
		}
		if _, err := read(t, key, 0, -1); !errors.Is(err, ErrNotFound) {
			t.Errorf("Get %s: %v, want ErrNotFound", key, err)
		}
	}

	t.Run("RoundTrip", func(t *testing.T) {
		for _, tc := range []struct {
			n    int
			size func(int) int64
		}{
			{0, func(n int) int64 { return int64(n) }},
			{0, func(int) int64 { return -1 }},
			{17, func(n int) int64 { return int64(n) }},
			{17, func(int) int64 { return -1 }},
			{big, func(n int) int64 { return int64(n) }},
			{big, func(int) int64 { return -1 }},
		} {
			key := fmt.Sprintf("rt/%d/%d", tc.n, tc.size(tc.n))
			b := data(tc.n, uint64(tc.n))
			put(t, key, b, tc.size(tc.n))
			if size, err := s.Head(ctx, key); err != nil || size != int64(tc.n) {
				t.Errorf("Head %s = %d, %v; want %d", key, size, err, tc.n)
			}
			got, err := read(t, key, 0, -1)
			if err != nil || !bytes.Equal(got, b) {
				t.Errorf("Get %s: %d bytes, %v; want %d bytes back", key, len(got), err, tc.n)
			}
			if err := s.Delete(ctx, key); err != nil {
				t.Errorf("Delete %s: %v", key, err)
			}
			gone(t, key)
		}
		// Replacing an object, and deleting a missing one.
		put(t, "rt/replace", []byte("first"), 5)
		put(t, "rt/replace", []byte("second!"), -1)
		if got, err := read(t, "rt/replace", 0, -1); err != nil || string(got) != "second!" {
			t.Errorf("replaced object reads %q, %v", got, err)
		}
		for range 2 {
			if err := s.Delete(ctx, "rt/replace"); err != nil {
				t.Errorf("Delete: %v", err)
			}
		}
		if err := s.Delete(ctx, "rt/never-there"); err != nil {
			t.Errorf("Delete of a missing key: %v", err)
		}
		gone(t, "rt/never-there")
	})

	t.Run("Ranges", func(t *testing.T) {
		b := data(100, 1)
		put(t, "range/obj", b, 100)
		put(t, "range/empty", nil, 0)
		for _, tc := range []struct {
			off, n   int64
			from, to int // want b[from:to]; from < 0: ErrInvalidRange
		}{
			{0, -1, 0, 100},
			{0, 1, 0, 1},
			{0, 100, 0, 100},
			{0, 1000, 0, 100},
			{1, 98, 1, 99},
			{99, 1, 99, 100},
			{99, -1, 99, 100},
			{50, 100, 50, 100},
			{100, 1, -1, 0},
			{100, -1, -1, 0},
			{150, -1, -1, 0},
			{-1, 5, -1, 0},
			{0, 0, -1, 0},
			{0, -2, -1, 0},
		} {
			got, err := read(t, "range/obj", tc.off, tc.n)
			if tc.from < 0 {
				if !errors.Is(err, ErrInvalidRange) {
					t.Errorf("Get(%d, %d): %v, want ErrInvalidRange", tc.off, tc.n, err)
				}
				continue
			}
			if err != nil || !bytes.Equal(got, b[tc.from:tc.to]) {
				t.Errorf("Get(%d, %d) = %d bytes, %v; want bytes %d to %d", tc.off, tc.n, len(got), err, tc.from, tc.to)
			}
		}
		if got, err := read(t, "range/empty", 0, -1); err != nil || len(got) != 0 {
			t.Errorf("empty object reads %d bytes, %v", len(got), err)
		}
		if _, err := read(t, "range/empty", 0, 1); !errors.Is(err, ErrInvalidRange) {
			t.Errorf("range of an empty object: %v, want ErrInvalidRange", err)
		}
		if _, err := read(t, "range/missing", 5, 5); !errors.Is(err, ErrNotFound) {
			t.Errorf("range of a missing object: %v, want ErrNotFound", err)
		}
		// Ranges across part boundaries of a large object.
		bb := data(big, 2)
		put(t, "range/big", bb, int64(big))
		for _, tc := range [][2]int{{0, big}, {big/3 - 7, big / 3}, {big - 1, 1}, {1, big - 2}} {
			got, err := read(t, "range/big", int64(tc[0]), int64(tc[1]))
			if err != nil || !bytes.Equal(got, bb[tc[0]:tc[0]+tc[1]]) {
				t.Errorf("big Get(%d, %d): %d bytes, %v", tc[0], tc[1], len(got), err)
			}
		}
		for _, k := range []string{"range/obj", "range/empty", "range/big"} {
			if err := s.Delete(ctx, k); err != nil {
				t.Error(err)
			}
		}
	})

	t.Run("BadKeys", func(t *testing.T) {
		for _, k := range []string{
			"", "..", "../x", "a/../../x", "a/..", "./a", "/abs", "a//b", "a/", "a\x00b",
			`a\b`, "A", "a b", "ü", ".hidden", "a/.tmp", "a/.", strings.Repeat("a", 513),
		} {
			if err := s.Put(ctx, k, strings.NewReader("x"), 1, nil); !errors.Is(err, ErrInvalidKey) {
				t.Errorf("Put %q: %v, want ErrInvalidKey", k, err)
			}
			if _, err := s.Get(ctx, k, 0, -1); !errors.Is(err, ErrInvalidKey) {
				t.Errorf("Get %q: %v, want ErrInvalidKey", k, err)
			}
			if _, err := s.Head(ctx, k); !errors.Is(err, ErrInvalidKey) {
				t.Errorf("Head %q: %v, want ErrInvalidKey", k, err)
			}
			if err := s.Delete(ctx, k); !errors.Is(err, ErrInvalidKey) {
				t.Errorf("Delete %q: %v, want ErrInvalidKey", k, err)
			}
			if k == "" {
				continue
			}
			if _, _, err := s.List(ctx, "x", k, 10); !errors.Is(err, ErrInvalidKey) {
				t.Errorf("List after %q: %v, want ErrInvalidKey", k, err)
			}
		}
		for _, p := range []string{"/", "../", "a//", "a/../", ".", "A"} {
			if _, _, err := s.List(ctx, p, "", 10); !errors.Is(err, ErrInvalidKey) {
				t.Errorf("List prefix %q: %v, want ErrInvalidKey", p, err)
			}
		}
	})

	t.Run("InterruptedPut", func(t *testing.T) {
		b := data(big, 3)
		cut := big * 2 / 3
		for _, size := range []int64{int64(big), -1} {
			err := s.Put(ctx, "int/obj", io.MultiReader(bytes.NewReader(b[:cut]), failingReader{}), size, nil)
			if err == nil || !errors.Is(err, errSourceBroke) {
				t.Errorf("Put from a failing reader (size %d): %v", size, err)
			}
			gone(t, "int/obj")
		}
		// A reader shorter or longer than its size.
		if err := s.Put(ctx, "int/obj", bytes.NewReader(b[:cut]), int64(big), nil); err == nil {
			t.Error("Put of a short reader succeeded")
		}
		gone(t, "int/obj")
		if err := s.Put(ctx, "int/obj", bytes.NewReader(b), int64(cut), nil); err == nil {
			t.Error("Put of a long reader succeeded")
		}
		gone(t, "int/obj")
		if err := s.Put(ctx, "int/small", strings.NewReader("abc"), 2, nil); err == nil {
			t.Error("Put of a long small reader succeeded")
		}
		gone(t, "int/small")
		// A cancelled context.
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := s.Put(cctx, "int/obj", bytes.NewReader(b), int64(big), nil); err == nil {
			t.Error("Put with a cancelled context succeeded")
		}
		gone(t, "int/obj")
		if es, _, err := s.List(ctx, "int/", "", 10); err != nil || len(es) != 0 {
			t.Errorf("List after failed Puts = %v, %v", es, err)
		}
	})

	t.Run("Digest", func(t *testing.T) {
		for _, n := range []int{0, 17, big} {
			b := data(n, uint64(n)+7)
			sum := sha512.Sum384(b)
			wrong := sha512.Sum384(append(slices.Clone(b), 'x'))
			for _, size := range []int64{int64(n), -1} {
				key := fmt.Sprintf("dig/%d/%d", n, size)
				err := s.Put(ctx, key, bytes.NewReader(b), size, wrong[:])
				if !errors.Is(err, ErrDigestMismatch) {
					t.Errorf("Put %s with a wrong digest: %v, want ErrDigestMismatch", key, err)
				}
				gone(t, key)
				if err := s.Put(ctx, key, bytes.NewReader(b), size, sum[:]); err != nil {
					t.Errorf("Put %s with its digest: %v", key, err)
				}
				// A mismatching replacement leaves the object as it was.
				if err := s.Put(ctx, key, strings.NewReader("other"), -1, sum[:]); !errors.Is(err, ErrDigestMismatch) {
					t.Errorf("replacing %s with a wrong digest: %v", key, err)
				}
				if got, err := read(t, key, 0, -1); err != nil || !bytes.Equal(got, b) {
					t.Errorf("%s after a failed replacement: %d bytes, %v", key, len(got), err)
				}
				if err := s.Delete(ctx, key); err != nil {
					t.Error(err)
				}
			}
		}
		// A reader that fails midway with a digest given.
		b := data(big, 9)
		sum := sha512.Sum384(b)
		if err := s.Put(ctx, "dig/broken", io.MultiReader(bytes.NewReader(b[:big/2]), failingReader{}), int64(big), sum[:]); !errors.Is(err, errSourceBroke) {
			t.Errorf("Put from a failing reader: %v", err)
		}
		gone(t, "dig/broken")
		if err := s.Put(ctx, "dig/short", strings.NewReader("x"), 1, sum[:10]); err == nil || errors.Is(err, ErrDigestMismatch) {
			t.Errorf("Put with a digest of the wrong length: %v", err)
		}
		gone(t, "dig/short")
		if es, _, err := s.List(ctx, "dig/", "", 10); err != nil || len(es) != 0 {
			t.Errorf("List after digest tests = %v, %v", es, err)
		}
	})

	t.Run("List", func(t *testing.T) {
		keys := []string{"ls/a-b", "ls/a.x", "ls/a/c", "ls/a/d/e", "ls/a0", "ls/b/x", "ls/b/y", "ls/b_", "ls/c", "lt/z"}
		for i, k := range keys {
			put(t, k, data(i, uint64(i)), int64(i))
		}
		sorted := slices.Clone(keys)
		slices.Sort(sorted)
		all := func(prefix, after string, limit int) []Entry {
			t.Helper()
			var out []Entry
			for range 100 {
				es, next, err := s.List(ctx, prefix, after, limit)
				if err != nil {
					t.Fatalf("List(%q, %q, %d): %v", prefix, after, limit, err)
				}
				if len(es) > limit {
					t.Fatalf("List returned %d entries over limit %d", len(es), limit)
				}
				for _, e := range es {
					// The blob sweep ages strays by it; the rest compares as is.
					if e.Modified.IsZero() {
						t.Fatalf("List gave %q no time", e.Key)
					}
					e.Modified = time.Time{}
					out = append(out, e)
				}
				if next == "" {
					return out
				}
				if len(es) == 0 || next != es[len(es)-1].Key {
					t.Fatalf("next %q after %v", next, es)
				}
				after = next
			}
			t.Fatal("listing does not end")
			return nil
		}
		want := func(prefix, after string) []Entry {
			var out []Entry
			for _, k := range sorted {
				if strings.HasPrefix(k, prefix) && k > after {
					out = append(out, Entry{Key: k, Size: int64(slices.Index(keys, k))})
				}
			}
			return out
		}
		for _, tc := range []struct {
			prefix, after string
		}{
			{"ls/", ""}, {"l", ""}, {"ls/a", ""}, {"ls/a/", ""}, {"ls/b", ""}, {"ls/", "ls/a-b"},
			{"ls/", "ls/a/c"}, {"ls/", "ls/a/b"}, {"ls/", "ls/a/d/e"}, {"ls/a/d", ""}, {"ls/", "ls/b/x"}, {"ls/", "ls/c"}, {"ls/zz", ""}, {"ls/", "ls/0"},
		} {
			for _, limit := range []int{1, 2, 3, 1000} {
				if got, w := all(tc.prefix, tc.after, limit), want(tc.prefix, tc.after); !slices.Equal(got, w) {
					t.Errorf("List(%q, %q, %d) = %v\nwant %v", tc.prefix, tc.after, limit, got, w)
				}
			}
		}
		for _, k := range keys {
			if err := s.Delete(ctx, k); err != nil {
				t.Error(err)
			}
		}
		if es, next, err := s.List(ctx, "ls/", "", 0); err != nil || len(es) != 0 || next != "" {
			t.Errorf("List after deleting = %v, %q, %v", es, next, err)
		}
	})
}

var errSourceBroke = errors.New("test source broke")

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errSourceBroke }
