//go:build !unix

package main

import "os"

// restrictUmask is a no-op where there is no umask.
func restrictUmask() {}

// ownedBySelf cannot be told without Unix ownership; assume so and let a
// failing chmod be logged.
func ownedBySelf(os.FileInfo) bool { return true }
