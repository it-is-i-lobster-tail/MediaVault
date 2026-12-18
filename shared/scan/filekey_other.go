//go:build !unix

package scan

import "io/fs"

// openNonBlock has no equivalent here; the handle's type is still checked
// before anything is read.
const openNonBlock = 0

// fileKey falls back to a hash of size, mtime and name where the platform
// has no inode numbers: renames are then followed only by path.
func fileKey(fi fs.FileInfo, name string) string { return hashKey(fi, name) }

// dirKey is unknown on these platforms; depth limits still bound the walk.
func dirKey(fs.FileInfo) string { return "" }
