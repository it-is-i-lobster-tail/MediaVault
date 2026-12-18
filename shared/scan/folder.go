package scan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"syscall"
	"unicode/utf8"
)

// Source is where a library folder's files come from. The framework never
// opens a file or directory itself; it lists, reads and opens through a
// Source. The import folder (FolderSource) is the first; uploads and
// verified native folders add implementations, not a second scan.
type Source interface {
	// Tree lists the folder: every file the kind wants with its name,
	// size, mtime and identity. An error means the folder is unavailable;
	// its text names why, without a path.
	Tree(ctx context.Context, names Names, rep Reporter) (*Dir, WalkStats, error)
	// Read reads a small sidecar with a size cap (Sidecars).
	Read(rel string, max int64) ([]byte, error)
	// WorkerInput is the media worker's input for a file.
	WorkerInput(rel string) (root, path string)
	// Open opens a file for the mode step.
	Open(rel string) (fs.File, error)
	// Close releases what the Source holds.
	Close() error
}

// Walk limits.
const (
	// maxDepth bounds folder nesting below a library folder.
	maxDepth = 32
	// readDirBatch is how many entries are read per ReadDir call.
	readDirBatch = 512
)

// maxDirEntries bounds how many entries of one folder are read. A folder cut
// short is incomplete: nothing recorded below it is marked missing. A
// variable so tests can lower it.
var maxDirEntries = 100_000

// WalkStats is what a walk saw besides the tree.
type WalkStats struct {
	// Media counts the originals seen: in the tree, empty, or with a name
	// that cannot be used. Samples and hidden files are not counted.
	Media int
	// Incomplete maps a folder-relative path ("" for the folder itself) to
	// the report code of why it could not be read completely. No recorded
	// file at or below such a path may be marked missing.
	Incomplete map[string]string
	// RootIgnored is set when the library folder itself holds an ignore
	// marker: an explicit "nothing here", not an unavailable folder.
	RootIgnored bool
}

// UnderIncomplete reports whether a folder-relative path is at or below a
// path the walk could not read completely.
func (s WalkStats) UnderIncomplete(rel string) bool {
	if len(s.Incomplete) == 0 {
		return false
	}
	if _, ok := s.Incomplete[""]; ok {
		return true
	}
	for p := rel; p != ""; p = ParentRel(p) {
		if _, ok := s.Incomplete[p]; ok {
			return true
		}
	}
	return false
}

// walker builds a Dir tree of one library folder through os.Root handles,
// so no path can leave the folder: os.Root refuses ".." and symlinks that
// escape. Every folder is opened from its parent's handle and every file is
// stat'ed relative to its folder's handle, so no path the kernel sees grows
// with the depth of the tree (no ENAMETOOLONG below PATH_MAX-deep trees).
//
// Symlinks: a link to a regular file inside the folder is followed (it is
// recorded under the link's path and the target's file key); a link to a
// directory is never followed, which rules out cycles through links. Bind
// mounts are caught by a device:inode check on directories.
type walker struct {
	root  *os.Root // the library folder
	names Names
	rep   Reporter
	seen  map[string]bool
	stats WalkStats
}

// walkTree walks a library folder opened as root.
func walkTree(ctx context.Context, root *os.Root, names Names, rep Reporter) (*Dir, WalkStats, error) {
	w := &walker{root: root, names: names, rep: rep, seen: map[string]bool{}, stats: WalkStats{Incomplete: map[string]string{}}}
	d := &Dir{}
	if fi, err := root.Stat("."); err == nil {
		if k := dirKey(fi); k != "" {
			w.seen[k] = true
		}
	}
	skip, err := w.walkDir(ctx, root, d, 0)
	if err != nil {
		return nil, w.stats, err
	}
	if skip {
		w.stats.RootIgnored = true
		return &Dir{}, w.stats, nil
	}
	SortTree(d)
	return d, w.stats, nil
}

// markIncomplete records that rel could not be read completely and reports
// it as an error.
func (w *walker) markIncomplete(rel, code, format string, args ...any) {
	if _, ok := w.stats.Incomplete[rel]; !ok {
		w.stats.Incomplete[rel] = code
	}
	w.rep.Error(code, rel, format+"; nothing recorded below it is marked missing in this scan", args...)
}

// readCode is the report code for a folder that could not be read.
func readCode(err error) string {
	if errors.Is(err, syscall.ENAMETOOLONG) {
		return CodePathTooLong
	}
	return CodeDirUnreadable
}

