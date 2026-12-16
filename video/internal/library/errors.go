package library

import (
	"errors"
	"fmt"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/db"
)

// Sentinel errors. Handlers map these to problem responses; callers test with
// errors.Is.
var (
	// ErrNotFound: the thing does not exist or the caller may not see it.
	ErrNotFound = errors.New("library: not found")
	// ErrConflict: the request clashes with current state (a duplicate name,
	// a scan already queued).
	ErrConflict = errors.New("library: conflict")
	// ErrInvalid: the input is malformed. The concrete error is an
	// *InvalidError whose Msg is safe to show to the client.
	ErrInvalid = errors.New("library: invalid input")
)

// InvalidError carries a client-safe explanation of rejected input. It
// matches ErrInvalid under errors.Is.
type InvalidError struct {
	Msg string
}

func (e *InvalidError) Error() string { return "library: invalid input: " + e.Msg }

// Is makes errors.Is(err, ErrInvalid) true.
func (e *InvalidError) Is(target error) bool { return target == ErrInvalid }

func invalid(msg string) error { return &InvalidError{Msg: msg} }

// dbErr wraps a database error with context, turning constraint failures
// into domain errors so no raw database message reaches a caller: a
// missing referenced row (foreign key) is ErrNotFound, a duplicate (unique
// or primary key) is ErrConflict.
func dbErr(what string, err error) error {
	switch {
	case db.IsForeignKeyViolation(err):
		return fmt.Errorf("library: %s: %w: a referenced row does not exist", what, ErrNotFound)
	case db.IsUniqueViolation(err):
		return fmt.Errorf("library: %s: %w: it would duplicate an existing row", what, ErrConflict)
	}
	return fmt.Errorf("library: %s: %w", what, err)
}
