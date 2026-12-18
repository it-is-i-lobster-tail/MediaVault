//go:build !unix

package vault

import "os"

// checkKeyFileOwner has nothing to compare off Unix.
func checkKeyFileOwner(os.FileInfo) error { return nil }
