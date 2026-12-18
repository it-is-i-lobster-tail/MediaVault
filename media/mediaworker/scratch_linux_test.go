//go:build linux

package mediaworker

import (
	"os"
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
}
