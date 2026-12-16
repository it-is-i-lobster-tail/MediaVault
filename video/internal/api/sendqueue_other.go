//go:build !linux && !darwin

package api

import "syscall"

// Elsewhere only whole pieces count as progress.
const sendQueueSupported = false

func sendQueued(syscall.RawConn) (int, bool) { return 0, false }
