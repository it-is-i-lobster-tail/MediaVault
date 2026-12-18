//go:build unix

package vault

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestLoadKeyFileSpecialFiles: a FIFO must be refused promptly, not block
// the server's start-up waiting for a writer.
func TestLoadKeyFileSpecialFiles(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	type res struct{ err error }
	done := make(chan res, 1)
	go func() { _, err := LoadKeyFile(fifo); done <- res{err} }()
	select {
	case r := <-done:
		if !errors.Is(r.err, ErrKeyFile) {
			t.Fatalf("fifo: %v", r.err)
		}
	case <-time.After(3 * time.Second):
		// Unblock the stuck open so the goroutine ends.
		if f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			f.Close()
		}
		t.Fatal("LoadKeyFile blocked on a FIFO with no writer")
	}
	for _, dev := range []string{"/dev/zero", "/dev/null", "/dev/full"} {
		if _, err := os.Stat(dev); err != nil {
			continue
		}
		if _, err := LoadKeyFile(dev); !errors.Is(err, ErrKeyFile) {
			t.Errorf("%s: %v", dev, err)
		}
	}
}
