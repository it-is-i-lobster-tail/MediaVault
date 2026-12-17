//go:build linux || darwin

package audiocore

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func acquire(dir string) (*os.File, error) {
	f, e := os.OpenFile(filepath.Join(dir, ".writer.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if e != nil {
		return nil, e
	}
	if e = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); e != nil {
		f.Close()
		return nil, e
	}
	return f, nil
}

// FreeBytes is the space available to unprivileged writers at path.
func FreeBytes(path string) uint64 {
	var s unix.Statfs_t
	if unix.Statfs(path, &s) != nil {
		return 0
	}
	return uint64(s.Bavail) * uint64(s.Bsize)
}
