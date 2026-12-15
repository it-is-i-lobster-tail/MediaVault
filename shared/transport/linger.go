package transport

import (
	"io"
	"net"
	"sync"
	"time"
)

// Lingering close bounds: how long a closed connection keeps draining the
// peer's input, and how much of it.
const (
	lingerTimeout = 500 * time.Millisecond
	lingerBytes   = 64 << 10
)

// LingerListener wraps a raw TCP listener so a connection the server closes
// is half-closed and drained before the socket goes away.
//
// Without it, a refused TLS 1.3 handshake loses its alert: the client counts
// the handshake as done once it sends its Finished and writes its request at
// once, the server rejects the certificate, sends the alert (e.g.
// certificate_expired) and closes with that request unread, and the kernel
// answers the close with a reset. The reset can reach the client before it
// reads the alert, so the client reports "connection reset by peer" and
// cannot tell an expired or refused credential from a network fault. With a
// lingering close the alert is followed by a FIN, the request is read and
// dropped, and the client sees the alert.
//
// Close returns at once; draining runs in the background and always ends
// within lingerTimeout.
func LingerListener(l net.Listener) net.Listener { return lingerListener{l} }

type lingerListener struct{ net.Listener }

func (l lingerListener) Accept() (net.Conn, error) {
	c, e := l.Listener.Accept()
	if e != nil {
		return nil, e
	}
	if _, ok := c.(interface{ CloseWrite() error }); !ok {
		return c, nil
	}
	return &lingerConn{Conn: c}, nil
}

type lingerConn struct {
	net.Conn
	once sync.Once
}

func (c *lingerConn) Close() error {
	err := net.ErrClosed
	c.once.Do(func() {
		if err = c.Conn.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
			// Already reset or closed by the peer: nothing to protect.
			c.Conn.Close()
			return
		}
		// The timer is the bound; the read deadline only ends the drain
		// early on an idle peer, and a deadline set by another user of the
		// connection cannot extend it.
		stop := time.AfterFunc(lingerTimeout, func() { c.Conn.Close() })
		go func() {
			c.Conn.SetReadDeadline(time.Now().Add(lingerTimeout))
			io.CopyN(io.Discard, c.Conn, lingerBytes)
			stop.Stop()
			c.Conn.Close()
		}()
	})
	return err
}
