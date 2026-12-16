package naming

import (
	"regexp"
	"sort"
	"strings"
)

// ExtraKind is the kind of an extra, matching items.extra_kind in the schema.
type ExtraKind string

// Extra kinds. The empty kind means "not an extra".
const (
	ExtraNone            ExtraKind = ""
	ExtraTrailer         ExtraKind = "trailer"
	ExtraBehindTheScenes ExtraKind = "behind_the_scenes"
	ExtraDeletedScene    ExtraKind = "deleted_scene"
	ExtraFeaturette      ExtraKind = "featurette"
	ExtraInterview       ExtraKind = "interview"
	ExtraScene           ExtraKind = "scene"
	ExtraShort           ExtraKind = "short"
	ExtraOther           ExtraKind = "other"
)

// Movie is what a movie folder or file name says.
type Movie struct {
	Title      string
	Year       int
	IDs        IDs
	Version    string    // version label: "1080p", "Director's Cut", "4K"; "" for the default
	Part       int       // 1-based part of a stacked movie, 0 when not stacked
	Extra      ExtraKind // set when the file is an extra
	Edition    string    // edition found anywhere in the name
	Resolution string    // resolution tag as written
}

var extraFolders = map[string]ExtraKind{
	"trailers": ExtraTrailer, "trailer": ExtraTrailer,
	"behind the scenes": ExtraBehindTheScenes, "behindthescenes": ExtraBehindTheScenes,
	"deleted scenes": ExtraDeletedScene, "deleted": ExtraDeletedScene, "deletedscenes": ExtraDeletedScene,
	"featurettes": ExtraFeaturette, "featurette": ExtraFeaturette,
	"interviews": ExtraInterview, "interview": ExtraInterview,
	"scenes": ExtraScene, "shorts": ExtraShort,
	"extras": ExtraOther, "extra": ExtraOther, "other": ExtraOther, "others": ExtraOther,
}

// ExtraFolderKind reports whether a folder name marks its files as extras.
// "Specials" is deliberately not an extra folder: in a show it is season 0.
//
//	ExtraFolderKind("Behind The Scenes") -> ExtraBehindTheScenes, true
//	ExtraFolderKind("deleted_scenes")    -> ExtraDeletedScene, true
//	ExtraFolderKind("Specials")          -> "", false
func ExtraFolderKind(name string) (ExtraKind, bool) {
	k, ok := extraFolders[strings.Join(normWords(lastElem(name)), " ")]
	return k, ok
}

type extraSuffix struct {
	words     string // space-separated, lower case
	kind      ExtraKind
	dashsOnly bool // ambiguous words need an explicit "-" separator
}

// Longest first so "deleted scene" wins over "scene".
var extraSuffixes = []extraSuffix{
	{"behind the scenes", ExtraBehindTheScenes, false},
	{"behindthescenes", ExtraBehindTheScenes, false},
	{"deleted scenes", ExtraDeletedScene, false},
	{"deletedscenes", ExtraDeletedScene, false},
	{"deleted scene", ExtraDeletedScene, false},
	{"deletedscene", ExtraDeletedScene, false},
	{"featurette", ExtraFeaturette, false},
	{"interview", ExtraInterview, true},
	{"trailer", ExtraTrailer, false},
	{"deleted", ExtraDeletedScene, true},
	{"scene", ExtraScene, true},
	{"short", ExtraShort, true},
	{"other", ExtraOther, true},
	{"extra", ExtraOther, true},
}

// extraBySuffix detects "Movie-trailer", "Movie.featurette", "Movie trailer 2"
// and a bare "trailer". It returns the kind and the name without the suffix.
func extraBySuffix(base string) (ExtraKind, string) {
	s := strings.TrimRight(base, " ")
	trimmed := strings.TrimRight(s, "0123456789")
	if trimmed != s {
		trimmed = strings.TrimRight(trimmed, " ._-")
	}
	low := strings.Map(func(r rune) rune {
		if r == '.' || r == '_' {
			return ' '
		}
		if r >= 'A' && r <= 'Z' {
			return r + 32
		}
		return r
	}, trimmed)
	if low == "trailer" {
		return ExtraTrailer, ""
	}
	for _, e := range extraSuffixes {
		if !strings.HasSuffix(low, e.words) || len(low) == len(e.words) {
			continue
		}
		at := len(low) - len(e.words)
		sep := low[at-1]
		if sep != '-' && (e.dashsOnly || sep != ' ') {
			continue
		}
		prefix := strings.TrimRight(trimmed[:at-1], " ._-")
		// A plain space before the word only marks an extra after a closing
		// bracket ("Movie (2010) trailer"); "The Making of Trailer" is a title.
		if strings.Trim(trimmed[len(prefix):at], " ") == "" && prefix != "" && !strings.ContainsRune(")]}", rune(prefix[len(prefix)-1])) {
			continue
		}
		switch lowerASCII(strings.TrimSpace(strings.Map(sepToSpace, strings.ReplaceAll(prefix, ".", " ")))) {
		case "", "the", "a", "an":
			continue // "The Interview", "A Short" are titles
		}
		return e.kind, prefix
	}
	return ExtraNone, base
}

