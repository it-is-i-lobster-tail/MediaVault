package scan

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"

	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/metadata"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/naming"
)

// ClassifyShows plans the series of one library folder.
//
// Every top-level folder is a series. Below it, season folders ("Season 1",
// "Series 2", "S03", "Specials" = 0) set the season; episodes may also sit
// directly in the series folder. Other folders are transparent, except
// extras folders, whose videos become extras of the series or season.
//
// Numbering choices:
//   - A multi-episode file (S01E03-E04) is one episode item with
//     index_number..index_number_end, also when its NFO holds several
//     <episodedetails>; their titles are joined with " / ".
//   - Date-based episodes go in a season per year (season = year of the air
//     date), numbered by air-date order inside it; the air date is stored
//     as premiered. Reported once per series as info.
//   - Absolute-numbered episodes go in their season folder's season, else
//     season 1, with the absolute number as index. Reported as info.
//   - Low-confidence numbers are used but reported as ambiguous_episode;
//     videos without any number are reported as unparsed_episode and not
//     added.
//
// Identity: a series is keyed by its folder, a season by series and number,
// an episode by series, season and first episode number (or air date), never
// by file name, so renaming a file or adding a version keeps the item.
func ClassifyShows(root *scanfw.Dir, sc scanfw.Sidecars, rep scanfw.Reporter) []*Item {
	for _, f := range root.Of(classVideo) {
		rep.Warn(CodeLooseFile, f.Rel, "video in the root of a shows library; put it in a series folder")
	}
	var out []*Item
	seen := map[string]string{}
	for _, d := range root.Dirs {
		if n, ok := naming.ParseSeasonFolder(d.Name); ok {
			if vids := allVideos(d); len(vids) > 0 {
				rep.Warn(CodeLooseSeasonFolder, d.Rel, "season %d folder in the root of a shows library, with no series folder around it; %d videos not added: %s",
					n, len(vids), videoList(vids))
			}
			continue
		}
		for _, it := range classifySeries(d, sc, rep) {
			k := strings.ToLower(it.Meta.Title)
			if it.Meta.Year != nil {
				k += "\x00" + strconv.Itoa(*it.Meta.Year)
			}
			rel := strings.TrimPrefix(it.Key, "s:")
			if first, dup := seen[k]; dup {
				rep.Warn(CodeDuplicateSeries, rel, "same title and year as %q; kept as a separate series", first)
			} else {
				seen[k] = rel
			}
			out = append(out, it)
		}
	}
	return out
}

// allVideos lists the videos at or below d.
func allVideos(d *scanfw.Dir) []*scanfw.File {
	out := d.Of(classVideo)
	for _, c := range d.Dirs {
		out = append(out, allVideos(c)...)
	}
	return out
}

// videoList names up to ten videos for a report message.
func videoList(vids []*scanfw.File) string {
	var names []string
	for i, v := range vids {
		if i == 10 {
			names = append(names, fmt.Sprintf("and %d more", len(vids)-10))
			break
		}
		names = append(names, strconv.Quote(v.Rel))
	}
	return strings.Join(names, ", ")
}

type showWalk struct {
	sc     scanfw.Sidecars
	rep    scanfw.Reporter
	series *Item
	sdir   *scanfw.Dir
	names  []string // normalised names of the series (folder, NFO title)
	cands  []epCandidate
	nested []*scanfw.Dir
	eps    map[string]*Item // by key
	order  []string
	extras []*seasonExtra
	art    map[int][]*scanfw.File // season art candidates, by season
	dates  int
	abs    int
}

// epCandidate is a video below a series that should be an episode.
type epCandidate struct {
	d      *scanfw.Dir
	f      *scanfw.File
	season *int
}

type seasonExtra struct {
	season *int
	item   *Item
}