// readDir reads at most maxDirEntries entries of the folder dir. truncated
// is set when there were more. On an error mid-listing the entries read so
// far are returned with it.
func readDir(dir *os.Root) (entries []fs.DirEntry, truncated bool, err error) {
	f, err := dir.OpenFile(".", os.O_RDONLY|openNonBlock, 0)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil {
		return nil, false, err
	} else if !st.IsDir() {
		return nil, false, errors.New("not a directory")
	}
	for {
		batch, err := f.ReadDir(readDirBatch)
		entries = append(entries, batch...)
		if len(entries) > maxDirEntries {
			return entries[:maxDirEntries], true, nil
		}
		if errors.Is(err, io.EOF) || (err == nil && len(batch) == 0) {
			return entries, false, nil
		}
		if err != nil {
			return entries, false, err
		}
	}
}

// walkDir fills d from the folder dir. skip is true when d holds an ignore
// marker or cannot be read at all.
func (w *walker) walkDir(ctx context.Context, dir *os.Root, d *Dir, depth int) (skip bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	entries, truncated, err := readDir(dir)
	if err != nil {
		if d.Rel == "" && len(entries) == 0 {
			return false, fmt.Errorf("scan: read library folder: %w", err)
		}
		w.markIncomplete(d.Rel, readCode(err), "cannot read folder: %s", pathFreeErr(err))
		if len(entries) == 0 {
			return true, nil
		}
	}
	if truncated {
		w.markIncomplete(d.Rel, CodeDirTruncated, "folder has more than %d entries; the rest were not scanned", maxDirEntries)
	}
	for _, e := range entries {
		if n := e.Name(); n == MarkerIgnore || n == MarkerNoMedia {
			w.rep.Info(CodeSkippedIgnoredDir, d.Rel, "folder holds %s; skipped with everything below it", n)
			return true, nil
		}
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		name := e.Name()
		rel := JoinRel(d.Rel, name)
		typ := e.Type()
		if !utf8.ValidString(name) {
			// The worker protocol is JSON: such a name cannot be sent intact,
			// so the file could never be probed or played.
			switch {
			case typ.IsDir():
				w.rep.Warn(CodeInvalidName, rel, "folder name is not valid UTF-8; skipped with everything below it")
			case w.names.Class(name) == ClassMedia:
				w.stats.Media++
				w.rep.Warn(CodeInvalidName, rel, "file name is not valid UTF-8; skipped")
			}
			continue
		}
		if w.names.Ignored(name) {
			switch {
			case name[0] == '.':
			case w.names.Sample(name):
				w.rep.Info(CodeSampleSkipped, rel, "sample skipped")
			case typ.IsDir():
				w.rep.Info(CodeSkippedIgnoredDir, rel, "system or NAS folder; skipped with everything below it")
			}
			continue
		}
		var fi fs.FileInfo
		if typ&fs.ModeSymlink != 0 {
			// Root.Stat follows the link but refuses targets outside the
			// library folder.
			st, err := w.root.Stat(rel)
			if err != nil {
				if errors.Is(err, syscall.ENAMETOOLONG) {
					w.markIncomplete(rel, CodePathTooLong, "link cannot be followed: path too long")
					continue
				}
				w.rep.Info(CodeSymlinkSkipped, rel, "link cannot be followed inside the media root")
				continue
			}
			if st.IsDir() {
				w.rep.Info(CodeSymlinkSkipped, rel, "links to folders are not followed")
				continue
			}
			fi, typ = st, st.Mode().Type()
		}
		switch {
		case typ.IsDir():
			if depth+1 > maxDepth {
				w.rep.Warn(CodeTooDeep, rel, "folder is nested more than %d levels deep; not scanned", maxDepth)
				continue
			}
			sub, err := dir.OpenRoot(name)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue // vanished while walking
				}
				w.markIncomplete(rel, readCode(err), "cannot open folder: %s", pathFreeErr(err))
				continue
			}
			if info, err := sub.Stat("."); err == nil {
				if k := dirKey(info); k != "" {
					if w.seen[k] {
						sub.Close()
						w.rep.Info(CodeSymlinkSkipped, rel, "folder already scanned under another path")
						continue
					}
					w.seen[k] = true
				}
			}
			c := &Dir{Name: name, Rel: rel}
			skip, err := w.walkDir(ctx, sub, c, depth+1)
			sub.Close()
			if err != nil {
				return false, err
			}
			if !skip {
				d.Dirs = append(d.Dirs, c)
			}
		case typ.IsRegular():
			class := w.names.Class(name)
			if class == "" {
				continue
			}
			if fi == nil {
				if fi, err = dir.Lstat(name); err != nil {
					if errors.Is(err, fs.ErrNotExist) {
						continue // vanished while walking
					}
					if class == ClassMedia {
						w.stats.Media++
						w.markIncomplete(rel, readCode(err), "cannot read file: %s", pathFreeErr(err))
					}
					continue
				}
				if !fi.Mode().IsRegular() {
					continue // replaced while walking
				}
			}
			if class == ClassMedia {
				w.stats.Media++
				if fi.Size() == 0 {
					w.rep.Warn(CodeEmptyOrCorruptFile, rel, "media file is empty (0 bytes); skipped")
					continue
				}
			}
			d.Files = append(d.Files, &File{
				Name: name, Rel: rel, Size: fi.Size(), Mtime: fi.ModTime().UnixMilli(),
				Key: fileKey(fi, name), Class: class,
			})
		}
	}
	return false, nil
}

