package watch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"testing"
)

type quoteErr struct{ s string }

func (e quoteErr) Error() string { return e.s }

func TestErrCodeNeverQuotesText(t *testing.T) {
	const secret = "Zq Secret Title (2031)"
	pe := &fs.PathError{Op: "open", Path: "/m/" + secret, Err: errors.New("denied " + secret)}
	cases := []error{
		errors.New(secret), fmt.Errorf("w %s: %w", secret, pe), errors.Join(pe, errors.New(secret)),
		&fs.PathError{Op: "x", Path: secret, Err: &fs.PathError{Op: "y", Path: secret, Err: errors.New(secret)}},
		&os.LinkError{Op: "l", Old: secret, New: secret, Err: errors.New(secret)},
		os.NewSyscallError(secret, errors.New(secret)),
		quoteErr{secret}, fmt.Errorf("%w", quoteErr{"/a/" + secret}),
	}
	for i, e := range cases {
		if got := errCode(e); got != "other" {
			t.Errorf("case %d: errCode = %q, want other", i, got)
		}
	}
	for _, e := range []error{
		&fs.PathError{Op: "x", Path: secret, Err: syscall.ENOENT},
		fmt.Errorf("w %s: %w", secret, &os.LinkError{Op: "l", Old: secret, New: secret, Err: syscall.EXDEV}),
		errors.Join(errors.New(secret), os.NewSyscallError("r", syscall.EIO)),
	} {
		got := errCode(e)
		if strings.Contains(got, secret) || strings.Trim(got, "0123456789") != "" {
			t.Errorf("errCode(%v) = %q, want digits", e, got)
		}
	}
}
