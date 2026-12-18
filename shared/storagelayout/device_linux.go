//go:build linux

package storagelayout

import (
	"os"
	"syscall"
)

// deviceOf is the device number of the file system holding path.
func deviceOf(path string) (uint64, bool) {
	st, ok := statDir(path)
	if !ok {
		return 0, false
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(sys.Dev), true
}

// statDir opens path as a root and stats it, as every file access does.
func statDir(path string) (os.FileInfo, bool) {
	r, err := os.OpenRoot(path)
	if err != nil {
		return nil, false
	}
	defer r.Close()
	st, err := r.Stat(".")
	return st, err == nil
}
