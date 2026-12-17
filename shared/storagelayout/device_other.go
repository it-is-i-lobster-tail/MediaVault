//go:build !linux

package storagelayout

// deviceOf is not known off Linux: directories are logged without a
// device and never warned about.
func deviceOf(string) (uint64, bool) { return 0, false }
