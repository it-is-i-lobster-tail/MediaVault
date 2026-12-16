//go:build !unix

package mediaworker

import (
	"errors"
	"os"
	"syscall"
)

// The worker passes inputs as inherited descriptors, which needs Unix.
const fdInputPath = ""

const openFlags = os.O_RDONLY

func sysProcAttr() *syscall.SysProcAttr { return nil }

func killGroup(int) error { return errors.ErrUnsupported }

func lowerGroupPriority(int, int) error { return errors.ErrUnsupported }
