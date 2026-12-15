//go:build !linux

package podfeed

import (
	"errors"
	"os"
)

func OpenRegular(root *os.Root, name string) (*os.File, error) {
	return nil, errors.New("podcast_workers_require_linux")
}
