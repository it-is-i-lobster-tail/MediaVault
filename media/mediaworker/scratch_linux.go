//go:build linux

package mediaworker

import (
	"fmt"
	"syscall"
)

// tmpfsMagic is TMPFS_MAGIC from linux/magic.h.
const tmpfsMagic = 0x01021994

// onTmpfs reports whether dir lies on a tmpfs, read from the file system
// itself rather than the mount table, which a container may not show.
func onTmpfs(dir string) (bool, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return false, fmt.Errorf("mediaworker: scratch dir: %w", err)
	}
	return int64(st.Type) == tmpfsMagic, nil
}
