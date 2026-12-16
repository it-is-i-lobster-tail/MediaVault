package api

import "syscall"

const sendQueueSupported = true

// sendQueued reads SO_NWRITE: the bytes in the socket's send buffer, which
// for TCP holds data until the peer acknowledges it.
func sendQueued(rc syscall.RawConn) (int, bool) {
	var n int
	var serr error
	err := rc.Control(func(fd uintptr) {
		n, serr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_NWRITE)
	})
	if err != nil || serr != nil || n < 0 {
		return 0, false
	}
	return n, true
}
