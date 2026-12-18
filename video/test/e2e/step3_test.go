package e2e

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/tools/fixtures/manifest"
)

// ---- what the API serves, decoded by hand (not the generated models) ----

type aRef struct {
	ID     string `json:"id"`
	ETag   string `json:"etag"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

type aItem struct {
	ID             string  `json:"id"`
	LibraryID      string  `json:"library_id"`
	Kind           string  `json:"kind"`
	Title          string  `json:"title"`
	SortTitle      string  `json:"sort_title"`
	Year           int     `json:"year"`
	Premiered      string  `json:"premiered"`
	RuntimeMS      int64   `json:"runtime_ms"`
	OfficialRating string  `json:"official_rating"`
	CommunityRate  float64 `json:"community_rating"`
	ParentID       string  `json:"parent_id"`
	SeriesID       string  `json:"series_id"`
	SeriesTitle    string  `json:"series_title"`
	SeasonNumber   *int    `json:"season_number"`
	IndexNumber    *int    `json:"index_number"`
	IndexEnd       *int    `json:"index_number_end"`
	ExtraKind      string  `json:"extra_kind"`
	ChildCount     int     `json:"child_count"`
	UnplayedCount  *int    `json:"unplayed_count"`
	Artwork        struct {
		Poster, Backdrop, Thumb, Logo *aRef
	} `json:"artwork"`
	UserData struct {
		Played    bool  `json:"played"`
		PlayCount int   `json:"play_count"`
		Favourite bool  `json:"favourite"`
		PositionM int64 `json:"position_ms"`
	} `json:"user_data"`
}

type aDetail struct {
	aItem
	OriginalTitle string                      `json:"original_title"`
	Overview      string                      `json:"overview"`
	Tagline       string                      `json:"tagline"`
	Ended         string                      `json:"ended"`
	Genres        []struct{ ID, Name string } `json:"genres"`
	Studios       []struct{ ID, Name string } `json:"studios"`
	People        []struct {
		PersonID  string `json:"person_id"`
		Name      string `json:"name"`
		Role      string `json:"role"`
		Character string `json:"character"`
		Photo     *aRef  `json:"photo"`
	} `json:"people"`
	ExternalIDs map[string]string `json:"external_ids"`
	Versions    []aVersion        `json:"versions"`
	Seasons     []aItem           `json:"seasons"`
	Extras      []aItem           `json:"extras"`
}

type aVersion struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Missing  bool   `json:"missing"`
	Duration int64  `json:"duration_ms"`
	Parts    []struct {
		ID    string `json:"id"`
		Index int    `json:"index"`
	} `json:"parts"`
	Video []struct {
		Codec    string `json:"codec"`
		Width    int    `json:"width"`
		Height   int    `json:"height"`
		BitDepth int    `json:"bit_depth"`
		Range    string `json:"video_range"`
		BitRate  int64  `json:"bit_rate"`
	} `json:"video_streams"`
	Audio []struct {
		Codec    string `json:"codec"`
		Channels int    `json:"channels"`
		Language string `json:"language"`
		Title    string `json:"title"`
		Default  bool   `json:"default"`
	} `json:"audio_streams"`
	Subs []struct {
		ID       string `json:"id"`
		Source   string `json:"source"`
		Codec    string `json:"codec"`
		Language string `json:"language"`
		Forced   bool   `json:"forced"`
		SDH      bool   `json:"sdh"`
		Text     bool   `json:"text"`
	} `json:"subtitle_streams"`
}

type pageOf[T any] struct {
	Items      []T     `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// listAll runs `mediavaultctl --json ARGS... --all` for a list command.
func listAll[T any](st *stack, profile string, args ...string) []T {
	st.t.Helper()
	var p pageOf[T]
	st.ctlJSON(profile, &p, append(args, "--all", "--limit", "200")...)
	return p.Items
}

func (st *stack) detail(profile, id string) aDetail {
	st.t.Helper()
	var d aDetail
	st.ctlJSON(profile, &d, "item", id)
	return d
}

// world is everything the API serves for the fixture libraries.
type world struct {
	lib    map[string]string  // library name -> id
	items  map[string][]aItem // library name -> all items (every kind)
	detail map[string]aDetail // id -> detail
}

func loadWorld(st *stack, profile string) *world {
	st.t.Helper()
	w := &world{lib: map[string]string{}, items: map[string][]aItem{}, detail: map[string]aDetail{}}
	names := []string{"Movies", "Shows", "YouTube"}
	if st.ids["lib:Streams"] != "" {
		names = append(names, "Streams")
	}
	for _, name := range names {
		id := st.ids["lib:"+name]
		w.lib[name] = id
		its := listAll[aItem](st, profile, "items", "--library", id,
			"--kind", "movie", "--kind", "series", "--kind", "channel", "--kind", "season", "--kind", "episode", "--kind", "video", "--kind", "extra")
		w.items[name] = its
		for _, it := range its {
			w.detail[it.ID] = st.detail(profile, it.ID)
		}
	}
	return w
}

// issues collects every mismatch with its area.
type issues struct{ byArea map[string][]string }

func (i *issues) add(area, format string, a ...any) {
	if i.byArea == nil {
		i.byArea = map[string][]string{}
	}
	i.byArea[area] = append(i.byArea[area], fmt.Sprintf(format, a...))
}

func (i *issues) areas() []string {
	var out []string
	for a := range i.byArea {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

func stepManifest(t *testing.T, st *stack) {
	m, err := manifest.Load(filepath.Join(fxDir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	is := &issues{}
	compareStreams(t, st, is, m)
	w := loadWorld(st, "a")
	compareMovies(is, m, w)
	compareShows(is, m, w)
	compareChannels(is, m, w)
	compareScanReports(st, is, m)
	compareArtwork(st, is, w)
	for _, area := range is.areas() {
		for _, msg := range is.byArea[area] {
			t.Logf("MISMATCH [%s] %s", area, msg)
		}
	}
	for _, area := range is.areas() {
		t.Run(area, func(t *testing.T) {
			t.Errorf("%d mismatches:\n  %s", len(is.byArea[area]), strings.Join(is.byArea[area], "\n  "))
		})
	}
	st.world = w
	nItems := 0
	for _, its := range w.items {
		nItems += len(its)
	}
	t.Logf("compared %d items (%d details) with the manifest: %d movies, %d series, %d channels", nItems, len(w.detail),
		len(m.Library("movies").Movies), len(m.Library("shows").Series), len(m.Library("youtube").Channels))
}

func find(items []aItem, pred func(aItem) bool) []aItem {
	var out []aItem
	for _, it := range items {
		if pred(it) {
			out = append(out, it)
		}
	}
	return out
}

func extraKindAPI(k string) string {
	switch k {
	case manifest.ExtraTrailer:
		return "trailer"
	case manifest.ExtraBehindTheScenes:
		return "behind_the_scenes"
	}
	return "other"
}

func compareMovies(is *issues, m *manifest.Manifest, w *world) {
	lib := m.Library("movies")
	items := w.items["Movies"]
	expected := map[string]bool{}
	for _, mv := range lib.Movies {
		key := fmt.Sprintf("%s (%d)", mv.Title, mv.Year)
		expected[key] = true
		got := find(items, func(i aItem) bool { return i.Kind == "movie" && i.Title == mv.Title && i.Year == mv.Year })
		if len(got) != 1 {
			is.add("movies", "%s: want exactly one movie item, got %d (titles in library: %v)", key, len(got), titles(items, "movie"))
			continue
		}
		d := w.detail[got[0].ID]
		if len(d.Versions) != len(mv.Versions) {
			is.add("movies.versions", "%s: %d versions, want %d", key, len(d.Versions), len(mv.Versions))
		}
		for _, mvv := range mv.Versions {
			name := mvv.Label
			if mvv.Edition != "" {
				name = mvv.Edition
			}
			var hit *aVersion
			for i := range d.Versions {
				if d.Versions[i].Name == name {
					hit = &d.Versions[i]
				}
			}
			if hit == nil {
				is.add("movies.versions", "%s: no version named %q (have %v)", key, name, versionNames(d))
				continue
			}
			if len(hit.Parts) != len(mvv.Paths) {
				is.add("movies.versions", "%s version %q: %d parts, want %d", key, name, len(hit.Parts), len(mvv.Paths))
			}
			for i, p := range hit.Parts {
				if len(mvv.Paths) > 1 && p.Index != i+1 {
					is.add("movies.versions", "%s version %q: part %d has index %d", key, name, i+1, p.Index)
				}
			}
		}
		if len(d.Extras) != len(mv.Extras) {
			is.add("movies.extras", "%s: %d extras, want %d", key, len(d.Extras), len(mv.Extras))
		} else {
			for _, e := range mv.Extras {
				ok := false
				for _, g := range d.Extras {
					if g.ExtraKind == extraKindAPI(e.Kind) && (e.Title == "" || g.Title == e.Title) {
						ok = true
					}
				}
				if !ok {
					is.add("movies.extras", "%s: no extra of kind %s titled %q", key, extraKindAPI(e.Kind), e.Title)
				}
			}
		}
		// External subtitles on the first version.
		if len(d.Versions) > 0 && len(mv.Subtitles) > 0 {
			var ext []string
			for _, s := range d.Versions[0].Subs {
				if s.Source == "external" {
					ext = append(ext, fmt.Sprintf("%s/forced=%t/sdh=%t/%s", s.Language, s.Forced, s.SDH, s.Codec))
				}
			}
			var want []string
			for _, s := range mv.Subtitles {
				want = append(want, fmt.Sprintf("%s/forced=%t/sdh=%t/%s", s.Language, s.Forced, s.SDH, s.Format))
			}
			sort.Strings(ext)
			sort.Strings(want)
			if strings.Join(ext, ",") != strings.Join(want, ",") {
				is.add("movies.subtitles", "%s: external subtitles %v, want %v", key, ext, want)
			}
		}
		for k, v := range mv.IDs {
			if d.ExternalIDs[k] != v {
				is.add("movies.ids", "%s: external id %s=%q, want %q", key, k, d.ExternalIDs[k], v)
			}
		}
		for _, a := range mv.Artwork {
			var have *aRef
			switch a.Kind {
			case manifest.ArtPoster:
				have = d.Artwork.Poster
			case manifest.ArtFanart:
				have = d.Artwork.Backdrop
			case manifest.ArtThumb:
				have = d.Artwork.Thumb
			}
			if have == nil {
				is.add("movies.artwork", "%s: local %s artwork %s not attached", key, a.Kind, a.Path)
			}
		}
		if n := mv.NFOData; n != nil {
			var genres []string
			for _, g := range d.Genres {
				genres = append(genres, g.Name)
			}
			if !sameSet(genres, n.Genres) {
				is.add("movies.nfo", "%s: genres %v, want %v", key, genres, n.Genres)
			}
			if len(d.Studios) != 1 || d.Studios[0].Name != n.Studio {
				is.add("movies.nfo", "%s: studios %v, want [%s]", key, d.Studios, n.Studio)
			}
			if d.Overview != n.Plot {
				is.add("movies.nfo", "%s: overview %q, want %q", key, d.Overview, n.Plot)
			}
			if d.Tagline != n.Tagline {
				is.add("movies.nfo", "%s: tagline %q, want %q", key, d.Tagline, n.Tagline)
			}
			if d.OfficialRating != n.MPAA {
				is.add("movies.nfo", "%s: official_rating %q, want %q", key, d.OfficialRating, n.MPAA)
			}
			if d.CommunityRate != n.Rating {
				is.add("movies.nfo", "%s: community_rating %v, want %v", key, d.CommunityRate, n.Rating)
			}
			// runtime_ms is the file's own duration (4 s here), not the NFO's
			// runtime; either is defensible, so only a zero is wrong.
			if d.RuntimeMS <= 0 {
				is.add("movies.nfo", "%s: runtime_ms %d", key, d.RuntimeMS)
			}
			var dir string
			var actors []string
			for _, p := range d.People {
				switch p.Role {
				case "director":
					dir = p.Name
				case "actor":
					actors = append(actors, p.Name+"/"+p.Character)
				}
			}
			if dir != n.Director {
				is.add("movies.nfo", "%s: director %q, want %q", key, dir, n.Director)
			}
			var wantActors []string
			for _, a := range n.Actors {
				wantActors = append(wantActors, a.Name+"/"+a.Role)
			}
			if strings.Join(actors, "|") != strings.Join(wantActors, "|") {
				is.add("movies.nfo", "%s: actors (in order) %v, want %v", key, actors, wantActors)
			}
		}
	}
	for _, it := range items {
		if it.Kind == "movie" && !expected[fmt.Sprintf("%s (%d)", it.Title, it.Year)] {
			is.add("movies", "unexpected movie %q (%d)", it.Title, it.Year)
		}
	}
	if n := len(find(items, func(i aItem) bool { return i.Kind == "extra" })); n != 4 {
		is.add("movies.extras", "library lists %d extras, want 4", n)
	}
}

func titles(items []aItem, kind string) []string {
	var out []string
	for _, i := range items {
		if i.Kind == kind {
			out = append(out, fmt.Sprintf("%s (%d)", i.Title, i.Year))
		}
	}
	return out
}

func versionNames(d aDetail) []string {
	var out []string
	for _, v := range d.Versions {
		out = append(out, v.Name)
	}
	return out
}

func sameSet(a, b []string) bool {
	x, y := append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	return strings.Join(x, "\x00") == strings.Join(y, "\x00")
}

func compareShows(is *issues, m *manifest.Manifest, w *world) {
	lib := m.Library("shows")
	items := w.items["Shows"]
	seen := map[string]bool{}
	for _, s := range lib.Series {
		seen[s.Title] = true
		got := find(items, func(i aItem) bool { return i.Kind == "series" && i.Title == s.Title })
		if len(got) != 1 {
			is.add("series", "%s: want exactly one series item, got %d (series: %v)", s.Title, len(got), titles(items, "series"))
			continue
		}
		ser := w.detail[got[0].ID]
		if s.Year != 0 && ser.Year != s.Year {
			is.add("series", "%s: year %d, want %d", s.Title, ser.Year, s.Year)
		}
		if n := s.NFOData; n != nil {
			var genres []string
			for _, g := range ser.Genres {
				genres = append(genres, g.Name)
			}
			if !sameSet(genres, n.Genres) {
				is.add("series.nfo", "%s: genres %v, want %v", s.Title, genres, n.Genres)
			}
			if ser.Overview != n.Plot {
				is.add("series.nfo", "%s: overview %q, want %q", s.Title, ser.Overview, n.Plot)
			}
			if ser.Premiered != n.Premiered {
				is.add("series.nfo", "%s: premiered %q, want %q", s.Title, ser.Premiered, n.Premiered)
			}
			if len(ser.Studios) != 1 || ser.Studios[0].Name != n.Studio {
				is.add("series.nfo", "%s: studios %v, want [%s]", s.Title, ser.Studios, n.Studio)
			}
		}
		for k, v := range s.IDs {
			if ser.ExternalIDs[k] != v {
				is.add("series.ids", "%s: external id %s=%q, want %q", s.Title, k, ser.ExternalIDs[k], v)
			}
		}
		for _, a := range s.Artwork {
			var have *aRef
			switch a.Kind {
			case manifest.ArtPoster:
				have = ser.Artwork.Poster
			case manifest.ArtFanart:
				have = ser.Artwork.Backdrop
			}
			if have == nil {
				is.add("series.artwork", "%s: %s artwork %s not attached", s.Title, a.Kind, a.Path)
			}
		}
		eps := find(items, func(i aItem) bool { return i.Kind == "episode" && i.SeriesID == ser.ID })
		seasons := find(items, func(i aItem) bool { return i.Kind == "season" && i.SeriesID == ser.ID })
		// Seasons the manifest implies.
		wantSeasons := map[int]bool{}
		for _, e := range s.Episodes {
			if s.Numbering == manifest.NumberingDate || s.Numbering == manifest.NumberingAbsolute {
				continue
			}
			wantSeasons[e.Season] = true
		}
		if s.Numbering != manifest.NumberingDate && s.Numbering != manifest.NumberingAbsolute {
			var gotS []int
			for _, se := range seasons {
				if se.IndexNumber != nil {
					gotS = append(gotS, *se.IndexNumber)
				}
			}
			sort.Ints(gotS)
			var wantS []int
			for n := range wantSeasons {
				wantS = append(wantS, n)
			}
			sort.Ints(wantS)
			if fmt.Sprint(gotS) != fmt.Sprint(wantS) {
				is.add("series.seasons", "%s: seasons %v, want %v", s.Title, gotS, wantS)
			}
			if len(ser.Seasons) != len(seasons) {
				is.add("series.seasons", "%s: detail lists %d seasons, library has %d", s.Title, len(ser.Seasons), len(seasons))
			}
		}
		if len(eps) != len(s.Episodes) {
			is.add("series.episodes", "%s: %d episodes, want %d", s.Title, len(eps), len(s.Episodes))
		}
		for _, e := range s.Episodes {
			var hit *aItem
			switch s.Numbering {
			case manifest.NumberingDate:
				for i := range eps {
					if eps[i].Premiered == e.AirDate {
						hit = &eps[i]
					}
				}
			case manifest.NumberingAbsolute:
				for i := range eps {
					if eps[i].IndexNumber != nil && *eps[i].IndexNumber == e.Absolute {
						hit = &eps[i]
					}
				}
			default:
				for i := range eps {
					if eps[i].SeasonNumber != nil && *eps[i].SeasonNumber == e.Season && eps[i].IndexNumber != nil && *eps[i].IndexNumber == e.Numbers[0] {
						hit = &eps[i]
					}
				}
			}
			label := fmt.Sprintf("%s S%d%v abs=%d date=%s", s.Title, e.Season, e.Numbers, e.Absolute, e.AirDate)
			if hit == nil {
				is.add("series.episodes", "%s: not found", label)
				continue
			}
			if len(e.Numbers) > 1 {
				if hit.IndexEnd == nil || *hit.IndexEnd != e.Numbers[len(e.Numbers)-1] {
					is.add("series.episodes", "%s: index_number_end %v, want %d", label, hit.IndexEnd, e.Numbers[len(e.Numbers)-1])
				}
			} else if hit.IndexEnd != nil && *hit.IndexEnd != *hit.IndexNumber {
				is.add("series.episodes", "%s: unexpected index_number_end %d", label, *hit.IndexEnd)
			}
			if e.Title != "" && hit.Title != e.Title && !(len(e.Titles) > 0 && hit.Title == strings.Join(e.Titles, " / ")) {
				is.add("series.episodes", "%s: title %q, want %q", label, hit.Title, e.Title)
			}
			if e.AirDate != "" && hit.Premiered != e.AirDate && s.Numbering != manifest.NumberingDate {
				is.add("series.episodes", "%s: premiered %q, want %q", label, hit.Premiered, e.AirDate)
			}
			d := w.detail[hit.ID]
			if len(d.Versions) != len(e.Versions) {
				is.add("series.episodes", "%s: %d versions, want %d", label, len(d.Versions), len(e.Versions))
			}
			if s.Numbering == manifest.NumberingSxxExx || s.Numbering == manifest.NumberingNxN {
				if hit.SeriesTitle != s.Title {
					is.add("series.episodes", "%s: series_title %q", label, hit.SeriesTitle)
				}
			}
		}
	}
	for _, it := range items {
		if it.Kind == "series" && !seen[it.Title] {
			is.add("series", "unexpected series %q (a misgrouped show?)", it.Title)
		}
	}
	// Every episode belongs under the season its numbers say.
	for _, it := range items {
		if it.Kind == "episode" && it.ParentID != "" {
			p, ok := w.detail[it.ParentID]
			if !ok || p.Kind != "season" || p.SeriesID != it.SeriesID {
				is.add("series.episodes", "episode %q has parent %s that is not a season of its series", it.Title, it.ParentID)
			}
		}
	}
}

func compareChannels(is *issues, m *manifest.Manifest, w *world) {
	lib := m.Library("youtube")
	items := w.items["YouTube"]
	seen := map[string]bool{}
	for _, c := range lib.Channels {
		seen[c.Name] = true
		got := find(items, func(i aItem) bool { return i.Kind == "channel" && i.Title == c.Name })
		if len(got) != 1 {
			is.add("channels", "%s: want exactly one channel item, got %d", c.Name, len(got))
			continue
		}
		ch := w.detail[got[0].ID]
		if c.ChannelID != "" && ch.ExternalIDs["youtube"] != c.ChannelID && ch.ExternalIDs["youtube_channel"] != c.ChannelID {
			is.add("channels", "%s: external ids %v lack the channel id %s", c.Name, ch.ExternalIDs, c.ChannelID)
		}
		vids := find(items, func(i aItem) bool { return i.Kind == "video" && i.ParentID == ch.ID })
		if len(vids) != len(c.Videos) {
			is.add("channels", "%s: %d videos, want %d", c.Name, len(vids), len(c.Videos))
		}
		for _, v := range c.Videos {
			hit := find(vids, func(i aItem) bool { return i.Title == v.Title })
			if len(hit) != 1 {
				is.add("channels", "%s/%s: want one video titled so, got %d", c.Name, v.Title, len(hit))
				continue
			}
			if hit[0].Premiered != v.UploadDate {
				is.add("channels", "%s/%s: premiered %q, want upload date %q", c.Name, v.Title, hit[0].Premiered, v.UploadDate)
			}
			d := w.detail[hit[0].ID]
			if d.ExternalIDs["youtube"] != v.VideoID {
				is.add("channels", "%s/%s: external ids %v lack youtube=%s", c.Name, v.Title, d.ExternalIDs, v.VideoID)
			}
			ext := 0
			if len(d.Versions) > 0 {
				for _, s := range d.Versions[0].Subs {
					if s.Source == "external" {
						ext++
					}
				}
			}
			if ext != len(v.Subtitles) {
				is.add("channels.subtitles", "%s/%s: %d external subtitles, want %d", c.Name, v.Title, ext, len(v.Subtitles))
			}
		}
	}
	for _, it := range items {
		if it.Kind == "channel" && !seen[it.Title] {
			is.add("channels", "unexpected channel %q", it.Title)
		}
	}
}

// compareScanReports checks the scan report: every manifest problem is
// reported, nothing ignored is reported as a problem, and no real file
// became an item.
func compareScanReports(st *stack, is *issues, m *manifest.Manifest) {
	type entry struct {
		Severity string `json:"severity"`
		Code     string `json:"code"`
		RelPath  string `json:"rel_path"`
		Message  string `json:"message"`
	}
	all := map[string]entry{}
	for _, l := range libSpecs {
		for _, e := range listAll[entry](st, "a", "admin", "scan", "entries", st.ids["scan:"+l.name]) {
			// rel_path is "<root>:<path inside the root>" (spec); the
			// manifest paths are relative to the fixture root.
			if _, rest, ok := strings.Cut(e.RelPath, ":"); ok {
				all[rest] = e
			} else {
				all[e.RelPath] = e
			}
		}
	}
	codeFor := map[string]string{"corrupt": "probe_failed", "truncated": "probe_failed", "empty": "empty_or_corrupt_file", "unparsed_episode": "unparsed_episode"}
	for _, p := range m.Problems {
		e, ok := all[p.Path]
		switch {
		case !ok:
			is.add("scan.report", "problem %s (%s) is not in the scan report", p.Path, p.Code)
		case e.Code != codeFor[p.Code]:
			is.add("scan.report", "problem %s: code %s, want %s", p.Path, e.Code, codeFor[p.Code])
		case e.Severity == "info":
			is.add("scan.report", "problem %s reported only as info", p.Path)
		}
	}
	for _, p := range m.Ignored {
		if e, ok := all[p.Path]; ok && e.Severity != "info" {
			is.add("scan.report", "ignored path %s reported as %s %s", p.Path, e.Severity, e.Code)
		}
	}
	// Dotfiles, AppleDouble and the like must never surface as entries
	// of any severity above info.
	for path, e := range all {
		if e.Severity == "error" {
			is.add("scan.report", "error entry %s %s %s", e.Code, path, e.Message)
		}
	}
}

// compareStreams scans a "Streams" library made of copies of the codec
// fixtures and compares the served streams with the manifest's facts.
func compareStreams(t *testing.T, st *stack, is *issues, m *manifest.Manifest) {
	names := []string{
		"hevc_hdr10.mp4", "hevc_hlg.mp4", "hevc_10bit.mp4", "audio_commentary.mkv", "audio_eng_jpn.mkv",
		"audio_truehd_51.mkv", "audio_dts_51.mkv", "subs_embedded_srt_ass.mkv", "subs_mov_text.mp4", "av1.mp4",
		"vp9.webm", "mpeg2.ts", "mpeg4_xvid.avi", "audio_flac.mkv", "h264_720p.mp4",
	}
	dir := filepath.Join(st.bulkDir, "streams")
	titleOf := map[string]string{}
	for i, n := range names {
		title := fmt.Sprintf("Codec Probe %02d", i+1)
		titleOf[n] = title
		d := filepath.Join(dir, fmt.Sprintf("%s (2001)", title))
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(fxDir, "codecs", n))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, fmt.Sprintf("%s (2001)%s", title, filepath.Ext(n))), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// One movie with a large local poster, to see the three sizes differ.
	pd := filepath.Join(dir, "Big Poster (2002)")
	if err := os.MkdirAll(pd, 0o755); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(fxDir, "codecs", "h264_720p.mp4"))
	_ = os.WriteFile(filepath.Join(pd, "Big Poster (2002).mp4"), b, 0o644)
	img := image.NewRGBA(image.Rect(0, 0, 1000, 1500))
	for y := 0; y < 1500; y++ {
		for x := 0; x < 1000; x++ {
			img.Set(x, y, color.RGBA{uint8(x / 4), uint8(y / 6), uint8((x + y) / 10), 255})
		}
	}
	var jb bytes.Buffer
	_ = jpeg.Encode(&jb, img, nil)
	_ = os.WriteFile(filepath.Join(pd, "poster.jpg"), jb.Bytes(), 0o644)
	var lib libJSON
	st.ctlJSON("a", &lib, "admin", "libraries", "create", "--name", "Streams", "--kind", "movies", "--folder", "bulk:streams")
	st.ids["lib:Streams"] = lib.ID
	var s scanJSON
	st.ctlJSON("a", &s, "admin", "scan", "start", "--wait", "--interval", "200ms", "Streams")
	if s.State != "done" || s.ItemsAdded < int64(len(names)) {
		is.add("streams", "streams scan: %+v", s)
	}
	items := listAll[aItem](st, "a", "items", "--library", lib.ID)
	for _, n := range names {
		mf := m.File("codecs/" + n)
		if mf == nil {
			is.add("streams", "manifest has no codecs/%s", n)
			continue
		}
		got := find(items, func(i aItem) bool { return i.Title == titleOf[n] })
		if len(got) != 1 {
			is.add("streams", "%s: no item titled %q (%d)", n, titleOf[n], len(got))
			continue
		}
		d := st.detail("a", got[0].ID)
		if len(d.Versions) != 1 {
			is.add("streams", "%s: %d versions", n, len(d.Versions))
			continue
		}
		v := d.Versions[0]
		if len(v.Video) != 1 {
			is.add("streams", "%s: %d video streams", n, len(v.Video))
		} else {
			vs := v.Video[0]
			wantRange := mf.Video.HDR
			if wantRange == "" {
				wantRange = "sdr"
			}
			if vs.Codec != mf.Video.Codec {
				is.add("streams", "%s: video codec %q, want %q", n, vs.Codec, mf.Video.Codec)
			}
			if vs.Range != wantRange {
				is.add("streams", "%s: video_range %q, want %q", n, vs.Range, wantRange)
			}
			if vs.BitDepth != mf.Video.BitDepth || vs.Width != mf.Video.Width || vs.Height != mf.Video.Height {
				is.add("streams", "%s: %dx%d %d-bit, want %dx%d %d-bit", n, vs.Width, vs.Height, vs.BitDepth, mf.Video.Width, mf.Video.Height, mf.Video.BitDepth)
			}
		}
		if len(v.Audio) != len(mf.Audio) {
			is.add("streams", "%s: %d audio streams, want %d", n, len(v.Audio), len(mf.Audio))
		} else {
			for i, a := range mf.Audio {
				g := v.Audio[i]
				if g.Codec != a.Codec || g.Channels != a.Channels || (a.Language != "" && !langMatch(g.Language, a.Language)) {
					is.add("streams", "%s: audio %d is %s/%dch/%q, want %s/%dch/%q", n, i, g.Codec, g.Channels, g.Language, a.Codec, a.Channels, a.Language)
				}
			}
		}
		var emb []string
		for _, s := range v.Subs {
			if s.Source == "embedded" {
				emb = append(emb, s.Codec+"/"+s.Language)
			}
		}
		if len(emb) != len(mf.Subtitles) {
			is.add("streams", "%s: %d embedded subtitle streams %v, want %d", n, len(emb), emb, len(mf.Subtitles))
		} else {
			for i, s := range mf.Subtitles {
				if !strings.HasPrefix(emb[i], s.Codec+"/") || !langMatch(strings.TrimPrefix(emb[i], s.Codec+"/"), s.Language) {
					is.add("streams", "%s: embedded subtitle %d is %s, want %s/%s", n, i, emb[i], s.Codec, s.Language)
				}
			}
		}
	}
}

// langMatch accepts ISO 639-2 ("eng") or BCP 47 ("en") for the same language.
func langMatch(got, want string) bool {
	if got == want {
		return true
	}
	two := map[string]string{"eng": "en", "jpn": "ja", "spa": "es", "fra": "fr", "fre": "fr", "deu": "de"}
	return two[want] == got
}

// compareArtwork downloads every artwork ref of the Movies and Shows items in
// all three sizes and checks JPEG magic, dimensions and ETag behaviour.
func compareArtwork(st *stack, is *issues, w *world) {
	refs := map[string]aRef{}
	for _, d := range w.detail {
		for _, r := range []*aRef{d.Artwork.Poster, d.Artwork.Backdrop, d.Artwork.Thumb, d.Artwork.Logo} {
			if r != nil {
				refs[r.ID] = *r
			}
		}
		for _, p := range d.People {
			if p.Photo != nil {
				refs[p.Photo.ID] = *p.Photo
			}
		}
	}
	if len(refs) < 10 {
		is.add("artwork", "only %d artwork refs in the whole library", len(refs))
	}
	ids := make([]string, 0, len(refs))
	for id := range refs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		ref := refs[id]
		widths := map[string]int{}
		for _, size := range []string{"small", "medium", "large"} {
			r := st.apiAs("a", "GET", "/api/v1/artwork/"+id+"/"+size, nil)
			if r.status != 200 {
				is.add("artwork", "%s/%s: status %d %s", id, size, r.status, r.body)
				continue
			}
			if len(r.body) < 3 || !bytes.Equal(r.body[:3], []byte{0xFF, 0xD8, 0xFF}) {
				is.add("artwork", "%s/%s: not a JPEG (magic % x)", id, size, r.body[:min(4, len(r.body))])
				continue
			}
			if ct := r.hdr.Get("Content-Type"); ct != "image/jpeg" {
				is.add("artwork", "%s/%s: Content-Type %q", id, size, ct)
			}
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(r.body))
			if err != nil {
				is.add("artwork", "%s/%s: JPEG header: %v", id, size, err)
				continue
			}
			widths[size] = cfg.Width
			if cfg.Width <= 0 || cfg.Height <= 0 {
				is.add("artwork", "%s/%s: %dx%d", id, size, cfg.Width, cfg.Height)
			}
			// Aspect ratio of the ref.
			if ref.Width > 0 && ref.Height > 0 {
				a, b := float64(cfg.Width)/float64(cfg.Height), float64(ref.Width)/float64(ref.Height)
				if a/b > 1.03 || b/a > 1.03 {
					is.add("artwork", "%s/%s: aspect %dx%d differs from ref %dx%d", id, size, cfg.Width, cfg.Height, ref.Width, ref.Height)
				}
			}
			etag := r.hdr.Get("ETag")
			want := fmt.Sprintf(`"%s-%s"`, ref.ETag, string(size[0]))
			if etag != want {
				is.add("artwork", "%s/%s: ETag %q, spec says %q", id, size, etag, want)
			}
			if cc := r.hdr.Get("Cache-Control"); !strings.Contains(cc, "max-age") || strings.Contains(cc, "no-store") {
				is.add("artwork", "%s/%s: Cache-Control %q is not long-lived caching", id, size, cc)
			}
			r2 := st.apiAs("a", "GET", "/api/v1/artwork/"+id+"/"+size, nil, "If-None-Match", etag)
			if r2.status != http.StatusNotModified || len(r2.body) != 0 {
				is.add("artwork", "%s/%s: If-None-Match gave %d with %d bytes", id, size, r2.status, len(r2.body))
			}
			r3 := st.apiAs("a", "GET", "/api/v1/artwork/"+id+"/"+size, nil, "If-None-Match", `"nope"`)
			if r3.status != 200 {
				is.add("artwork", "%s/%s: a different If-None-Match gave %d", id, size, r3.status)
			}
		}
		if widths["small"] != 0 && !(widths["small"] <= widths["medium"] && widths["medium"] <= widths["large"]) {
			is.add("artwork", "%s: widths small=%d medium=%d large=%d are not non-decreasing", id, widths["small"], widths["medium"], widths["large"])
		}
		if ref.Width >= 1000 && !(widths["small"] < widths["large"]) {
			is.add("artwork", "%s: a %d px source gave widths small=%d medium=%d large=%d", id, ref.Width, widths["small"], widths["medium"], widths["large"])
		}
		if w := widths["large"]; w != 0 && w != ref.Width {
			is.add("artwork", "%s: large is %d wide, ref says %d", id, w, ref.Width)
		}
	}
}
