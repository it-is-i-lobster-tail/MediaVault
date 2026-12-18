//go:build linux

package watch

import (
	"encoding/binary"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/naming"
)

// inotifyAvailable reports whether this platform has an inotify backend.
const inotifyAvailable = true

// watchMask is what a watched directory reports. IN_MODIFY makes a file
// still being copied keep its library from going quiet.
const watchMask = syscall.IN_CREATE | syscall.IN_DELETE | syscall.IN_MODIFY | syscall.IN_ATTRIB |
	syscall.IN_CLOSE_WRITE | syscall.IN_MOVED_FROM | syscall.IN_MOVED_TO |
	syscall.IN_DELETE_SELF | syscall.IN_MOVE_SELF | syscall.IN_ONLYDIR | syscall.IN_EXCL_UNLINK

// Overflow back-off. The first overflow of the event queue rebuilds the
// library's watches at once. One that comes while that rebuild runs, or
// within overflowWindow of its end, means the library changes faster than
// its queue drains: its watches are dropped and it is polled for a
// back-off that starts at overflowBackoffMin and doubles up to
// overflowBackoffMax, instead of rebuilding in a loop.
const (
	overflowWindow     = 30 * time.Second
	overflowBackoffMin = 2 * time.Second
	overflowBackoffMax = 5 * time.Minute
)

type dirRef struct {
	folder int
	rel    string
}

// fileID is a directory's identity.
type fileID struct{ dev, ino uint64 }

// watchedDir is one inotify watch: the directory's current path, the
// watch of the directory it was found in, the watches found in it, and
// the directory's identity (so a path can be checked to still name it).
type watchedDir struct {
	ref      dirRef
	parent   int32 // 0: a library folder's own directory, or orphaned
	kids     map[int32]struct{}
	dev, ino uint64
}

// inoWatch watches one library's folders with one inotify instance, so an
// overflow of its queue is known to be this library's.
//
// Directories are opened through os.Root on the media root, exactly like
// the scanner opens them, and the watch is added on the open handle
// (/proc/self/fd/N), never on a path the kernel would resolve again: no
// symlink swapped in later can point a watch outside the folder. Links to
// directories are never followed, as in the scanner. The watcher lists
// directories and nothing else; it never opens a file.
//
// Bookkeeping: a watch descriptor names a directory (an inode), never a
// path. Each watch has one current path; byPath maps paths back. When a
// walk meets a directory that is already watched under another path (the
// kernel returns the existing descriptor for the same inode), the watch
// and everything below it move to the new path unless the old path still
// names that directory (a bind mount). A directory moved within the
// library (IN_MOVED_FROM and IN_MOVED_TO paired by cookie) is moved the
// same way without listing it again. A watched directory reporting
// IN_MOVE_SELF whose path no longer names it left the watched area: its
// watches are removed, following the watches found in it, so the cost is
// that of the subtree. A path never decides what to remove: a directory
// deleted is dropped when the kernel drops its watch (IN_IGNORED), or when
// its parent reports it deleted (IN_DELETE) and its path no longer names
// it: not every file system sends IN_DELETE_SELF and IN_IGNORED for a
// directory deleted while a walk had it open (overlayfs was seen to keep
// such a watch for ever, holding a watch of the budget).
//
// A walk records a directory under the watch of the directory it opened
// it from, found by identity, and takes its path from that watch's
// current one: a parent moved (and its watch moved by the reader) between
// the walk's open and its record does not leave the directory recorded
// under the parent's old path, outside the parent's subtree.
//
// Walks hold mu only to add a watch and record it, never across listing a
// directory. The reader never walks: a directory that appears (created,
// moved in from outside or by a move whose IN_MOVED_FROM it did not see,
// or become readable) is queued for the walker goroutine, so a large tree
// moved in does not stall the event queue. The event itself already marks
// the library changed; the walker marks it changed again once the tree is
// watched, covering what happened in the tree before its watches existed.
type inoWatch struct {
	log     *slog.Logger
	roots   map[string]string
	folders []library.Folder
	budget  *budget
	notify  func()
	fd      int
	file    *os.File
	done    chan struct{} // the reader ended
	quit    chan struct{} // closed by close
	wg      sync.WaitGroup

	mu          sync.Mutex
	byWd        map[int32]*watchedDir
	byPath      map[dirRef]int32
	byID        map[fileID]int32  // the watch of each directory identity
	moves       map[uint32]dirRef // IN_MOVED_FROM of a watched directory, by cookie, until the batch ends
	lost        []bool            // the folder's own directory is not watched
	incomplete  bool              // a watch limit kept some directories unwatched
	limitLogged bool
	addErr      error // first failure to add a watch other than a limit
	closed      bool

	epoch      uint64 // bumped when every watch is dropped; walks of an older epoch stop
	rebuilding bool   // a rebuild after an overflow is waiting or running
	rebuildAt  time.Time
	rebuildEnd time.Time // when the last rebuild finished
	backoff    time.Duration

	walks    []walkJob     // directories the walker is to watch, in order
	walkKick chan struct{} // capacity 1: the walker has work
	walking  *dirRef       // the walk in progress, if any
	parked   []parkedWalk  // walks that could not open their path, oldest first
}

