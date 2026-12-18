//go:build unix

package scan

import (
	"io/fs"
	"strconv"
	"syscall"
)

// openNonBlock is or'ed into the flags of every file the scanner opens for
// reading: open(2) of a FIFO swapped in for a sidecar or folder then returns
// at once instead of waiting for a writer, and the handle's type is checked
// before anything is read.
const openNonBlock = syscall.O_NONBLOCK

// fileKey identifies a file across renames: device and inode where the
// platform has them.
func fileKey(fi fs.FileInfo, name string) string {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Ino != 0 {
		return strconv.FormatUint(uint64(st.Dev), 10) + ":" + strconv.FormatUint(uint64(st.Ino), 10)
	}
	return hashKey(fi, name)
}

// dirKey identifies a directory for cycle detection; "" when unknown.
func dirKey(fi fs.FileInfo) string {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Ino != 0 {
		return strconv.FormatUint(uint64(st.Dev), 10) + ":" + strconv.FormatUint(uint64(st.Ino), 10)
	}
	return ""
}