// ParseMovieFolder reads a movie folder name.
//
//	ParseMovieFolder("The Matrix (1999) [imdbid-tt0133093]")
//	    -> {Title: "The Matrix", Year: 1999, IDs: {"imdb": "tt0133093"}}
//	ParseMovieFolder("Blade.Runner.2049.2017.2160p.UHD") -> {Title: "Blade Runner 2049", Year: 2017, ...}
func ParseMovieFolder(name string) Movie {
	return movieFrom(analyse(tokenize(lastElem(name))), lastElem(name))
}

// ParseMovieFile reads a movie file name or a relative path ending in one.
// Parent folders named like extras folders ("Trailers", "Extras") make the
// file an extra.
//
//	ParseMovieFile("Movie (2010) - 1080p.mkv")            -> {Title: "Movie", Year: 2010, Version: "1080p"}
//	ParseMovieFile("Movie (2010) - Director's Cut.mkv")   -> {..., Version: "Director's Cut"}
//	ParseMovieFile("Movie (2010) {edition-Extended}.mkv") -> {..., Version: "Extended", Edition: "Extended"}
//	ParseMovieFile("Movie (2010) [4K].mkv")               -> {..., Version: "4K"}
//	ParseMovieFile("Movie (2010) - cd2.avi")              -> {..., Part: 2}
//	ParseMovieFile("Movie (2010)-trailer.mkv")            -> {..., Extra: ExtraTrailer}
//	ParseMovieFile("Movie (2010)/Featurettes/Making of.mkv") -> {Title: "Making of", Extra: ExtraFeaturette}
func ParseMovieFile(path string) Movie {
	base := stripKnownExt(path)
	for _, p := range parentElems(path) {
		if k, ok := ExtraFolderKind(p); ok {
			m := movieFrom(analyse(tokenize(base)), base)
			m.Extra, m.Version, m.Part = k, "", 0
			return m
		}
	}
	kind, rest := extraBySuffix(base)
	if kind != ExtraNone {
		m := Movie{Extra: kind}
		if rest != "" {
			m = movieFrom(analyse(tokenize(rest)), rest)
			m.Extra, m.Version, m.Part = kind, "", 0
		}
		return m
	}
	return movieFrom(analyse(tokenize(base)), base)
}

func movieFrom(a analysis, raw string) Movie {
	m := Movie{Title: a.Title.Title, Year: a.Year, IDs: a.IDs, Edition: a.Edition, Resolution: a.Resolution}
	if m.Title == "" {
		m.Title = fallbackTitle(raw)
	}
	m.Part, m.Version = partAndLabel(a.rest, a.Edition)
	return m
}

// partAndLabel reads the part number and version label out of the tokens
// that follow a title.
func partAndLabel(rest []token, edition string) (int, string) {
	part := 0
	var kept []token
	for i := 0; i < len(rest); {
		if p, n := partAt(rest, i); n > 0 && part == 0 {
			part = p
			i += n
			continue
		}
		if p, n := letterPartAt(rest, i); n > 0 && part == 0 {
			part = p
			i += n
			continue
		}
		kept = append(kept, rest[i])
		i++
	}
	for len(kept) > 0 && kept[len(kept)-1].kind == tDash {
		kept = kept[:len(kept)-1]
	}
	if len(kept) == 0 {
		return part, edition
	}
	switch first := kept[0]; {
	case first.kind == tDash:
		return part, joinToks(kept[1:])
	case first.kind == tSquare || first.kind == tParen:
		if !isHash(first.text) {
			return part, first.text
		}
	}
	return part, edition
}

