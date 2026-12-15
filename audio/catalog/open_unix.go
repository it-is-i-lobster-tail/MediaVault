//go:build linux

package catalog

import (
	"os"

	"golang.org/x/sys/unix"
)

func openNonblock(r *os.Root, name string) (*os.File, error) {
	base, e := r.Open(".")
	if e != nil {
		return nil, e
	}
	defer base.Close()
	// Resolve and reject symlinks atomically, including intermediate components.
	fd, e := unix.Openat2(int(base.Fd()), name, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if e != nil {
		return nil, e
	}
	return os.NewFile(uintptr(fd), name), nil
}
