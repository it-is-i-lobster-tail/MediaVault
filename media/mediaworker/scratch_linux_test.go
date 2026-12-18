//go:build linux

package mediaworker

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

// TestOnTmpfsReal checks the real detection: /dev/shm is a tmpfs wherever
// it exists, /proc never is.
func TestOnTmpfsReal(t *testing.T) {
	if got, err := onTmpfs("/proc"); err != nil || got {
		t.Errorf("onTmpfs(/proc) = %v, %v; want false", got, err)
	}
	if _, err := os.Stat("/dev/shm"); err != nil {
		t.Skip("no /dev/shm")
	}
	if got, err := onTmpfs("/dev/shm"); err != nil || !got {
		t.Errorf("onTmpfs(/dev/shm) = %v, %v; want true", got, err)
	}
	if _, err := onTmpfs("/nonexistent/scratch"); err == nil {
		t.Error("a missing directory reads as checked")
	}
	if n, err := fsSize("/dev/shm"); err != nil || n <= 0 {
		t.Errorf("fsSize(/dev/shm) = %d, %v; want its size", n, err)
	}
}

// TestScratchSizeRealTmpfs mounts a 64 MiB tmpfs, which needs the right to
// mount (root with CAP_SYS_ADMIN), and checks that its size is read from
// the mount and that the worker refuses it as too small for the caps.
func TestScratchSizeRealTmpfs(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mount("tmpfs", dir, "tmpfs", 0, "size=64m,mode=0700"); err != nil {
		t.Skipf("environment: cannot mount a tmpfs: %v", err)
	}
	t.Cleanup(func() { syscall.Unmount(dir, 0) })
	if n, err := fsSize(dir); err != nil || n != 64<<20 {
		t.Errorf("fsSize = %d, %v; want %d", n, err, 64<<20)
	}
	_, err := New(t.Context(), Config{Roots: map[string]string{"a": t.TempDir()}, ScratchDir: dir, HLSTotalScratchBytes: 64 << 20})
	if !errors.Is(err, ErrScratchTooSmall) {
		t.Errorf("64 MiB tmpfs under 64 MiB of caps plus the margin: %v, want ErrScratchTooSmall", err)
	}
}
