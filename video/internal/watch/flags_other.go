//go:build !unix

package watch

// openDirFlags has no equivalent here; ReadDir fails on anything but a
// directory.
const openDirFlags = 0
