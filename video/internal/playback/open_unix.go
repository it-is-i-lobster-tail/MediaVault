//go:build unix

package playback

import (
	"os"
	"syscall"
)

// openReadFlags opens without blocking: a FIFO or device put in place of a
// media file would otherwise hold the request (and its goroutine) until a
// writer appears. On a regular file O_NONBLOCK changes nothing.
const openReadFlags = os.O_RDONLY | syscall.O_NONBLOCK