// parkedWalk is a walk whose path could not be opened. A directory created
// and then, before the walker reached it, carried away by a move of a
// directory above it is opened at its old path and missed; the reader
// handles that move later and walks the parked directory at its new path.
type parkedWalk struct {
	ref   dirRef
	epoch uint64
	at    time.Time
}

// parkFor bounds how long a parked walk waits for the move that explains
// it; a directory that is simply gone is forgotten then.
const parkFor = time.Minute

// walkJob is a directory for the walker: folder's rel, as part of epoch.
type walkJob struct {
	ref   dirRef
	epoch uint64
}

// maxQueuedWalks bounds the walker's queue; past it the library's watches
// are rebuilt (as after an overflow), which covers every queued walk.
const maxQueuedWalks = 4096

// startInotify watches the folders' trees and reports changes through
// notify until close. An error means inotify cannot be used for this
// library (no instance left, no /proc): the caller polls it instead.
func startInotify(log *slog.Logger, roots map[string]string, folders []library.Folder, b *budget, notify func()) (inotifier, error) {
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return nil, os.NewSyscallError("inotify_init1", err)
	}
	w := &inoWatch{
		log: log, roots: roots, folders: folders, budget: b, notify: notify, fd: fd,
		// A non-blocking descriptor goes to the runtime poller, so Close
		// wakes the reader.
		file: os.NewFile(uintptr(fd), "inotify"),
		done: make(chan struct{}), quit: make(chan struct{}),
		byWd: map[int32]*watchedDir{}, byPath: map[dirRef]int32{}, byID: map[fileID]int32{}, moves: map[uint32]dirRef{},
		lost: make([]bool, len(folders)), walkKick: make(chan struct{}, 1),
	}
	for i := range folders {
		if !w.addTree(i, ".", 0) {
			w.lost[i] = true
		}
	}
	w.mu.Lock()
	failed := len(w.byWd) == 0 && w.addErr != nil
	addErr := w.addErr
	w.mu.Unlock()
	if failed {
		w.file.Close()
		return nil, addErr
	}
	w.wg.Add(1)
	go w.walker()
	go w.read()
	return w, nil
}

// queueWalk hands the directory ref to the walker (see inoWatch).
func (w *inoWatch) queueWalk(ref dirRef, epoch uint64) {
	w.mu.Lock()
	if w.closed || w.epoch != epoch {
		w.mu.Unlock()
		return
	}
	if len(w.walks) >= maxQueuedWalks {
		w.mu.Unlock()
		w.overflow()
		return
	}
	w.walks = append(w.walks, walkJob{ref, epoch})
	w.mu.Unlock()
	select {
	case w.walkKick <- struct{}{}:
	default:
	}
}

