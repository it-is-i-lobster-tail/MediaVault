package naming

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Expected groups are written with G, V and X and compared as canonical text.
type (
	gvers struct {
		label string
		files []string
	}
	gextra struct {
		file  string
		kind  ExtraKind
		title string
	}
	wantGroup struct {
		title string
		year  int
		ids   string
		vers  []gvers
		extra []gextra
	}
)

func V(label string, files ...string) gvers { return gvers{label, files} }
func X(file string, kind ExtraKind, title string) gextra {
	return gextra{file, kind, title}
}

// G builds an expected group from V and X items; an item of type string
// "id=imdb:tt1" sets ids.
func G(title string, year int, items ...any) wantGroup {
	g := wantGroup{title: title, year: year}
	for _, it := range items {
		switch v := it.(type) {
		case gvers:
			g.vers = append(g.vers, v)
		case gextra:
			g.extra = append(g.extra, v)
		case string:
			g.ids = strings.TrimPrefix(v, "id=")
		}
	}
	return g
}

func (g wantGroup) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s|%d|%s", g.title, g.year, g.ids)
	for _, v := range g.vers {
		fmt.Fprintf(&b, "\n  V %q %q", v.label, v.files)
	}
	for _, e := range g.extra {
		fmt.Fprintf(&b, "\n  X %q %s %q", e.file, e.kind, e.title)
	}
	return b.String()
}

func gotGroups(gs []MovieGroup) string {
	var parts []string
	for _, g := range gs {
		w := wantGroup{title: g.Title, year: g.Year, ids: idsString(g.IDs)}
		for _, v := range g.Versions {
			w.vers = append(w.vers, gvers{v.Label, v.Files})
		}
		for _, e := range g.Extras {
			w.extra = append(w.extra, gextra{e.File, e.Kind, e.Title})
		}
		parts = append(parts, w.String())
	}
	return strings.Join(parts, "\n")
}

type grow struct {
	folder string
	files  []string
	want   []wantGroup
	bug    string
}

func gr(folder string, files []string, want ...wantGroup) grow {
	return grow{folder: folder, files: files, want: want}
}

func fs(f ...string) []string { return f }

func wantString(ws []wantGroup) string {
	var parts []string
	for _, w := range ws {
		parts = append(parts, w.String())
	}
	return strings.Join(parts, "\n")
}

func genGroupRows() []grow {
	var rows []grow
	for _, f := range famousMovies {
		y := strconv.Itoa(f.year)
		scene := f.scene
		if scene == "" {
			scene = strings.ReplaceAll(f.title, " ", ".")
		}
		sc := strings.TrimRight(scene, ".")
		st := f.st
		if st == "" {
			st = f.title
		}
		folder := f.title + " (" + y + ")"
		main := f.title + " (" + y + ")"
		ft := libTitle(f)
		rows = append(rows,
			gr(folder, fs(main+".mkv"), G(ft, f.year, V("", main+".mkv"))),
			gr(folder, fs(main+" - 2160p.mkv", main+" - 1080p.mkv"), G(ft, f.year, V("1080p", main+" - 1080p.mkv"), V("2160p", main+" - 2160p.mkv"))),
			gr(folder, fs(main+" - cd2.mkv", main+" - cd1.mkv"), G(ft, f.year, V("", main+" - cd1.mkv", main+" - cd2.mkv"))),
			gr(folder, fs(main+".mkv", main+"-trailer.mkv"), G(ft, f.year, V("", main+".mkv"), X(main+"-trailer.mkv", ExtraTrailer, ft))),
			gr(folder, fs(main+".mkv", main+" - Director's Cut.mkv"), G(ft, f.year, V("", main+".mkv"), V("Director's Cut", main+" - Director's Cut.mkv"))),
			gr(folder, fs(main+".mkv", "Unrelated Film (1950).mkv"), G(ft, f.year, V("", main+".mkv")), G("Unrelated Film", 1950, V("", "Unrelated Film (1950).mkv"))),
		)
		if norm(st) == norm(f.title) {
			a, b := sc+"."+y+".1080p.BluRay.x264-GRP.mkv", sc+"."+y+".720p.WEB-DL.x264-GRP.mkv"
			rows = append(rows, gr(folder, fs(b, a), G(ft, f.year, V("1080p", a), V("720p", b))))
		}
	}
	return rows
}

