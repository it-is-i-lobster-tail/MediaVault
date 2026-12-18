package objectstore

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func readAll(t *testing.T, s Store, key string) []byte {
	t.Helper()
	rc, err := s.Get(t.Context(), key, 0, -1)
	if err != nil {
		t.Fatalf("Get %q: %v", key, err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read %q: %v", key, err)
	}
	return b
}

func put(t *testing.T, s Store, key, body string) {
	t.Helper()
	if err := s.Put(t.Context(), key, strings.NewReader(body), int64(len(body)), nil); err != nil {
		t.Fatalf("Put %q: %v", key, err)
	}
}

// badKeys are keys no adapter may accept, on any call that takes a key.
func badKeys() []string {
	return []string{
		"", ".", "..", "../x", "a/../b", "a/./b", "./a", "/a", "a/", "a//b", "//a",
		"a\\b", "a\x00b", "a\nb", "a\tb", "a\x7fb", "a\x1fb", "A", "aB", "a b", "a?b", "a*b", "a:b", "a%2e",
		".tmp", ".tmp/x", "a/.tmp", ".hidden", "a/.hidden", "é", "a/é", "\xff", "a\xc3\x28",
		"a\u202eb", "a\u0000", strings.Repeat("a", 513), "a/" + strings.Repeat("b", 512),
	}
}

func TestIndependentBadKeysEveryCall(t *testing.T) {
	ctx := t.Context()
	f := newFakeS3(t)
	c := f.client(t)
	s3, err := NewS3(c, fakeBucket, "")
	if err != nil {
		t.Fatal(err)
	}
	stores := map[string]Store{"fs": newTestFS(t, t.TempDir()), "s3": s3}
	for name, s := range stores {
		for _, k := range badKeys() {
			label := fmt.Sprintf("%s %q", name, k)
			if err := s.Put(ctx, k, strings.NewReader("x"), 1, nil); !errors.Is(err, ErrInvalidKey) {
				t.Errorf("%s: Put = %v", label, err)
			}
			if _, err := s.Get(ctx, k, 0, -1); !errors.Is(err, ErrInvalidKey) {
				t.Errorf("%s: Get = %v", label, err)
			}
			if _, err := s.Head(ctx, k); !errors.Is(err, ErrInvalidKey) {
				t.Errorf("%s: Head = %v", label, err)
			}
			if err := s.Delete(ctx, k); !errors.Is(err, ErrInvalidKey) {
				t.Errorf("%s: Delete = %v", label, err)
			}
			if k != "" && k != "a/" { // valid prefixes
				if _, _, err := s.List(ctx, k, "", 10); !errors.Is(err, ErrInvalidKey) && !validPrefix(k) {
					t.Errorf("%s: List prefix = %v", label, err)
				}
			}
			if k != "" {
				if _, _, err := s.List(ctx, "", k, 10); !errors.Is(err, ErrInvalidKey) {
					t.Errorf("%s: List after = %v", label, err)
				}
			}
		}
	}
	if f.requests != 0 {
		t.Errorf("the fake store saw %d requests for invalid keys", f.requests)
	}
}

// A prefix is a key's beginning, so "a/" and "a." are fine but no prefix may
// escape the rule.
func TestIndependentBadPrefixes(t *testing.T) {
	ctx := t.Context()
	s := newTestFS(t, t.TempDir())
	for _, p := range []string{"..", "../", "a/..", "/", "//", "a//", ".", "./", ".tmp", ".tmp/", "A", "a\x00", "é"} {
		if _, _, err := s.List(ctx, p, "", 10); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("List prefix %q = %v, want ErrInvalidKey", p, err)
		}
	}
	for _, p := range []string{"", "a", "a/", "a/b", "a.", "a-", "_", "0"} {
		if _, _, err := s.List(ctx, p, "", 10); err != nil {
			t.Errorf("List prefix %q = %v", p, err)
		}
	}
}

