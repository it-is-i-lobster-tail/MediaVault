package scan

import (
	"errors"
	"path"
	"sort"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/naming"
)

// Dir is one directory of a library folder as the walker saw it. The tree
// holds only what classifiers can use: videos, subtitles, images, NFO and
// info.json files; ignored names and marker subtrees are already gone.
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
	Class naming.FileClass
}

// Base is the file name without its extension.
func (f *File) Base() string {
	b, _ := naming.SplitExt(f.Name)
	return b
}

// Sidecars reads small text sidecar files (NFO, info.json) by
// folder-relative path. Implementations cap the read at max bytes and fail
// with errSidecarTooLarge past it.
type Sidecars interface {
	Read(rel string, max int64) ([]byte, error)
}

var errSidecarTooLarge = errors.New("scan: sidecar exceeds size cap")

// MapSidecars is an in-memory Sidecars for tests and tools.
type MapSidecars map[string]string

// Read implements Sidecars.
func (m MapSidecars) Read(rel string, max int64) ([]byte, error) {
	s, ok := m[rel]
	if !ok {
		return nil, errors.New("scan: no such sidecar")
	}
	if int64(len(s)) > max {
		return nil, errSidecarTooLarge
	}
	return []byte(s), nil
}

// files returns the files of a class, in name order.
func (d *Dir) files(c naming.FileClass) []*File {
	var out []*File
	for _, f := range d.Files {
		if f.Class == c {
			out = append(out, f)
		}
	}
	return out
}

// sortTree orders a tree by name so classification is deterministic.
func sortTree(d *Dir) {
	sort.Slice(d.Dirs, func(i, j int) bool { return d.Dirs[i].Name < d.Dirs[j].Name })
	sort.Slice(d.Files, func(i, j int) bool { return d.Files[i].Name < d.Files[j].Name })
	for _, c := range d.Dirs {
		sortTree(c)
	}
}

// BuildTree makes a tree from slash-separated file paths, for tests. Sizes
// default to 1000 bytes, mtimes to 1, keys to the path; a path ending in "/"
// is an empty directory.
func BuildTree(paths ...string) *Dir {
	root := &Dir{}
	dirs := map[string]*Dir{"": root}
	var get func(rel string) *Dir
	get = func(rel string) *Dir {
		if d, ok := dirs[rel]; ok {
			return d
		}
		parent := get(parentRel(rel))
		d := &Dir{Name: path.Base(rel), Rel: rel}
		parent.Dirs = append(parent.Dirs, d)
		dirs[rel] = d
		return d
	}
	for _, p := range paths {
		if strings.HasSuffix(p, "/") {
			get(strings.TrimSuffix(p, "/"))
			continue
		}
		d := get(parentRel(p))
		name := path.Base(p)
		d.Files = append(d.Files, &File{Name: name, Rel: p, Size: 1000, Mtime: 1, Key: "k:" + p, Class: naming.Classify(name)})
	}
	sortTree(root)
	return root
}

func parentRel(rel string) string {
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		return rel[:i]
	}
	return ""
}

// joinRel joins folder-relative path elements, treating "" as the folder.
func joinRel(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

// keyPath normalises a library-relative path for use in a scan key: slashes
// are cleaned, case is kept. On a case-sensitive file system "Movie" and
// "movie" are two folders and so two items; a folder renamed only in case is
// followed like any other rename (by its files).
func keyPath(rel string) string {
	rel = strings.ReplaceAll(rel, `\`, "/")
	rel = path.Clean("/" + rel)
	return strings.TrimPrefix(rel, "/")
}