var plainGroups = []grow{
	gr("Movie (2010)", nil),
	gr("Movie (2010)", fs()),
	gr("", nil),
	gr("Movie (2010)", fs("Movie (2010).mkv"), G("Movie", 2010, V("", "Movie (2010).mkv"))),
	gr("Movie (2010)", fs("movie (2010).mkv"), G("Movie", 2010, V("", "movie (2010).mkv"))),
	gr("Movie (2010)", fs("movie.mkv"), G("Movie", 2010, V("", "movie.mkv"))),
	gr("Movie (2010)", fs("video.mkv"), G("Movie", 2010, V("", "video.mkv"))),
	gr("Movie (2010)", fs("1080p.mkv"), G("Movie", 2010, V("", "1080p.mkv"))),
	gr("Movie (2010)", fs("a.mkv"), G("Movie", 2010, V("", "a.mkv"))),
	gr("Movie (2010) [imdbid-tt0133093]", fs("movie.mkv"), G("Movie", 2010, V("", "movie.mkv"), "id=imdb:tt0133093")),
	gr("Movie (2010) {tmdb-603}", fs("Movie (2010).mkv"), G("Movie", 2010, V("", "Movie (2010).mkv"), "id=tmdb:603")),
	gr("Movies", fs("Heat (1995).mkv"), G("Heat", 1995, V("", "Heat (1995).mkv"))),
	gr("Movies", fs("Heat.1995.1080p.BluRay.x264-GRP.mkv"), G("Heat", 1995, V("", "Heat.1995.1080p.BluRay.x264-GRP.mkv"))),
	gr("Heat", fs("Heat (1995).mkv"), G("Heat", 1995, V("", "Heat (1995).mkv"))),
	gr("Heat (1995)", fs("Heat.1995.1080p.BluRay.x264-GRP.mkv"), G("Heat", 1995, V("", "Heat.1995.1080p.BluRay.x264-GRP.mkv"))),
	gr("Heat.1995.1080p.BluRay.x264-GRP", fs("Heat.1995.1080p.BluRay.x264-GRP.mkv"), G("Heat", 1995, V("", "Heat.1995.1080p.BluRay.x264-GRP.mkv"))),
	// versions
	gr("Movie (2010)", fs("Movie (2010) - 1080p.mkv", "Movie (2010) - 2160p.mkv"),
		G("Movie", 2010, V("1080p", "Movie (2010) - 1080p.mkv"), V("2160p", "Movie (2010) - 2160p.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) - 2160p.mkv", "Movie (2010).mkv"),
		G("Movie", 2010, V("", "Movie (2010).mkv"), V("2160p", "Movie (2010) - 2160p.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) - 4K.mkv", "Movie (2010) - 1080p.mkv", "Movie (2010) - 720p.mkv", "Movie (2010).mkv"),
		G("Movie", 2010, V("", "Movie (2010).mkv"), V("1080p", "Movie (2010) - 1080p.mkv"), V("4K", "Movie (2010) - 4K.mkv"), V("720p", "Movie (2010) - 720p.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) - Extended.mkv", "Movie (2010) - Director's Cut.mkv", "Movie (2010).mkv"),
		G("Movie", 2010, V("", "Movie (2010).mkv"), V("Director's Cut", "Movie (2010) - Director's Cut.mkv"), V("Extended", "Movie (2010) - Extended.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) {edition-Extended}.mkv", "Movie (2010).mkv"),
		G("Movie", 2010, V("", "Movie (2010).mkv"), V("Extended", "Movie (2010) {edition-Extended}.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) [1080p].mkv", "Movie (2010) [720p].mkv"),
		G("Movie", 2010, V("1080p", "Movie (2010) [1080p].mkv"), V("720p", "Movie (2010) [720p].mkv"))),
	gr("Movie (2010)", fs("Movie (2010) 1080p.mkv", "Movie (2010) 2160p.mkv"),
		G("Movie", 2010, V("1080p", "Movie (2010) 1080p.mkv"), V("2160p", "Movie (2010) 2160p.mkv"))),
	gr("Movie (2010)", fs("Movie.2010.1080p.BluRay.x264-GRP.mkv", "Movie.2010.720p.WEB-DL.x264-GRP.mkv"),
		G("Movie", 2010, V("1080p", "Movie.2010.1080p.BluRay.x264-GRP.mkv"), V("720p", "Movie.2010.720p.WEB-DL.x264-GRP.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) - 3D.mkv", "Movie (2010).mkv"),
		G("Movie", 2010, V("", "Movie (2010).mkv"), V("3D", "Movie (2010) - 3D.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) - IMAX.mkv", "Movie (2010) - Theatrical.mkv"),
		G("Movie", 2010, V("IMAX", "Movie (2010) - IMAX.mkv"), V("Theatrical", "Movie (2010) - Theatrical.mkv"))),
	// parts
	gr("Movie (2010)", fs("Movie (2010) - cd1.mkv", "Movie (2010) - cd2.mkv"), G("Movie", 2010, V("", "Movie (2010) - cd1.mkv", "Movie (2010) - cd2.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) - cd2.mkv", "Movie (2010) - cd1.mkv"), G("Movie", 2010, V("", "Movie (2010) - cd1.mkv", "Movie (2010) - cd2.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) - cd3.mkv", "Movie (2010) - cd1.mkv", "Movie (2010) - cd2.mkv"),
		G("Movie", 2010, V("", "Movie (2010) - cd1.mkv", "Movie (2010) - cd2.mkv", "Movie (2010) - cd3.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) - cd1.mkv", "Movie (2010) - cd3.mkv"), G("Movie", 2010, V("", "Movie (2010) - cd1.mkv", "Movie (2010) - cd3.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) - cd1.mkv"), G("Movie", 2010, V("", "Movie (2010) - cd1.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) - cd2.mkv"), G("Movie", 2010, V("", "Movie (2010) - cd2.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) cd1.mkv", "Movie (2010) cd2.mkv"), G("Movie", 2010, V("", "Movie (2010) cd1.mkv", "Movie (2010) cd2.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) CD 1.mkv", "Movie (2010) CD 2.mkv"), G("Movie", 2010, V("", "Movie (2010) CD 1.mkv", "Movie (2010) CD 2.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) disc1.mkv", "Movie (2010) disc2.mkv"), G("Movie", 2010, V("", "Movie (2010) disc1.mkv", "Movie (2010) disc2.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) part1.mkv", "Movie (2010) part2.mkv"), G("Movie", 2010, V("", "Movie (2010) part1.mkv", "Movie (2010) part2.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) - pt1.mkv", "Movie (2010) - pt2.mkv"), G("Movie", 2010, V("", "Movie (2010) - pt1.mkv", "Movie (2010) - pt2.mkv"))),
	gr("Movie (2010)", fs("Movie (2010) - Part 1.mkv", "Movie (2010) - Part 2.mkv"), G("Movie", 2010, V("", "Movie (2010) - Part 1.mkv", "Movie (2010) - Part 2.mkv"))),
	gr("Movie (2010)", fs("Movie.2010.CD1.avi", "Movie.2010.CD2.avi"), G("Movie", 2010, V("", "Movie.2010.CD1.avi", "Movie.2010.CD2.avi"))),
	gr("Movie (2010)", fs("Movie (2010) - 1080p - cd1.mkv", "Movie (2010) - 1080p - cd2.mkv", "Movie (2010) - 720p.mkv"),
		G("Movie", 2010, V("1080p", "Movie (2010) - 1080p - cd1.mkv", "Movie (2010) - 1080p - cd2.mkv"), V("720p", "Movie (2010) - 720p.mkv"))),
	gr("Movie (2010)", fs("Movie part a.mkv", "Movie part b.mkv"), G("Movie", 2010, V("", "Movie part a.mkv", "Movie part b.mkv"))),
	gr("Movie", fs("Movie part b.mkv", "Movie part a.mkv"), G("Movie", 0, V("", "Movie part a.mkv", "Movie part b.mkv"))),
	gr("Movie", fs("Movie - cd a.mkv", "Movie - cd b.mkv"), G("Movie", 0, V("", "Movie - cd a.mkv", "Movie - cd b.mkv"))),
	gr("Movie", fs("Movie disc a.mkv", "Movie disc b.mkv", "Movie disc c.mkv"), G("Movie", 0, V("", "Movie disc a.mkv", "Movie disc b.mkv", "Movie disc c.mkv"))),
	gr("Movie", fs("Movie.part.a.mkv", "Movie.part.b.mkv"), G("Movie", 0, V("", "Movie.part.a.mkv", "Movie.part.b.mkv"))),
	// parts that belong to the title
	gr("Harry Potter and the Deathly Hallows Part 1 (2010)", fs("Harry Potter and the Deathly Hallows Part 1 (2010).mkv", "Harry Potter and the Deathly Hallows Part 2 (2011).mkv"),
		G("Harry Potter and the Deathly Hallows Part 1", 2010, V("", "Harry Potter and the Deathly Hallows Part 1 (2010).mkv")),
		G("Harry Potter and the Deathly Hallows Part 2", 2011, V("", "Harry Potter and the Deathly Hallows Part 2 (2011).mkv"))),
	gr("Kill Bill Vol. 1 (2003)", fs("Kill Bill Vol. 1 (2003).mkv", "Kill Bill Vol. 2 (2004).mkv"),
		G("Kill Bill Vol. 1", 2003, V("", "Kill Bill Vol. 1 (2003).mkv")), G("Kill Bill Vol. 2", 2004, V("", "Kill Bill Vol. 2 (2004).mkv"))),
	gr("Kill Bill", fs("Kill Bill Vol. 1 (2003).mkv", "Kill Bill Vol. 2 (2004).mkv"),
		G("Kill Bill Vol. 1", 2003, V("", "Kill Bill Vol. 1 (2003).mkv")), G("Kill Bill Vol. 2", 2004, V("", "Kill Bill Vol. 2 (2004).mkv"))),
	gr("Dune Part Two (2024)", fs("Dune Part Two (2024).mkv", "Dune (2021).mkv"),
		G("Dune Part Two", 2024, V("", "Dune Part Two (2024).mkv")), G("Dune", 2021, V("", "Dune (2021).mkv"))),
	gr("Dune (2021)", fs("Dune (2021).mkv", "Dune Part Two (2024).mkv"),
		G("Dune", 2021, V("", "Dune (2021).mkv")), G("Dune Part Two", 2024, V("", "Dune Part Two (2024).mkv"))),
	// different movies in one folder
	gr("Movies", fs("Alien (1979).mkv", "Aliens (1986).mkv"), G("Alien", 1979, V("", "Alien (1979).mkv")), G("Aliens", 1986, V("", "Aliens (1986).mkv"))),
	gr("Alien (1979)", fs("Alien (1979).mkv", "Aliens (1986).mkv"), G("Alien", 1979, V("", "Alien (1979).mkv")), G("Aliens", 1986, V("", "Aliens (1986).mkv"))),
	gr("Alien", fs("Alien.mkv", "Aliens.mkv"), G("Alien", 0, V("", "Alien.mkv")), G("Aliens", 0, V("", "Aliens.mkv"))),
	gr("Movie (2010)", fs("Movie (2010).mkv", "Movie 2 (2012).mkv"), G("Movie", 2010, V("", "Movie (2010).mkv")), G("Movie 2", 2012, V("", "Movie 2 (2012).mkv"))),
	gr("Movie", fs("Movie.mkv", "Movie 2.mkv"), G("Movie", 0, V("", "Movie.mkv")), G("Movie 2", 0, V("", "Movie 2.mkv"))),
	gr("Movie", fs("Movie 2.mkv", "Movie.mkv"), G("Movie", 0, V("", "Movie.mkv")), G("Movie 2", 0, V("", "Movie 2.mkv"))),
	gr("Movie (2010)", fs("Movie (2010).mkv", "Movie (2011).mkv"), G("Movie", 2010, V("", "Movie (2010).mkv")), G("Movie", 2011, V("", "Movie (2011).mkv"))),
	gr("Dune", fs("Dune (1984).mkv", "Dune (2021).mkv"), G("Dune", 1984, V("", "Dune (1984).mkv")), G("Dune", 2021, V("", "Dune (2021).mkv"))),
	gr("Movie (2010)", fs("Movie (2010).mkv", "Other Film (2001).mkv"), G("Movie", 2010, V("", "Movie (2010).mkv")), G("Other Film", 2001, V("", "Other Film (2001).mkv"))),
	gr("Movie (2010)", fs("Other Film (2001).mkv", "Movie (2010).mkv"), G("Movie", 2010, V("", "Movie (2010).mkv")), G("Other Film", 2001, V("", "Other Film (2001).mkv"))),
	gr("Movie (2010)", fs("Movie (2010).mkv", "Movie (2010) - 4K.mkv", "Other Film (2001) - cd1.mkv", "Other Film (2001) - cd2.mkv"),
		G("Movie", 2010, V("", "Movie (2010).mkv"), V("4K", "Movie (2010) - 4K.mkv")),
		G("Other Film", 2001, V("", "Other Film (2001) - cd1.mkv", "Other Film (2001) - cd2.mkv"))),
	gr("Movie (2010)", fs("Movie (2010).mkv", "Other Film (2001).mkv", "Third (1999).mkv"),
		G("Movie", 2010, V("", "Movie (2010).mkv")), G("Other Film", 2001, V("", "Other Film (2001).mkv")), G("Third", 1999, V("", "Third (1999).mkv"))),
	// folder disagrees with the only file
	gr("Movie (2010)", fs("Other Film (2001).mkv"), G("Movie", 2010, V("", "Other Film (2001).mkv"))),
	gr("Movie (2010) [tmdbid-1]", fs("Totally Different.mkv"), G("Movie", 2010, V("", "Totally Different.mkv"), "id=tmdb:1")),
	gr("Movies", fs("Totally Different.mkv"), G("Totally Different", 0, V("", "Totally Different.mkv"))),
	gr("Movie", fs("Totally Different.mkv"), G("Totally Different", 0, V("", "Totally Different.mkv"))),
	gr("Movie (2010)", fs("Movie (2012).mkv"), G("Movie", 2010, V("", "Movie (2012).mkv"))),
	// samples and junk
	gr("Movie (2010)", fs("Movie (2010).mkv", "Movie (2010)-sample.mkv"), G("Movie", 2010, V("", "Movie (2010).mkv"))),
	gr("Movie (2010)", fs("Movie (2010).mkv", "sample.mkv"), G("Movie", 2010, V("", "Movie (2010).mkv"))),
	gr("Movie (2010)", fs("Movie (2010).mkv", "Sample.mkv", "movie.sample.mkv"), G("Movie", 2010, V("", "Movie (2010).mkv"))),
	gr("Movie (2010)", fs("sample.mkv"), nil...),
	gr("Movie (2010)", fs(".DS_Store", "._Movie (2010).mkv", "Movie (2010).mkv"), G("Movie", 2010, V("", "Movie (2010).mkv"))),
	gr("Movie (2010)", fs("@eaDir", "Thumbs.db", "Movie (2010).mkv"), G("Movie", 2010, V("", "Movie (2010).mkv"))),
	gr("Movie (2010)", fs("Samples.mkv"), G("Movie", 2010, V("", "Samples.mkv"))),
	// extras
	gr("Movie (2010)", fs("Movie (2010).mkv", "Movie (2010)-trailer.mkv"), G("Movie", 2010, V("", "Movie (2010).mkv"), X("Movie (2010)-trailer.mkv", ExtraTrailer, "Movie"))),
	gr("Movie (2010)", fs("Movie (2010)-trailer.mkv", "Movie (2010).mkv"), G("Movie", 2010, V("", "Movie (2010).mkv"), X("Movie (2010)-trailer.mkv", ExtraTrailer, "Movie"))),
	gr("Movie (2010)", fs("Movie (2010)-trailer.mkv"), G("Movie", 2010, X("Movie (2010)-trailer.mkv", ExtraTrailer, "Movie"))),
	gr("Movie (2010)", fs("trailer.mkv"), G("Movie", 2010, X("trailer.mkv", ExtraTrailer, ""))),
	gr("Movie (2010)", fs("Movie (2010).mkv", "trailer.mkv"), G("Movie", 2010, V("", "Movie (2010).mkv"), X("trailer.mkv", ExtraTrailer, ""))),
	gr("Movie (2010)", fs("Movie (2010).mkv", "Movie (2010)-featurette.mkv", "Movie (2010)-behindthescenes.mkv", "Movie (2010)-deleted.mkv"),
		G("Movie", 2010, V("", "Movie (2010).mkv"), X("Movie (2010)-featurette.mkv", ExtraFeaturette, "Movie"), X("Movie (2010)-behindthescenes.mkv", ExtraBehindTheScenes, "Movie"), X("Movie (2010)-deleted.mkv", ExtraDeletedScene, "Movie"))),
	gr("Movie (2010)", fs("Movie (2010).mkv", "Other Film (2001).mkv", "Other Film (2001)-trailer.mkv"),
		G("Movie", 2010, V("", "Movie (2010).mkv")), G("Other Film", 2001, V("", "Other Film (2001).mkv"), X("Other Film (2001)-trailer.mkv", ExtraTrailer, "Other Film"))),
	gr("Movies", fs("Heat (1995).mkv", "Heat (1995)-trailer.mkv", "Se7en (1995).mkv", "Se7en (1995)-trailer.mkv"),
		G("Heat", 1995, V("", "Heat (1995).mkv"), X("Heat (1995)-trailer.mkv", ExtraTrailer, "Heat")), G("Se7en", 1995, V("", "Se7en (1995).mkv"), X("Se7en (1995)-trailer.mkv", ExtraTrailer, "Se7en"))),
	gr("Movie (2010)", fs("Movie (2010).mkv", "Unknown Thing-trailer.mkv"), G("Movie", 2010, V("", "Movie (2010).mkv"), X("Unknown Thing-trailer.mkv", ExtraTrailer, "Unknown Thing"))),
	gr("Movie (2010)", fs("Movie (2010).mkv", "Movie (2010) - Trailer.mkv", "Movie (2010) - Trailer 2.mkv"),
		G("Movie", 2010, V("", "Movie (2010).mkv"), X("Movie (2010) - Trailer.mkv", ExtraTrailer, "Movie"), X("Movie (2010) - Trailer 2.mkv", ExtraTrailer, "Movie"))),
	// duplicates differing only by extension, two files same label
	// folder name forms
	gr("The Matrix (1999)", fs("The.Matrix.1999.1080p.BluRay.x264-GRP.mkv"), G("The Matrix", 1999, V("", "The.Matrix.1999.1080p.BluRay.x264-GRP.mkv"))),
	gr("Spider-Man No Way Home (2021)", fs("Spider-Man.No.Way.Home.2021.1080p.mkv", "Spider-Man.No.Way.Home.2021.2160p.mkv"),
		G("Spider-Man No Way Home", 2021, V("1080p", "Spider-Man.No.Way.Home.2021.1080p.mkv"), V("2160p", "Spider-Man.No.Way.Home.2021.2160p.mkv"))),
	gr("Tron - Legacy (2010)", fs("Tron Legacy (2010).mkv"), G("Tron - Legacy", 2010, V("", "Tron Legacy (2010).mkv"))),
	gr("Mr. & Mrs. Smith (2005)", fs("Mr and Mrs Smith (2005).mkv"), G("Mr. & Mrs. Smith", 2005, V("", "Mr and Mrs Smith (2005).mkv"))),
	gr("Amélie (2001)", fs("Amélie (2001).mkv", "Amélie (2001) - 4K.mkv"), G("Amélie", 2001, V("", "Amélie (2001).mkv"), V("4K", "Amélie (2001) - 4K.mkv"))),
	gr("千と千尋の神隠し (2001)", fs("千と千尋の神隠し (2001).mkv"), G("千と千尋の神隠し", 2001, V("", "千と千尋の神隠し (2001).mkv"))),
	gr("1917 (2019)", fs("1917 (2019).mkv", "1917 (2019) - 4K.mkv"), G("1917", 2019, V("", "1917 (2019).mkv"), V("4K", "1917 (2019) - 4K.mkv"))),
	gr("300 (2006)", fs("300 (2006).mkv", "300 (2006) - 1080p.mkv"), G("300", 2006, V("", "300 (2006).mkv"), V("1080p", "300 (2006) - 1080p.mkv"))),
	gr("Blade Runner (1982)", fs("Blade Runner (1982) {edition-Final Cut}.mkv", "Blade Runner (1982) {edition-Theatrical Cut}.mkv", "Blade Runner (1982) {edition-Director's Cut}.mkv"),
		G("Blade Runner", 1982, V("Director's Cut", "Blade Runner (1982) {edition-Director's Cut}.mkv"), V("Final Cut", "Blade Runner (1982) {edition-Final Cut}.mkv"), V("Theatrical Cut", "Blade Runner (1982) {edition-Theatrical Cut}.mkv"))),
	gr("The Extended Family (2008)", fs("The Extended Family (2008).mkv"), G("The Extended Family", 2008, V("", "The Extended Family (2008).mkv"))),
	gr("The Extended Family", fs("The Extended Family.mkv", "The Extended Family - Extended.mkv"), G("The Extended Family", 0, V("", "The Extended Family.mkv"), V("Extended", "The Extended Family - Extended.mkv"))),
	gr("Movie (2010)", fs("Movie (2010).MKV", "Movie (2010) - 1080p.MKV"), G("Movie", 2010, V("", "Movie (2010).MKV"), V("1080p", "Movie (2010) - 1080p.MKV"))),
	gr("Movie (2010)", fs("sub/Movie (2010).mkv"), G("Movie", 2010, V("", "sub/Movie (2010).mkv"))),
}

// collection builds a folder with n unrelated movies.
func collection(n int) ([]string, []wantGroup) {
	var files []string
	var want []wantGroup
	words := []string{"Alpha", "Bravo", "Charlie", "Delta", "Echo", "Foxtrot", "Golf", "Hotel", "India", "Juliet"}
	for i := 0; i < n; i++ {
		title := words[i%len(words)] + " " + strconv.Itoa(1000+i)
		f := fmt.Sprintf("%s (%d).mkv", title, 1950+i%70)
		files = append(files, f)
		want = append(want, G(title, 1950+i%70, V("", f)))
	}
	return files, want
}

func TestTTGroupMovieFolder(t *testing.T) {
	rows := append(append([]grow{}, plainGroups...), genGroupRows()...)
	cf, cw := collection(10)
	rows = append(rows, gr("Collection", cf, cw...))
	cf, cw = collection(10)
	rows = append(rows, gr("Alpha 1000 (1950)", cf, cw...))
	sort.SliceStable(rows, func(i, j int) bool { return false })
	n := 0
	for i, r := range rows {
		n++
		o := map[string]string{}
		if r.bug != "" {
			o["bug"] = r.bug
		}
		run(t, i, r.folder+" :: "+strings.Join(r.files, " | "), o, func(t *testing.T) {
			got := gotGroups(GroupMovieFolder(r.folder, r.files))
			if want := wantString(r.want); got != want {
				t.Errorf("GroupMovieFolder(%q, %q)\n got:\n%s\nwant:\n%s", r.folder, r.files, got, want)
			}
		})
	}
	t.Logf("%d group scenarios", n)
}

// Scenarios whose exact shape is a convention call: assert the invariants
// that matter (every file appears exactly once, nothing is dropped or
// duplicated) rather than a layout.
func TestTTGroupMovieFolderInvariants(t *testing.T) {
	cases := []struct {
		folder string
		files  []string
	}{
		{"Movie (2010)", fs("Movie (2010) - 1080p.mkv", "Movie (2010) - 1080p.mp4")},
		{"Movie (2010)", fs("Movie (2010).mkv", "Movie (2010).mp4")},
		{"Movie (2010)", fs("Movie (2010) - cd1.mkv", "Movie (2010) - cd1.avi")},
		{"2012 (2009)", fs("2012 (2009).mkv", "2012.2009.1080p.BluRay.x264-GRP.mkv")},
		{"Movie (2010)", fs("Movie (2010) - 1080p.mkv", "Movie (2010) - 1080p - Copy.mkv")},
		{"Movie (2010)", fs("Movie (2010).mkv", "Movie (2010) (1).mkv", "Movie (2010) (2).mkv")},
		{"Movie (2010)", fs("Movie (2010) - 4K.mkv", "Movie (2010) [4K].mkv", "Movie (2010) 2160p.mkv")},
		{"Movies", fs("A.mkv", "B.mkv", "C.mkv", "D.mkv")},
		{"", fs("Movie (2010).mkv", "Movie (2010)-trailer.mkv")},
		{"Movie (2010)", fs("-trailer.mkv", "trailer.mkv", "trailer2.mkv")},
	}
	for i, c := range cases {
		t.Run(fmt.Sprintf("%02d", i), func(t *testing.T) {
			gs := GroupMovieFolder(c.folder, c.files)
			seen := map[string]int{}
			labels := map[string]map[string]bool{}
			for gi, g := range gs {
				labels[strconv.Itoa(gi)] = map[string]bool{}
				for _, v := range g.Versions {
					for _, f := range v.Files {
						seen[f]++
					}
				}
				for _, e := range g.Extras {
					seen[e.File]++
				}
			}
			want := map[string]int{}
			for _, f := range c.files {
				want[f]++
			}
			for f, n := range want {
				if seen[f] != n && !(seen[f] >= 1 && n > 1) {
					t.Errorf("file %q appears %d times in the result, want %d", f, seen[f], n)
				}
			}
		})
	}
}

// Duplicates that differ only by extension must stay distinguishable.
func TestTTGroupDuplicateLabels(t *testing.T) {
	for _, files := range [][]string{
		fs("Movie (2010).mkv", "Movie (2010).mp4"),
		fs("Movie (2010) - 1080p.mkv", "Movie (2010) - 1080p.mp4"),
		fs("Movie (2010) - cd1.mkv", "Movie (2010) - cd1.avi"),
	} {
		run(t, 0, strings.Join(files, "|"), map[string]string{}, func(t *testing.T) {
			gs := GroupMovieFolder("Movie (2010)", files)
			seen := map[string]bool{}
			for _, g := range gs {
				for _, v := range g.Versions {
					if seen[v.Label] {
						t.Errorf("duplicate version label %q in %+v", v.Label, gs)
					}
					seen[v.Label] = true
				}
			}
		})
	}
}

func timeIt(f func()) time.Duration {
	best := time.Duration(1 << 62)
	for i := 0; i < 3; i++ {
		s := time.Now()
		f()
		if d := time.Since(s); d < best {
			best = d
		}
	}
	return best
}

func TestTTGroupMovieFolderLarge(t *testing.T) {
	mk := func(n int, f func(i int) string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = f(i)
		}
		return out
	}
	gens := map[string]func(i int) string{
		"unrelated movies":  func(i int) string { return fmt.Sprintf("Film %d (%d).mkv", i, 1950+i%70) },
		"versions":          func(i int) string { return fmt.Sprintf("Movie (2010) - v%d.mkv", i) },
		"parts":             func(i int) string { return fmt.Sprintf("Movie (2010) - cd%d.mkv", i+1) },
		"same name":         func(i int) string { return "Movie (2010).mkv" },
		"extras":            func(i int) string { return fmt.Sprintf("Movie (2010)-trailer%d.mkv", i) },
		"scene dupes":       func(i int) string { return fmt.Sprintf("Movie.2010.1080p.BluRay.x264-GRP%d.mkv", i) },
		"resolution labels": func(i int) string { return fmt.Sprintf("Movie (2010) %dp.mkv", 100+i) },
	}
	for name, g := range gens {
		t.Run(name, func(t *testing.T) {
			small, big := mk(500, g), mk(2000, g)
			var n int
			d1 := timeIt(func() { n = len(GroupMovieFolder("Movie (2010)", small)) })
			d2 := timeIt(func() { n = len(GroupMovieFolder("Movie (2010)", big)) })
			_ = n
			t.Logf("500 files: %v, 2000 files: %v", d1, d2)
			if d2 > 3*time.Second {
				t.Errorf("2000 files took %v", d2)
			}
			// linear work grows 4x; quadratic 16x. Allow generous slack for noise.
			if d2 > 10*d1+30*time.Millisecond {
				t.Errorf("super-linear: 500 files %v, 2000 files %v", d1, d2)
			}
		})
	}
}
