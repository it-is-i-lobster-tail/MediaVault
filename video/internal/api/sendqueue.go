package api

import (
	"context"
	"net"
	"syscall"
)

// connKey is the context key under which ConnContext stores the
// connection.
type connKey struct{}

// ConnContext is the http.Server ConnContext hook of MediaVault's listener. It
// lets a direct-play response read its connection's send queue: with
// sendfile the byte count only moves once a whole piece has gone into the
// kernel, and the kernel takes a piece only when half of its send buffer is
// free. Linux grows that buffer to megabytes, so a client reading steadily
// below about (buffer / 2) / Idle sees whole pieces accepted less often than
// once per Idle although it keeps taking data. The queue shrinking shows the
// client is acknowledging bytes in between (see watchDirect).
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	return context.WithValue(ctx, connKey{}, c)
}

// sendQueueOf returns a function reporting how many bytes the kernel still
// holds for the request's connection (sent or not, not yet acknowledged by
// the client), or nil where the server was not given ConnContext or the
// platform cannot tell.
func sendQueueOf(ctx context.Context) func() (int, bool) {
	c, _ := ctx.Value(connKey{}).(net.Conn)
	if tc, ok := c.(interface{ NetConn() net.Conn }); ok {
		c = tc.NetConn() // TLS: the queue of the TCP connection under it
	}
	sc, ok := c.(syscall.Conn)
	if !ok || !sendQueueSupported {
		return nil
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return nil
	}
	return func() (int, bool) { return sendQueued(rc) }
}
