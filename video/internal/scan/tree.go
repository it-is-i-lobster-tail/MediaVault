package scan

import (
	"path"
	"strings"

	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/naming"
)

// fileBase is the file name without its extension.
func fileBase(f *scanfw.File) string {
	b, _ := naming.SplitExt(f.Name)
	return b
}

// BuildTree makes a tree from slash-separated file paths, for tests. Sizes
// default to 1000 bytes, mtimes to 1, keys to the path; a path ending in "/"
// is an empty directory.
func BuildTree(paths ...string) *scanfw.Dir {
	root := &scanfw.Dir{}
	dirs := map[string]*scanfw.Dir{"": root}
	var get func(rel string) *scanfw.Dir
	get = func(rel string) *scanfw.Dir {
		if d, ok := dirs[rel]; ok {
			return d
		}
		parent := get(scanfw.ParentRel(rel))
		d := &scanfw.Dir{Name: path.Base(rel), Rel: rel}
		parent.Dirs = append(parent.Dirs, d)
		dirs[rel] = d
		return d
	}
	for _, p := range paths {
		if strings.HasSuffix(p, "/") {
			get(strings.TrimSuffix(p, "/"))
			continue
		}
		d := get(scanfw.ParentRel(p))
		name := path.Base(p)
		d.Files = append(d.Files, &scanfw.File{Name: name, Rel: p, Size: 1000, Mtime: 1, Key: "k:" + p, Class: fileClass(name)})
	}
	scanfw.SortTree(root)
	return root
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

// lowerName is a case-insensitive file name for sidecar lookups.
func lowerName(s string) string { return strings.ToLower(s) }
