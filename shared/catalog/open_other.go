//go:build !linux

package catalog

import "os"

func openNonblock(r *os.Root, name string) (*os.File, error) { return r.Open(name) }
