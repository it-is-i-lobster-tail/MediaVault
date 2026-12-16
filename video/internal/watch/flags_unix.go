//go:build unix

package watch

import "syscall"

// openDirFlags make opening a directory handle refuse anything else, and
// never block on a FIFO swapped in for a directory.
const openDirFlags = syscall.O_DIRECTORY | syscall.O_NONBLOCK
