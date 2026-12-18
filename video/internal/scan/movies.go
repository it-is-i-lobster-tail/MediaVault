package scan

import (
	"strconv"
	"strings"

	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/metadata"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/naming"
)

// ClassifyMovies plans the movies of one library folder.
//
// A folder that directly holds videos is a movie folder: its videos are
// grouped with naming.GroupMovieFolder into the folder's movie (versions,
// parts, extras by suffix) and any unrelated movies that share the folder.
// Extras folders ("Trailers", "Behind The Scenes", "Extras") inside it
// belong to the folder's movie. A folder without direct videos is a
// grouping or collection folder and is descended into, as is any other
// subfolder of a movie folder. Loose videos in the library root are movies
// of their own.
//
// Identity: the folder's movie is keyed by the folder path; any other movie
// by its folder path plus parsed title and year, so renaming a file,
// adding a version or splitting into parts keeps the item.
func ClassifyMovies(root *scanfw.Dir, sc scanfw.Sidecars, rep scanfw.Reporter) []*Item {
	c := &movieClassifier{sc: sc, rep: rep}
	c.dir(root)
	return c.out
}

type movieClassifier struct {
	sc  scanfw.Sidecars
	rep scanfw.Reporter
	out []*Item
}

func (c *movieClassifier) dir(d *scanfw.Dir) {
	videos := d.Of(classVideo)
	isRoot := d.Rel == ""
	var extrasDirs []*scanfw.Dir
	for _, sub := range d.Dirs {
		if _, ok := naming.ExtraFolderKind(sub.Name); ok {
			extrasDirs = append(extrasDirs, sub)
		}
	}
	attached := false
	if len(videos) > 0 {
		attached = c.movieFolder(d, videos, isRoot, extrasDirs)
	}
	if !attached {
		for _, x := range extrasDirs {
			if n := countVideos(x); n > 0 {
				c.rep.Warn(CodeLooseFile, x.Rel, "extras folder outside a movie folder; %d videos not added", n)
			}
		}
	}
	for _, sub := range d.Dirs {
		if _, ok := naming.ExtraFolderKind(sub.Name); ok {
			continue
		}
		if isSubsName(sub.Name) {
			reportVideosIn(c.rep, sub, CodeUnexpectedVideo, "video in a subtitles folder; not added")
			continue
		}
		c.dir(sub)
	}
}

func countVideos(d *scanfw.Dir) int {
	n := len(d.Of(classVideo))
	for _, s := range d.Dirs {
		n += countVideos(s)
	}
	return n
}

