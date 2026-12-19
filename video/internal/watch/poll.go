package watch

import (
	"context"
	"errors"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"syscall"

	"github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/naming"
)

// Walk limits, the scanner's: deeper or larger folders are not scanned, so
// they need not be watched either.
const (
	maxDepth      = 32
	maxDirEntries = 100_000
	readDirBatch  = 512
)

// snapshot is one listing of a library's folders: a hash per directory
// (keyed by folder index and path inside the folder) of its entries'
// names, types, and for files sizes and mtimes. Two snapshots differ
// exactly where something a scan would see changed. newest is the latest
// mtime seen of any directory or file, unix ms.
type snapshot struct {
	dirs   map[string]uint64
	newest int64
}

// equal reports whether two snapshots list the same trees.
func (s snapshot) equal(o snapshot) bool {
	if len(s.dirs) != len(o.dirs) {
		return false
	}
	for k, v := range s.dirs {
		if w, ok := o.dirs[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// relevantName reports whether a change to a directory entry of this name
// can matter to a scan: the scanner skips hidden, sample and NAS-system
// names, but an ignore marker matters by being there.
func relevantName(name string) bool {
	if name == scan.MarkerIgnore || name == scan.MarkerNoMedia {
		return true
	}
	return !naming.IsIgnoredName(name)
}

// openFolder opens a library folder through os.Root on its media root.
// The caller closes both handles (folder may equal media).
func openFolder(roots map[string]string, f library.Folder) (media, folder *os.Root, err error) {
	dir, ok := roots[f.Root]
	if !ok {
		return nil, nil, errUnknownRoot
	}
	media, err = os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	if f.Path == "" || f.Path == "." {
		return media, media, nil
	}
	folder, err = media.OpenRoot(f.Path)
	if err != nil {
		media.Close()
		return nil, nil, err
	}
	return media, folder, nil
}

var errUnknownRoot = errors.New("media root is not configured")

func closeFolder(media, folder *os.Root) {
	if folder != nil && folder != media {
		folder.Close()
	}
	if media != nil {
		media.Close()
	}
}

// takeSnapshot lists every folder of a library through os.Root handles. It
// only lists directories and stats their entries; no file is opened.
// Symlinks are recorded as entries but never followed, so nothing outside
// the folder is listed (os.Root refuses escapes anyway). A folder or
// directory that cannot be read is recorded as such, so it counts as a
// change only when that changes.
func takeSnapshot(ctx context.Context, roots map[string]string, folders []library.Folder) (snapshot, error) {
	s := snapshot{dirs: map[string]uint64{}}
	for i, f := range folders {
		prefix := strconv.Itoa(i) + "\x00"
		media, root, err := openFolder(roots, f)
		if err != nil {
			s.dirs[prefix+"!"] = hashString("unavailable:" + errCode(err))
			continue
		}
		err = snapDir(ctx, &s, root, prefix, ".", 0)
		closeFolder(media, root)
		if err != nil {
			return snapshot{}, err
		}
	}
	return s, nil
}

func snapDir(ctx context.Context, s *snapshot, dir *os.Root, prefix, rel string, depth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if fi, err := dir.Stat("."); err == nil {
		s.newest = max(s.newest, fi.ModTime().UnixMilli())
	}
	entries, truncated, err := listDir(dir)
	if err != nil && len(entries) == 0 {
		s.dirs[prefix+rel] = hashString("unreadable:" + errCode(err))
		return nil
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int {
		switch {
		case a.Name() < b.Name():
			return -1
		case a.Name() > b.Name():
			return 1
		}
		return 0
	})
	h := fnv.New64a()
	if truncated {
		h.Write([]byte("truncated\x00"))
	}
	marker := false
	var subdirs []string
	for _, e := range entries {
		name := e.Name()
		if !relevantName(name) {
			continue
		}
		if name == scan.MarkerIgnore || name == scan.MarkerNoMedia {
			marker = true
		}
		typ := e.Type()
		h.Write([]byte(name))
		h.Write([]byte{0, byte(typ >> 24)})
		switch {
		case typ.IsDir():
			subdirs = append(subdirs, name)
		case typ.IsRegular() || typ&fs.ModeSymlink != 0:
			// Lstat through the folder's handle: the link itself, never
			// its target, and no path the kernel sees grows with depth.
			fi, err := dir.Lstat(name)
			if err != nil {
				h.Write([]byte("?" + errCode(err)))
				continue
			}
			m := fi.ModTime().UnixMilli()
			s.newest = max(s.newest, m)
			h.Write([]byte(strconv.FormatInt(fi.Size(), 10) + ":" + strconv.FormatInt(fi.ModTime().UnixNano(), 10)))
		}
		h.Write([]byte{0})
	}
	s.dirs[prefix+rel] = h.Sum64()
	if marker || depth+1 > maxDepth {
		return nil // the scanner skips what is below
	}
	for _, name := range subdirs {
		sub, err := dir.OpenRoot(name)
		child := joinRel(rel, name)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				s.dirs[prefix+child] = hashString("unreadable:" + errCode(err))
			}
			continue
		}
		err = snapDir(ctx, s, sub, prefix, child, depth+1)
		sub.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// listDir reads at most maxDirEntries entries of dir.
func listDir(dir *os.Root) (entries []fs.DirEntry, truncated bool, err error) {
	f, err := dir.OpenFile(".", os.O_RDONLY|openDirFlags, 0)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	return readEntries(f)
}

// readEntries reads at most maxDirEntries entries of the open directory f.
// On an error mid-listing the entries read so far are returned with it.
func readEntries(f *os.File) (entries []fs.DirEntry, truncated bool, err error) {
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

func joinRel(dir, name string) string {
	if dir == "." || dir == "" {
		return name
	}
	return dir + "/" + name
}

func hashString(s string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(s))
	return h.Sum64()
}

// errCode is a path-free description of a filesystem error: its errno, or
// the fixed word "other". It is logged, so no error text is ever used: a
// path error's cause can itself be a path error, and other errors can
// quote anything.
func errCode(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return strconv.Itoa(int(errno))
	}
	return "other"
}
