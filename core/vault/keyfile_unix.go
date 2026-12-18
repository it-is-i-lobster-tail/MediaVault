//go:build unix

package vault

import (
	"os"
	"syscall"
)

// checkKeyFileOwner refuses a key file that belongs to another user: with
// no group or other bits, only its owner should be able to replace it.
func checkKeyFileOwner(st os.FileInfo) error {
	s, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if int(s.Uid) != os.Geteuid() {
		return keyFileErr(0, "owned by another user; want the server's own user")
	}
	return nil
}