// walker watches the queued directories off the reader goroutine. A walk
// of an older epoch is skipped: the rebuild that bumped it covers it.
func (w *inoWatch) walker() {
	defer w.wg.Done()
	for {
		select {
		case <-w.quit:
			return
		case <-w.walkKick:
		}
		for {
			w.mu.Lock()
			if w.closed || len(w.walks) == 0 {
				w.walks = nil
				w.mu.Unlock()
				break
			}
			j := w.walks[0]
			w.walks = w.walks[1:]
			current := j.epoch == w.epoch
			if current {
				w.walking = &j.ref
			}
			w.mu.Unlock()
			if current {
				ok := w.addTree(j.ref.folder, j.ref.rel, j.epoch)
				w.mu.Lock()
				w.walking = nil
				if !ok && j.ref.rel != "." && j.epoch == w.epoch {
					w.park(j)
				}
				w.mu.Unlock()
				w.notify()
			}
		}
	}
}

// park keeps a walk that could not open its path (see parkedWalk),
// dropping expired ones and, past maxQueuedWalks, the oldest. Called with
// mu held.
func (w *inoWatch) park(j walkJob) {
	now := time.Now()
	keep := w.parked[:0]
	for _, p := range w.parked {
		if now.Sub(p.at) < parkFor && p.epoch == w.epoch {
			keep = append(keep, p)
		}
	}
	if len(keep) >= maxQueuedWalks {
		keep = keep[1:]
	}
	w.parked = append(keep, parkedWalk{j.ref, j.epoch, now})
}

// complete reports whether every directory of the library is watched.
func (w *inoWatch) complete() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.incomplete || w.rebuilding {
		return false
	}
	for _, l := range w.lost {
		if l {
			return false
		}
	}
	return true
}

// retry watches folders whose own directory was gone again.
func (w *inoWatch) retry() {
	w.mu.Lock()
	if w.closed || w.rebuilding {
		w.mu.Unlock()
		return
	}
	epoch := w.epoch
	var lost []int
	for i, l := range w.lost {
		if l {
			lost = append(lost, i)
		}
	}
	w.mu.Unlock()
	for _, i := range lost {
		if w.addTree(i, ".", epoch) {
			w.mu.Lock()
			if w.epoch == epoch {
				w.lost[i] = false
			}
			w.mu.Unlock()
		}
	}
}

// watched is the number of directories watched.
func (w *inoWatch) watched() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.byWd)
}

func (w *inoWatch) close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	w.mu.Unlock()
	close(w.quit)
	w.file.Close()
	<-w.done
	w.wg.Wait()
	w.mu.Lock()
	w.budget.give(len(w.byWd))
	w.byWd, w.byPath, w.byID = map[int32]*watchedDir{}, map[dirRef]int32{}, map[fileID]int32{}
	w.mu.Unlock()
}

// addTree watches folder's directory rel and everything below it, as part
// of epoch. It reports whether rel itself is watched.
func (w *inoWatch) addTree(folder int, rel string, epoch uint64) bool {
	media, root, err := openFolder(w.roots, w.folders[folder])
	if err != nil {
		return false
	}
	defer closeFolder(media, root)
	if rel == "." {
		return w.addDir(root, dirRef{folder, rel}, fileID{}, 0, epoch)
	}
	// The directory is opened from its parent's handle, so the parent's
	// identity is the directory it was in when it was opened.
	parent := root
	if pr := path.Dir(rel); pr != "." {
		if parent, err = root.OpenRoot(pr); err != nil {
			return false
		}
		defer parent.Close()
	}
	pid, err := dirID(parent)
	if err != nil {
		return false
	}
	dir, err := parent.OpenRoot(path.Base(rel))
	if err != nil {
		return false
	}
	defer dir.Close()
	return w.addDir(dir, dirRef{folder, rel}, pid, strings.Count(rel, "/")+1, epoch)
}

// dirID is the identity of the directory dir.
func dirID(dir *os.Root) (fileID, error) {
	f, err := dir.OpenFile(".", os.O_RDONLY|openDirFlags, 0)
	if err != nil {
		return fileID{}, err
	}
	defer f.Close()
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return fileID{}, err
	}
	return fileID{uint64(st.Dev), uint64(st.Ino)}, nil
}

