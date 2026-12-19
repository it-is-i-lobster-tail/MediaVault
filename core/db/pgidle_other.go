//go:build !unix

package db

import "net"

// sentUnasked cannot peek at a socket here; pgx's own ping of a
// connection idle for over a second is the only check.
func sentUnasked(net.Conn) bool { return false }
