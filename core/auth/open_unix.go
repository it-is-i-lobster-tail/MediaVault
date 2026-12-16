//go:build unix

package auth

import (
	"os"
	"syscall"
)

// openReadFlags opens the key file without blocking: a FIFO put in its
// place would otherwise hold start-up until a writer appears.
const openReadFlags = os.O_RDONLY | syscall.O_NONBLOCK
