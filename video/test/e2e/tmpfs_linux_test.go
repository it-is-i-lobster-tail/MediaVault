//go:build linux

package e2e

import "syscall"

// onTmpfs reports whether dir lies on a tmpfs (TMPFS_MAGIC), as the worker
// reads it.
func onTmpfs(dir string) bool {
	var st syscall.Statfs_t
	return syscall.Statfs(dir, &st) == nil && int64(st.Type) == 0x01021994
}