// letterPartAt recognises a lettered part, "cd a" or "part b", at toks[i].
func letterPartAt(toks []token, i int) (part, n int) {
	if i+1 >= len(toks) || toks[i].kind != tWord || toks[i+1].kind != tWord || !partWords[lowerASCII(toks[i].text)] {
		return 0, 0
	}
	if l := toks[i+1].text; len(l) == 1 && l[0]|0x20 >= 'a' && l[0]|0x20 <= 'd' {
		return int(l[0]|0x20-'a') + 1, 2
	}
	return 0, 0
}

// isHash spots CRC tags such as [ABCD1234].
func isHash(s string) bool {
	if len(s) != 8 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i] | 0x20
		if !isDigit(s[i]) && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// MovieVersion is one playable version of a movie: one file, or several
// stacked parts in order.
type MovieVersion struct {
	Label string   // "" for the default version
	Files []string // file names as given, in part order
}

// MovieExtra is an extra file found among a movie's files.
type MovieExtra struct {
	File  string
	Kind  ExtraKind
	Title string
}

// MovieGroup is one movie found in a folder.
type MovieGroup struct {
	Title    string
	Year     int
	IDs      IDs
	Versions []MovieVersion // the default version ("" label) first, then by label
	Extras   []MovieExtra
}

// GroupMovieFolder groups the video file names found directly in one movie
// folder. The first group is the movie the folder is named for; any further
// groups are unrelated movies that happen to share the folder, each its own
// movie. Files that name the folder's movie (by parsed title, or by starting
// with the folder's title) become its versions and parts; extras by suffix
// attach to the movie whose title they carry, else to the first group.
//
//	GroupMovieFolder("Movie (2010)", []string{
//	    "Movie (2010) - 1080p.mkv", "Movie (2010) - 2160p.mkv",
//	    "Movie (2010)-trailer.mkv", "Other Film (2001).mkv"})
//	-> [{Title: "Movie", Year: 2010,
//	     Versions: [{"1080p", [..1080p.mkv]}, {"2160p", [..2160p.mkv]}],
//	     Extras: [{"Movie (2010)-trailer.mkv", trailer, "Movie"}]},
//	    {Title: "Other Film", Year: 2001, Versions: [{"", ["Other Film (2001).mkv"]}]}]
//
// When no file matches the folder and all files are one movie, that movie is
// the folder's: titled after the folder if the folder carries a year or ids,
// else after the files. Ignored and sample names are skipped.
func GroupMovieFolder(folder string, files []string) []MovieGroup {
	fm := ParseMovieFolder(folder)
	ftoks := normToks(tokenize(fm.Title))
	type member struct {
		file  string
		m     Movie
		label string
		part  int
	}
	type bucket struct {
		key     string
		main    bool // named like the folder
		title   string
		year    int
		ids     IDs
		members []member
	}
	var buckets []*bucket
	byKey := map[string]*bucket{}
	get := func(key string, main bool, title string, year int, ids IDs) *bucket {
		if b := byKey[key]; b != nil {
			return b
		}
		b := &bucket{key: key, main: main, title: title, year: year, ids: ids}
		byKey[key] = b
		buckets = append(buckets, b)
		return b
	}
	// mainFor returns the folder's bucket for a file of the given year. A
	// folder without a year takes the year from its files, and files with
	// different years are different movies (Dune 1984, Dune 2021).
	mainFor := func(year int) *bucket {
		if fm.Year != 0 {
			return get("\x00folder", true, fm.Title, fm.Year, fm.IDs)
		}
		return get("\x00folder\x00"+itoa(year), true, fm.Title, year, fm.IDs)
	}
	var extras []member
	for _, f := range files {
		if IsIgnoredName(f) {
			continue
		}
		m := ParseMovieFile(lastElem(f))
		if m.Extra != ExtraNone {
			extras = append(extras, member{file: f, m: m})
			continue
		}
		if len(ftoks) > 0 {
			sameYear := m.Year == 0 || fm.Year == 0 || m.Year == fm.Year
			if norm(m.Title) == norm(fm.Title) && sameYear {
				b := mainFor(m.Year)
				b.members = append(b.members, member{f, m, m.Version, m.Part})
				continue
			}
			if rest, ok := afterPrefix(tokenize(stripKnownExt(lastElem(f))), ftoks, fm.Year); ok && sameYear {
				part, label := partAndLabel(rest, m.Edition)
				b := mainFor(m.Year)
				b.members = append(b.members, member{f, m, label, part})
				continue
			}
		}
		key := norm(m.Title) + "\x00" + itoa(m.Year)
		b := get(key, false, m.Title, m.Year, m.IDs)
		b.members = append(b.members, member{f, m, m.Version, m.Part})
	}
	if fm.Year == 0 {
		// Year-less files of the folder's movie join the one dated version
		// when there is exactly one; with several dates they stay apart.
		var dated []*bucket
		undated := byKey["\x00folder\x000"]
		for _, b := range buckets {
			if b.main && b.year != 0 {
				dated = append(dated, b)
			}
		}
		if len(dated) == 1 && undated != nil {
			dated[0].members = append(undated.members, dated[0].members...)
			kept := buckets[:0]
			for _, b := range buckets {
				if b != undated {
					kept = append(kept, b)
				}
			}
			buckets = kept
		}
		for _, b := range buckets {
			if b.main {
				for _, mb := range b.members {
					b.ids = mergeIDs(b.ids, mb.m.IDs)
				}
			}
		}
	}
	// The folder's movie goes first.
	sort.SliceStable(buckets, func(i, j int) bool { return buckets[i].main && !buckets[j].main })
	if len(buckets) == 1 && !buckets[0].main && (fm.Year != 0 || len(fm.IDs) > 0) {
		buckets[0].title, buckets[0].year, buckets[0].ids = fm.Title, fm.Year, mergeIDs(fm.IDs, buckets[0].ids)
	}
	if len(buckets) == 0 && len(extras) > 0 {
		buckets = append(buckets, &bucket{key: "\x00folder", main: true, title: fm.Title, year: fm.Year, ids: fm.IDs})
	}
	out := make([]MovieGroup, len(buckets))
	for i, b := range buckets {
		g := MovieGroup{Title: b.title, Year: b.year, IDs: b.ids}
		byLabel := map[string][]member{}
		var labels []string
		for _, mb := range b.members {
			if _, seen := byLabel[mb.label]; !seen {
				labels = append(labels, mb.label)
			}
			byLabel[mb.label] = append(byLabel[mb.label], mb)
		}
		for _, l := range labels {
			ms := byLabel[l]
			names := make([]string, len(ms))
			parts := make([]int, len(ms))
			for k, mb := range ms {
				names[k], parts[k] = mb.file, mb.part
			}
			if len(ms) == 1 {
				g.Versions = append(g.Versions, MovieVersion{l, names})
				continue
			}
			if !distinctPositive(parts) {
				parts = letterParts(names)
			}
			if distinctPositive(parts) {
				idx := make([]int, len(ms))
				for k := range idx {
					idx[k] = k
				}
				sort.Slice(idx, func(x, y int) bool { return parts[idx[x]] < parts[idx[y]] })
				v := MovieVersion{Label: l}
				for _, k := range idx {
					v.Files = append(v.Files, names[k])
				}
				g.Versions = append(g.Versions, v)
				continue
			}
			// Same label, no stacking: tell them apart by resolution, else by
			// file name; uniqueLabels settles what is still the same.
			res := make([]string, len(ms))
			for k, mb := range ms {
				res[k] = strings.TrimSpace(l + " " + mb.m.Resolution)
			}
			if !distinctStrings(res) {
				byName := make([]string, len(ms))
				for k, mb := range ms {
					byName[k] = stripKnownExt(lastElem(mb.file))
				}
				if distinctStrings(byName) {
					res = byName
				}
			}
			for k := range ms {
				g.Versions = append(g.Versions, MovieVersion{res[k], names[k : k+1]})
			}
		}
		uniqueLabels(g.Versions)
		sort.SliceStable(g.Versions, func(x, y int) bool {
			lx, ly := g.Versions[x].Label, g.Versions[y].Label
			if (lx == "") != (ly == "") {
				return lx == ""
			}
			return lx < ly
		})
		out[i] = g
	}
	for _, e := range extras {
		target := -1
		if e.m.Title != "" {
			for pass := 0; pass < 2 && target < 0; pass++ {
				for i, b := range buckets {
					if norm(b.title) == norm(e.m.Title) && (pass == 1 || e.m.Year == 0 || b.year == e.m.Year) {
						target = i
						break
					}
				}
			}
		}
		if target < 0 {
			target = 0
		}
		out[target].Extras = append(out[target].Extras, MovieExtra{File: e.file, Kind: e.m.Extra, Title: e.m.Title})
	}
	return out
}