// pathFreeErr describes a filesystem error without the path it carries.
func pathFreeErr(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

// FolderSource is an import folder: a library folder read through os.Root
// on its media root.
type FolderSource struct {
	roots  map[string]string
	folder Folder
	media  *os.Root // the media root, when the folder is below it
	root   *os.Root // the library folder, nil until Tree opened it
}

// NewFolderSource returns the Source of a library folder under the named
// media roots. It opens nothing until Tree.
func NewFolderSource(roots map[string]string, f Folder) *FolderSource {
	return &FolderSource{roots: roots, folder: f}
}

// Tree implements Source.
func (s *FolderSource) Tree(ctx context.Context, names Names, rep Reporter) (*Dir, WalkStats, error) {
	f := s.folder
	dir, ok := s.roots[f.Root]
	if !ok {
		return nil, WalkStats{}, fmt.Errorf("media root %q is not configured", f.Root)
	}
	media, err := os.OpenRoot(dir)
	if err != nil {
		return nil, WalkStats{}, fmt.Errorf("cannot open media root %q: %s", f.Root, pathFreeErr(err))
	}
	root := media
	if f.Path != "." && f.Path != "" {
		s.media = media
		if root, err = media.OpenRoot(f.Path); err != nil {
			return nil, WalkStats{}, fmt.Errorf("cannot open library folder: %s", pathFreeErr(err))
		}
	}
	s.root = root
	tree, stats, err := walkTree(ctx, root, names, rep)
	if err != nil {
		if ctx.Err() != nil {
			return nil, stats, ctx.Err()
		}
		return nil, stats, fmt.Errorf("cannot read library folder: %s", pathFreeErr(err))
	}
	return tree, stats, nil
}

// WorkerInput implements Source: the media root's name and the
// root-relative path, the names the worker is configured with.
func (s *FolderSource) WorkerInput(rel string) (root, path string) {
	if s.folder.Path == "" || s.folder.Path == "." {
		return s.folder.Root, rel
	}
	return s.folder.Root, s.folder.Path + "/" + rel
}

// Close implements Source.
func (s *FolderSource) Close() error {
	if s.root != nil {
		s.root.Close()
	}
	if s.media != nil {
		s.media.Close()
	}
	return nil
}

var errNotListed = errors.New("library folder not listed")

// open opens a regular file of the folder non-blocking and checks it on the
// open handle: a FIFO or device swapped in after the walk is refused
// without blocking.
func (s *FolderSource) open(rel string) (*os.File, error) {
	if s.root == nil {
		return nil, errNotListed
	}
	f, err := s.root.OpenFile(rel, os.O_RDONLY|openNonBlock, 0)
	if err != nil {
		return nil, errors.New(pathFreeErr(err))
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, errors.New(pathFreeErr(err))
	}
	if !st.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("not a regular file")
	}
	return f, nil
}

// Open implements Source.
func (s *FolderSource) Open(rel string) (fs.File, error) { return s.open(rel) }

// Read implements Sidecars. A file grown past the cap is never read.
func (s *FolderSource) Read(rel string, max int64) ([]byte, error) {
	f, err := s.open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, errors.New(pathFreeErr(err))
	}
	if st.Size() > max {
		return nil, ErrSidecarTooLarge
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, errors.New(pathFreeErr(err))
	}
	if int64(len(b)) > max {
		return nil, ErrSidecarTooLarge
	}
	return b, nil
}
