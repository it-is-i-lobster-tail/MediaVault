//go:build linux

package podfeed

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
)

// OpenRegular confines the read and rejects symlinks and non-regular files.
func OpenRegular(root *os.Root, name string) (*os.File, error) {
	if !SafeRelative(name) {
		return nil, errors.New("invalid_relative_path")
	}
	base, e := root.Open(".")
	if e != nil {
		return nil, e
	}
	defer base.Close()
	fd, e := unix.Openat2(int(base.Fd()), name, &unix.OpenHow{Flags: unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_SYMLINKS})
	if e != nil {
		return nil, e
	}
	f := os.NewFile(uintptr(fd), name)
	st, e := f.Stat()
	if e != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("not_regular_file")
	}
	return f, nil
}
