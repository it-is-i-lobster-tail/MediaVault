package scan

import (
	"errors"
	"fmt"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/metadata"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/naming"
)

// Item is one planned item: what a classifier concluded from a folder tree.
// Kind, Key and the metadata columns map onto library.ItemInput; parent
// linkage is the tree itself (Children).
type Item struct {
	Kind string
	Key  string // scan_key
	Meta library.ItemInput
	// Genres, Studios and Credits replace the item's lists when non-nil.
	Genres  []string
	Studios []string
	Credits []library.CreditInput
	// NameOnly says the metadata came from file and folder names only, so
	// embedded container tags may improve it after the probe.
	NameOnly bool
	Files    []*PlannedFile
	Art      []ArtCandidate
	Children []*Item

	id      string            // set by the applier
	input   library.ItemInput // what the applier wrote, linkage included
	created bool              // the applier created it in this scan
}

// PlannedFile is a media file of an item: one version, or one part of one.
type PlannedFile struct {
	File      *File
	FolderID  string // set by the service after classification
	Version   string
	Part      int
	Subtitles []library.SubtitleInput

	// Set by the applier.
	mediaID  string
	known    *library.KnownFile // the recorded row this file matched, if any
	moved    bool               // matched by file key at another path
	held     bool               // unchanged since a failed probe and not in the library: kept out
	prevItem string             // item the file belonged to before this scan
	failed   bool               // its probe failed (in this scan, or unchanged since)
}

// ArtCandidate is a local image for an item; the first candidate of a kind
// wins.
type ArtCandidate struct {
	Kind     string // poster | backdrop | thumb | logo
	File     *File
	FolderID string
}

// walk visits an item tree depth first, parents before children.
func walkItems(items []*Item, fn func(it, parent *Item)) {
	var rec func(it, parent *Item)
	rec = func(it, parent *Item) {
		fn(it, parent)
		for _, c := range it.Children {
			rec(c, it)
		}
	}
	for _, it := range items {
		rec(it, nil)
	}
}

// allFiles lists the files of an item and its descendants.
func (it *Item) allFiles() []*PlannedFile {
	var out []*PlannedFile
	walkItems([]*Item{it}, func(c, _ *Item) { out = append(out, c.Files...) })
	return out
}

// mergeItems merges top-level item lists from several library folders:
// items with the same kind and key become one, their files and children
// combined; the first item's metadata wins. Version labels are made unique
// again afterwards, since two folders may hold files of the same name.
func mergeItems(lists ...[]*Item) []*Item {
	out := mergeLists(lists...)
	walkItems(out, func(it, _ *Item) { distinctVersions(it.Files) })
	return out
}

func mergeLists(lists ...[]*Item) []*Item {
	var out []*Item
	byKey := map[string]*Item{}
	for _, l := range lists {
		for _, it := range l {
			k := it.Kind + "\x00" + it.Key
			if have, ok := byKey[k]; ok {
				have.Files = append(have.Files, it.Files...)
				have.Art = append(have.Art, it.Art...)
				have.Children = mergeLists(have.Children, it.Children)
				continue
			}
			byKey[k] = it
			out = append(out, it)
		}
	}
	return out
}

// applyMeta fills an item's columns from a metadata item; fields already set
// stay (callers layer sources from most to least trusted).
func applyMeta(it *Item, m metadata.Item) {
	in := &it.Meta
	fill := func(d *string, s string) {
		if strings.TrimSpace(*d) == "" {
			*d = s
		}
	}
	fill(&in.Title, strings.TrimSpace(m.Title))
	fill(&in.OriginalTitle, m.OriginalTitle)
	fill(&in.SortTitle, m.SortTitle)
	fill(&in.Overview, m.Overview)
	fill(&in.Tagline, m.Tagline)
	fill(&in.Premiered, m.Premiered)
	fill(&in.Ended, m.Ended)
	fill(&in.OfficialRating, m.OfficialRating)
	if in.Year == nil && m.Year > 0 {
		in.Year = intp(m.Year)
	}
	if in.CommunityRating == nil && m.CommunityRating > 0 {
		r := m.CommunityRating
		in.CommunityRating = &r
	}
	for k, v := range m.IDs {
		if v == "" {
			continue
		}
		if in.ExternalIDs == nil {
			in.ExternalIDs = map[string]string{}
		}
		if in.ExternalIDs[k] == "" {
			in.ExternalIDs[k] = v
		}
	}
	if it.Genres == nil && len(m.Genres) > 0 {
		it.Genres = append([]string(nil), m.Genres...)
	}
	if it.Studios == nil && len(m.Studios) > 0 {
		it.Studios = append([]string(nil), m.Studios...)
	}
	if it.Credits == nil && len(m.People) > 0 {
		for i, p := range m.People {
			it.Credits = append(it.Credits, library.CreditInput{Name: p.Name, Role: string(p.Role), Character: p.Character, Position: i})
		}
	}
}