// addDir watches dir (folder's directory ref.rel, opened from the
// directory whose identity is parent; none for the folder's own) and
// recurses into its subdirectories.
func (w *inoWatch) addDir(dir *os.Root, ref dirRef, parent fileID, depth int, epoch uint64) bool {
	f, err := dir.OpenFile(".", os.O_RDONLY|openDirFlags, 0)
	if err != nil {
		return false // vanished, or unreadable: the scanner cannot read it either
	}
	defer f.Close()
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		return false
	}
	// A watch removed while watch looked at it (the reader handling its
	// IN_MOVE_SELF from the old path while this walk meets it at the new
	// one) is added again: the directory is here, the kernel gives a new
	// descriptor. An epoch change or a closed watcher ends the tries.
	var walk, ok, again bool
	for range 3 {
		if _, walk, ok, again = w.watch(f, ref, parent, uint64(st.Dev), uint64(st.Ino), epoch); !again {
			break
		}
	}
	if !ok || !walk {
		return ok
	}
	self := fileID{uint64(st.Dev), uint64(st.Ino)}
	// Listed after the watch was added: nothing created meanwhile is lost.
	entries, _, _ := readEntries(f)
	var subdirs []string
	for _, e := range entries {
		name := e.Name()
		if name == naming.MarkerIgnore || name == naming.MarkerNoMedia {
			return true // the scanner skips everything below
		}
		if e.Type().IsDir() && relevantName(name) {
			subdirs = append(subdirs, name)
		}
	}
	if depth+1 > maxDepth {
		return true
	}
	for _, name := range subdirs {
		sub, err := dir.OpenRoot(name)
		if err != nil {
			continue
		}
		w.addDir(sub, dirRef{ref.folder, joinRel(ref.rel, name)}, self, depth+1, epoch)
		sub.Close()
	}
	return true
}

// watch adds the watch of the open directory f, found at ref in the
// directory whose identity is parent, and records it. ok reports whether
// the directory is watched; walk whether its entries should be listed (not
// for a directory already watched where it was first seen through another
// path); again that the existing watch the kernel returned was removed
// meanwhile, so adding it again may succeed.
func (w *inoWatch) watch(f *os.File, ref dirRef, parent fileID, dev, ino uint64, epoch uint64) (wd int32, walk, ok, again bool) {
	w.mu.Lock()
	if w.closed || w.epoch != epoch {
		w.mu.Unlock()
		return 0, false, false, false
	}
	ref, pwd, placed := w.place(ref, parent)
	if !placed {
		w.mu.Unlock()
		return 0, false, false, false
	}
	if !w.budget.take() {
		w.limitReached("MEDIAVAULT_VIDEO_WATCH_MAX_DIRS")
		w.mu.Unlock()
		return 0, false, false, false
	}
	// The watch is on the handle just opened through os.Root.
	n, err := syscall.InotifyAddWatch(w.fd, "/proc/self/fd/"+strconv.FormatUint(uint64(f.Fd()), 10), watchMask)
	if err != nil {
		w.budget.give(1)
		switch {
		case errors.Is(err, syscall.ENOSPC):
			w.limitReached("fs.inotify.max_user_watches")
		case w.addErr == nil:
			w.addErr = os.NewSyscallError("inotify_add_watch", err)
		}
		w.mu.Unlock()
		return 0, false, false, false
	}
	wd = int32(n)
	d, exists := w.byWd[wd]
	if !exists {
		w.put(wd, ref, pwd, dev, ino)
		w.mu.Unlock()
		return wd, true, true, false
	}
	w.budget.give(1) // the kernel returned the existing watch
	old := d.ref
	w.mu.Unlock()
	if old == ref {
		w.mu.Lock()
		if ref, pwd, placed = w.place(ref, parent); placed && w.byWd[wd] == d {
			switch {
			case w.byPath[ref] != wd:
				w.setPath(wd, ref, pwd) // displaced meanwhile: it is here
			case d.parent != pwd:
				w.link(wd, pwd)
			}
		}
		w.mu.Unlock()
		return wd, true, true, false
	}
	// The same directory under another path: a bind mount (the old path
	// still names it; it stays watched where it was first seen, as the
	// scanner lists it), or a directory moved before its move was handled.
	alias := w.pathIs(old, dev, ino)
	w.mu.Lock()
	defer w.mu.Unlock()
	d, exists = w.byWd[wd]
	if !exists {
		// Removed meanwhile: its IN_MOVE_SELF found the old path empty
		// (the caller adds it again), or every watch was dropped (the
		// epoch check ends that), or it was deleted (the open fails).
		return 0, false, false, w.epoch == epoch && !w.closed
	}
	if ref, pwd, placed = w.place(ref, parent); !placed {
		return wd, false, true, false // its parent left meanwhile: left as it is
	}
	switch {
	case d.ref == ref:
		return wd, true, true, false
	case alias && d.ref == old:
		return wd, false, true, false
	default:
		w.setPath(wd, ref, pwd)
		return wd, true, true, false
	}
}

