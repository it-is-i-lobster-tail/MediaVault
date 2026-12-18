package scan

import (
	"context"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

// diffState is what the diff learned about the recorded files, kept for
// deciding which of them vanished.
type diffState struct {
	allKnown    []*Known
	knownFolder map[*Known]string
	matched     map[*Known]bool
}

// transientProbe says a recorded probe error is worth retrying every scan.
func transientProbe(code string) bool {
	return code == worker.CodeTimeout || code == worker.CodeBusy || code == worker.CodeUnavailable
}

// diff matches the planned originals to the recorded files: by (folder,
// rel_path), then by file key for renames and moves.
func (j *Job) diff(ctx context.Context, plannedFiles []*Original) (*diffState, error) {
	type fkey struct{ folder, rel string }
	known := map[fkey]*Known{}
	d := &diffState{knownFolder: map[*Known]string{}, matched: map[*Known]bool{}}
	for _, f := range j.folders {
		if !f.OK {
			continue // leave an unavailable folder's files alone
		}
		rows, err := j.s.deps.Store.KnownFiles(ctx, f.ID)
		if err != nil {
			return nil, err
		}
		for i := range rows {
			k := &rows[i]
			known[fkey{f.ID, k.RelPath}] = k
			d.allKnown = append(d.allKnown, k)
			d.knownFolder[k] = f.ID
		}
	}
	matched := d.matched
	plannedAt := map[fkey]bool{}
	for _, pf := range plannedFiles {
		plannedAt[fkey{pf.FolderID, pf.File.Rel}] = true
		if k := known[fkey{pf.FolderID, pf.File.Rel}]; k != nil && !matched[k] {
			pf.Known, matched[k] = k, true
		}
	}
	byFileKey := map[string][]*Known{}
	for _, k := range d.allKnown {
		if !matched[k] && !plannedAt[fkey{d.knownFolder[k], k.RelPath}] {
			byFileKey[k.FileKey] = append(byFileKey[k.FileKey], k)
		}
	}
	for _, pf := range plannedFiles {
		if pf.Known != nil {
			continue
		}
		for _, k := range byFileKey[pf.File.Key] {
			if !matched[k] {
				pf.Known, pf.Moved, matched[k] = k, true, true
				break
			}
		}
	}
	for _, pf := range plannedFiles {
		if pf.Known == nil {
			continue
		}
		pf.PrevItem = pf.Known.ItemID
		unchanged := pf.Known.Size == pf.File.Size && pf.Known.Mtime == pf.File.Mtime
		if !unchanged || pf.Known.ProbeError == "" || pf.Known.ProbedAt == nil || transientProbe(pf.Known.ProbeErrorCode) {
			continue
		}
		// A failed probe never takes a file out of the library it is in;
		// a file whose item was dropped for it stays out until it changes.
		pf.Failed = true
		pf.Held = pf.PrevItem == ""
		j.Report.Warn(CodeProbeFailed, j.RootRel(pf.FolderID, pf.File.Rel), "unchanged since the media worker could not read it: %s", pf.Known.ProbeError)
	}
	return d, nil
}

// vanished sorts the recorded files the diff did not match, folder by
// folder, into those to mark missing now and those to delete, applying the
// brakes.
func (j *Job) vanished(d *diffState) (missing, gone []string) {
	byFolder := map[string][]*Known{}
	for _, k := range d.allKnown {
		byFolder[d.knownFolder[k]] = append(byFolder[d.knownFolder[k]], k)
	}
	deleteBefore := j.deleteMissingBefore()
	for _, f := range j.folders {
		if !f.OK {
			continue
		}
		rows := byFolder[f.ID]
		var notFound []*Known
		for _, k := range rows {
			if !d.matched[k] {
				notFound = append(notFound, k)
			}
		}
		if len(notFound) == 0 {
			continue
		}
		if f.Stats.Media == 0 && !f.Stats.RootIgnored && !j.opts.Force {
			j.Report.Error(CodeFolderUnavailable, f.ReportPath("."),
				"the folder held %d recorded files and now holds no video; it looks unmounted, so nothing in it was changed", len(rows))
			j.problems = append(j.problems, "library folder "+f.ReportPath(".")+" unavailable")
			continue
		}
		mass := len(rows) >= massMissingMin && len(notFound)*10 >= len(rows)*9 && !j.opts.Force
		if mass {
			j.Report.Error(CodeMassMissing, f.ReportPath("."),
				"%d of %d recorded files vanished at once; they are marked missing but kept until they return or a forced scan", len(notFound), len(rows))
		}
		for _, k := range notFound {
			if f.Stats.UnderIncomplete(k.RelPath) {
				continue // its directory was not fully read
			}
			switch {
			case k.MissingSince == nil:
				missing = append(missing, k.ID)
			case mass:
				// Kept, reported mass_missing above.
			// <=, not <: this scan marks files only in Plan.Finish, after
			// these rows were read, so a mark seen here is an earlier
			// scan's even when it shares this scan's start millisecond.
			case *k.MissingSince <= deleteBefore:
				gone = append(gone, k.ID)
			case *k.MissingSince <= j.StartedAt:
				j.Report.Info(CodeMissingGrace, f.ReportPath(k.RelPath),
					"missing since %s; a %s scan deletes it only once it has been missing for %s (MEDIAVAULT_VIDEO_SCAN_MISSING_GRACE), a manual scan does now",
					time.UnixMilli(*k.MissingSince).UTC().Format(time.RFC3339), j.opts.Trigger, j.s.deps.MissingGrace)
			}
		}
	}
	return missing, gone
}

// deleteMissingBefore is the newest missing_since (unix ms) a vanished file
// may carry for this scan to delete it. A person asked for a manual or
// forced scan and reads its report, so an earlier scan's mark is enough. A
// watch or scheduled scan runs with nobody between it and the last one: a
// folder moved out and back, or a share remounted, within minutes must not
// cost its items their ids and users' progress, so such a scan deletes only
// files missing for at least the grace.
func (j *Job) deleteMissingBefore() int64 {
	if j.opts.Force || !unattended(j.opts.Trigger) {
		return j.StartedAt
	}
	return j.StartedAt - j.s.deps.MissingGrace.Milliseconds()
}

// unattended reports whether a scan with this trigger was started by the
// server itself rather than by a person.
func unattended(trigger string) bool {
	return trigger == TriggerWatch || trigger == TriggerSchedule
}

// massMissingMin is the smallest number of recorded files in a folder for
// which nearly all of them vanishing at once is taken for an accident.
const massMissingMin = 20
