package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// Worker retry policy.
const (
	// maxBusyRetries bounds retries of a job the worker refused as busy.
	maxBusyRetries = 40
	// maxFailRetries bounds retries after a transport or worker failure;
	// past it the worker counts as unreachable and the scan fails.
	maxFailRetries = 3
	// maxBackoff caps one back-off delay.
	maxBackoff = 5 * time.Second
	// probeBatch is how many probe results go into one transaction.
	probeBatch = 32
)

// errWorkerUnreachable wraps the error that ended a scan because the worker
// could not be reached; the framework logs it as the scan's cause.
var errWorkerUnreachable = scanfw.ErrWorkerUnreachable

// callWorker runs fn with the retry policy: file errors return at once
// (the caller reports them), busy answers and transport failures are
// retried with back-off.
func (j *job) callWorker(ctx context.Context, fn func(context.Context) error) error {
	busy, fails := 0, 0
	delay := j.deps.RetryBase
	for {
		err := fn(ctx)
		if err == nil || worker.IsFileError(err) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if worker.IsBusy(err) {
			busy++
			if busy > maxBusyRetries {
				return fmt.Errorf("%w: still busy after %d retries: %v", errWorkerUnreachable, maxBusyRetries, err)
			}
		} else {
			fails++
			if fails > maxFailRetries {
				return fmt.Errorf("%w: %v", errWorkerUnreachable, err)
			}
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		delay = min(delay*2, maxBackoff)
	}
}

// indexKeyframes builds and stores the keyframe index of a freshly probed
// file's video stream (the one playback copies: the default, else the
// first), so that HLS play sessions need not wait for it. It runs outside
// any write transaction; the index is stored in a write of its own. A file
// whose stored index matches its size and mtime is left alone, and a file
// without video needs none.
func (j *job) indexKeyframes(ctx context.Context, fs *scanfw.Listing, f library.UnprobedFile, res *worker.ProbeResult) error {
	if len(res.Video) == 0 {
		return nil
	}
	v := res.Video[0]
	for _, c := range res.Video {
		if c.Default {
			v = c
			break
		}
	}
	st := j.store()
	if idx, ok, err := st.Keyframes(ctx, f.ID, v.Index); err == nil && ok && idx.Size == f.Size && idx.Mtime == f.Mtime && idx.GOPBytes != nil {
		return nil
	}
	return j.buildKeyframes(ctx, fs, f, v.Index)
}

// buildKeyframes asks the worker for a stream's keyframe index and stores it.
func (j *job) buildKeyframes(ctx context.Context, fs *scanfw.Listing, f library.UnprobedFile, stream int) error {
	st := j.store()
	var kf *worker.KeyframesResult
	err := j.callWorker(ctx, func(ctx context.Context) error {
		var err error
		root, p := fs.Source.WorkerInput(f.RelPath)
		kf, err = j.deps.Worker.Keyframes(ctx, worker.KeyframesRequest{Root: root, Path: p, Stream: stream})
		return err
	})
	if err != nil {
		return err
	}
	return st.SetKeyframes(ctx, f.ID, stream, library.KeyframeIndex{Size: f.Size, Mtime: f.Mtime, TimesMS: kf.TimesMS, DurationMs: kf.DurationMS, GOPBytes: kf.GOPBytes})
}

type probeOutcome struct {
	file library.UnprobedFile
	res  *worker.ProbeResult
	raw  json.RawMessage // res encoded for storage
	err  error           // a file error
}

// probe asks the worker about every new or changed file, a bounded number
// at a time, and stores the results in small batches.
func (j *job) probe(ctx context.Context) error {
	st := j.store()
	files, err := st.UnprobedFiles(ctx, j.Library.ID)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	tagItems := map[string][]*Item{}
	walkItems(j.items, func(it, _ *Item) {
		if it.id == "" || !it.NameOnly || !tagKinds[it.Kind] {
			return
		}
		if pf := primaryFile(it); pf != nil && pf.mediaID != "" {
			tagItems[pf.mediaID] = append(tagItems[pf.mediaID], it)
		}
	})

	byMedia := map[string][]*PlannedFile{}
	walkItems(j.items, func(it, _ *Item) {
		for _, pf := range it.Files {
			if pf.mediaID != "" {
				byMedia[pf.mediaID] = append(byMedia[pf.mediaID], pf)
			}
		}
	})

	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan library.UnprobedFile)
	results := make(chan probeOutcome)
	var fatal error
	var fatalOnce sync.Once
	var wg sync.WaitGroup
	for range min(j.deps.Concurrency, len(files)) {
		j.Go(&wg, func() {
			for f := range jobs {
				fs := j.Folder(f.FolderID)
				if fs == nil {
					continue
				}
				hook("probe", fs.ReportPath(f.RelPath))
				var res *worker.ProbeResult
				err := j.callWorker(pctx, func(ctx context.Context) error {
					j.Probes.Add(1)
					var err error
					root, p := fs.Source.WorkerInput(f.RelPath)
					res, err = j.deps.Worker.Probe(ctx, worker.ProbeRequest{Root: root, Path: p})
					return err
				})
				if err != nil && !worker.IsFileError(err) {
					fatalOnce.Do(func() { fatal = err; cancel() })
					return
				}
				if err == nil {
					sanitizeProbe(res)
					if kerr := j.indexKeyframes(pctx, fs, f, res); kerr != nil {
						if !worker.IsFileError(kerr) && pctx.Err() != nil {
							return
						}
						j.Report.Warn(CodeKeyframesFailed, fs.ReportPath(f.RelPath),
							"the keyframe index could not be built; the first HLS play session builds it: %s", workerMessage(kerr))
					}
				}
				select {
				case results <- probeOutcome{file: f, res: res, err: err}:
				case <-pctx.Done():
					return
				}
			}
		})
	}
	go func() {
		defer j.RecoverPanic()
		defer close(jobs)
		for _, f := range files {
			select {
			case jobs <- f:
			case <-pctx.Done():
				return
			}
		}
	}()
	go func() { wg.Wait(); close(results) }()

	var batch []probeOutcome
	var retag []*Item
	write := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := st.Write(ctx, func(w *library.Writer) error {
			for _, o := range batch {
				if o.err != nil {
					// The file stays where it is; see failedItems.
					if err := w.SetProbeFailure(ctx, o.file.ID, workerCode(o.err), workerMessage(o.err)); err != nil {
						return err
					}
					continue
				}
				d := library.ProbeData{Container: o.res.Container, Probe: o.raw}
				if o.res.DurationMS > 0 {
					d.DurationMs = &o.res.DurationMS
				}
				if o.res.BitRate > 0 {
					d.BitRate = &o.res.BitRate
				}
				if err := w.SetProbeResult(ctx, o.file.ID, d); err != nil {
					return err
				}
			}
			return nil
		})
		batch = batch[:0]
		return err
	}
	for o := range results {
		if o.err == nil {
			// Encode before the transaction. A result over the library's
			// size cap keeps only its format-level fields (no streams,
			// chapters or tags), or no JSON at all if even that is too big.
			raw, err := json.Marshal(o.res)
			if err == nil && len(raw) > library.MaxProbeBytes {
				j.Report.Warn(CodeProbeTooLarge, j.RootRel(o.file.FolderID, o.file.RelPath),
					"the media worker's answer is %d bytes, over the %d byte limit; streams, chapters and tags are not stored", len(raw), library.MaxProbeBytes)
				r := o.res
				raw, err = json.Marshal(worker.ProbeResult{Container: r.Container, FormatLongName: r.FormatLongName, DurationMS: r.DurationMS,
					Size: r.Size, BitRate: r.BitRate, HasCover: r.HasCover, FastStart: r.FastStart})
				if len(raw) > library.MaxProbeBytes {
					raw = nil
				}
			}
			if err != nil {
				cancel()
				for range results {
				}
				return fmt.Errorf("encode probe: %w", err)
			}
			o.raw = raw
		}
		if o.err != nil {
			for _, pf := range byMedia[o.file.ID] {
				pf.Failed = true
			}
			j.Report.Warn(scanfw.CodeProbeFailed, j.RootRel(o.file.FolderID, o.file.RelPath), "the media worker could not read the file: %s", workerMessage(o.err))
		} else {
			for _, it := range tagItems[o.file.ID] {
				if applyTags(it, o.res.Tags) {
					retag = append(retag, it)
				}
			}
		}
		batch = append(batch, o)
		if len(batch) >= probeBatch {
			if err := write(); err != nil {
				cancel()
				for range results {
				}
				return err
			}
		}
	}
	if err := write(); err != nil {
		return err
	}
	if fatal != nil {
		return fatal
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// Embedded tags improved some names; items this scan created for files
	// the worker cannot read are taken out again.
	drop := j.failedItems()
	var pruned library.PruneResult
	err = st.Write(ctx, func(w *library.Writer) error {
		for _, it := range drop {
			for _, pf := range it.Files {
				if pf.mediaID != "" && !pf.Held {
					if err := w.AttachMediaFile(ctx, pf.mediaID, "", "", 0); err != nil {
						return err
					}
				}
			}
		}
		for _, it := range retag {
			in := it.input
			in.Title, in.SortTitle, in.Year, in.Premiered, in.Overview = it.Meta.Title, it.Meta.SortTitle, it.Meta.Year, it.Meta.Premiered, it.Meta.Overview
			if _, _, err := w.UpsertItem(ctx, in); err != nil {
				return err
			}
			if it.Genres != nil {
				if err := w.SetItemGenres(ctx, it.id, it.Genres); err != nil {
					return err
				}
			}
		}
		var err error
		if pruned, err = w.PruneItems(ctx, j.Library.ID); err != nil {
			return err
		}
		return w.RecomputeLibrary(ctx, j.Library.ID)
	})
	if err != nil {
		return fmt.Errorf("finish probe: %w", err)
	}
	j.countPruned(pruned)
	j.removeArtworkFiles(pruned.ArtworkIDs)
	return ctx.Err()
}