// uniqueLabels makes version labels unique within one movie, so a scanner
// can key versions by label. Labels that collide get the container appended
// ("1080p mkv", "1080p mp4"); labels that still collide get a counter
// (" 2", " 3", ...) in input order. The result does not depend on anything
// but the input, and the work is linear in the number of versions.
func uniqueLabels(vs []MovieVersion) {
	count := make(map[string]int, len(vs))
	for _, v := range vs {
		count[v.Label]++
	}
	dup := false
	for k := range vs {
		if count[vs[k].Label] > 1 {
			_, ext := SplitExt(vs[k].Files[0])
			vs[k].Label = strings.TrimSpace(vs[k].Label + " " + ext)
			dup = true
		}
	}
	if !dup {
		return
	}
	used := make(map[string]bool, len(vs))
	for _, v := range vs {
		used[v.Label] = false
	}
	next := map[string]int{}
	for k := range vs {
		l := vs[k].Label
		if !used[l] {
			used[l] = true
			continue
		}
		n := next[l]
		if n < 2 {
			n = 2
		}
		for {
			cand := strings.TrimSpace(l + " " + itoa(n))
			if _, taken := used[cand]; !taken {
				vs[k].Label = cand
				used[cand] = true
				break
			}
			n++
		}
		next[l] = n + 1
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 && i > 1 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

func mergeIDs(a, b IDs) IDs {
	if len(a) == 0 {
		return b
	}
	out := IDs{}
	for k, v := range b {
		out[k] = v
	}
	for k, v := range a {
		out[k] = v
	}
	return out
}

func distinctPositive(parts []int) bool {
	seen := map[int]bool{}
	for _, p := range parts {
		if p <= 0 || seen[p] {
			return false
		}
		seen[p] = true
	}
	return true
}

func distinctStrings(ss []string) bool {
	seen := map[string]bool{}
	for _, s := range ss {
		if seen[s] {
			return false
		}
		seen[s] = true
	}
	return true
}

var letterPartRE = regexp.MustCompile(`(?i)^(.*?)[ ._-]*(?:cd|dvd|disc|disk|part|pt)[ ._-]*([a-d])$`)

// letterParts stacks "Movie part a" / "Movie part b" when every name differs
// only in that letter; otherwise it returns zeros.
func letterParts(names []string) []int {
	parts := make([]int, len(names))
	key := ""
	for i, n := range names {
		sm := letterPartRE.FindStringSubmatch(stripKnownExt(lastElem(n)))
		if sm == nil {
			return make([]int, len(names))
		}
		k := lowerASCII(sm[1])
		if i > 0 && k != key {
			return make([]int, len(names))
		}
		key = k
		parts[i] = int(lowerASCII(sm[2])[0]-'a') + 1
	}
	return parts
}

// normToks lists the normalised non-empty texts of tokens.
func normToks(toks []token) []string {
	var out []string
	for _, t := range toks {
		if n := norm(t.text); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// afterPrefix matches the folder title (and optionally its year) at the start
// of a file's tokens and returns the remaining tokens.
func afterPrefix(toks []token, prefix []string, year int) ([]token, bool) {
	toks, _, _ = prepare(toks)
	i, k := 0, 0
	for i < len(toks) && k < len(prefix) {
		n := norm(toks[i].text)
		if n == "" {
			i++
			continue
		}
		if n != prefix[k] {
			return nil, false
		}
		i++
		k++
	}
	if k < len(prefix) {
		return nil, false
	}
	if year != 0 {
		for j := i; j < len(toks); j++ {
			if toks[j].kind == tDash {
				continue
			}
			if y, ok := tokYear(toks[j]); ok && y == year {
				i = j + 1
			}
			break
		}
	}
	rest := toks[i:]
	// "Movie 2" next to "Movie" is a sequel, not a version: what follows the
	// prefix must look like a label, part or tags.
	letter := len(rest) == 2 && partWords[lowerASCII(rest[0].text)] && len(rest[1].text) == 1 && rest[1].text[0]|0x20 >= 'a' && rest[1].text[0]|0x20 <= 'd'
	if len(rest) > 0 && rest[0].kind == tWord && !letter && !isStrongTok(rest[0]) && weakRunEnd(rest, 0, len(rest)) != len(rest) {
		return nil, false
	}
	return rest, true
}
