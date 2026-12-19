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
	err = rc.Read(func(fd uintptr) bool {
		var b [1]byte
		n, _, err := syscall.Recvfrom(int(fd), b[:], syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
		// Data (n > 0), the close (0 with no error) or a socket error.
		pending = n > 0 || err == nil || (err != syscall.EAGAIN && err != syscall.EWOULDBLOCK)
		return true
	})
	return pending || err != nil
}
