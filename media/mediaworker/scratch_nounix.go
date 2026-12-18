//go:build !unix

package mediaworker

import "errors"

// fsSize is unknown off Unix, where the worker cannot run its jobs anyway.
func fsSize(string) (int64, error) {
	return 0, errors.New("mediaworker: scratch dir: size unknown on this system")
}
