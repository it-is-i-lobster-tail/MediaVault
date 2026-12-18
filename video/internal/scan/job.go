package scan

import (
	"context"

	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/naming"
)

// The file classes the video kinds keep: their originals are videos.
const (
	classVideo    = scanfw.ClassMedia
	classSubtitle = scanfw.Class(naming.ClassSubtitle)
	classImage    = scanfw.Class(naming.ClassImage)
	classNFO      = scanfw.Class(naming.ClassNFO)
	classInfoJSON = scanfw.Class(naming.ClassInfoJSON)
)

// fileClass is the class the walk records for a file name.
func fileClass(name string) scanfw.Class {
	if c := naming.Classify(name); c != naming.ClassVideo {
		return scanfw.Class(c)
	}
	return classVideo
}

// classifier is one video library kind for the framework.
type classifier struct {
	deps     *Deps
	classify func(root *scanfw.Dir, sc scanfw.Sidecars, rep scanfw.Reporter) []*Item
}

func (c *classifier) Class(name string) scanfw.Class { return fileClass(name) }
func (c *classifier) Ignored(name string) bool       { return naming.IsIgnoredName(name) }
func (c *classifier) Sample(name string) bool        { return naming.IsSample(name) }

func (c *classifier) Begin(j *scanfw.Job) scanfw.Plan {
	return &job{Job: j, deps: c.deps, classify: c.classify}
}

// job is the video kinds' part of one running scan.
type job struct {
	*scanfw.Job
	deps     *Deps
	classify func(root *scanfw.Dir, sc scanfw.Sidecars, rep scanfw.Reporter) []*Item
	items    []*Item
	created  map[string]bool // items created by this scan and still present
}

func (j *job) store() *library.Store { return j.deps.Store }

// Classify runs the library kind's classifier on every walked folder and
// merges the results.
func (j *job) Classify(folders []*scanfw.Listing) []*scanfw.Original {
	var lists [][]*Item
	for _, f := range folders {
		if !f.OK {
			continue
		}
		hook("classify", f.ReportPath("."))
		items := j.classify(f.Tree, f.Source, f.Reporter())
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
	var out []*scanfw.Original
	walkItems(j.items, func(it, _ *Item) {
		for _, pf := range it.Files {
			out = append(out, &pf.Original)
		}
	})
	return out
}

// Process probes new and changed files, indexes their keyframes and makes
// artwork.
func (j *job) Process(ctx context.Context) error {
	if j.deps.Worker == nil {
		j.Log.Warn("scan: no media worker configured; files are not probed and no artwork is made")
		return nil
	}
	if err := j.probe(ctx); err != nil {
		return err
	}
	if err := j.refreshKeyframes(ctx); err != nil {
		return err
	}
	if err := j.Flush(ctx); err != nil {
		return err
	}
	return j.artwork(ctx)
}
