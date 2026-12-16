package playback

import (
	"bytes"
	"os"
	"sync"
	"testing"
)

// TestXLoadOrCreateKeyConcurrent: several starts racing on a fresh data
// directory (a second process, a supervisor restart) must all end up with
// the one stored key, none failing because it read the file between its
// creation and the write of its contents.
func TestXLoadOrCreateKeyConcurrent(t *testing.T) {
	for round := 0; round < 200; round++ {
		dir := t.TempDir()
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		const n = 8
		keys := make([][]byte, n)
		errs := make([]error, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				keys[i], errs[i] = LoadOrCreateKey(root, nil)
			}()
		}
		close(start)
		wg.Wait()
		root.Close()
		for i := range keys {
			if errs[i] != nil {
				t.Fatalf("round %d: starter %d failed: %v", round, i, errs[i])
			}
			if !bytes.Equal(keys[i], keys[0]) {
				t.Fatalf("round %d: starters got different keys", round)
			}
		}
	}
}

// TestXLoadOrCreateKeyFilePermissions: a generated key is 0600 whatever the
// umask; a loose existing one is tightened; a symlink or directory in its
// place is refused.
func TestXLoadOrCreateKeyFilePermissions(t *testing.T) {
	dir := t.TempDir()
	root, _ := os.OpenRoot(dir)
	defer root.Close()
	old := umaskSet(0)
	defer umaskSet(old)
	if _, err := LoadOrCreateKey(root, nil); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(dir + "/" + KeyFile); st.Mode().Perm() != 0o600 {
		t.Errorf("generated key mode %v with umask 0", st.Mode().Perm())
	}
	_ = os.Chmod(dir+"/"+KeyFile, 0o666)
	if _, err := LoadOrCreateKey(root, nil); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(dir + "/" + KeyFile); st.Mode().Perm() != 0o600 {
		t.Errorf("loose key mode left at %v", st.Mode().Perm())
	}
	// Symlink to a file elsewhere: never followed out of the data dir.
	dir2 := t.TempDir()
	outside := dir2 + "/outside"
	_ = os.WriteFile(outside, bytes.Repeat([]byte("x"), 64), 0o600)
	_ = os.Remove(dir + "/" + KeyFile)
	if err := os.Symlink(outside, dir+"/"+KeyFile); err != nil {
		t.Skip(err)
	}
	if k, err := LoadOrCreateKey(root, nil); err == nil && bytes.Equal(k, bytes.Repeat([]byte("x"), 64)) {
		t.Error("a symlinked key file outside the data dir was followed")
	}
}

// TestXLoadOrCreateKeyLongFile: a stored key longer than the 4096 byte read
// limit is not silently truncated into a different key.
func TestXLoadOrCreateKeyLongFile(t *testing.T) {
	dir := t.TempDir()
	root, _ := os.OpenRoot(dir)
	defer root.Close()
	long := bytes.Repeat([]byte("abcdefgh"), 1024) // 8192
	if err := os.WriteFile(dir+"/"+KeyFile, long, 0o600); err != nil {
		t.Fatal(err)
	}
	k, err := LoadOrCreateKey(root, nil)
	if err == nil && !bytes.Equal(k, long) {
		t.Errorf("an 8192 byte key file was read as a %d byte key", len(k))
	}
}

// TestXConfiguredKeyIsCopied: the caller's slice is not aliased.
func TestXConfiguredKeyIsCopied(t *testing.T) {
	conf := bytes.Repeat([]byte("c"), 32)
	k, err := LoadOrCreateKey(nil, conf)
	if err != nil {
		t.Fatal(err)
	}
	conf[0] = 'X'
	if k[0] != 'c' {
		t.Error("the returned key aliases the configured slice")
	}
}
