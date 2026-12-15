package api

import (
	"syscall"
	"unsafe"
)

const sendQueueSupported = true

// sendQueued reads SIOCOUTQ (TIOCOUTQ on a socket): the bytes in the send
// queue that the peer has not acknowledged.
func sendQueued(rc syscall.RawConn) (int, bool) {
	var n int32
	var errno syscall.Errno
	err := rc.Control(func(fd uintptr) {
		_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TIOCOUTQ, uintptr(unsafe.Pointer(&n)))
	})
	if err != nil || errno != 0 || n < 0 {
		return 0, false
	}
	return int(n), true
}