// failedItems lists the items created in this scan that are left with no
// readable file: every file of their own failed its probe and every child
// is in the list too. Items that existed before the scan never are: a file
// that cannot be read now (a partial copy, a flaky disk) must not cost an
// item its identity and every user's state. Each top-most one is reported.
func (j *job) failedItems() []*Item {
	var out []*Item
	var dead func(it *Item) bool
	dead = func(it *Item) bool {
		d := it.id != "" && it.created && (len(it.Files) > 0 || len(it.Children) > 0)
		for _, pf := range it.Files {
			if !pf.Failed && !pf.Held {
				d = false
			}
		}
		for _, c := range it.Children {
			if !dead(c) {
				d = false
			}
		}
		if d {
			out = append(out, it)
		}
		return d
	}
	for _, top := range j.items {
		dead(top)
	}
	isDead := map[*Item]bool{}
	for _, it := range out {
		isDead[it] = true
	}
	walkItems(j.items, func(it, parent *Item) {
		if !isDead[it] || (parent != nil && isDead[parent]) {
			return
		}
		path := ""
		if fs := it.allFiles(); len(fs) > 0 {
			path = j.RootRel(fs[0].FolderID, fs[0].File.Rel)
		}
		j.Report.Warn(scanfw.CodeProbeFailed, path, "%s %q was not added: the media worker could not read any of its files", it.Kind, it.Meta.Title)
	})
	return out
}