// applyNameIDs adds provider ids found in names.
func applyNameIDs(it *Item, ids naming.IDs) {
	applyMeta(it, metadata.Item{IDs: ids})
}

func intp(n int) *int { return &n }

// reporter receives scan report entries; paths are folder-relative.
type reporter interface {
	Info(code, rel, format string, args ...any)
	Warn(code, rel, format string, args ...any)
	Error(code, rel, format string, args ...any)
}

// readNFO reads and parses an NFO sidecar, reporting problems. ok is false
// when the file cannot be used.
func readNFO(sc Sidecars, f *File, rep reporter) (*metadata.NFO, bool) {
	if sc == nil {
		return nil, false
	}
	b, err := sc.Read(f.Rel, metadata.MaxNFOSize)
	if err != nil {
		rep.Warn(CodeNFOInvalid, f.Rel, "cannot read NFO: %s", sidecarErr(err))
		return nil, false
	}
	n, err := metadata.ParseNFOBytes(b)
	if err != nil {
		rep.Warn(CodeNFOInvalid, f.Rel, "cannot use NFO: %s", sidecarErr(err))
		return nil, false
	}
	if len(n.Warnings) > 0 {
		rep.Info(CodeNFOWarning, f.Rel, "%s", strings.Join(n.Warnings[:min(len(n.Warnings), 5)], "; "))
	}
	if len(n.Items) == 0 {
		return nil, false
	}
	return n, true
}

// readInfoJSON reads and parses a yt-dlp info.json sidecar.
func readInfoJSON(sc Sidecars, f *File, rep reporter) (*metadata.InfoJSON, bool) {
	if sc == nil {
		return nil, false
	}
	b, err := sc.Read(f.Rel, metadata.MaxInfoJSONSize)
	if err != nil {
		rep.Warn(CodeInfoJSONInvalid, f.Rel, "cannot read info.json: %s", sidecarErr(err))
		return nil, false
	}
	ij, err := metadata.ParseInfoJSON(strings.NewReader(string(b)))
	if err != nil {
		rep.Warn(CodeInfoJSONInvalid, f.Rel, "cannot use info.json: %s", sidecarErr(err))
		return nil, false
	}
	return ij, true
}

// sidecarErr is a short, path-free description of a sidecar error.
func sidecarErr(err error) string {
	switch {
	case errors.Is(err, errSidecarTooLarge), errors.Is(err, metadata.ErrTooLarge):
		return "file exceeds the size cap"
	case errors.Is(err, metadata.ErrNoMetadata):
		return "no usable metadata"
	}
	msg := err.Error()
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return msg
}

// subtitleFormats are the external subtitle formats the schema knows.
var subtitleFormats = map[string]bool{"srt": true, "ass": true, "ssa": true, "vtt": true, "sub": true, "sup": true}

// subtitlesFor finds external subtitles for a video among the files of dirs.
// siblings are the other videos the subtitles could belong to (the videos of
// the video's folder): a subtitle goes only to the video whose name matches
// it most strongly, so "Movie.2.en.srt" belongs to "Movie.2", not "Movie".
func subtitlesFor(video *File, siblings []*File, dirs ...*Dir) []library.SubtitleInput {
	base := video.Base()
	var out []library.SubtitleInput
	for _, d := range dirs {
		if d == nil {
			continue
		}
	subs:
		for _, f := range d.files(naming.ClassSubtitle) {
			_, ext := naming.SplitExt(f.Name)
			if !subtitleFormats[ext] {
				continue
			}
			s, strength, ok := naming.MatchSubtitle(base, f.Name)
			if !ok {
				continue
			}
			for _, o := range siblings {
				if o == video {
					continue
				}
				if _, st, ok := naming.MatchSubtitle(o.Base(), f.Name); ok && st > strength {
					continue subs
				}
			}
			out = append(out, library.SubtitleInput{RelPath: f.Rel, Format: ext, Language: s.Language, Title: s.Title, Forced: s.Forced, SDH: s.SDH, Default: s.Default})
		}
	}
	return out
}

