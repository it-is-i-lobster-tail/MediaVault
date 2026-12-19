//go:build unix

package mediaworker

import (
	"fmt"
	"math"
	"syscall"
)

// fsSize is the size of the file system holding dir: for a tmpfs, its
// size= mount option.
func fsSize(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, fmt.Errorf("mediaworker: scratch dir: %w", err)
	}
	blocks, bsize := uint64(st.Blocks), uint64(st.Bsize)
	if bsize != 0 && blocks > math.MaxInt64/bsize {
		return math.MaxInt64, nil
	}
	return int64(blocks * bsize), nil
}