// place finds where a directory opened as ref's last element from the
// directory whose identity is parent is now: under the watch of that
// directory, at its current path plus the name. placed is false when that
// directory is not watched, or watched without a path (moved, its new path
// not known yet): the directory is then not recorded; the walk that finds
// its parent again lists it. A folder's own directory (ref.rel ".") is
// placed at its path. Called with mu held.
func (w *inoWatch) place(ref dirRef, parent fileID) (at dirRef, pwd int32, placed bool) {
	if ref.rel == "." {
		return ref, 0, true
	}
	pwd, ok := w.byID[parent]
	if !ok {
		return ref, 0, false
	}
	p := w.byWd[pwd]
	if w.byPath[p.ref] != pwd {
		return ref, 0, false
	}
	return dirRef{p.ref.folder, joinRel(p.ref.rel, path.Base(ref.rel))}, pwd, true
}

// pathIs reports whether ref names the directory dev/ino now (lstat
// through os.Root, links not followed).
func (w *inoWatch) pathIs(ref dirRef, dev, ino uint64) bool {
	media, root, err := openFolder(w.roots, w.folders[ref.folder])
	if err != nil {
		return false
	}
	defer closeFolder(media, root)
	fi, err := root.Lstat(ref.rel)
	if err != nil || !fi.IsDir() {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && uint64(st.Dev) == dev && uint64(st.Ino) == ino
}

// put records a new watch. A watch recorded at ref before is a directory
// that is no longer at that path (the kernel has just said which inode
// is): it keeps its watch, without a path, until it is met again under its
// new one, reports that it moved away (IN_MOVE_SELF), or is deleted
// (IN_IGNORED). Called with mu held.
func (w *inoWatch) put(wd int32, ref dirRef, parent int32, dev, ino uint64) {
	w.byWd[wd] = &watchedDir{ref: ref, dev: dev, ino: ino}
	w.link(wd, parent)
	w.byPath[ref] = wd
	w.byID[fileID{dev, ino}] = wd
}

// link makes wd a child of parent in the tree of watches. Called with mu
// held.
func (w *inoWatch) link(wd, parent int32) {
	d := w.byWd[wd]
	if d.parent != 0 {
		if p := w.byWd[d.parent]; p != nil {
			delete(p.kids, wd)
		}
	}
	d.parent = 0
	if p := w.byWd[parent]; p != nil && parent != wd {
		if p.kids == nil {
			p.kids = map[int32]struct{}{}
		}
		p.kids[wd] = struct{}{}
		d.parent = parent
	}
}

// setPath moves wd, and every watch below it, to ref under parent. Called
// with mu held.
func (w *inoWatch) setPath(wd int32, ref dirRef, parent int32) {
	w.link(wd, parent)
	var move func(wd int32, ref dirRef)
	move = func(wd int32, ref dirRef) {
		d := w.byWd[wd]
		if w.byPath[d.ref] == wd {
			delete(w.byPath, d.ref)
		}
		d.ref = ref
		w.byPath[ref] = wd
		for k := range d.kids {
			// A watch below was found in this directory: its path is this
			// one's plus its own name.
			move(k, dirRef{ref.folder, joinRel(ref.rel, path.Base(w.byWd[k].ref.rel))})
		}
	}
	move(wd, ref)
}

// rebaseWalks follows a move of the directory at from to to for the
// walks not done yet: a directory created in the moved tree and queued
// before the move is walked at its new path, not at one that no longer
// exists. It reports whether the walk in progress is in the moved tree;
// that walk may have missed the part that moved, so the caller walks the
// tree again. Parked walks in the moved tree are queued at their new
// path. Called with mu held.
func (w *inoWatch) rebaseWalks(from, to dirRef) (inFlight bool) {
	under := func(r dirRef) (string, bool) {
		if r.folder != from.folder {
			return "", false
		}
		if r.rel == from.rel {
			return to.rel, true
		}
		if from.rel == "." {
			return joinRel(to.rel, r.rel), true
		}
		if rest, ok := strings.CutPrefix(r.rel, from.rel+"/"); ok {
			return joinRel(to.rel, rest), true
		}
		return "", false
	}
	for i, j := range w.walks {
		if rel, ok := under(j.ref); ok {
			w.walks[i].ref = dirRef{to.folder, rel}
		}
	}
	keep := w.parked[:0]
	now := time.Now()
	for _, p := range w.parked {
		switch rel, ok := under(p.ref); {
		case p.epoch != w.epoch || now.Sub(p.at) >= parkFor:
		case ok:
			w.walks = append(w.walks, walkJob{dirRef{to.folder, rel}, p.epoch})
		default:
			keep = append(keep, p)
		}
	}
	w.parked = keep
	if w.walking != nil {
		_, inFlight = under(*w.walking)
	}
	return inFlight
}

// removeWatches removes wd and every watch below it. Called with mu held.
func (w *inoWatch) removeWatches(wd int32) {
	d := w.byWd[wd]
	if d == nil {
		return
	}
	for k := range d.kids {
		w.removeWatches(k)
	}
	// The kernel's IN_IGNORED for it finds no entry and is dropped.
	_, _ = syscall.InotifyRmWatch(w.fd, uint32(wd))
	w.forget(wd)
}

// forget drops wd's record (its watch is gone or being removed); watches
// below it are orphaned, not dropped: each is dropped by its own
// IN_IGNORED or removal. Called with mu held.
func (w *inoWatch) forget(wd int32) {
	d := w.byWd[wd]
	if d == nil {
		return
	}
	if p := w.byWd[d.parent]; p != nil {
		delete(p.kids, wd)
	}
	for k := range d.kids {
		if kd := w.byWd[k]; kd != nil {
			kd.parent = 0
		}
	}
	if w.byPath[d.ref] == wd {
		delete(w.byPath, d.ref)
	}
	if id := (fileID{d.dev, d.ino}); w.byID[id] == wd {
		delete(w.byID, id)
	}
	delete(w.byWd, wd)
	w.budget.give(1)
}

// dropAll removes every watch. Called with mu held.
func (w *inoWatch) dropAll() {
	for wd := range w.byWd {
		_, _ = syscall.InotifyRmWatch(w.fd, uint32(wd))
	}
	w.budget.give(len(w.byWd))
	w.byWd, w.byPath, w.byID, w.moves = map[int32]*watchedDir{}, map[dirRef]int32{}, map[fileID]int32{}, map[uint32]dirRef{}
}

func (w *inoWatch) limitReached(limit string) {
	w.incomplete = true
	if !w.limitLogged {
		w.limitLogged = true
		w.log.Warn("watch: inotify watch limit reached; the directories left over are polled", "limit", limit, "watched", len(w.byWd))
	}
}

// overflow handles a full event queue: what changed meanwhile, new
// directories included, is unknown, so every watch is dropped and built
// again, at once the first time, after a back-off when overflows repeat
// (the library is polled meanwhile).
func (w *inoWatch) overflow() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	now := time.Now()
	repeated := w.rebuilding || (!w.rebuildEnd.IsZero() && now.Sub(w.rebuildEnd) < overflowWindow)
	if repeated {
		w.backoff = min(max(2*w.backoff, overflowBackoffMin), overflowBackoffMax)
		w.log.Warn("watch: inotify event queue overflowed again; polling the library before watching it again", "backoff", w.backoff.String())
	} else {
		w.backoff = 0
		w.log.Warn("watch: inotify event queue overflowed; rebuilding the library's watches and rescanning it")
	}
	w.epoch++
	w.dropAll()
	w.rebuildAt = now.Add(w.backoff)
	if !w.rebuilding {
		w.rebuilding = true
		w.wg.Add(1)
		go w.rebuild()
	}
}

