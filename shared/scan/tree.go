package scan

import (
	"errors"
	"sort"
	"strings"
)

// Class is what a file is to a library kind (Names.Class); "" is a file the
// kind does not want.
type Class string

// ClassMedia marks an original: a file the kind turns into items. Every
// other class is the kind's own (sidecars, images).
const ClassMedia Class = "media"

// Names is how a library kind reads file names during the walk.
type Names interface {
	// Class says what a file is; "" leaves it out of the tree.
	Class(name string) Class
	// Ignored says a file or folder is never scanned (hidden, system or
	// NAS junk, samples).
	Ignored(name string) bool
	// Sample says an ignored name was a sample, which the report notes.
	Sample(name string) bool
}

// Marker file names. A folder holding either is skipped with everything
// below it, whatever the kind; .nomedia is the Android/Kodi convention,
// .ignore the MediaVault one.
const (
	MarkerIgnore  = ".ignore"
	MarkerNoMedia = ".nomedia"
)

// Dir is one directory of a library folder as the walker saw it. The tree
// holds only what the kind wants; ignored names and marker subtrees are
// already gone.
type Dir struct {
	Name  string // last path element; "" for the folder itself
	Rel   string // relative to the library folder; "" for the folder itself
	Dirs  []*Dir
	Files []*File
}

// File is one file in a Dir.
type File struct {
	Name  string
	Rel   string // relative to the library folder
	Size  int64
	Mtime int64 // unix ms
	Key   string
	Class Class
}

// Of returns the files of a class, in name order.
func (d *Dir) Of(c Class) []*File {
	var out []*File
	for _, f := range d.Files {
		if f.Class == c {
			out = append(out, f)
		}
	}
	return out
}

// Sidecars reads small text sidecar files (NFO, info.json) by
// folder-relative path. Implementations cap the read at max bytes and fail
// with ErrSidecarTooLarge past it.
type Sidecars interface {
	Read(rel string, max int64) ([]byte, error)
}

// ErrSidecarTooLarge is a sidecar over the size cap of its read.
var ErrSidecarTooLarge = errors.New("scan: sidecar exceeds size cap")

// MapSidecars is an in-memory Sidecars for tests and tools.
type MapSidecars map[string]string

// Read implements Sidecars.
func (m MapSidecars) Read(rel string, max int64) ([]byte, error) {
	s, ok := m[rel]
	if !ok {
		return nil, errors.New("scan: no such sidecar")
	}
	if int64(len(s)) > max {
		return nil, ErrSidecarTooLarge
	}
	return []byte(s), nil
}

// SortTree orders a tree by name so classification is deterministic.
func SortTree(d *Dir) {
	sort.Slice(d.Dirs, func(i, j int) bool { return d.Dirs[i].Name < d.Dirs[j].Name })
	sort.Slice(d.Files, func(i, j int) bool { return d.Files[i].Name < d.Files[j].Name })
	for _, c := range d.Dirs {
		SortTree(c)
	}
}

// ParentRel is the folder-relative path of rel's parent, "" for the folder.
func ParentRel(rel string) string {
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		return rel[:i]
	}
	return ""
}

// JoinRel joins folder-relative path elements, treating "" as the folder.
func JoinRel(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}