// Caps on what a probe result may carry into the database.
const (
	maxProbeStreams  = 64 // per stream type
	maxProbeChapters = 256
	maxProbeShortStr = 64  // codec names, languages, layouts
	maxProbeLongStr  = 512 // titles, the format's long name
	maxProbeTagKey   = 64
)

// sanitizeProbe bounds a worker's probe answer: the worker is trusted to
// parse files, not to be well-behaved. Negative numbers become 0, lists and
// strings are capped, strings made valid UTF-8.
func sanitizeProbe(r *worker.ProbeResult) {
	short := func(s *string) { *s = capString(*s, maxProbeShortStr) }
	long := func(s *string) { *s = capString(*s, maxProbeLongStr) }
	pos := func(n *int64) { *n = max(*n, 0) }
	posI := func(n *int) { *n = max(*n, 0) }
	short(&r.Container)
	long(&r.FormatLongName)
	pos(&r.DurationMS)
	pos(&r.Size)
	pos(&r.BitRate)
	r.Video = r.Video[:min(len(r.Video), maxProbeStreams)]
	r.Audio = r.Audio[:min(len(r.Audio), maxProbeStreams)]
	r.Subtitles = r.Subtitles[:min(len(r.Subtitles), maxProbeStreams)]
	r.Chapters = r.Chapters[:min(len(r.Chapters), maxProbeChapters)]
	for i := range r.Video {
		v := &r.Video[i]
		posI(&v.Index)
		for _, s := range []*string{&v.Codec, &v.Profile, &v.DisplayAspect, &v.PixFmt, &v.ColorPrimaries, &v.ColorTransfer,
			&v.ColorSpace, &v.HDR, &v.Language, &v.CodecTag} {
			short(s)
		}
		long(&v.Title)
		for _, n := range []*int{&v.Level, &v.Width, &v.Height, &v.BitDepth, &v.DVProfile, &v.DVLevel, &v.DVBLCompatID, &v.Rotation} {
			posI(n)
		}
		if v.FrameRate < 0 || v.FrameRate > 1e6 || v.FrameRate != v.FrameRate {
			v.FrameRate = 0
		}
		pos(&v.BitRate)
	}
	for i := range r.Audio {
		a := &r.Audio[i]
		posI(&a.Index)
		for _, s := range []*string{&a.Codec, &a.Profile, &a.ChannelLayout, &a.Language} {
			short(s)
		}
		long(&a.Title)
		posI(&a.Channels)
		posI(&a.SampleRate)
		pos(&a.BitRate)
	}
	for i := range r.Subtitles {
		s := &r.Subtitles[i]
		posI(&s.Index)
		short(&s.Codec)
		short(&s.Language)
		long(&s.Title)
	}
	for i := range r.Chapters {
		c := &r.Chapters[i]
		pos(&c.StartMS)
		pos(&c.EndMS)
		long(&c.Title)
	}
	if len(r.Tags) > 0 {
		keys := slices.Sorted(maps.Keys(r.Tags))
		tags := make(map[string]string, min(len(keys), worker.MaxTags))
		for _, k := range keys {
			if len(tags) == worker.MaxTags {
				break
			}
			ck := capString(k, maxProbeTagKey)
			if _, dup := tags[ck]; ck == "" || dup {
				continue
			}
			tags[ck] = capString(r.Tags[k], worker.MaxTagValueLen)
		}
		r.Tags = tags
	}
}

