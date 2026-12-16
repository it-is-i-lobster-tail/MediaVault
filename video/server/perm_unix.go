//go:build unix

package server

import (
	"os"
	"syscall"
)

// RestrictUmask makes every file the server creates private to its user:
// the database's -wal and -shm files, artwork directories (0700) and files
// (0600), whatever mode the code creating them asks for.
func RestrictUmask() { syscall.Umask(0o077) }

// ownedBySelf reports whether this process's user owns fi.
func ownedBySelf(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
