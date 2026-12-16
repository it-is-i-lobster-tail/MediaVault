//go:build !unix

package auth

import "os"

// openReadFlags is a plain read-only open where O_NONBLOCK does not exist;
// the regular-file check after the open still refuses anything else.
const openReadFlags = os.O_RDONLY
