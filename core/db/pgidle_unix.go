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
// The peek runs under Control, not Read: pgconn's background reader,
// started by a slow write, can still be parked in Read on an idle
// connection, holding the socket's read lock until the server sends
// something, so waiting for that lock would never return. While that
// reader is parked it may take what the server sends before the peek
// sees it; a close is still seen (the end of the stream stays readable),
// and an error sent ahead of the close is then only missed for the
// moment between the two, which costs the statement at worst what it
// cost with no check at all.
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
