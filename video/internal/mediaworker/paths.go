package mediaworker

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

const maxRelPathLen = 4096

// validateRel is the strict form of validateRelShape that also refuses a
// leading '-'. Use it for any path that could end up in an argument vector,
// where it would be read as an option. No current code path does that (see
// openInput), so requests are checked with validateRelShape.
func validateRel(rel string) error {
	if strings.HasPrefix(rel, "-") {
		return errors.New("path starts with '-'")
	}
	return validateRelShape(rel)
}

// validateRelShape checks a request's relative path before it touches the
// filesystem. os.Root would refuse escapes anyway; this rejects odd forms
// early so they never reach a log line as "not found". A leading '-' is
// allowed: it is a legal file name and the path never reaches argv.
func validateRelShape(rel string) error {
	switch {
	case rel == "":
		return errors.New("empty path")
	case len(rel) > maxRelPathLen:
		return errors.New("path too long")
	case strings.ContainsRune(rel, 0):
		return errors.New("path contains NUL")
	case strings.HasPrefix(rel, "/"), filepath.IsAbs(rel):
		return errors.New("path is absolute")
	case path.Clean(rel) != rel:
		return errors.New("path is not clean")
	case !filepath.IsLocal(rel):
		return errors.New("path is not local")
	}
	for _, el := range strings.Split(rel, "/") {
		if el == ".." || el == "." {
			return errors.New("path has dot elements")
		}
	}
	return nil
}

// openInput resolves (root, rel) through os.Root and returns the opened
// regular file and its size.
//
// The returned *os.File is handed to ffprobe/ffmpeg as fd 3 and read as
// /proc/self/fd/3, so the file that was checked here is exactly the file
// the child decodes: there is no second path resolution and no TOCTOU
// window between validation and use. The Stat before the Open only exists
// to refuse FIFOs and devices without opening them; the post-open Fstat
// is the authoritative check.
func (s *Server) openInput(rootName, rel string) (*os.File, int64, error) {
	root, ok := s.roots[rootName]
	if !ok {
		return nil, 0, &jobError{code: worker.CodeNotFound, msg: "unknown root"}
	}
	// Invariant: the request path is used only to open the file through
	// os.Root; the child reads it as fd 3 via inputURL and never sees the
	// name. That is why a leading '-' is accepted here. Any future code
	// that puts a path into an argument vector must use validateRel.
	if err := validateRelShape(rel); err != nil {
		return nil, 0, &jobError{code: worker.CodeBadRequest, msg: err.Error()}
	}
	fi, err := root.Stat(rel)
	if err != nil {
		return nil, 0, statError(err)
	}
	if !fi.Mode().IsRegular() {
		return nil, 0, &jobError{code: worker.CodeNotFound, msg: "not a regular file"}
	}
	f, err := root.OpenFile(rel, openFlags, 0)
	if err != nil {
		return nil, 0, statError(err)
	}
	fi2, err := f.Stat()
	if err != nil || !fi2.Mode().IsRegular() || !os.SameFile(fi, fi2) {
		f.Close()
		return nil, 0, &jobError{code: worker.CodeNotFound, msg: "file changed while opening"}
	}
	return f, fi2.Size(), nil
}

func statError(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return &jobError{code: worker.CodeNotFound, msg: "file not found"}
	}
	// os.Root reports escapes (.., symlinks out of the root) as errors that
	// are not ErrNotExist. To the caller it is simply not there.
	return &jobError{code: worker.CodeNotFound, msg: "file not accessible", err: fmt.Errorf("resolve: %w", err)}
}
