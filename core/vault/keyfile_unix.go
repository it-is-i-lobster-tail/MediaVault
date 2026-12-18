//go:build unix

package vault

import (
	"os"
	"syscall"
)

// checkKeyFileOwner refuses a key file that belongs to another user: its
// owner can rewrite it. Root is allowed, since a mounted Secret is root's.
func checkKeyFileOwner(st os.FileInfo) error {
	s, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if s.Uid != 0 && int(s.Uid) != os.Geteuid() {
		return keyFileErr(0, "owned by another user; want the server's own user or root")
	}
	return nil
}

// openKeyFile opens without blocking, so a FIFO with no writer is refused
// by the regular-file check on the handle instead of hanging start-up.
func openKeyFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