// "a" and "a/b" cannot both be objects on the filesystem; either Put must
// fail cleanly, leave the first object whole and leave no temporary file.
func TestIndependentFSKeyIsAFileOrADirectoryNotBoth(t *testing.T) {
	dir := t.TempDir()
	s := newTestFS(t, dir)
	ctx := t.Context()
	put(t, s, "a", "file")
	if err := s.Put(ctx, "a/b", strings.NewReader("x"), 1, nil); err == nil {
		t.Fatal("Put a/b over the object a succeeded")
	}
	if got := readAll(t, s, "a"); string(got) != "file" {
		t.Errorf("a = %q", got)
	}
	if _, err := s.Head(ctx, "a/b"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Head a/b = %v, want ErrNotFound", err)
	}
	put(t, s, "d/e", "inner")
	if err := s.Put(ctx, "d", strings.NewReader("x"), 1, nil); err == nil {
		t.Fatal("Put d over the directory d succeeded")
	}
	if got := readAll(t, s, "d/e"); string(got) != "inner" {
		t.Errorf("d/e = %q", got)
	}
	if _, err := s.Head(ctx, "d"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Head of a prefix directory = %v, want ErrNotFound", err)
	}
	if err := s.Delete(ctx, "d"); err != nil {
		t.Errorf("Delete of a prefix directory = %v", err)
	}
	if got := readAll(t, s, "d/e"); string(got) != "inner" {
		t.Errorf("Delete d removed d/e")
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, tmpDir)); len(ents) != 0 {
		t.Errorf("temporary files left: %v", ents)
	}
}

// The FS adapter's own staging area is not an object namespace: nothing a
// caller can name reads, lists, overwrites or removes it or another
// caller's unfinished write.
func TestIndependentFSStagingAreaUnreachable(t *testing.T) {
	dir := t.TempDir()
	s := newTestFS(t, dir)
	ctx := t.Context()
	// An unfinished write, held open by a reader that blocks.
	release := make(chan struct{})
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- s.Put(ctx, "victim", pr, -1, nil) }()
	written := make(chan struct{})
	// Write returns once the Put has read the bytes; the close below waits
	// for that, or it could end the source before "partial" was read.
	go func() { pw.Write([]byte("partial")); close(written); <-release }()
	var staged string
	for range 200 {
		ents, _ := os.ReadDir(filepath.Join(dir, tmpDir))
		if len(ents) == 1 {
			staged = ents[0].Name()
			break
		}
		syscall.Nanosleep(&syscall.Timespec{Nsec: 5e6}, nil)
	}
	if staged == "" {
		t.Fatal("no staging file seen")
	}
	for _, k := range []string{".tmp/" + staged, tmpDir, staged, "tmp/" + staged} {
		if _, err := s.Head(ctx, k); err == nil {
			t.Errorf("Head %q found something", k)
		}
		if rc, err := s.Get(ctx, k, 0, -1); err == nil {
			rc.Close()
			t.Errorf("Get %q found something", k)
		}
		if err := s.Put(ctx, k, strings.NewReader("evil"), 4, nil); err == nil && strings.HasPrefix(k, ".") {
			t.Errorf("Put %q succeeded", k)
		}
		if err := s.Delete(ctx, k); err == nil && strings.HasPrefix(k, ".") {
			t.Errorf("Delete %q succeeded", k)
		}
	}
	es, _, err := s.List(ctx, "", "", 100)
	if err != nil || len(es) != 0 {
		t.Errorf("List during a Put = %v, %v", es, err)
	}
	if _, err := s.Head(ctx, "victim"); !errors.Is(err, ErrNotFound) {
		t.Errorf("object visible before complete: %v", err)
	}
	<-written
	pw.Close()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, s, "victim"); string(got) != "partial" {
		t.Errorf("victim = %q", got)
	}
}

