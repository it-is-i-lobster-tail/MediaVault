//go:build !unix

package server

import "os"

// RestrictUmask is a no-op where there is no umask.
func RestrictUmask() {}

// ownedBySelf cannot be told without Unix ownership; assume so and let a
// failing chmod be logged.
func ownedBySelf(os.FileInfo) bool { return true }