// classifySeries plans the series of folder d, followed by any series found
// nested in it. A series with nothing to add is left out.
func classifySeries(d *scanfw.Dir, sc scanfw.Sidecars, rep scanfw.Reporter) []*Item {
	sf := naming.ParseSeriesFolder(d.Name)
	it := &Item{Kind: library.ItemSeries, Key: "s:" + keyPath(d.Rel), NameOnly: true}
	if f := findFile(d, classNFO, "tvshow.nfo"); f != nil {
		if n, ok := readNFO(sc, f, rep); ok {
			switch n.Kind {
			case metadata.NFOShow, metadata.NFOURL:
				applyMeta(it, n.Items[0])
				it.NameOnly = n.Kind == metadata.NFOURL
			default:
				rep.Warn(CodeNFOInvalid, f.Rel, "expected a tvshow NFO, found %s", n.Kind)
			}
		}
	}
	title := strings.TrimSpace(sf.Title)
	if title == "" {
		title = strings.TrimSpace(d.Name)
	}
	if title == "" {
		title = "Untitled"
	}
	applyMeta(it, metadata.Item{Title: title, Year: sf.Year})
	applyNameIDs(it, sf.IDs)

	w := &showWalk{sc: sc, rep: rep, series: it, sdir: d, eps: map[string]*Item{}, art: map[int][]*scanfw.File{}}
	for _, n := range []string{sf.Title, it.Meta.Title} {
		if k := nameKey(n); k != "" {
			w.names = append(w.names, k)
		}
	}
	for _, img := range d.Of(classImage) {
		a, ok := naming.ParseArtwork("", img.Name)
		if !ok || a.ForBase != "" {
			continue
		}
		if a.Season != nil {
			if a.Kind == naming.ArtPoster {
				w.art[*a.Season] = append(w.art[*a.Season], img)
			}
			continue
		}
		it.addArt(artKind(a.Kind), img)
	}
	w.walk(d, nil, true)
	w.episodes()
	var out []*Item
	if len(w.eps) > 0 || len(w.extras) > 0 {
		w.build()
		if w.dates > 0 {
			rep.Info(CodeDateEpisodes, d.Rel, "%d date-based episodes: season is the air year, numbered by air date", w.dates)
		}
		if w.abs > 0 {
			rep.Info(CodeAbsoluteEpisodes, d.Rel, "%d absolute-numbered episodes: numbered by their absolute number", w.abs)
		}
		out = append(out, it)
	}
	for _, nd := range w.nested {
		out = append(out, classifySeries(nd, sc, rep)...)
	}
	return out
}