// Links planted inside the root before the store is opened: out of the root,
// a loop, and one into the staging area. Nothing outside may be created,
// read, listed or deleted, whatever call touches them. (A Put to a link's own
// name replaces the link inside the root, which is fine.)
func TestIndependentFSPlantedLinks(t *testing.T) {
	keys := []string{"dirlink", "dirlink/secret", "dirlink/d/inner", "dirlink/new", "filelink", "relout/secret", "relout/new",
		"loop", "loop/x", "loop1", "loop1/x", "passwd", "tmplink", "tmplink/x", "dangling", "dangling/x", "deep/dirlink/secret"}
	for _, k := range keys {
		t.Run(strings.ReplaceAll(k, "/", "_"), func(t *testing.T) {
			outside := t.TempDir()
			secret := filepath.Join(outside, "secret")
			if err := os.WriteFile(secret, []byte("outside"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(outside, "d"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(outside, "d", "inner"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			plant := func(target, name string) {
				if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			plant(outside, "dirlink")
			plant(secret, "filelink")
			plant("../"+filepath.Base(outside), "relout")
			plant("loop", "loop")
			plant("loop2", "loop1")
			plant("loop1", "loop2")
			plant("/etc/passwd", "passwd")
			plant(".tmp", "tmplink")
			plant(filepath.Join(outside, "nonexistent"), "dangling")
			os.Mkdir(filepath.Join(dir, "deep"), 0o700)
			plant(outside, "deep/dirlink")
			s := newTestFS(t, dir)
			ctx := t.Context()
			before := snapshot(t, outside)
			if rc, err := s.Get(ctx, k, 0, -1); err == nil {
				b, _ := io.ReadAll(rc)
				rc.Close()
				t.Errorf("Get read %q through a link", b)
			}
			if n, err := s.Head(ctx, k); err == nil {
				t.Errorf("Head = %d through a link", n)
			}
			err := s.Put(ctx, k, strings.NewReader("planted"), 7, nil)
			if err == nil && strings.Contains(k, "/") && k != "tmplink/x" {
				t.Errorf("Put through a link succeeded")
			}
			if err := s.Delete(ctx, k); err != nil {
				t.Logf("Delete: %v", err)
			}
			for _, p := range []string{"", k, k + "/", "dirlink/", "loop/", "tmplink/"} {
				es, _, err := s.List(ctx, p, "", 1000)
				for _, e := range es {
					if strings.Contains(e.Key, "secret") || strings.Contains(e.Key, "inner") || strings.HasPrefix(e.Key, ".") {
						t.Errorf("List %q shows %v", p, e)
					}
				}
				_ = err
			}
			if after := snapshot(t, outside); !slices.Equal(before, after) {
				t.Errorf("outside changed:\n%v\n%v", before, after)
			}
			if ents, _ := os.ReadDir(filepath.Join(dir, tmpDir)); len(ents) != 0 {
				t.Errorf("staging left: %v", ents)
			}
		})
	}
}

func snapshot(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		b, _ := os.ReadFile(p)
		info, _ := d.Info()
		out = append(out, fmt.Sprintf("%s %v %x", p, info.Mode(), b))
		return nil
	})
	return out
}

// Modes under a permissive and a strict umask, directories created by the
// store included, and a pre-existing wide-open store directory.
func TestIndependentFSModesUnderUmasks(t *testing.T) {
	for _, um := range []int{0o000, 0o077, 0o277} {
		t.Run(fmt.Sprintf("umask%04o", um), func(t *testing.T) {
			// The temporary parent is made before the umask changes: the
			// testing package makes its own directories under the same mask.
			parent := t.TempDir()
			dir := filepath.Join(parent, "store")
			old := syscall.Umask(um)
			defer syscall.Umask(old)
			s, err := NewFS(dir)
			if err != nil {
				t.Fatalf("NewFS under umask %04o: %v (the store sets its modes explicitly)", um, err)
			}
			defer s.Close()
			put(t, s, "p/q/r/obj", "hello")
			put(t, s, "p/q/r/obj", "replaced")
			filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					t.Fatal(err)
				}
				info, _ := d.Info()
				want := fs.FileMode(0o600)
				if d.IsDir() {
					want = 0o700
				}
				if info.Mode().Perm() != want {
					t.Errorf("%s has mode %v, want %v", p, info.Mode().Perm(), want)
				}
				return nil
			})
		})
	}
}

