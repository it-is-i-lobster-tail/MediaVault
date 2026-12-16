package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/metadata"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// applier writes a plan. It holds the state of the database it needs (known
// files, existing item keys) in memory, read before any transaction opens.
type applier struct {
	j        *job
	existing map[string]string // kind\x00scan_key -> id
	byID     map[string]library.ItemKey
	origKey  map[string]string   // id -> scan_key when the scan started
	byParent map[string][]string // parent id when the scan started -> child ids
	planned  map[string]bool     // kind\x00scan_key of every planned item
	reused   map[string]bool
}

func kindKey(kind, key string) string { return kind + "\x00" + key }

// transientProbe says a recorded probe error is worth retrying every scan.
func transientProbe(code string) bool {
	return code == worker.CodeTimeout || code == worker.CodeBusy || code == worker.CodeUnavailable
}

// apply diffs the plan against the recorded files and writes it.
func (j *job) apply(ctx context.Context) error {
	st := j.store()
	plannedFiles := []*PlannedFile{}
	walkItems(j.items, func(it, _ *Item) { plannedFiles = append(plannedFiles, it.Files...) })

	// Diff by (folder, rel_path), then by file key for renames and moves.
	type fkey struct{ folder, rel string }
	known := map[fkey]*library.KnownFile{}
	var allKnown []*library.KnownFile
	knownFolder := map[*library.KnownFile]string{}
	for _, f := range j.folders {
		if !f.ok {
			continue // leave an unavailable folder's files alone
		}
		rows, err := st.KnownFiles(ctx, f.ID)
		if err != nil {
			return err
		}
		for i := range rows {
			k := &rows[i]
			known[fkey{f.ID, k.RelPath}] = k
			allKnown = append(allKnown, k)
			knownFolder[k] = f.ID
		}
	}
	matched := map[*library.KnownFile]bool{}
	plannedAt := map[fkey]bool{}
	for _, pf := range plannedFiles {
		plannedAt[fkey{pf.FolderID, pf.File.Rel}] = true
		if k := known[fkey{pf.FolderID, pf.File.Rel}]; k != nil && !matched[k] {
			pf.known, matched[k] = k, true
		}
	}
	byFileKey := map[string][]*library.KnownFile{}
	for _, k := range allKnown {
		if !matched[k] && !plannedAt[fkey{knownFolder[k], k.RelPath}] {
			byFileKey[k.FileKey] = append(byFileKey[k.FileKey], k)
		}
	}
	for _, pf := range plannedFiles {
		if pf.known != nil {
			continue
		}
		for _, k := range byFileKey[pf.File.Key] {
			if !matched[k] {
				pf.known, pf.moved, matched[k] = k, true, true
				break
			}
		}
	}
	for _, pf := range plannedFiles {
		if pf.known == nil {
			continue
		}
		pf.prevItem = pf.known.ItemID
		unchanged := pf.known.Size == pf.File.Size && pf.known.Mtime == pf.File.Mtime
		if !unchanged || pf.known.ProbeError == "" || pf.known.ProbedAt == nil || transientProbe(pf.known.ProbeErrorCode) {
			continue
		}
		// A failed probe never takes a file out of the library it is in;
		// a file whose item was dropped for it stays out until it changes.
		pf.failed = true
		pf.held = pf.prevItem == ""
		j.rep.Warn(CodeProbeFailed, j.rootRel(pf.FolderID, pf.File.Rel), "unchanged since the media worker could not read it: %s", pf.known.ProbeError)
	}

	if err := j.applyStoredTags(ctx); err != nil {
		return err
	}

	keys, err := st.ItemKeys(ctx, j.libraryID)
	if err != nil {
		return err
	}
	a := &applier{j: j, existing: map[string]string{}, byID: map[string]library.ItemKey{}, origKey: map[string]string{},
		byParent: map[string][]string{}, planned: map[string]bool{}, reused: map[string]bool{}}
	for _, k := range keys {
		a.existing[kindKey(k.Kind, k.ScanKey)] = k.ID
		a.byID[k.ID] = k
		a.origKey[k.ID] = k.ScanKey
		if k.ParentID != "" {
			a.byParent[k.ParentID] = append(a.byParent[k.ParentID], k.ID)
		}
	}
	walkItems(j.items, func(it, _ *Item) { a.planned[kindKey(it.Kind, it.Key)] = true })

	for _, top := range j.items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !hasLiveFiles(top) {
			continue
		}
		err := st.Write(ctx, func(w *library.Writer) error { return a.item(ctx, w, top, top.Key, "", "") })
		if err != nil {
			return fmt.Errorf("apply %s: %w", top.Key, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Vanished files, folder by folder.
	byFolder := map[string][]*library.KnownFile{}
	for _, k := range allKnown {
		byFolder[knownFolder[k]] = append(byFolder[knownFolder[k]], k)
	}
	var missing, gone []string
	deleteBefore := j.deleteMissingBefore()
	for _, f := range j.folders {
		if !f.ok {
			continue
		}
		rows := byFolder[f.ID]
		var notFound []*library.KnownFile
		for _, k := range rows {
			if !matched[k] {
				notFound = append(notFound, k)
			}
		}
		if len(notFound) == 0 {
			continue
		}
		if f.stats.videos == 0 && !f.stats.rootIgnored && !j.opts.Force {
			j.rep.Error(CodeFolderUnavailable, f.reportPath("."),
				"the folder held %d recorded files and now holds no video; it looks unmounted, so nothing in it was changed", len(rows))
			j.problems = append(j.problems, "library folder "+f.reportPath(".")+" unavailable")
			continue
		}
		mass := len(rows) >= massMissingMin && len(notFound)*10 >= len(rows)*9 && !j.opts.Force
		if mass {
			j.rep.Error(CodeMassMissing, f.reportPath("."),
				"%d of %d recorded files vanished at once; they are marked missing but kept until they return or a forced scan", len(notFound), len(rows))
		}
		for _, k := range notFound {
			if f.stats.underIncomplete(k.RelPath) {
				continue // its directory was not fully read
			}
			switch {
			case k.MissingSince == nil:
				missing = append(missing, k.ID)
			case mass:
				// Kept, reported mass_missing above.
			// <=, not <: this scan marks files only in finishApply, after
			// these rows were read, so a mark seen here is an earlier
			// scan's even when it shares this scan's start millisecond.
			case *k.MissingSince <= deleteBefore:
				gone = append(gone, k.ID)
			case *k.MissingSince <= j.startedAt:
				j.rep.Info(CodeMissingGrace, f.reportPath(k.RelPath),
					"missing since %s; a %s scan deletes it only once it has been missing for %s (CUEMARKD_SCAN_MISSING_GRACE), a manual scan does now",
					time.UnixMilli(*k.MissingSince).UTC().Format(time.RFC3339), j.opts.Trigger, j.s.deps.MissingGrace)
			}
		}
	}
	return j.finishApply(ctx, missing, gone)
}

// deleteMissingBefore is the newest missing_since (unix ms) a vanished file
// may carry for this scan to delete it. A person asked for a manual or
// forced scan and reads its report, so an earlier scan's mark is enough. A
// watch or scheduled scan runs with nobody between it and the last one: a
// folder moved out and back, or a share remounted, within minutes must not
// cost its items their ids and users' progress, so such a scan deletes only
// files missing for at least the grace.
func (j *job) deleteMissingBefore() int64 {
	if j.opts.Force || !unattended(j.opts.Trigger) {
		return j.startedAt
	}
	return j.startedAt - j.s.deps.MissingGrace.Milliseconds()
}

// unattended reports whether a scan with this trigger was started by the
// server itself rather than by a person.
func unattended(trigger string) bool {
	return trigger == library.TriggerWatch || trigger == library.TriggerSchedule
}

// massMissingMin is the smallest number of recorded files in a folder for
// which nearly all of them vanishing at once is taken for an accident.
const massMissingMin = 20

// finishApply marks vanished files missing, deletes the files that were
// already missing before this scan started, and prunes empty items.
func (j *job) finishApply(ctx context.Context, missing, gone []string) error {
	var pruned library.PruneResult
	err := j.store().Write(ctx, func(w *library.Writer) error {
		if _, err := w.MarkFilesMissing(ctx, missing); err != nil {
			return err
		}
		n, err := w.DeleteMediaFiles(ctx, gone)
		if err != nil {
			return err
		}
		j.counters.FilesRemoved += n
		if pruned, err = w.PruneItems(ctx, j.libraryID); err != nil {
			return err
		}
		return w.RecomputeLibrary(ctx, j.libraryID)
	})
	if err != nil {
		return fmt.Errorf("finish apply: %w", err)
	}
	j.countPruned(pruned)
	j.removeArtworkFiles(pruned.ArtworkIDs)
	return ctx.Err()
}

// countPruned counts the net effect of a prune: an item this scan created
// and then removed (a part merged into its movie, an item whose every file
// failed its probe) was never added, so it leaves items_added instead of
// adding to items_removed.
func (j *job) countPruned(pruned library.PruneResult) {
	for _, id := range pruned.ItemIDs {
		if j.created[id] {
			delete(j.created, id)
			j.counters.ItemsAdded--
		} else {
			j.counters.ItemsRemoved++
		}
	}
}

func hasLiveFiles(it *Item) bool {
	for _, pf := range it.allFiles() {
		if !pf.held {
			return true
		}
	}
	return false
}

// item writes one planned item and its subtree. topKey is the key of the
// planned top-level item it is under.
func (a *applier) item(ctx context.Context, w *library.Writer, it *Item, topKey, parentID, seriesID string) error {
	if !hasLiveFiles(it) {
		return nil
	}
	j := a.j
	k := kindKey(it.Kind, it.Key)
	if _, ok := a.existing[k]; !ok {
		x := ""
		if parentID != "" {
			x = a.childMatch(it, topKey, parentID)
		}
		if x == "" {
			x = a.reuseCandidate(it)
		}
		if x != "" {
			if err := w.SetItemScanKey(ctx, x, it.Key); err != nil {
				return err
			}
			old := a.byID[x]
			delete(a.existing, kindKey(old.Kind, old.ScanKey))
			old.ScanKey = it.Key
			a.byID[x] = old
			a.existing[k] = x
			a.reused[x] = true
		}
	}
	in := it.Meta
	in.LibraryID, in.Kind, in.ScanKey, in.ParentID, in.SeriesID = j.libraryID, it.Kind, it.Key, parentID, seriesID
	id, created, err := w.UpsertItem(ctx, in)
	if err != nil {
		return err
	}
	if created {
		j.counters.ItemsAdded++
		if j.created == nil {
			j.created = map[string]bool{}
		}
		j.created[id] = true
		a.existing[k] = id
		it.created = true
	}
	a.reused[id] = true
	it.id, it.input = id, in
	if it.Genres != nil {
		if err := w.SetItemGenres(ctx, id, it.Genres); err != nil {
			return err
		}
	}
	if it.Studios != nil {
		if err := w.SetItemStudios(ctx, id, it.Studios); err != nil {
			return err
		}
	}
	if it.Credits != nil {
		if _, err := w.SetItemPeople(ctx, id, it.Credits); err != nil {
			return err
		}
	}
	for _, pf := range it.Files {
		if err := a.file(ctx, w, id, pf); err != nil {
			return err
		}
	}
	childSeries := seriesID
	if it.Kind == library.ItemSeries {
		childSeries = id
	}
	for _, c := range it.Children {
		cs := childSeries
		if c.Kind == library.ItemExtra {
			cs = "" // series_id is denormalised on seasons and episodes only
		}
		if err := a.item(ctx, w, c, topKey, id, cs); err != nil {
			return err
		}
	}
	return nil
}

func (a *applier) file(ctx context.Context, w *library.Writer, itemID string, pf *PlannedFile) error {
	j := a.j
	switch {
	case pf.known == nil:
		j.counters.FilesAdded++
	case pf.moved || pf.known.Size != pf.File.Size || pf.known.Mtime != pf.File.Mtime:
		j.counters.FilesChanged++
	}
	if pf.moved {
		if err := w.MoveMediaFile(ctx, pf.known.ID, pf.FolderID, pf.File.Rel); err != nil {
			return err
		}
	}
	mid, err := w.UpsertMediaFile(ctx, library.MediaFileInput{
		LibraryID: j.libraryID, FolderID: pf.FolderID, RelPath: pf.File.Rel,
		FileKey: pf.File.Key, Size: pf.File.Size, Mtime: pf.File.Mtime,
	})
	if err != nil {
		return err
	}
	pf.mediaID = mid
	if pf.held {
		return nil // never attached, and stays so until the file changes
	}
	if err := w.AttachMediaFile(ctx, mid, itemID, pf.Version, pf.Part); err != nil {
		return err
	}
	return w.SetSubtitles(ctx, mid, pf.Subtitles)
}

// relIdentity is the identity of an item inside its top-level item: its key
// with the top-level key taken off, extras and file-named videos reduced to
// their base name so a move inside the container keeps them.
func relIdentity(key, topKey string) string {
	rel, ok := strings.CutPrefix(key, topKey+"/")
	if !ok {
		return ""
	}
	for _, p := range []string{"x:", "vf:"} {
		if rest, ok := strings.CutPrefix(rel, p); ok {
			return p + path.Base(rest)
		}
	}
	return rel
}

// childMatch implements the first half of the rename rule for an item
// under a container that already has an id: an existing child of that
// container (as it was when the scan started) of the same kind and the same
// identity inside it is the same item, so a renamed series keeps its
// seasons and episodes by number, not only by which files they own.
func (a *applier) childMatch(it *Item, topKey, parentID string) string {
	want := relIdentity(it.Key, topKey)
	if want == "" {
		return ""
	}
	var x string
	for _, id := range a.byParent[parentID] {
		old := a.byID[id]
		if old.Kind != it.Kind || a.reused[id] || a.planned[kindKey(old.Kind, old.ScanKey)] {
			continue
		}
		if relIdentity(a.origKey[id], a.origKey[a.topOf(id)]) != want {
			continue
		}
		if x != "" {
			return "" // not unique
		}
		x = id
	}
	return x
}

// topOf is the top-level ancestor of an item as the scan started.
func (a *applier) topOf(id string) string {
	for range 8 {
		k, ok := a.byID[id]
		if !ok || k.ParentID == "" {
			return id
		}
		id = k.ParentID
	}
	return id
}

// reuseCandidate implements the rename rule: a planned item with no item of
// its key re-uses an existing item of the same kind when every one of its
// already-recorded files currently belongs to that item (or to a descendant
// of it), and that item's own key is not planned any more. So a renamed
// series folder keeps its series, seasons and episodes, and with them
// every user's played state and favourites.
func (a *applier) reuseCandidate(it *Item) string {
	var x string
	for _, pf := range it.allFiles() {
		if pf.prevItem == "" {
			continue
		}
		anc := a.ancestor(pf.prevItem, it.Kind)
		if anc == "" || (x != "" && anc != x) {
			return ""
		}
		x = anc
	}
	if x == "" || a.reused[x] {
		return ""
	}
	if old := a.byID[x]; a.planned[kindKey(old.Kind, old.ScanKey)] {
		return ""
	}
	return x
}

// ancestor walks up from an item to the nearest item of kind (itself
// included).
func (a *applier) ancestor(id, kind string) string {
	for range 8 {
		k, ok := a.byID[id]
		if !ok {
			return ""
		}
		if k.Kind == kind {
			return id
		}
		id = k.ParentID
	}
	return ""
}

// primaryFile is the file that stands for an item's media: the default
// version's first part.
func primaryFile(it *Item) *PlannedFile {
	var live []*PlannedFile
	for _, pf := range it.Files {
		if !pf.held {
			live = append(live, pf)
		}
	}
	if len(live) == 0 {
		return nil
	}
	sort.SliceStable(live, func(i, k int) bool {
		a, b := live[i], live[k]
		if (a.Version == "") != (b.Version == "") {
			return a.Version == ""
		}
		if a.Version != b.Version {
			return a.Version < b.Version
		}
		return a.Part < b.Part
	})
	return live[0]
}

// tagKinds are the item kinds whose metadata embedded tags may improve.
var tagKinds = map[string]bool{library.ItemMovie: true, library.ItemEpisode: true, library.ItemVideo: true}

// applyStoredTags merges the stored container tags of unchanged, probed
// files into items that only have names to go on, so a rescan keeps what
// the first probe found.
func (j *job) applyStoredTags(ctx context.Context) error {
	want := map[string][]*Item{}
	var ids []string
	walkItems(j.items, func(it, _ *Item) {
		if !it.NameOnly || !tagKinds[it.Kind] {
			return
		}
		pf := primaryFile(it)
		if pf == nil || pf.known == nil || pf.known.ProbedAt == nil || pf.known.ProbeError != "" ||
			pf.known.Size != pf.File.Size || pf.known.Mtime != pf.File.Mtime {
			return
		}
		if want[pf.known.ID] == nil {
			ids = append(ids, pf.known.ID)
		}
		want[pf.known.ID] = append(want[pf.known.ID], it)
	})
	if len(ids) == 0 {
		return nil
	}
	probes, err := j.store().FileProbes(ctx, ids)
	if err != nil {
		return err
	}
	for id, raw := range probes {
		var pr worker.ProbeResult
		if json.Unmarshal(raw, &pr) != nil {
			continue
		}
		for _, it := range want[id] {
			applyTags(it, pr.Tags)
		}
	}
	return nil
}

// applyTags layers embedded tags over name-derived metadata; an NFO
// (handled elsewhere) beats both. A film's or an extra's title and year
// come from its folder or file name, which a person chose: release groups
// fill the container title with their own text ("Title - TLR-2 -
// site.com"), so tags only add a year the name lacks. Episodes and videos
// take the embedded title, which their names often lack.
func applyTags(it *Item, tags map[string]string) bool {
	if len(tags) == 0 {
		return false
	}
	t := metadata.FromTags(tags)
	changed := false
	named := it.Kind == library.ItemMovie || it.Kind == library.ItemExtra
	if t.Title != "" && t.Title != it.Meta.Title && !named {
		it.Meta.Title, it.Meta.SortTitle, changed = t.Title, "", true
	}
	if t.Year > 0 && (it.Meta.Year == nil || *it.Meta.Year != t.Year) && (!named || it.Meta.Year == nil) {
		it.Meta.Year, changed = intp(t.Year), true
	}
	if t.Premiered != "" && it.Meta.Premiered != t.Premiered {
		it.Meta.Premiered, changed = t.Premiered, true
	}
	if t.Overview != "" && it.Meta.Overview == "" {
		it.Meta.Overview, changed = t.Overview, true
	}
	if it.Genres == nil && len(t.Genres) > 0 {
		it.Genres, changed = t.Genres, true
	}
	return changed
}