// isSubsName reports whether a folder name is a subtitles folder.
func isSubsName(name string) bool {
	switch strings.ToLower(name) {
	case "subs", "subtitles", "sub":
		return true
	}
	return false
}

// subsDirs returns the "Subs", "Sub" or "Subtitles" children of d.
func subsDirs(d *Dir) []*Dir {
	var out []*Dir
	for _, c := range d.Dirs {
		if isSubsName(c.Name) {
			out = append(out, c)
		}
	}
	return out
}

// withSubs is d followed by its subtitles folders.
func withSubs(d *Dir) []*Dir { return append([]*Dir{d}, subsDirs(d)...) }

// reportVideosIn reports every video at or below d with code; d is a folder
// whose videos the classifier does not add.
func reportVideosIn(rep reporter, d *Dir, code, format string) {
	for _, f := range d.files(naming.ClassVideo) {
		rep.Warn(code, f.Rel, "%s", format)
	}
	for _, c := range d.Dirs {
		reportVideosIn(rep, c, code, format)
	}
}

// addArt appends a local art candidate unless one of the kind is present.
func (it *Item) addArt(kind string, f *File) {
	for _, a := range it.Art {
		if a.Kind == kind {
			return
		}
	}
	it.Art = append(it.Art, ArtCandidate{Kind: kind, File: f})
}

// artKind maps naming's artwork kinds onto the schema's.
func artKind(k naming.ArtworkKind) string { return string(k) }

// extraTitle names an extra found by its suffix ("Movie-trailer.mkv").
func extraTitle(kind naming.ExtraKind, n int) string {
	t := map[naming.ExtraKind]string{
		naming.ExtraTrailer: "Trailer", naming.ExtraBehindTheScenes: "Behind the Scenes",
		naming.ExtraDeletedScene: "Deleted Scene", naming.ExtraFeaturette: "Featurette",
		naming.ExtraInterview: "Interview", naming.ExtraScene: "Scene", naming.ExtraShort: "Short",
	}[kind]
	if t == "" {
		t = "Extra"
	}
	if n > 1 {
		t = fmt.Sprintf("%s %d", t, n)
	}
	return t
}

// extraKind maps naming's extra kinds onto the schema's.
func extraKind(k naming.ExtraKind) string {
	if k == naming.ExtraNone {
		return string(naming.ExtraOther)
	}
	return string(k)
}

// distinctVersions makes the version names of an item's files unique where
// two files would otherwise be the same version and part: the later file
// falls back to its base name, then its full name, then its name with a
// counter. Files come in a stable order, so the labels are stable too.
func distinctVersions(files []*PlannedFile) {
	seen := map[string]bool{}
	key := func(v string, p int) string { return fmt.Sprintf("%s\x00%d", v, p) }
	for _, f := range files {
		if k := key(f.Version, f.Part); !seen[k] {
			seen[k] = true
			continue
		}
		label := ""
		for _, c := range []string{f.File.Base(), f.File.Name} {
			if !seen[key(c, f.Part)] {
				label = c
				break
			}
		}
		for n := 2; label == ""; n++ {
			if c := fmt.Sprintf("%s (%d)", f.File.Name, n); !seen[key(c, f.Part)] {
				label = c
			}
		}
		f.Version = label
		seen[key(label, f.Part)] = true
	}
}

// fileTitle is a title for a file whose name gave none: its base name, else
// its whole name. Never blank (the store refuses blank titles).
func fileTitle(f *File) string {
	if t := strings.TrimSpace(f.Base()); t != "" {
		return t
	}
	if t := strings.TrimSpace(f.Name); t != "" {
		return t
	}
	return "Untitled"
}