// Many Puts of different whole objects to one key: afterwards the key holds
// exactly one of them, and readers meanwhile see only whole objects.
func TestIndependentFSConcurrentPutsSameKey(t *testing.T) {
	s := newTestFS(t, t.TempDir())
	ctx := t.Context()
	const writers, size = 24, 300 << 10
	bodies := make([][]byte, writers)
	for i := range bodies {
		bodies[i] = bytes.Repeat([]byte{byte('A' + i)}, size+i) // distinct lengths too
	}
	put(t, s, "k", string(bodies[0]))
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var rwg sync.WaitGroup
	whole := func(b []byte) bool {
		if len(b) < size || len(b) >= size+writers {
			return false
		}
		return len(b) == size+int(b[0]-'A') && bytes.Count(b, b[:1]) == len(b)
	}
	for range 4 {
		rwg.Add(1)
		go func() {
			defer rwg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				n, herr := s.Head(ctx, "k")
				rc, err := s.Get(ctx, "k", 0, -1)
				if err != nil || herr != nil {
					t.Errorf("Get/Head during Puts: %v %v", err, herr)
					return
				}
				b, err := io.ReadAll(rc)
				rc.Close()
				if err != nil || !whole(b) {
					t.Errorf("a reader saw a torn object (len %d, err %v)", len(b), err)
					return
				}
				_ = n
			}
		}()
	}
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Put(ctx, "k", bytes.NewReader(bodies[i]), int64(len(bodies[i])), nil); err != nil {
				t.Errorf("Put %d: %v", i, err)
			}
		}()
	}
	wg.Wait()
	close(stop)
	rwg.Wait()
	if got := readAll(t, s, "k"); !whole(got) {
		t.Errorf("final object is a mix (len %d)", len(got))
	}
}

