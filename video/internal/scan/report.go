package scan

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// Scan report codes. They are stable: clients and tests match on them.
//
// Report paths have one form everywhere: "<media root>:<path>", where path
// is relative to the media root, slash-separated, exactly as the library
// folder (root, path) and the file's rel_path are stored ("films:Heat
// (1995)/Heat (1995).mkv"; "films:." for the media root itself). An entry
// about the library as a whole (report_truncated) has an empty path.
const (
	// CodeUnparsedEpisode: a video in a shows library has no episode
	// number the scanner could read; it was not added.
	CodeUnparsedEpisode = "unparsed_episode"
	// CodeAmbiguousEpisode: an episode number was read with low
	// confidence (a bare number, "Episode 5" without a season).
	CodeAmbiguousEpisode = "ambiguous_episode"
	// CodeSpecialEpisode: an OVA, OAD, SP, NCOP, ... was filed under
	// season 0 (Specials). Info.
	CodeSpecialEpisode = "special_episode"
	// CodeDuplicateEpisode: two files claim the same episode of one series;
	// they were kept as two versions of it. Info; the message names the
	// other file.
	CodeDuplicateEpisode = "duplicate_episode"
	// CodeDateEpisodes: date-based episodes were put in a season per year,
	// numbered by air date.
	CodeDateEpisodes = "date_based_episodes"
	// CodeAbsoluteEpisodes: absolute-numbered episodes were put in season 1
	// (or their season folder) with the absolute number as index.
	CodeAbsoluteEpisodes = "absolute_episodes"
	// CodeDuplicateSeries: two series folders resolve to the same title and
	// year; both were kept as separate series.
	CodeDuplicateSeries = "duplicate_series"
	// CodeNestedSeries: a folder inside a series looks like a series of its
	// own (tvshow.nfo, or season folders and episodes of another name); it
	// was classified as its own series, keyed by its path. Warning.
	CodeNestedSeries = "nested_series"
	// CodeLooseSeasonFolder: a season folder sits directly in the root of a
	// shows library, with no series folder around it; nothing was added.
	CodeLooseSeasonFolder = "loose_season_folder"
	// CodeOrphanExtra: an extra (by suffix, "X-trailer.mkv", or in an
	// extras folder) has no movie to belong to; it was not added.
	CodeOrphanExtra = "orphan_extra"
	// CodeUnexpectedVideo: a video inside a Subs/Sub/Subtitles folder; it
	// was not added.
	CodeUnexpectedVideo = "unexpected_video"
	// CodeProbeFailed: the media worker could not read the file. A file of
	// an item that existed before the scan stays attached (the version is
	// unplayable); a new item none of whose files can be read is not added.
	// The file is probed again when it changes, or on every scan when the
	// error was a timeout.
	CodeProbeFailed = "probe_failed"
	// CodeProbeTooLarge: the worker's probe answer was over the library's
	// size cap; only its format-level fields were stored.
	CodeProbeTooLarge = "probe_too_large"
	// CodeKeyframesFailed: the keyframe index of the file's video could not
	// be built or stored. The file is playable; its first HLS play session
	// builds the index (and may wait for it).
	CodeKeyframesFailed = "keyframes_failed"
	// CodeNFOInvalid: an NFO file could not be used.
	CodeNFOInvalid = "nfo_invalid"
	// CodeNFOWarning: an NFO file was used but had problems.
	CodeNFOWarning = "nfo_warning"
	// CodeInfoJSONInvalid: a yt-dlp .info.json file could not be used.
	CodeInfoJSONInvalid = "infojson_invalid"
	// CodeSkippedIgnoredDir: a folder holding a .ignore or .nomedia marker,
	// or a NAS/OS junk folder (@eaDir, #recycle, ...), was skipped with
	// everything below it.
	CodeSkippedIgnoredDir = "skipped_ignored_dir"
	// CodeSampleSkipped: a sample file or folder was skipped.
	CodeSampleSkipped = "sample_skipped"
	// CodeEmptyOrCorruptFile: a media file is empty (0 bytes) and was skipped.
	CodeEmptyOrCorruptFile = "empty_or_corrupt_file"
	// CodeLooseFile: a video sits where the library kind expects folders
	// (the root of a shows or YouTube library); it was not added.
	CodeLooseFile = "loose_file"
	// CodeInvalidName: a file or folder name is not valid UTF-8, so it
	// cannot be named to the media worker; it was skipped. Warning.
	CodeInvalidName = "invalid_name"
	// CodeSymlinkSkipped: a symbolic link to a directory was not followed,
	// or a link that leaves the media root was refused.
	CodeSymlinkSkipped = "symlink_skipped"
	// CodeTooDeep: a folder is nested deeper than the scanner descends.
	CodeTooDeep = "too_deep"
	// CodeDirTruncated: a folder holds more entries than the scanner reads.
	// Error; nothing recorded below it is marked missing in this scan.
	CodeDirTruncated = "dir_truncated"
	// CodePathTooLong: a path could not be opened because it is too long.
	// Error; nothing recorded below it is marked missing in this scan.
	CodePathTooLong = "path_too_long"
	// CodeDirUnreadable: a folder could not be (fully) listed: permissions,
	// I/O error. Error; nothing recorded below it is marked missing.
	CodeDirUnreadable = "dir_unreadable"
	// CodeUnreadable: a file could not be read (permissions, I/O).
	CodeUnreadable = "unreadable"
	// CodeFolderUnavailable: a library folder could not be opened, or it
	// held recorded files and now holds no video at all (an unmounted
	// share looks like that). Error; its files were left as they were.
	CodeFolderUnavailable = "folder_unavailable"
	// CodeMassMissing: at least 90% of a folder's recorded files (and at
	// least 20) vanished at once. Error, repeated every scan; they are
	// marked missing but not deleted until they return or a scan is forced.
	CodeMassMissing = "mass_missing"
	// CodeMissingGrace: a file missing since an earlier scan was kept by a
	// scan nobody asked for (trigger watch or schedule) because it has not
	// been missing for MEDIAVAULT_VIDEO_SCAN_MISSING_GRACE yet. Info; a manual scan
	// deletes it.
	CodeMissingGrace = "missing_grace"
	// CodeArtworkFailed: the worker could not make an image from a source,
	// or what it returned was not acceptable; nothing was written.
	CodeArtworkFailed = "artwork_failed"
	// CodeTruncated: the report hit its cap for one severity; later entries
	// of that severity were dropped (one marker per severity).
	CodeTruncated = "report_truncated"
)

