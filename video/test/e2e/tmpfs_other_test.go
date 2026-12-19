//go:build !linux

package e2e

// onTmpfs is false off Linux, where the worker counts no scratch as a
// tmpfs.
func onTmpfs(string) bool { return false }