// rebuild walks every folder again once rebuildAt has come, without
// holding mu across listing; an overflow during the walk starts it over at
// its new time.
func (w *inoWatch) rebuild() {
	defer w.wg.Done()
	for {
		w.mu.Lock()
		if w.closed {
			w.rebuilding = false
			w.mu.Unlock()
			return
		}
		wait := time.Until(w.rebuildAt)
		epoch := w.epoch
		if wait <= 0 {
			w.incomplete, w.limitLogged = false, false
		}
		w.mu.Unlock()
		if wait > 0 {
			t := time.NewTimer(wait)
			select {
			case <-w.quit:
				t.Stop()
			case <-t.C:
			}
			continue
		}
		lost := make([]bool, len(w.folders))
		for i := range w.folders {
			lost[i] = !w.addTree(i, ".", epoch)
		}
		w.mu.Lock()
		if w.epoch == epoch || w.closed {
			copy(w.lost, lost)
			w.rebuilding = false
			w.rebuildEnd = time.Now()
			w.mu.Unlock()
			return
		}
		w.mu.Unlock()
	}
}

func (w *inoWatch) read() {
	defer close(w.done)
	buf := make([]byte, 64<<10)
	for {
		n, err := w.file.Read(buf)
		if err != nil {
			if !errors.Is(err, fs.ErrClosed) {
				w.log.Warn("watch: read inotify events", "err", err)
				w.mu.Lock()
				w.incomplete = true // the poll takes over
				w.mu.Unlock()
			}
			return
		}
		changed := false
		for off := 0; off+syscall.SizeofInotifyEvent <= n; {
			wd := int32(binary.NativeEndian.Uint32(buf[off:]))
			mask := binary.NativeEndian.Uint32(buf[off+4:])
			cookie := binary.NativeEndian.Uint32(buf[off+8:])
			l := int(binary.NativeEndian.Uint32(buf[off+12:]))
			end := off + syscall.SizeofInotifyEvent + l
			if end > n {
				break
			}
			name := strings.TrimRight(string(buf[off+syscall.SizeofInotifyEvent:end]), "\x00")
			off = end
			if w.handleMove(wd, mask, cookie, name) {
				changed = true
			}
		}
		// A move whose IN_MOVED_TO did not follow in the same read went
		// out of the watched area; its IN_MOVE_SELF settles it.
		w.mu.Lock()
		clear(w.moves)
		w.mu.Unlock()
		if changed {
			w.notify()
		}
	}
}