// Severities.
const (
	sevInfo    = "info"
	sevWarning = "warning"
	sevError   = "error"
)

// maxReportEntries caps one scan's report so a hostile or huge library
// cannot flood the table. It is reserved by severity, so a flood of infos
// or warnings never pushes out an error.
const (
	maxReportEntries  = maxReportInfos + maxReportWarnings + maxReportErrors
	maxReportInfos    = 2000
	maxReportWarnings = 2000
	maxReportErrors   = 1000
	// reportLateShare is the fraction (1/n) of each severity's budget kept
	// for the probe and artwork phases, so their entries still land after
	// the walk and classification produced a flood.
	reportLateShare = 5
)

// reportCap is the budget of a severity, before (late false) or during
// (late true) the probe and artwork phases.
func reportCap(sev string, late bool) int {
	n := map[string]int{sevInfo: maxReportInfos, sevWarning: maxReportWarnings, sevError: maxReportErrors}[sev]
	if !late {
		n -= n / reportLateShare
	}
	return n
}

// Report collects scan report entries. Safe for concurrent use.
type Report struct {
	mu      sync.Mutex
	entries []library.ScanEntry
	count   map[string]int
	cut     map[string]bool
	late    bool
}

func (r *Report) add(sev, code, rel, format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.count == nil {
		r.count, r.cut = map[string]int{}, map[string]bool{}
	}
	if limit := reportCap(sev, r.late); r.count[sev] >= limit {
		if !r.cut[sev] {
			r.cut[sev] = true
			r.entries = append(r.entries, library.ScanEntry{Severity: sev, Code: CodeTruncated,
				Message: fmt.Sprintf("more than %d %s entries; the rest were dropped", limit, sev)})
		}
		return
	}
	r.count[sev]++
	msg := strings.ToValidUTF8(fmt.Sprintf(format, args...), "\uFFFD")
	if len(msg) > 2000 {
		msg = strings.ToValidUTF8(msg[:2000], "")
	}
	r.entries = append(r.entries, library.ScanEntry{Severity: sev, Code: code, RelPath: strings.ToValidUTF8(rel, "\uFFFD"), Message: msg})
}

// lateEntries opens the reserve of the probe and artwork phases.
func (r *Report) lateEntries() {
	r.mu.Lock()
	r.late = true
	r.mu.Unlock()
}

// Info, Warn and Error add an entry.
func (r *Report) Info(code, rel, format string, args ...any) {
	r.add(sevInfo, code, rel, format, args...)
}

// Warn adds a warning entry.
func (r *Report) Warn(code, rel, format string, args ...any) {
	r.add(sevWarning, code, rel, format, args...)
}

// Error adds an error entry.
func (r *Report) Error(code, rel, format string, args ...any) {
	r.add(sevError, code, rel, format, args...)
}

// take returns and clears the buffered entries.
func (r *Report) take() []library.ScanEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.entries
	r.entries = nil
	return out
}

// Entries returns the buffered entries without clearing them (for tests).
func (r *Report) Entries() []library.ScanEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]library.ScanEntry(nil), r.entries...)
}

// prefixed returns a view of r for one library folder that turns
// folder-relative paths into the report form "<root>:<path>".
func (r *Report) prefixed(root, folderPath string) *folderReport {
	return &folderReport{r: r, root: root, prefix: folderPath}
}

// folderReport is a Report for one library folder.
type folderReport struct {
	r      *Report
	root   string
	prefix string
}

func (f *folderReport) rel(rel string) string { return reportPath(f.root, f.prefix, rel) }

// reportPath is the report form of a folder-relative path: the media root
// name, a colon, and the root-relative path ("." for the root itself).
func reportPath(root, folder, rel string) string {
	p := rel
	if rel == "." {
		rel = ""
	}
	switch {
	case folder != "" && folder != "." && rel == "":
		p = folder
	case folder != "" && folder != ".":
		p = folder + "/" + rel
	case rel == "":
		p = "."
	}
	return root + ":" + p
}

func (f *folderReport) Info(code, rel, format string, args ...any) {
	f.r.Info(code, f.rel(rel), format, args...)
}

func (f *folderReport) Warn(code, rel, format string, args ...any) {
	f.r.Warn(code, f.rel(rel), format, args...)
}

func (f *folderReport) Error(code, rel, format string, args ...any) {
	f.r.Error(code, f.rel(rel), format, args...)
}

// flush writes buffered entries to the store.
func (r *Report) flush(ctx context.Context, st *library.Store, scanID string) error {
	e := r.take()
	if len(e) == 0 {
		return nil
	}
	return st.AddScanEntries(ctx, scanID, e)
}
