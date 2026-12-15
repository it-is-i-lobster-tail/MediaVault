package scan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/naming"
)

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

// walkStats is what a walk saw besides the tree.
type walkStats struct {
	// videos counts the video files seen: in the tree, empty, or with a
	// name that cannot be used. Samples and hidden files are not counted.
	videos int
	// incomplete maps a folder-relative path ("" for the folder itself) to
	// the report code of why it could not be read completely. No recorded
	// file at or below such a path may be marked missing.
	incomplete map[string]string
	// rootIgnored is set when the library folder itself holds an ignore
	// marker: an explicit "nothing here", not an unavailable folder.
	rootIgnored bool
}

// underIncomplete reports whether a folder-relative path is at or below a
// path the walk could not read completely.
func (s walkStats) underIncomplete(rel string) bool {
	if len(s.incomplete) == 0 {
		return false
	}
	if _, ok := s.incomplete[""]; ok {
		return true
	}
	for p := rel; p != ""; p = parentRel(p) {
		if _, ok := s.incomplete[p]; ok {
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
	rep   reporter
	seen  map[string]bool
	stats walkStats
}

// walkTree walks a library folder opened as root.
func walkTree(ctx context.Context, root *os.Root, rep reporter) (*Dir, walkStats, error) {
	w := &walker{root: root, rep: rep, seen: map[string]bool{}, stats: walkStats{incomplete: map[string]string{}}}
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
		w.stats.rootIgnored = true
		return &Dir{}, w.stats, nil
	}
	sortTree(d)
	return d, w.stats, nil
}

// markIncomplete records that rel could not be read completely and reports
// it as an error.
func (w *walker) markIncomplete(rel, code, format string, args ...any) {
	if _, ok := w.stats.incomplete[rel]; !ok {
		w.stats.incomplete[rel] = code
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
		if n := e.Name(); n == naming.MarkerIgnore || n == naming.MarkerNoMedia {
			w.rep.Info(CodeSkippedIgnoredDir, d.Rel, "folder holds %s; skipped with everything below it", n)
			return true, nil
		}
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		name := e.Name()
		rel := joinRel(d.Rel, name)
		typ := e.Type()
		if !utf8.ValidString(name) {
			// The worker protocol is JSON: such a name cannot be sent intact,
			// so the file could never be probed or played.
			switch {
			case typ.IsDir():
				w.rep.Warn(CodeInvalidName, rel, "folder name is not valid UTF-8; skipped with everything below it")
			case naming.Classify(name) == naming.ClassVideo:
				w.stats.videos++
				w.rep.Warn(CodeInvalidName, rel, "file name is not valid UTF-8; skipped")
			}
			continue
		}
		if naming.IsIgnoredName(name) {
			switch {
			case name[0] == '.':
			case naming.IsSample(name):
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
			class := naming.Classify(name)
			if class == naming.ClassUnknown {
				continue
			}
			if fi == nil {
				if fi, err = dir.Lstat(name); err != nil {
					if errors.Is(err, fs.ErrNotExist) {
						continue // vanished while walking
					}
					if class == naming.ClassVideo {
						w.stats.videos++
						w.markIncomplete(rel, readCode(err), "cannot read file: %s", pathFreeErr(err))
					}
					continue
				}
				if !fi.Mode().IsRegular() {
					continue // replaced while walking
				}
			}
			if class == naming.ClassVideo {
				w.stats.videos++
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

// rootSidecars reads sidecars through the library folder's os.Root.
type rootSidecars struct{ root *os.Root }

// Read implements Sidecars. The file is opened non-blocking and checked on
// the open handle: a FIFO or device swapped in after the walk is refused
// without blocking, and a file grown past the cap is never read.
func (r rootSidecars) Read(rel string, max int64) ([]byte, error) {
	f, err := r.root.OpenFile(rel, os.O_RDONLY|openNonBlock, 0)
	if err != nil {
		return nil, errors.New(pathFreeErr(err))
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, errors.New(pathFreeErr(err))
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if st.Size() > max {
		return nil, errSidecarTooLarge
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, errors.New(pathFreeErr(err))
	}
	if int64(len(b)) > max {
		return nil, errSidecarTooLarge
	}
	return b, nil
}

// lowerName is a case-insensitive file name for sidecar lookups.
func lowerName(s string) string { return strings.ToLower(s) }
