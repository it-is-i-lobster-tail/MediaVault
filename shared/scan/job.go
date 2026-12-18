package scan

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
)

// Classifier is what one library kind brings to the framework: how it
// reads file names during the walk (Names), and its part of each scan.
type Classifier interface {
	Names
	// Begin starts the kind's part of one scan.
	Begin(j *Job) Plan
}

// Plan is a kind's part of one scan. The framework calls its methods in
// order, each once, from the scan's goroutine.
type Plan interface {
	// Classify plans the walked folders (those with OK set) into the
	// kind's items, reading sidecars through each folder's Source, and
	// returns every planned original. The diff and the mode step fill in
	// their fields before Apply.
	Classify(folders []*Listing) []*Original
	// Apply writes the plan into the kind's tables.
	Apply(ctx context.Context) error
	// Finish marks the recorded files in missing as missing, deletes the
	// files in gone and drops what is left empty.
	Finish(ctx context.Context, missing, gone []string) error
	// Process runs the kind's worker phases (probes, artwork) after the
	// plan is applied.
	Process(ctx context.Context) error
}

// Original is one planned original (a media file) of a kind's plan.
type Original struct {
	File     *File
	FolderID string // set by the classifier

	// Set by the diff.
	Known    *Known // the recorded row this file matched, if any
	Moved    bool   // matched by file key at another path
	Held     bool   // unchanged since a failed probe and not in the library: kept out
	PrevItem string // item the file belonged to before this scan
	Failed   bool   // its probe failed (in this scan, or unchanged since)

	// Stored is what the library's mode step made of it.
	Stored Stored
}

// Listing is one library folder as this scan listed it.
type Listing struct {
	Folder
	Source Source
	Tree   *Dir
	Stats  WalkStats
	OK     bool // walked; only then can its vanished files be missing
	rep    *Report
}

// ReportPath is the report form of a folder-relative path.
func (f *Listing) ReportPath(rel string) string { return reportPath(f.Root, f.Path, rel) }

// Reporter is the scan report for this folder: paths given to it are
// folder-relative.
func (f *Listing) Reporter() Reporter { return f.rep.prefixed(f.Root, f.Path) }

// Job is one running scan, as its classifier sees it.
type Job struct {
	ScanID    string
	Library   Library
	Log       *slog.Logger
	Report    *Report
	Counters  Counters
	StartedAt int64
	// Probes and Images count the classifier's worker calls, for the log.
	Probes atomic.Int64
	Images atomic.Int64

	s        *Service
	opts     StartOptions
	cancel   context.CancelFunc
	panicMsg atomic.Pointer[string]
	problems []string // folder-level failures; the scan ends done with these as its error
	folders  []*Listing
	byFolder map[string]*Listing
}

// Folder is the listing of a library folder, nil for an unknown id.
func (j *Job) Folder(id string) *Listing { return j.byFolder[id] }

// RootRel is a file's report path (root:path/inside).
func (j *Job) RootRel(folderID, rel string) string {
	if f := j.byFolder[folderID]; f != nil {
		return f.ReportPath(rel)
	}
	return rel
}

// Flush writes the report entries gathered so far.
func (j *Job) Flush(ctx context.Context) error { return j.Report.flush(ctx, j.s.deps.Store, j.ScanID) }

func (j *Job) run(ctx context.Context) error {
	st := j.s.deps.Store
	if err := st.MarkScanRunning(ctx, j.ScanID); err != nil {
		return fmt.Errorf("mark running: %w", err)
	}
	sc, err := st.GetScan(ctx, j.ScanID)
	if err != nil {
		return err
	}
	if sc.StartedAt != nil {
		j.StartedAt = *sc.StartedAt
	}
	j.Library, err = st.ScanLibrary(ctx, j.Library.ID)
	if err != nil {
		return fmt.Errorf("load library: %w", err)
	}
	cl := j.s.deps.Classifiers[j.Library.Kind]
	if cl == nil {
		return fmt.Errorf("no classifier for library kind %q", j.Library.Kind)
	}
	step, err := j.s.modeStep(j.Library.Mode)
	if err != nil {
		return err
	}
	plan := cl.Begin(j)
	defer func() {
		for _, f := range j.folders {
			f.Source.Close()
		}
	}()

	if err := j.walk(ctx, cl); err != nil {
		return err
	}
	originals := plan.Classify(j.folders)
	if err := j.Flush(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	d, err := j.diff(ctx, originals)
	if err != nil {
		return err
	}
	for _, o := range originals {
		if o.Stored, err = step(ctx, j.Library, o, j.byFolder[o.FolderID].Source); err != nil {
			return fmt.Errorf("mode step: %w", err)
		}
	}
	if err := plan.Apply(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	missing, gone := j.vanished(d)
	if err := plan.Finish(ctx, missing, gone); err != nil {
		return err
	}
	if err := j.Flush(ctx); err != nil {
		return err
	}
	j.Report.lateEntries()
	return plan.Process(ctx)
}

// walk lists every library folder.
func (j *Job) walk(ctx context.Context, names Names) error {
	j.byFolder = map[string]*Listing{}
	for _, f := range j.Library.Folders {
		fs := &Listing{Folder: f, Source: j.s.open(f), rep: j.Report}
		j.folders = append(j.folders, fs)
		j.byFolder[f.ID] = fs
		tree, stats, err := fs.Source.Tree(ctx, names, fs.Reporter())
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			fs.Reporter().Error(CodeFolderUnavailable, "", "%s; nothing in this folder was changed", err)
			j.problems = append(j.problems, "library folder "+reportPath(f.Root, f.Path, ".")+" unavailable")
			continue
		}
		fs.Tree, fs.Stats, fs.OK = tree, stats, true
		j.Counters.FilesSeen += int64(stats.Media)
	}
	return nil
}
