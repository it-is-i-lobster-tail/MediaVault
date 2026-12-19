package logging

import (
	"errors"
	"io/fs"
	"os"
)

// Pathless returns err with every path an *fs.PathError or *os.LinkError
// in it carries left out of the text, so an error about a media file can be
// logged or wrapped without naming the file. errors.Is and errors.As still
// reach the underlying cause (fs.ErrNotExist, fs.ErrPermission, the
// syscall.Errno). Only the outermost path error's operation and its cause
// are kept: whatever wraps it may quote the path too, so it is dropped. An
// error holding no path error is returned as it is; nil stays nil.
func Pathless(err error) error {
	if err == nil {
		return nil
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return &pathlessError{op: pe.Op, err: Pathless(pe.Err)}
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return &pathlessError{op: le.Op, err: Pathless(le.Err)}
	}
	return err
}

type pathlessError struct {
	op  string
	err error
}

func (e *pathlessError) Error() string { return e.op + ": " + e.err.Error() }

func (e *pathlessError) Unwrap() error { return e.err }