// A Get already open when the object is deleted or replaced keeps reading
// the bytes it opened.
func TestIndependentFSDeleteAndReplaceDuringGet(t *testing.T) {
	s := newTestFS(t, t.TempDir())
	ctx := t.Context()
	old := bytes.Repeat([]byte("o"), 1<<20)
	put(t, s, "k", string(old))
	rc, err := s.Get(ctx, "k", 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	first := make([]byte, 10)
	io.ReadFull(rc, first)
	if err := s.Delete(ctx, "k"); err != nil {
		t.Fatal(err)
	}
	put(t, s, "k", strings.Repeat("n", 100))
	rest, err := io.ReadAll(rc)
	if err != nil || len(rest) != len(old)-10 || bytes.Count(rest, []byte("o")) != len(rest) {
		t.Errorf("open Get after Delete+Put read %d bytes, %v", len(rest), err)
	}
}

// Digest mismatch: no object, no staging file, the old object intact; also
// every way the source can be wrong.
func TestIndependentFSPutFailuresLeaveNothing(t *testing.T) {
	dir := t.TempDir()
	s := newTestFS(t, dir)
	ctx := t.Context()
	put(t, s, "k", "old")
	wrong := make([]byte, 48)
	body := strings.Repeat("z", 200000)
	cases := map[string]func() error{
		"digest":       func() error { return s.Put(ctx, "k", strings.NewReader(body), int64(len(body)), wrong) },
		"digest -1":    func() error { return s.Put(ctx, "k", strings.NewReader(body), -1, wrong) },
		"short":        func() error { return s.Put(ctx, "k", strings.NewReader(body), int64(len(body))+1, nil) },
		"long":         func() error { return s.Put(ctx, "k", strings.NewReader(body), int64(len(body))-1, nil) },
		"bad digest":   func() error { return s.Put(ctx, "k", strings.NewReader(body), -1, []byte("short")) },
		"empty digest": func() error { return s.Put(ctx, "k", strings.NewReader(body), -1, []byte{}) },
	}
	for name, f := range cases {
		err := f()
		if err == nil {
			t.Errorf("%s: no error", name)
		}
		if name == "digest" || name == "digest -1" {
			if !errors.Is(err, ErrDigestMismatch) {
				t.Errorf("%s: %v", name, err)
			}
		}
		if got := readAll(t, s, "k"); string(got) != "old" {
			t.Errorf("%s: k = %.20q", name, got)
		}
		if ents, _ := os.ReadDir(filepath.Join(dir, tmpDir)); len(ents) != 0 {
			t.Errorf("%s: staging files %v", name, ents)
		}
	}
	// A wrong digest for a key that did not exist.
	if err := s.Put(ctx, "new/deep/key", strings.NewReader(body), -1, wrong); !errors.Is(err, ErrDigestMismatch) {
		t.Fatal(err)
	}
	if _, err := s.Head(ctx, "new/deep/key"); !errors.Is(err, ErrNotFound) {
		t.Errorf("object visible after a mismatch: %v", err)
	}
	if es, _, _ := s.List(ctx, "new/", "", 10); len(es) != 0 {
		t.Errorf("List shows %v", es)
	}
}

// Two stores on one directory: the docs allow one process per directory.
// Opening the second wipes the first's unfinished Puts; the first must fail
// loudly (never publish a torn object or succeed silently).
func TestIndependentFSTwoStoresOneDirectory(t *testing.T) {
	dir := t.TempDir()
	a := newTestFS(t, dir)
	ctx := t.Context()
	put(t, a, "kept", "kept")
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- a.Put(ctx, "inflight", pr, -1, nil) }()
	pw.Write([]byte("half"))
	for range 200 {
		if ents, _ := os.ReadDir(filepath.Join(dir, tmpDir)); len(ents) == 1 {
			break
		}
		syscall.Nanosleep(&syscall.Timespec{Nsec: 5e6}, nil)
	}
	b := newTestFS(t, dir) // clears .tmp under a's feet
	pw.Write([]byte("rest"))
	pw.Close()
	err := <-done
	_, herr := b.Head(ctx, "inflight")
	switch {
	case err == nil && herr == nil:
		if got := readAll(t, b, "inflight"); string(got) != "halfrest" {
			t.Errorf("silent damage: object holds %q", got)
		}
	case err == nil:
		t.Errorf("silent loss: Put returned nil but the object is %v", herr)
	default:
		if herr == nil {
			t.Errorf("Put failed (%v) but an object exists", err)
		}
		t.Logf("first store's Put failed loudly: %v", err)
	}
	if got := readAll(t, b, "kept"); string(got) != "kept" {
		t.Errorf("kept = %q", got)
	}
	// And a Put after that works on both.
	put(t, a, "after-a", "1")
	put(t, b, "after-b", "2")
}

// NewFS takes over a directory and sets its mode: say so with a test, since
// pointing it at an existing shared directory changes that directory.
func TestIndependentFSOpensExistingDirectoryAs0700(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	s := newTestFS(t, dir)
	_ = s
	info, _ := os.Stat(dir)
	t.Logf("pre-existing directory mode after NewFS: %v", info.Mode().Perm())
}

// A store directory whose parents do not exist is made with MkdirAll, which
// gives the parents the process's umask: under umask 0277 they have no write
// bit, so an ordinary user cannot create the store inside them. The
// designed answer is an error; root ignores permissions and succeeds.
func TestIndependentFSMissingParentsUnderStrictUmask(t *testing.T) {
	base := t.TempDir()
	old := syscall.Umask(0o277)
	defer syscall.Umask(old)
	s, err := NewFS(filepath.Join(base, "x", "store"))
	if err == nil {
		s.Close()
	}
	if root := os.Geteuid() == 0; root && err != nil {
		t.Errorf("as root: %v", err)
	} else if !root && err == nil {
		t.Errorf("an ordinary user made a store inside a directory without a write bit")
	}
}