// movieFolder plans the movies of a folder that directly holds videos. It
// reports whether the folder's extras folders went to a movie.
func (c *movieClassifier) movieFolder(d *scanfw.Dir, videos []*scanfw.File, isRoot bool, extrasDirs []*scanfw.Dir) bool {
	names := make([]string, len(videos))
	byName := map[string]*scanfw.File{}
	for i, v := range videos {
		names[i] = v.Name
		byName[v.Name] = v
	}
	folderName := d.Name
	if isRoot {
		folderName = ""
	}
	groups := naming.GroupMovieFolder(folderName, names)
	main := -1
	if !isRoot {
		fm := naming.ParseMovieFolder(d.Name)
		for i, g := range groups {
			if len(g.Versions) > 0 && strings.EqualFold(g.Title, fm.Title) && (g.Year == 0 || fm.Year == 0 || g.Year == fm.Year) {
				main = i
				break
			}
		}
		if main < 0 {
			playable := -1
			for i, g := range groups {
				if len(g.Versions) > 0 {
					if playable >= 0 {
						playable = -2
						break
					}
					playable = i
				}
			}
			if playable >= 0 {
				main = playable
			}
		}
	}
	subs := subsDirs(d)
	dirs := append([]*scanfw.Dir{d}, subs...)
	keys := map[string]bool{}
	attached := false
	planned := map[string]bool{}
	for i, g := range groups {
		var key string
		if i == main {
			key = "d:" + keyPath(d.Rel)
		} else {
			label := g.Title
			if g.Year > 0 {
				label += " (" + strconv.Itoa(g.Year) + ")"
			}
			key = "f:" + keyPath(scanfw.JoinRel(d.Rel, label))
		}
		for n, base := 2, key; keys[key]; n++ {
			key = base + "#" + strconv.Itoa(n)
		}
		it := &Item{Kind: library.ItemMovie, Key: key, NameOnly: true}
		var bases []string
		for _, v := range g.Versions {
			for p, n := range v.Files {
				f := byName[n]
				if f == nil || planned[n] {
					continue
				}
				planned[n] = true
				part := 0
				if len(v.Files) > 1 {
					part = p + 1
				}
				it.Files = append(it.Files, &PlannedFile{Original: scanfw.Original{File: f}, Version: v.Label, Part: part, Subtitles: subtitlesFor(f, videos, dirs...)})
				bases = append(bases, fileBase(f))
			}
		}
		if len(it.Files) == 0 {
			// Extras only: nothing to play, nothing to hang them on.
			for _, x := range g.Extras {
				if f := byName[x.File]; f != nil && !planned[x.File] {
					planned[x.File] = true
					c.rep.Warn(CodeOrphanExtra, f.Rel, "%s without its movie; not added", extraTitle(x.Kind, 1))
				}
			}
			continue
		}
		keys[key] = true
		distinctVersions(it.Files)

		// Metadata: NFO first, then the names.
		nfoNames := []string{}
		for _, b := range bases {
			nfoNames = append(nfoNames, lowerName(b+".nfo"))
		}
		if i == main {
			nfoNames = append(nfoNames, "movie.nfo")
		}
		if f := findFile(d, classNFO, nfoNames...); f != nil {
			if n, ok := readNFO(c.sc, f, c.rep); ok {
				switch n.Kind {
				case metadata.NFOMovie, metadata.NFOURL:
					applyMeta(it, n.Items[0])
					it.NameOnly = n.Kind == metadata.NFOURL || n.Items[0].Title == ""
				default:
					c.rep.Warn(CodeNFOInvalid, f.Rel, "expected a movie NFO, found %s", n.Kind)
				}
			}
		}
		title := strings.TrimSpace(g.Title)
		if title == "" {
			title = fileTitle(it.Files[0].File)
		}
		applyMeta(it, metadata.Item{Title: title, Year: g.Year})
		applyNameIDs(it, g.IDs)

		// Artwork: images named after a file first, then folder images.
		for _, img := range d.Of(classImage) {
			for _, b := range bases {
				a, ok := naming.ParseArtwork(b, img.Name)
				if !ok || a.ForBase == "" {
					continue
				}
				kind := artKind(a.Kind)
				if a.Kind == naming.ArtThumb && strings.EqualFold(fileBase(img), b) {
					kind = string(naming.ArtPoster) // "<movie>.jpg" is the poster
				}
				it.addArt(kind, img)
				break
			}
		}
		if i == main {
			for _, img := range d.Of(classImage) {
				if a, ok := naming.ParseArtwork("", img.Name); ok && a.ForBase == "" && a.Season == nil {
					it.addArt(artKind(a.Kind), img)
				}
			}
		}

		// Extras by suffix, then (folder's movie only) extras folders.
		counts := map[naming.ExtraKind]int{}
		for _, x := range g.Extras {
			f := byName[x.File]
			if f == nil || planned[x.File] {
				continue
			}
			planned[x.File] = true
			counts[x.Kind]++
			c.addExtra(it, f, x.Kind, extraTitle(x.Kind, counts[x.Kind]), videos, dirs...)
		}
		if i == main {
			for _, xd := range extrasDirs {
				kind, _ := naming.ExtraFolderKind(xd.Name)
				c.extrasDir(it, xd, kind)
			}
			attached = true
		}
		c.out = append(c.out, it)
	}
	// GroupMovieFolder accounts for every name it was given; whatever it did
	// not place anyway is reported rather than lost.
	for _, v := range videos {
		if !planned[v.Name] {
			c.rep.Warn(CodeOrphanExtra, v.Rel, "no movie found for this file; not added")
		}
	}
	return attached
}

func (c *movieClassifier) extrasDir(movie *Item, d *scanfw.Dir, kind naming.ExtraKind) {
	videos := d.Of(classVideo)
	for _, f := range videos {
		m := naming.ParseMovieFile(f.Rel)
		k := kind
		if m.Extra != naming.ExtraNone {
			k = m.Extra
		}
		title := strings.TrimSpace(m.Title)
		if title == "" {
			title = fileTitle(f)
		}
		c.addExtra(movie, f, k, title, videos, d)
	}
	for _, sub := range d.Dirs {
		c.extrasDir(movie, sub, kind)
	}
}

func (c *movieClassifier) addExtra(parent *Item, f *scanfw.File, kind naming.ExtraKind, title string, siblings []*scanfw.File, dirs ...*scanfw.Dir) {
	x := &Item{Kind: library.ItemExtra, Key: parent.Key + "/x:" + keyPath(f.Rel), NameOnly: true}
	x.Meta.Title = title
	x.Meta.ExtraKind = extraKind(kind)
	x.Files = []*PlannedFile{{Original: scanfw.Original{File: f}, Subtitles: subtitlesFor(f, siblings, dirs...)}}
	for _, img := range dirs[0].Of(classImage) {
		if a, ok := naming.ParseArtwork(fileBase(f), img.Name); ok && a.ForBase != "" {
			x.addArt(string(naming.ArtThumb), img)
		}
	}
	parent.Children = append(parent.Children, x)
}

// findFile returns the first file of class c whose lower-cased name is one
// of names, trying names in order.
func findFile(d *scanfw.Dir, c scanfw.Class, names ...string) *scanfw.File {
	files := d.Of(c)
	for _, n := range names {
		for _, f := range files {
			if lowerName(f.Name) == n {
				return f
			}
		}
	}
	return nil
}
