//go:build unix

package db

import (
	"crypto/tls"
	"net"
	"syscall"
)

// sentUnasked reports whether the server has sent something on an idle
// connection, or closed it, without blocking: it peeks at the socket. The
// server sends nothing unasked to an idle session of ours except to end
// it (an error and the close, as when it shuts down or restarts).
//
// The peek goes through Control, not Read: Read waits for the descriptor's
// read lock, and pgx can leave a read of its own in flight on an idle
// connection (its background reader), which holds that lock until the
// server sends something. A peek behind it never returned, and neither did
// the pool. MSG_DONTWAIT keeps the peek from blocking without the lock.
func sentUnasked(c net.Conn) bool {
	if tc, ok := c.(*tls.Conn); ok {
		c = tc.NetConn()
	}
	sc, ok := c.(syscall.Conn)
	if !ok {
		return false
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return false
	}
	var pending bool
	err = rc.Control(func(fd uintptr) {
		var b [1]byte
		n, _, err := syscall.Recvfrom(int(fd), b[:], syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
		// Data (n > 0), the close (0 with no error) or a socket error.
		pending = n > 0 || err == nil || (err != syscall.EAGAIN && err != syscall.EWOULDBLOCK)
	})
	return pending || err != nil
}