// handle applies one event without a cookie to the watches and reports
// whether it is a change the library's scan should see.
func (w *inoWatch) handle(wd int32, mask uint32, name string) bool {
	return w.handleMove(wd, mask, 0, name)
}

// handleMove applies one event to the watches and reports whether it is a
// change the library's scan should see. It holds mu only to read and
// update the records, never across a walk.
func (w *inoWatch) handleMove(wd int32, mask, cookie uint32, name string) bool {
	if mask&syscall.IN_Q_OVERFLOW != 0 {
		w.overflow()
		return true
	}
	w.mu.Lock()
	d, ok := w.byWd[wd]
	if !ok {
		w.mu.Unlock()
		return false
	}
	ref, epoch := d.ref, w.epoch
	homed := w.byPath[ref] == wd
	if mask&syscall.IN_IGNORED != 0 {
		// The kernel dropped the watch: the directory was deleted or its
		// file system unmounted.
		w.forget(wd)
		root := ref.rel == "." && homed
		if root {
			w.lost[ref.folder] = true
		}
		w.mu.Unlock()
		return root
	}
	if mask&(syscall.IN_DELETE_SELF|syscall.IN_MOVE_SELF) != 0 {
		if ref.rel == "." && homed {
			// The library folder itself was deleted or moved away.
			w.removeWatches(wd)
			w.lost[ref.folder] = true
			w.mu.Unlock()
			return true
		}
		if mask&syscall.IN_DELETE_SELF != 0 {
			w.mu.Unlock()
			return false // IN_IGNORED follows; its parent reports it
		}
		// Moved: if its path no longer names it and no walk or paired
		// move has found it under a new one, it left the watched area.
		dev, ino := d.dev, d.ino
		w.mu.Unlock()
		here := w.pathIs(ref, dev, ino)
		w.mu.Lock()
		if d2, ok := w.byWd[wd]; ok && d2 == d && d.ref == ref && !here {
			w.removeWatches(wd)
		}
		w.mu.Unlock()
		return false // its parent reports it, with its name
	}
	if name != "" && !relevantName(name) {
		w.mu.Unlock()
		return false
	}
	if mask&syscall.IN_ISDIR == 0 || name == "" {
		w.mu.Unlock()
		return true
	}
	if !homed {
		// A directory moved away whose new path is not known yet: what is
		// created in it is a change, but its path cannot be walked.
		w.mu.Unlock()
		return true
	}
	child := dirRef{ref.folder, joinRel(ref.rel, name)}
	_, watched := w.byPath[child]
	switch {
	case mask&syscall.IN_DELETE != 0:
		// The directory at child was deleted. Its own IN_IGNORED usually
		// came first and dropped it; where it did not (see inoWatch), the
		// watch found in this directory under that name whose path no
		// longer names it is that directory.
		type gone struct {
			wd int32
			d  *watchedDir
		}
		var cands []gone
		for k := range d.kids {
			if kd := w.byWd[k]; kd != nil && kd.ref == child {
				cands = append(cands, gone{k, kd})
			}
		}
		if k, ok := w.byPath[child]; ok && w.byWd[k].parent != wd {
			cands = append(cands, gone{k, w.byWd[k]})
		}
		w.mu.Unlock()
		for _, c := range cands {
			if w.pathIs(child, c.d.dev, c.d.ino) {
				continue
			}
			w.mu.Lock()
			if w.epoch == epoch && w.byWd[c.wd] == c.d && c.d.ref == child {
				w.removeWatches(c.wd)
			}
			w.mu.Unlock()
		}
		return true
	case mask&syscall.IN_MOVED_FROM != 0:
		if watched && cookie != 0 {
			w.moves[cookie] = child
		}
		w.mu.Unlock()
		return true
	case mask&syscall.IN_MOVED_TO != 0:
		src, paired := w.moves[cookie]
		var moved *watchedDir
		var movedWd int32
		if paired && cookie != 0 {
			delete(w.moves, cookie)
			movedWd = w.byPath[src]
			moved = w.byWd[movedWd]
		}
		w.mu.Unlock()
		if moved != nil && w.pathIs(child, moved.dev, moved.ino) {
			// Moved within the library: its watches follow it; nothing
			// in it needs listing again.
			w.mu.Lock()
			if w.epoch == epoch && w.byWd[movedWd] == moved && w.byWd[wd] == d {
				w.setPath(movedWd, child, wd)
				queued := len(w.walks)
				again := w.rebaseWalks(src, child)
				kick := len(w.walks) > queued
				w.mu.Unlock()
				if again {
					w.queueWalk(child, epoch)
				} else if kick {
					select {
					case w.walkKick <- struct{}{}:
					default:
					}
				}
				return true
			}
			w.mu.Unlock()
		}
		// Moved in from outside the library, or a pair split across
		// reads: walked by the walker, never here.
		w.queueWalk(child, epoch)
		return true
	case mask&syscall.IN_CREATE != 0 || (mask&syscall.IN_ATTRIB != 0 && !watched):
		// IN_ATTRIB: a directory that could not be opened may have become
		// readable.
		w.mu.Unlock()
		w.queueWalk(child, epoch)
		return true
	}
	w.mu.Unlock()
	return true
}

// budget is the number of inotify watches left under the cap, shared by
// every library.
type budget struct{ left atomic.Int64 }

func (b *budget) take() bool {
	if b.left.Add(-1) < 0 {
		b.left.Add(1)
		return false
	}
	return true
}

func (b *budget) give(n int) { b.left.Add(int64(n)) }