// capString makes s valid UTF-8 and cuts it to at most n bytes on a rune
// boundary.
func capString(s string, n int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// workerCode is the worker's machine code for a file error.
func workerCode(err error) string {
	var we *worker.Error
	if errors.As(err, &we) {
		return we.Code
	}
	return ""
}

// workerMessage is the worker's own message for a file error.
func workerMessage(err error) string {
	var we *worker.Error
	if errors.As(err, &we) {
		msg := we.Code
		if we.Message != "" {
			msg += ": " + we.Message
		}
		return capString(msg, 500)
	}
	return err.Error()
}

// refreshKeyframes rebuilds the keyframe indexes of unchanged files that
// were stored without byte counts (before migration 0004), which the probe
// step skips, so the copy variant's BANDWIDTH can be measured. A worker
// that cannot answer stops the pass, to be resumed by the next scan; a
// failed file is reported like a failed index of a probed file.
func (j *job) refreshKeyframes(ctx context.Context) error {
	stale, err := j.store().KeyframesWithoutBytes(ctx, j.Library.ID)
	if err != nil || len(stale) == 0 {
		return err
	}
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	work := make(chan library.StaleKeyframeIndex)
	var wg sync.WaitGroup
	for range min(j.deps.Concurrency, len(stale)) {
		j.Go(&wg, func() {
			for k := range work {
				fs := j.Folder(k.File.FolderID)
				if fs == nil {
					continue
				}
				err := j.buildKeyframes(pctx, fs, k.File, k.Stream)
				if err == nil {
					continue
				}
				if !worker.IsFileError(err) {
					cancel()
					return
				}
				j.Report.Warn(CodeKeyframesFailed, fs.ReportPath(k.File.RelPath),
					"the keyframe index could not be rebuilt; the first HLS play session builds it: %s", workerMessage(err))
			}
		})
	}
	for _, k := range stale {
		select {
		case work <- k:
		case <-pctx.Done():
		}
		if pctx.Err() != nil {
			break
		}
	}
	close(work)
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}
