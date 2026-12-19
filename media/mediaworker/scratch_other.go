//go:build !linux

package mediaworker

// onTmpfs reports false: tmpfs is a Linux file system, so a worker
// elsewhere (VideoToolbox on macOS) runs only with ScratchOnDisk.
func onTmpfs(string) (bool, error) { return false, nil }
