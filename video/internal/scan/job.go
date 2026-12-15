package scan

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// job is one running scan.
type job struct {
	s         *Service
	scanID    string
	libraryID string
	opts      StartOptions
	log       *slog.Logger
	rep       *Report
	cancel    context.CancelFunc
	panicMsg  atomic.Pointer[string]
	problems  []string // folder-level failures; the scan ends done with these as its error

	lib       library.Library
	startedAt int64
	folders   []*folderState
	byFolder  map[string]*folderState
	items     []*Item
	counters  library.ScanCounters
	created   map[string]bool // items created by this scan and still present
	probes    atomic.Int64
	images    atomic.Int64
}

func (j *job) store() *library.Store { return j.s.deps.Store }

func (j *job) run(ctx context.Context) error {
	st := j.store()
	if err := st.MarkScanRunning(ctx, j.scanID); err != nil {
		return fmt.Errorf("mark running: %w", err)
	}
	sc, err := st.GetScan(ctx, j.scanID)
	if err != nil {
		return err
	}
	if sc.StartedAt != nil {
		j.startedAt = *sc.StartedAt
	}
	j.lib, err = st.GetLibrary(ctx, library.SystemAccess, j.libraryID)
	if err != nil {
		return fmt.Errorf("load library: %w", err)
	}
	defer func() {
		for _, f := range j.folders {
			f.close()
		}
	}()

	if err := j.walk(ctx); err != nil {
		return err
	}
	j.classify()
	if err := j.rep.flush(ctx, st, j.scanID); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := j.apply(ctx); err != nil {
		return err
	}
	if err := j.rep.flush(ctx, st, j.scanID); err != nil {
		return err
	}
	if j.s.deps.Worker == nil {
		j.log.Warn("scan: no media worker configured; files are not probed and no artwork is made")
		return nil
	}
	j.rep.lateEntries()
	if err := j.probe(ctx); err != nil {
		return err
	}
	if err := j.refreshKeyframes(ctx); err != nil {
		return err
	}
	if err := j.rep.flush(ctx, st, j.scanID); err != nil {
		return err
	}
	if err := j.artwork(ctx); err != nil {
		return err
	}
	return nil
}

// walk lists every library folder.
func (j *job) walk(ctx context.Context) error {
	j.byFolder = map[string]*folderState{}
	for _, f := range j.lib.Folders {
		fs := &folderState{Folder: f}
		j.folders = append(j.folders, fs)
		j.byFolder[f.ID] = fs
		rep := j.rep.prefixed(f.Root, f.Path)
		unavailable := func(format string, args ...any) {
			rep.Error(CodeFolderUnavailable, "", format, args...)
			j.problems = append(j.problems, "library folder "+reportPath(f.Root, f.Path, ".")+" unavailable")
		}
		dir, ok := j.s.deps.Roots[f.Root]
		if !ok {
			unavailable("media root %q is not configured; nothing in this folder was changed", f.Root)
			continue
		}
		media, err := os.OpenRoot(dir)
		if err != nil {
			unavailable("cannot open media root %q: %s; nothing in this folder was changed", f.Root, pathFreeErr(err))
			continue
		}
		fs.media = media
		root := media
		if f.Path != "." && f.Path != "" {
			if root, err = media.OpenRoot(f.Path); err != nil {
				unavailable("cannot open library folder: %s; nothing in this folder was changed", pathFreeErr(err))
				continue
			}
			fs.root = root
		} else {
			fs.root, fs.media = media, nil
		}
		tree, stats, err := walkTree(ctx, fs.root, rep)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			unavailable("cannot read library folder: %s; nothing in this folder was changed", pathFreeErr(err))
			continue
		}
		fs.tree, fs.stats, fs.ok = tree, stats, true
		j.counters.FilesSeen += int64(stats.videos)
	}
	return nil
}

// classify runs the library kind's classifier on every walked folder.
func (j *job) classify() {
	var lists [][]*Item
	for _, f := range j.folders {
		if !f.ok {
			continue
		}
		hook("classify", f.reportPath("."))
		rep := j.rep.prefixed(f.Root, f.Path)
		sc := rootSidecars{root: f.root}
		var items []*Item
		switch j.lib.Kind {
		case library.KindMovies:
			items = ClassifyMovies(f.tree, sc, rep)
		case library.KindShows:
			items = ClassifyShows(f.tree, sc, rep)
		case library.KindYouTube:
			items = ClassifyYouTube(f.tree, sc, rep)
		}
		walkItems(items, func(it, _ *Item) {
			for _, pf := range it.Files {
				pf.FolderID = f.ID
			}
			for i := range it.Art {
				it.Art[i].FolderID = f.ID
			}
		})
		lists = append(lists, items)
	}
	j.items = mergeItems(lists...)
}

// rootRel is a file's report path (root:path/inside).
func (j *job) rootRel(folderID, rel string) string {
	if f := j.byFolder[folderID]; f != nil {
		return f.reportPath(rel)
	}
	return rel
}