// nameKey folds a series name for comparison: letters and digits only,
// lower-cased.
func nameKey(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// walk visits a folder below the series with the season context so far.
func (w *showWalk) walk(d *scanfw.Dir, season *int, isSeries bool) {
	if !isSeries && season != nil {
		for _, img := range d.Of(classImage) {
			if a, ok := naming.ParseArtwork("", img.Name); ok && a.ForBase == "" && a.Season == nil && a.Kind == naming.ArtPoster {
				w.art[*season] = append(w.art[*season], img)
			}
		}
	}
	for _, f := range d.Of(classVideo) {
		w.cands = append(w.cands, epCandidate{d: d, f: f, season: season})
	}
	for _, sub := range d.Dirs {
		if n, ok := naming.ParseSeasonFolder(sub.Name); ok {
			w.walk(sub, intp(n), false)
			continue
		}
		if kind, ok := naming.ExtraFolderKind(sub.Name); ok {
			w.extrasDir(sub, season, kind)
			continue
		}
		if isSubsName(sub.Name) {
			reportVideosIn(w.rep, sub, CodeUnexpectedVideo, "video in a subtitles folder; not added")
			continue
		}
		if w.isNestedSeries(sub) {
			w.rep.Warn(CodeNestedSeries, sub.Rel, "folder inside the series %q looks like a series of its own; classified as a separate series", w.series.Meta.Title)
			w.nested = append(w.nested, sub)
			continue
		}
		w.walk(sub, season, false)
	}
}

// isNestedSeries reports whether a plain subfolder of a series is a series
// of its own: it has a tvshow.nfo, or it has season folders or episodes and
// every series name its episodes carry differs from this series' name.
func (w *showWalk) isNestedSeries(d *scanfw.Dir) bool {
	if findFile(d, classNFO, "tvshow.nfo") != nil {
		return true
	}
	vids := d.Of(classVideo)
	seasons := false
	for _, c := range d.Dirs {
		if _, ok := naming.ParseSeasonFolder(c.Name); ok {
			seasons = true
			vids = append(vids, c.Of(classVideo)...)
		}
	}
	if !seasons && len(vids) == 0 {
		return false
	}
	named := 0
	for _, f := range vids {
		ep := naming.ParseEpisode(f.Name, naming.EpisodeHints{})
		k := nameKey(ep.SeriesName)
		if !ep.OK() || k == "" {
			continue
		}
		for _, n := range w.names {
			if k == n {
				return false
			}
		}
		named++
	}
	return named > 0
}

func (w *showWalk) extrasDir(d *scanfw.Dir, season *int, kind naming.ExtraKind) {
	videos := d.Of(classVideo)
	for _, f := range videos {
		m := naming.ParseMovieFile(f.Rel)
		title := strings.TrimSpace(m.Title)
		if title == "" {
			title = fileTitle(f)
		}
		x := &Item{Kind: library.ItemExtra, Key: w.series.Key + "/x:" + keyPath(f.Rel), NameOnly: true}
		x.Meta.Title = title
		x.Meta.ExtraKind = extraKind(kind)
		x.Files = []*PlannedFile{{Original: scanfw.Original{File: f}, Subtitles: subtitlesFor(f, videos, d)}}
		w.extras = append(w.extras, &seasonExtra{season: season, item: x})
	}
	for _, sub := range d.Dirs {
		w.extrasDir(sub, season, kind)
	}
}

func (w *showWalk) rel(f *scanfw.File) string { return strings.TrimPrefix(f.Rel, w.sdir.Rel+"/") }

// episodes turns the candidates into episodes. A series whose names are
// mostly air dates is parsed as date-based, so compact dates (20230115)
// count too.
func (w *showWalk) episodes() {
	dated, parsed := 0, 0
	for _, c := range w.cands {
		ep := naming.ParseEpisode(w.rel(c.f), naming.EpisodeHints{Season: c.season})
		if ep.OK() {
			parsed++
			if ep.Form == naming.FormDate {
				dated++
			}
		}
	}
	dateBased := dated > 0 && dated*2 > parsed
	for _, c := range w.cands {
		w.episode(c.d, c.f, c.season, dateBased)
	}
}

func (w *showWalk) episode(d *scanfw.Dir, f *scanfw.File, season *int, dateBased bool) {
	ep := naming.ParseEpisode(w.rel(f), naming.EpisodeHints{Season: season, DateBased: dateBased})

	// The episode's own NFO overrides numbering and metadata, and rescues a
	// name without an episode marker.
	var nfoItems []metadata.Item
	if nf := findFile(d, classNFO, lowerName(fileBase(f)+".nfo")); nf != nil {
		if n, ok := readNFO(w.sc, nf, w.rep); ok {
			if n.Kind == metadata.NFOEpisode {
				nfoItems = n.Items
			} else {
				w.rep.Warn(CodeNFOInvalid, nf.Rel, "expected an episode NFO, found %s", n.Kind)
			}
		}
	}
	nfoNumbered := len(nfoItems) > 0 && nfoItems[0].Season != nil && nfoItems[0].Episode != nil
	if !ep.OK() && !nfoNumbered {
		w.rep.Warn(CodeUnparsedEpisode, f.Rel, "no episode number in the file name; not added")
		return
	}
	var sn, idx int
	var idxEnd *int
	var key, airDate string
	switch {
	case !ep.OK():
		// Numbered by its NFO alone (below).
	case ep.Form == naming.FormDate:
		airDate = ep.AirDate
		sn, _ = strconv.Atoi(airDate[:4])
		key = "date:" + airDate
		w.dates++
	case ep.Form == naming.FormAbsolute:
		sn = 1
		if season != nil {
			sn = *season
		}
		if ep.Absolute != nil {
			idx = *ep.Absolute
		} else if ep.Episode != nil {
			idx = *ep.Episode
		}
		w.abs++
	default:
		switch {
		case ep.Special:
			sn = 0
		case ep.Season != nil:
			sn = *ep.Season
		case season != nil:
			sn = *season
		default:
			sn = 1
		}
		if ep.Episode != nil {
			idx = *ep.Episode
		}
		idxEnd = ep.EndEpisode
	}
	switch {
	case !ep.OK():
	case ep.Special:
		w.rep.Info(CodeSpecialEpisode, f.Rel, "special (OVA, OAD, SP, ...) filed under Specials as episode %d", idx)
	case ep.Confidence == naming.ConfidenceLow:
		w.rep.Warn(CodeAmbiguousEpisode, f.Rel, "episode number read with low confidence as season %d episode %d", sn, idx)
	}

	if nfoNumbered && airDate == "" {
		first := nfoItems[0]
		sn, idx = *first.Season, *first.Episode
		idxEnd = nil
		last := idx
		for _, ni := range nfoItems[1:] {
			if ni.Episode != nil && *ni.Episode > last {
				last = *ni.Episode
			}
		}
		if last > idx {
			idxEnd = intp(last)
		}
	}
	if key == "" {
		key = fmt.Sprintf("s%d/e%d", sn, idx)
	}
	key = w.series.Key + "/" + key

	it := w.eps[key]
	if it == nil {
		it = &Item{Kind: library.ItemEpisode, Key: key, NameOnly: len(nfoItems) == 0}
		it.Meta.SeasonNumber = intp(sn)
		if airDate == "" {
			it.Meta.IndexNumber = intp(idx)
			it.Meta.IndexNumberEnd = idxEnd
		}
		switch len(nfoItems) {
		case 0:
		case 1:
			applyMeta(it, nfoItems[0])
		default:
			var titles, plots []string
			for _, ni := range nfoItems {
				if strings.TrimSpace(ni.Title) != "" {
					titles = append(titles, ni.Title)
				}
				if ni.Overview != "" {
					plots = append(plots, ni.Overview)
				}
			}
			it.Meta.Title = strings.Join(titles, " / ")
			it.Meta.Overview = strings.Join(plots, "\n\n")
			applyMeta(it, nfoItems[0])
		}
		it.Meta.Premiered = firstNonEmpty(it.Meta.Premiered, airDate)
		title := strings.TrimSpace(ep.Title)
		if title == "" {
			switch {
			case airDate != "":
				title = airDate
			case idxEnd != nil:
				title = fmt.Sprintf("Episodes %d-%d", idx, *idxEnd)
			default:
				title = fmt.Sprintf("Episode %d", idx)
			}
		}
		applyMeta(it, metadata.Item{Title: title})
		w.eps[key] = it
		w.order = append(w.order, key)
	} else {
		for _, o := range it.Files {
			if o.Version == ep.Version && o.Part == ep.Part {
				w.rep.Info(CodeDuplicateEpisode, f.Rel, "the same episode as %q (season %d, episode %d); kept as another version of it", o.File.Rel, sn, idx)
				break
			}
		}
	}
	it.Files = append(it.Files, &PlannedFile{Original: scanfw.Original{File: f}, Version: ep.Version, Part: ep.Part, Subtitles: subtitlesFor(f, d.Of(classVideo), withSubs(d)...)})
	for _, img := range d.Of(classImage) {
		if a, ok := naming.ParseArtwork(fileBase(f), img.Name); ok && a.ForBase != "" && a.Kind == naming.ArtThumb {
			it.addArt(string(naming.ArtThumb), img)
		}
	}
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// build arranges the episodes into seasons under the series.
func (w *showWalk) build() {
	seasons := map[int]*Item{}
	var numbers []int
	season := func(n int) *Item {
		if s := seasons[n]; s != nil {
			return s
		}
		s := &Item{Kind: library.ItemSeason, Key: w.series.Key + "/season:" + strconv.Itoa(n), NameOnly: true}
		s.Meta.Title = "Season " + strconv.Itoa(n)
		if n == 0 {
			s.Meta.Title = "Specials"
		}
		s.Meta.IndexNumber = intp(n)
		s.Meta.SeasonNumber = intp(n)
		for _, img := range w.art[n] {
			s.addArt(string(naming.ArtPoster), img)
		}
		seasons[n] = s
		numbers = append(numbers, n)
		return s
	}
	for _, k := range w.order {
		ep := w.eps[k]
		distinctVersions(ep.Files)
		s := season(*ep.Meta.SeasonNumber)
		s.Children = append(s.Children, ep)
	}
	sort.Ints(numbers)
	for _, n := range numbers {
		s := seasons[n]
		// Date-based episodes are numbered by air date within their season.
		var dated []*Item
		for _, ep := range s.Children {
			if ep.Meta.IndexNumber == nil {
				dated = append(dated, ep)
			}
		}
		sort.SliceStable(dated, func(i, j int) bool { return dated[i].Meta.Premiered < dated[j].Meta.Premiered })
		for i, ep := range dated {
			ep.Meta.IndexNumber = intp(i + 1)
		}
		sort.SliceStable(s.Children, func(i, j int) bool { return *s.Children[i].Meta.IndexNumber < *s.Children[j].Meta.IndexNumber })
		w.series.Children = append(w.series.Children, s)
	}
	for _, x := range w.extras {
		parent := w.series
		if x.season != nil && seasons[*x.season] != nil {
			parent = seasons[*x.season]
		}
		parent.Children = append(parent.Children, x.item)
	}
}
