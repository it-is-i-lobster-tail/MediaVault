package naming

import "strings"

// Series is what a series folder name says.
type Series struct {
	Title string
	Year  int
	IDs   IDs
}

// ParseSeriesFolder reads a series folder name. Season-pack names lose the
// season marker and everything after it.
//
//	ParseSeriesFolder("Doctor Who (2005) [tvdbid-78804]")
//	    -> {Title: "Doctor Who", Year: 2005, IDs: {"tvdb": "78804"}}
//	ParseSeriesFolder("The Office (US)") -> {Title: "The Office (US)"}
//	ParseSeriesFolder("Breaking.Bad.S01-S05.COMPLETE.1080p.BluRay") -> {Title: "Breaking Bad"}
//	ParseSeriesFolder("Breaking Bad Season 1-3") -> {Title: "Breaking Bad"}
func ParseSeriesFolder(name string) Series {
	raw := lastElem(name)
	toks := tokenize(raw)
	a := analyse(toks[:seriesPackCut(toks)])
	if a.Title.Title == "" {
		a.Title.Title = fallbackTitle(raw)
	}
	return Series{Title: a.Title.Title, Year: a.Year, IDs: a.IDs}
}

var packWords = toSet("series", "season", "seasons", "collection", "pack", "boxset", "box")

// seriesPackCut returns where the series name in a season-pack folder name
// ends: before "S01", "S01-S05", "Season 1", "Season 1-3", or a "Complete"
// that is followed by pack words or release tags. The name before the cut
// must keep a title word.
func seriesPackCut(toks []token) int {
	for i := 1; i < len(toks); i++ {
		t := toks[i]
		if t.kind != tWord || !hasTitleWord(toks[:i]) {
			continue
		}
		lw := lowerASCII(t.text)
		if isSeasonPackWord(lw) {
			return i
		}
		if isSeasonWord(lw) || lw == "seasons" {
			if i+1 < len(toks) && toks[i+1].kind == tWord && isSeasonRange(toks[i+1].text) {
				return i
			}
		}
		if lw == "complete" {
			if i+1 == len(toks) {
				return i
			}
			n := toks[i+1]
			if n.kind != tWord || packWords[lowerASCII(n.text)] || isStrongTok(n) || isSeasonPackWord(lowerASCII(n.text)) {
				return i
			}
		}
	}
	return len(toks)
}

// isSeasonPackWord matches "s01", "s1-s5", "s01-05" and "s01e01".
func isSeasonPackWord(lw string) bool {
	if len(lw) < 2 || lw[0] != 's' || !isDigit(lw[1]) {
		return false
	}
	j := digitsAt(lw, 1)
	if j-1 > 4 {
		return false
	}
	rest := lw[j:]
	switch {
	case rest == "":
		return true
	case rest[0] == '-':
		r := strings.TrimPrefix(rest[1:], "s")
		return r != "" && len(r) <= 4 && allDigits(r)
	case rest[0] == 'e':
		return len(rest) > 1 && isDigit(rest[1])
	}
	return false
}

// isSeasonRange matches "1", "01", "1-3".
func isSeasonRange(s string) bool {
	a, b, _ := strings.Cut(s, "-")
	return a != "" && len(a) <= 4 && allDigits(a) && (b == "" || len(b) <= 4 && allDigits(b))
}

// seasonWords are season words in the languages libraries commonly use.
// ASCII ones are compared after an ASCII case fold, the others with
// strings.EqualFold on a slice of the same byte length.
var seasonWords = []string{"season", "series", "staffel", "saison", "temporada", "stagione", "seizoen", "sezon", "kausi", "säsong", "sæson", "sesong", "сезон", "シーズン", "시즌"}

func isSeasonWord(lw string) bool {
	for _, w := range seasonWords {
		if strings.EqualFold(lw, w) {
			return true
		}
	}
	return false
}

// spelledNumbers maps "one" ... "twenty" for "Season One".
var spelledNumbers = func() map[string]int {
	m := map[string]int{}
	for i, w := range strings.Fields("one two three four five six seven eight nine ten eleven twelve thirteen fourteen fifteen sixteen seventeen eighteen nineteen twenty") {
		m[w] = i + 1
	}
	return m
}()

// hasFoldPrefix reports whether s[i:] starts with w, ignoring case. The
// comparison is on a slice of exactly len(w) bytes, so it never shifts
// offsets; ASCII words are compared on the ASCII-folded string.
func hasFoldPrefix(s string, i int, w string) bool {
	return i >= 0 && i+len(w) <= len(s) && strings.EqualFold(s[i:i+len(w)], w)
}

// ParseSeasonFolder reads a season folder name. Specials are season 0.
//
//	ParseSeasonFolder("Season 01")           -> 1, true
//	ParseSeasonFolder("S02")                 -> 2, true
//	ParseSeasonFolder("Series 3")            -> 3, true  (UK usage)
//	ParseSeasonFolder("Staffel 1")           -> 1, true
//	ParseSeasonFolder("Season One")          -> 1, true
//	ParseSeasonFolder("Сезон 1"), ("シーズン1"), ("第1季"), ("第1期"), ("시즌 1") -> 1, true
//	ParseSeasonFolder("Season 1 - Pilots")   -> 1, true
//	ParseSeasonFolder("Specials")            -> 0, true
//	ParseSeasonFolder("Season 00")           -> 0, true
//	ParseSeasonFolder("Extras")              -> 0, false
//	ParseSeasonFolder("Season 1-3"), ("S01-S03"), ("Season 1.5"), ("01") -> 0, false
//
// A bare number is not a season folder: "1" or "01" is as likely a disc,
// an episode or a part as a season.
func ParseSeasonFolder(name string) (int, bool) {
	s := strings.TrimSpace(lastElem(name))
	low := lowerASCII(s)
	if low == "specials" || low == "special" || hasWordPrefix(low, "specials") {
		return 0, true
	}
	for _, w := range seasonWords {
		if hasFoldPrefix(s, 0, w) {
			return seasonNumber(low[len(w):], true)
		}
	}
	if strings.HasPrefix(s, "第") {
		j := digitsAt(s, len("第"))
		n, ok := numIn(s, len("第"), j, 1, 4)
		rest := s[j:]
		if ok && (strings.HasPrefix(rest, "季") || strings.HasPrefix(rest, "期")) {
			if rest = rest[len("季"):]; rest == "" || strings.ContainsRune(" -._([", rune(rest[0])) {
				return n, true
			}
		}
		return 0, false
	}
	if len(low) >= 2 && low[0] == 's' && isDigit(low[1]) {
		return seasonNumber(low[1:], false)
	}
	return 0, false
}

func hasWordPrefix(s, w string) bool {
	return strings.HasPrefix(s, w) && len(s) > len(w) && strings.ContainsRune(" -._([", rune(s[len(w)]))
}

// seasonNumber reads "  01", "1 - Subtitle", "1 (2010)" or "One" after the
// season word; the number must be followed by the end or a separator, and
// not by a range ("1-3", "01-S03") or a decimal ("1.5").
func seasonNumber(rest string, allowSep bool) (int, bool) {
	if allowSep {
		rest = strings.TrimLeft(rest, " ._-")
	}
	j := 0
	for j < len(rest) && isDigit(rest[j]) {
		j++
	}
	if j == 0 && allowSep {
		k := 0
		for k < len(rest) && isASCIIAlpha(rest[k]) {
			k++
		}
		if n, ok := spelledNumbers[rest[:k]]; ok && (k == len(rest) || strings.ContainsRune(" -._([", rune(rest[k]))) {
			return n, true
		}
		return 0, false
	}
	if j == 0 || j > 4 {
		return 0, false
	}
	if j < len(rest) {
		c := rest[j]
		if !strings.ContainsRune(" -._([", rune(c)) {
			return 0, false
		}
		if next := rest[j+1:]; (c == '-' || c == '.') && next != "" && (isDigit(next[0]) || next[0] == 's' && len(next) > 1 && isDigit(next[1])) {
			return 0, false
		}
	}
	n, _ := atoi(rest[:j])
	return n, true
}

// Confidence says how sure an episode match is.
type Confidence string

// Confidence levels. Low means the classifier should prefer other evidence
// (an NFO, a sibling pattern) and report the file for review.
const (
	ConfidenceNone Confidence = ""
	ConfidenceHigh Confidence = "high"
	ConfidenceLow  Confidence = "low"
)

// EpisodeForm names the pattern an episode was matched by.
type EpisodeForm string

// Episode forms.
const (
	FormNone     EpisodeForm = ""
	FormSxxEyy   EpisodeForm = "sxxeyy"   // S01E02, s01e02e03, S01E02-03, S01E01-S01E02, Season 1 Episode 2, Staffel 1 Folge 2
	FormNxNN     EpisodeForm = "nxnn"     // 1x02, 1x2, 1x02-03, 1x01x02, 1x01-1x02
	FormDate     EpisodeForm = "date"     // 2023-01-15, 2023.01.15; compact 20230115 (see ParseEpisode)
	FormEpisode  EpisodeForm = "episode"  // Episode 12, Ep12, E12, #12, Folge 12, 第12話; "Show S2 - 05"; OVA 2 and other specials
	FormSEE      EpisodeForm = "see"      // 102 meaning season 1 episode 2 (always low confidence)
	FormAbsolute EpisodeForm = "absolute" // 012 as an absolute episode number
)

// Episode is what an episode file name says. Pointer fields are nil when the
// name does not say.
type Episode struct {
	SeriesName string // series name before the marker, cleaned; may be ""
	SeriesYear int
	Season     *int
	Episode    *int
	EndEpisode *int   // last episode of a multi-episode file
	AirDate    string // YYYY-MM-DD for date-based shows
	Absolute   *int   // absolute episode number (anime style)
	Title      string // episode title after the marker; may be ""
	Confidence Confidence
	Form       EpisodeForm
	Version    string // version label as for movies
	Part       int
	// Special is set for numbered OVA, OAD, ONA, SP, Special, NCOP, NCED, PV
	// and Menu items. They are filed under season 0 with low confidence and
	// are never regular episodes.
	Special bool
}

// OK reports whether an episode marker was found.
func (e Episode) OK() bool { return e.Form != FormNone }

// EpisodeHints is context from the folders above an episode file.
type EpisodeHints struct {
	// Season from the season folder, nil when there is none. When nil and
	// the path passed to ParseEpisode has a season folder, that is used. A
	// value outside 0..9999 is ignored.
	Season *int
	// DateBased says the show is known to be date-based (news, talk shows),
	// so a compact 20230115 is read as an air date with high confidence.
	DateBased bool
}

type epMatch struct {
	start, end int
	seriesEnd  int // where the series name ends; start when 0 is not meant
	season, ep *int
	endEp, abs *int
	date       string
	form       EpisodeForm
	conf       Confidence
	special    bool
}

// ParseEpisode reads an episode file name or a relative path ending in one.
//
//	ParseEpisode("Show.Name.S01E02.Title.1080p.WEB.x264-GRP.mkv", EpisodeHints{})
//	    -> {SeriesName: "Show Name", Season: 1, Episode: 2, Title: "Title", Confidence: high}
//	ParseEpisode("Show - s01e02e03.mkv", ...)       -> Season 1, Episode 2, EndEpisode 3
//	ParseEpisode("Show S01E01-S01E02.mkv", ...)     -> Season 1, Episode 1, EndEpisode 2
//	ParseEpisode("Show 1x02-03 Title.mkv", ...)     -> Season 1, Episode 2, EndEpisode 3
//	ParseEpisode("Show 2023.01.15 News.mkv", ...)   -> AirDate "2023-01-15"
//	ParseEpisode("Season 2/Episode 12.mkv", ...)    -> Season 2, Episode 12
//	ParseEpisode("Show - 102 - Title.mkv", ...)     -> Season 1, Episode 2, Form see, low
//	ParseEpisode("[Grp] Show - 012 [1080p].mkv", ...) -> Absolute 12, Episode 12, Form absolute
//	ParseEpisode("One Piece - 1071.mkv", ...)       -> Absolute 1071 (4 digits are SEE only when the season hint agrees)
//	ParseEpisode("Show Season 2 - 05.mkv", ...)     -> SeriesName "Show", Season 2, Episode 5
//	ParseEpisode("Show - OVA 2.mkv", ...)           -> Season 0, Episode 2, Special, low
//	ParseEpisode("Show 20230115.mkv", ...)          -> AirDate "2023-01-15", low (high with DateBased)
//
// Resolutions (1080p, 1920x1080), codecs (x264, H.264), years, audio
// channels (5.1, DDP5.1, AAC2.0), bit depths and bracketed hashes are never
// taken as numbers. A season marker without an episode number ("Show
// Season 1") is not an episode. A range that goes backwards or crosses
// seasons is read as its first episode with low confidence.
func ParseEpisode(path string, hints EpisodeHints) Episode {
	if hints.Season != nil && (*hints.Season < 0 || *hints.Season > 9999) {
		hints.Season = nil
	}
	if hints.Season == nil {
		for _, p := range parentElems(path) {
			if n, ok := ParseSeasonFolder(p); ok {
				hints.Season = intp(n)
				break
			}
		}
	}
	s := stripKnownExt(path)
	ml := maskCodecs(lowerASCII(s))
	out := outsideBrackets(s)
	m, ok := findEpisode(s, ml, out, hints)
	if !ok {
		return Episode{Title: cleanName(s).Title}
	}
	e := Episode{Season: m.season, Episode: m.ep, EndEpisode: m.endEp, Absolute: m.abs,
		AirDate: m.date, Form: m.form, Confidence: m.conf, Special: m.special}
	if pre := s[:m.seriesEnd]; strings.Trim(pre, " ._-#") != "" {
		t := analyse(tokenize(pre))
		e.SeriesName, e.SeriesYear = t.Title.Title, t.Year
	}
	e.Title, e.Part, e.Version = episodeTail(s[m.end:])
	return e
}

func findEpisode(s, ml string, out []bool, hints EpisodeHints) (epMatch, bool) {
	m, ok := matchSxxEyy(s, ml)
	if !ok {
		m, ok = matchNxNN(ml)
	}
	if !ok {
		m, ok = matchDate(ml)
	}
	if !ok && hints.DateBased {
		m, ok = matchCompactDate(ml, out, ConfidenceHigh)
	}
	if !ok {
		// A special marker counts unless a " - 05" episode number comes
		// first: in "Show - 05 - The Special 2" the special is the title.
		if sm, sok := matchSpecial(s, ml, out); sok {
			if bm, bok := matchBareNumber(ml, out, 0, nil); !bok || bm.start > sm.start || !precededByDash(ml, bm.start) {
				m, ok = sm, true
			}
		}
	}
	if !ok {
		if ms, me, season, found := findSeasonMarker(s, ml, out); found {
			m, ok = matchEpisodeWord(s, ml, out, me, intp(season))
			if !ok {
				m, ok = matchBareNumber(ml, out, me, intp(season))
			}
			if !ok {
				return epMatch{}, false // "Show Season 1" alone is no episode
			}
			conf := ConfidenceLow
			if m.form == FormEpisode || precededByDash(ml, m.start) {
				conf = ConfidenceHigh
			}
			n := *m.ep
			if m.abs != nil {
				n = *m.abs
			}
			m = epMatch{start: m.start, end: m.end, seriesEnd: ms, season: intp(season), ep: intp(n),
				form: FormEpisode, conf: conf}
			return m, true
		}
	}
	if !ok {
		m, ok = matchEpisodeWord(s, ml, out, 0, hints.Season)
	}
	if !ok {
		m, ok = matchBareNumber(ml, out, 0, hints.Season)
	}
	if !ok {
		m, ok = matchCompactDate(ml, out, ConfidenceLow)
	}
	if ok && m.seriesEnd == 0 {
		m.seriesEnd = m.start
	}
	return m, ok
}

func precededByDash(s string, i int) bool {
	return i >= 3 && s[i-1] == ' ' && s[i-2] == '-' && s[i-3] == ' '
}

// maskCodecs returns low (an ASCII-folded name) with the digits of codec,
// resolution, bit-depth and audio tags replaced by 'z', so that no number
// matcher can read "H.264" as season 2 episode 64 or "DDP5.1" as episode 5.
// The result has the byte length of low, so offsets carry over.
func maskCodecs(low string) string {
	var b []byte
	mask := func(i, j int) {
		if b == nil {
			b = []byte(low)
		}
		for k := i; k < j; k++ {
			if isDigit(b[k]) {
				b[k] = 'z'
			}
		}
	}
	wordByte := func(c byte) bool { return isAlnumByte(c) || c == '+' }
	for i := 0; i < len(low); {
		if !wordByte(low[i]) {
			i++
			continue
		}
		j := i
		for j < len(low) && wordByte(low[j]) {
			j++
		}
		w := low[i:j]
		switch {
		case (w == "h" || w == "x") && j+4 <= len(low) && low[j] == '.' && (low[j+1:j+4] == "264" || low[j+1:j+4] == "265") && boundaryAfter(low, j+4):
			mask(j, j+4) // H.264
			j += 4
		case strings.IndexFunc(w, func(r rune) bool { return r >= '0' && r <= '9' }) >= 0 && isStrongWord(w):
			mask(i, j)
			// "DDP5.1", "AAC2.0": the channel count after the dot too.
			if isDigit(low[j-1]) && j+1 < len(low) && low[j] == '.' && isDigit(low[j+1]) {
				k := digitsAt(low, j+1)
				mask(j, k)
				j = k
			}
		}
		i = j
	}
	if b == nil {
		return low
	}
	return string(b)
}

func isSep(c byte) bool { return c == ' ' || c == '.' || c == '_' || c == '-' }

func boundaryBefore(s string, i int) bool { return i == 0 || !isAlnumByte(s[i-1]) }

func boundaryAfter(s string, i int) bool { return i >= len(s) || !isAlnumByte(s[i]) }

// digitsAt reads a run of digits at i and returns its end.
func digitsAt(s string, i int) int {
	j := i
	for j < len(s) && isDigit(s[j]) {
		j++
	}
	return j
}

func numIn(s string, i, j, minLen, maxLen int) (int, bool) {
	if j-i < minLen || j-i > maxLen {
		return 0, false
	}
	return atoi(s[i:j])
}

// episodeWords introduce an episode number, longest first per language.
var episodeWords = []string{"episode", "épisode", "episodio", "folge", "capitulo", "capítulo", "aflevering", "серия", "ep"}

// wordAt reports whether word w starts at i. ASCII words are compared on
// the folded string ml, others on s with a same-length case fold.
func wordAt(s, ml string, i int, w string) bool {
	for k := 0; k < len(w); k++ {
		if w[k] >= 0x80 {
			return hasFoldPrefix(s, i, w)
		}
	}
	return strings.HasPrefix(ml[i:], w)
}

func matchSxxEyy(s, ml string) (epMatch, bool) {
	// "Season 1 Episode 2", "Staffel 1 Folge 2", "Temporada 1 Capitulo 2"
	for i := 0; i < len(ml); i++ {
		if !boundaryBefore(ml, i) || !isAlnumByte(ml[i]) {
			continue
		}
		if m, ok := verboseSeason(s, ml, i); ok {
			return m, true
		}
	}
	for i := 0; i < len(ml); i++ {
		if ml[i] != 's' || !boundaryBefore(ml, i) {
			continue
		}
		j := digitsAt(ml, i+1)
		season, ok := numIn(ml, i+1, j, 1, 4)
		if !ok {
			continue
		}
		k := j
		if k < len(ml) && isSep(ml[k]) {
			k++
		}
		if k >= len(ml) || ml[k] != 'e' {
			continue
		}
		l := digitsAt(ml, k+1)
		ep, ok := numIn(ml, k+1, l, 1, 4)
		if !ok {
			continue
		}
		last, end, low := ep, l, false
		for end < len(ml) {
			q := end
			for q < len(ml) && q-end < 3 && strings.IndexByte(" ._-+&", ml[q]) >= 0 {
				q++
			}
			sep := ml[end:q]
			explicit := strings.ContainsAny(sep, "-+&")
			r := q
			if explicit && r < len(ml) && ml[r] == 's' {
				t := digitsAt(ml, r+1)
				s2, ok := numIn(ml, r+1, t, 1, 4)
				if !ok || t >= len(ml) || ml[t] != 'e' {
					break
				}
				if s2 != season {
					low = true // S01E24-S02E01 crosses seasons
					break
				}
				r = t
			}
			hasE := r < len(ml) && ml[r] == 'e'
			if hasE {
				r++
			} else if sep != "-" {
				break
			}
			t := digitsAt(ml, r)
			n, ok := numIn(ml, r, t, 1, 4)
			if !ok || !boundaryAfter(ml, t) && ml[t] != 'e' {
				break
			}
			if n <= last {
				low = low || explicit || sep == ""
				break
			}
			if n > last+100 {
				break
			}
			last, end = n, t
		}
		m := epMatch{start: i, end: end, season: intp(season), ep: intp(ep), form: FormSxxEyy, conf: ConfidenceHigh}
		if last > ep {
			m.endEp = intp(last)
		}
		if low {
			m.conf = ConfidenceLow
		}
		return m, true
	}
	return epMatch{}, false
}

// verboseSeason matches a season word, a number, an episode word and a
// number at i.
func verboseSeason(s, ml string, i int) (epMatch, bool) {
	p := -1
	for _, w := range seasonWords {
		if wordAt(s, ml, i, w) {
			p = i + len(w)
			break
		}
	}
	if p < 0 {
		return epMatch{}, false
	}
	for p < len(ml) && isSep(ml[p]) {
		p++
	}
	q := digitsAt(ml, p)
	season, ok := numIn(ml, p, q, 1, 4)
	if !ok {
		return epMatch{}, false
	}
	for q < len(ml) && isSep(ml[q]) {
		q++
	}
	for _, w := range episodeWords {
		if q < len(ml) && wordAt(s, ml, q, w) {
			r := q + len(w)
			for r < len(ml) && isSep(ml[r]) && r-q-len(w) < 2 {
				r++
			}
			t := digitsAt(ml, r)
			if ep, ok := numIn(ml, r, t, 1, 4); ok && boundaryAfter(ml, t) {
				return epMatch{start: i, end: t, season: intp(season), ep: intp(ep), form: FormSxxEyy, conf: ConfidenceHigh}, true
			}
		}
	}
	return epMatch{}, false
}

func matchNxNN(ml string) (epMatch, bool) {
	for i := 0; i < len(ml); i++ {
		if !isDigit(ml[i]) || !boundaryBefore(ml, i) {
			continue
		}
		j := digitsAt(ml, i)
		season, ok := numIn(ml, i, j, 1, 2)
		if !ok || j >= len(ml) || ml[j] != 'x' {
			i = j
			continue
		}
		k := digitsAt(ml, j+1)
		ep, ok := numIn(ml, j+1, k, 1, 3)
		if !ok || (k-j-1 == 3 && (ep == 264 || ep == 265)) || !nxAfter(ml, k) {
			i = j
			continue
		}
		// "1x2" with a one-digit episode only stands alone: "3x3 Eyes" is a
		// title.
		if k-j-1 == 1 {
			rest := strings.TrimLeft(ml[k:], " ._")
			if rest != "" && !strings.ContainsRune("-[(x", rune(rest[0])) {
				i = j
				continue
			}
		}
		last, end, low := ep, k, false
		for end+1 < len(ml) && (ml[end] == '-' || ml[end] == 'x') {
			p := end + 1
			if ml[end] == '-' {
				// "1x01-1x02": the season may be repeated.
				if t := digitsAt(ml, p); t > p && t < len(ml) && ml[t] == 'x' {
					if s2, ok := numIn(ml, p, t, 1, 2); !ok || s2 != season {
						low = true
						break
					}
					p = t + 1
				}
			}
			q := digitsAt(ml, p)
			n, ok := numIn(ml, p, q, 1, 3)
			if !ok || !nxAfter(ml, q) {
				break
			}
			if n <= last {
				low = true
				break
			}
			last, end = n, q
		}
		m := epMatch{start: i, end: end, season: intp(season), ep: intp(ep), form: FormNxNN, conf: ConfidenceHigh}
		if last > ep {
			m.endEp = intp(last)
		}
		if low {
			m.conf = ConfidenceLow
		}
		return m, true
	}
	return epMatch{}, false
}

// nxAfter accepts the end of an NxNN episode number: a boundary, or a
// further "x02" / "-03" of a range.
func nxAfter(ml string, k int) bool {
	return boundaryAfter(ml, k) || k+1 < len(ml) && (ml[k] == 'x' || ml[k] == '-') && isDigit(ml[k+1])
}

func matchDate(ml string) (epMatch, bool) {
	for i := 0; i+10 <= len(ml); i++ {
		if !isDigit(ml[i]) || !boundaryBefore(ml, i) {
			continue
		}
		sep := ml[i+4]
		if sep != '-' && sep != '.' && sep != '_' && sep != ' ' || ml[i+7] != sep {
			continue
		}
		y, ok1 := numIn(ml, i, i+4, 4, 4)
		mo, ok2 := numIn(ml, i+5, i+7, 2, 2)
		d, ok3 := numIn(ml, i+8, i+10, 2, 2)
		if !ok1 || !ok2 || !ok3 || !validDate(y, mo, d) || !boundaryAfter(ml, i+10) {
			continue
		}
		return epMatch{start: i, end: i + 10, date: ml[i:i+4] + "-" + ml[i+5:i+7] + "-" + ml[i+8:i+10],
			form: FormDate, conf: ConfidenceHigh}, true
	}
	return epMatch{}, false
}

// matchCompactDate reads a standalone YYYYMMDD outside brackets. It is
// tried first for date-based shows and otherwise only when nothing else
// matched, since eight digits are as often an id or a counter.
func matchCompactDate(ml string, out []bool, conf Confidence) (epMatch, bool) {
	for i := 0; i < len(ml); i++ {
		if !isDigit(ml[i]) {
			continue
		}
		j := digitsAt(ml, i)
		if j-i == 8 && out[i] && boundaryBefore(ml, i) && boundaryAfter(ml, j) {
			y, _ := atoi(ml[i : i+4])
			mo, _ := atoi(ml[i+4 : i+6])
			d, _ := atoi(ml[i+6 : i+8])
			if validDate(y, mo, d) {
				return epMatch{start: i, end: j, date: ml[i:i+4] + "-" + ml[i+4:i+6] + "-" + ml[i+6:i+8],
					form: FormDate, conf: conf}, true
			}
		}
		i = j
	}
	return epMatch{}, false
}

// outsideBrackets returns a mask of bytes not inside (), [] or {}; hashes and
// tags live there.
func outsideBrackets(s string) []bool {
	mask := make([]bool, len(s))
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
			continue
		}
		mask[i] = depth == 0
	}
	return mask
}

// specialWords mark numbered specials: original video animations and their
// kin, specials, creditless openings and endings, promotional videos and
// disc menus.
var specialWords = []string{"specials", "special", "ncop", "nced", "menu", "ova", "oad", "ona", "sp", "pv"}

func matchSpecial(s, ml string, out []bool) (epMatch, bool) {
	for i := 0; i < len(ml); i++ {
		if !out[i] || !isASCIIAlpha(ml[i]) || !boundaryBefore(ml, i) {
			continue
		}
		for _, w := range specialWords {
			if !strings.HasPrefix(ml[i:], w) {
				continue
			}
			p := i + len(w)
			if p < len(ml) && (ml[p] == ' ' || ml[p] == '.' || ml[p] == '_') {
				p++
			}
			q := digitsAt(ml, p)
			n, ok := numIn(ml, p, q, 1, 3)
			if !ok || !boundaryAfter(ml, q) && !versionAfter(ml, q) {
				continue
			}
			end := q
			if versionAfter(ml, q) {
				end = digitsAt(ml, q+1)
			}
			return epMatch{start: i, end: end, season: intp(0), ep: intp(n), form: FormEpisode,
				conf: ConfidenceLow, special: true}, true
		}
	}
	return epMatch{}, false
}

// versionAfter spots a release version suffix such as the "v2" of "05v2".
func versionAfter(ml string, j int) bool {
	return j+1 < len(ml) && ml[j] == 'v' && isDigit(ml[j+1]) && boundaryAfter(ml, digitsAt(ml, j+1))
}

// findSeasonMarker finds a season named without an episode marker: "Season
// 2", "Staffel 2", "2nd Season" or a standalone "S2". It returns where the
// marker starts and ends and the season.
func findSeasonMarker(s, ml string, out []bool) (start, end, season int, ok bool) {
	for i := 0; i < len(ml); i++ {
		if !out[i] || !boundaryBefore(ml, i) || !isAlnumByte(ml[i]) {
			continue
		}
		// "S2", "S02"
		if ml[i] == 's' && i+1 < len(ml) && isDigit(ml[i+1]) {
			j := digitsAt(ml, i+1)
			if n, ok := numIn(ml, i+1, j, 1, 4); ok && boundaryAfter(ml, j) && !rangeAfter(ml, j) {
				return i, j, n, true
			}
		}
		// "2nd Season"
		if isDigit(ml[i]) {
			j := digitsAt(ml, i)
			if n, ok := numIn(ml, i, j, 1, 2); ok && j+2 < len(ml) {
				suf := ml[j : j+2]
				if suf == "st" || suf == "nd" || suf == "rd" || suf == "th" {
					k := j + 2
					if k < len(ml) && isSep(ml[k]) && strings.HasPrefix(ml[k+1:], "season") && boundaryAfter(ml, k+1+len("season")) {
						return i, k + 1 + len("season"), n, true
					}
				}
			}
		}
		// "Season 2"
		for _, w := range seasonWords {
			if !wordAt(s, ml, i, w) || !boundaryAfter(ml, i+len(w)) {
				continue
			}
			p := i + len(w)
			for p < len(ml) && isSep(ml[p]) && p-i-len(w) < 3 {
				p++
			}
			j := digitsAt(ml, p)
			if n, ok := numIn(ml, p, j, 1, 4); ok && boundaryAfter(ml, j) && !rangeAfter(ml, j) {
				return i, j, n, true
			}
		}
	}
	return 0, 0, 0, false
}

// rangeAfter spots "-3" or ".5" right after a number: a season range or a
// decimal, not a season.
func rangeAfter(ml string, j int) bool {
	return j+1 < len(ml) && (ml[j] == '-' || ml[j] == '.') && isDigit(ml[j+1])
}

func matchEpisodeWord(s, ml string, out []bool, from int, season *int) (epMatch, bool) {
	for i := from; i < len(ml); i++ {
		if !out[i] {
			continue
		}
		p := -1
		switch {
		case ml[i] == '#':
			p = i + 1
		case strings.HasPrefix(ml[i:], "第"):
			// 第05話, 第5话, 第5集
			q := digitsAt(ml, i+len("第"))
			if n, ok := numIn(ml, i+len("第"), q, 1, 4); ok {
				for _, suf := range []string{"話", "话", "集"} {
					if strings.HasPrefix(ml[q:], suf) {
						return epMatch{start: i, end: q + len(suf), ep: intp(n), form: FormEpisode,
							conf: seasonConf(season), season: copyInt(season)}, true
					}
				}
			}
			continue
		case boundaryBefore(ml, i):
			for _, w := range episodeWords {
				if wordAt(s, ml, i, w) {
					p = i + len(w)
					if p < len(ml) && (ml[p] == ' ' || ml[p] == '.' || ml[p] == '_') {
						p++
					}
					break
				}
			}
			if p < 0 && ml[i] == 'e' {
				p = i + 1
			}
		}
		if p < 0 {
			continue
		}
		q := digitsAt(ml, p)
		ep, ok := numIn(ml, p, q, 1, 4)
		if !ok || !boundaryAfter(ml, q) {
			continue
		}
		return epMatch{start: i, end: q, ep: intp(ep), form: FormEpisode, conf: seasonConf(season), season: copyInt(season)}, true
	}
	return epMatch{}, false
}

func seasonConf(season *int) Confidence {
	if season != nil {
		return ConfidenceHigh
	}
	return ConfidenceLow
}

func copyInt(p *int) *int {
	if p == nil {
		return nil
	}
	return intp(*p)
}

// matchBareNumber finds a standalone 1-4 digit number at or after from,
// preferring one right after " - ". Three digits without a leading zero are
// read as SEE (season, episode); four digits only when the season hint
// agrees with the split ("One Piece - 1071" is episode 1071); others are
// absolute numbers.
func matchBareNumber(ml string, out []bool, from int, season *int) (epMatch, bool) {
	best := -1
	bestEnd := 0
	bestScore := 0
	for i := from; i < len(ml); i++ {
		if !isDigit(ml[i]) || !out[i] || !boundaryBefore(ml, i) {
			continue
		}
		j := digitsAt(ml, i)
		if j-i > 4 {
			i = j
			continue
		}
		next := byte(' ')
		if j < len(ml) {
			next = ml[j]
		}
		okNext := j >= len(ml) || next == ' ' || next == '-' || next == '_' || next == '[' || next == '(' ||
			(next == '.' && !(j+1 < len(ml) && isDigit(ml[j+1]))) || versionAfter(ml, j)
		decimal := i >= 2 && ml[i-1] == '.' && isDigit(ml[i-2])
		// "2023-02-30", "9-1-1": digit groups joined by dashes are not episodes.
		if i >= 2 && ml[i-1] == '-' && isDigit(ml[i-2]) || next == '-' && j+1 < len(ml) && isDigit(ml[j+1]) {
			i = j
			continue
		}
		_, year := isYear(ml[i:j])
		if !okNext || decimal || year {
			i = j
			continue
		}
		score := 0
		if precededByDash(ml, i) {
			score = 2
		} else if i >= 1 && (ml[i-1] == '-' || ml[i-1] == '#') {
			score = 1
		}
		if best < 0 || score > bestScore || (score == bestScore && best == from) {
			best, bestEnd, bestScore = i, j, score
		}
		i = j
	}
	if best < 0 {
		return epMatch{}, false
	}
	d := ml[best:bestEnd]
	n, _ := atoi(d)
	m := epMatch{start: best, end: bestEnd, conf: ConfidenceLow}
	if versionAfter(ml, bestEnd) {
		m.end = digitsAt(ml, bestEnd+1)
	}
	see := len(d) >= 3 && d[0] != '0' && n%100 != 0 && (season == nil || *season == n/100)
	if len(d) == 4 && season == nil {
		see = false
	}
	if see {
		m.form, m.season, m.ep = FormSEE, intp(n/100), intp(n%100)
		return m, true
	}
	m.form, m.abs, m.ep = FormAbsolute, intp(n), intp(n)
	if season != nil {
		m.season = intp(*season)
	}
	if bestScore == 2 && (len(d) <= 2 || d[0] == '0') {
		m.conf = ConfidenceHigh
	}
	return m, true
}

// episodeTail splits what follows the marker into title, part and version.
// Release tags never become the title: the title ends at the first strong
// tag or at a run of ambiguous tags (WEB, iNTERNAL, MULTi, FRENCH, PROPER)
// that leads into strong ones; a tail made only of ambiguous tags is no
// title unless it was set off with " - ". A version label needs a " - "
// before it ("S01E01 - 1080p"); bracket tags after an episode are usually
// quality or CRC tags, not versions.
func episodeTail(s string) (string, int, string) {
	toks, _, _ := prepareTokens(tokenize(s), false)
	lead := 0
	for lead < len(toks) && toks[lead].kind == tDash {
		lead++
	}
	firstStrong := len(toks)
	for i := lead; i < len(toks); i++ {
		if isStrongTok(toks[i]) {
			firstStrong = i
			break
		}
	}
	cut := firstStrong
	reach := weakReach(toks, firstStrong)
	for i := lead; i < firstStrong; i++ {
		if reach[i] && toks[i].kind != tDash && (firstStrong < len(toks) || i == lead && lead == 0) {
			cut = i
			break
		}
	}
	k := cut
	for k > lead && toks[k-1].kind == tDash {
		k--
	}
	title, rest := toks[lead:k], toks[k:]
	if len(title) == 0 {
		rest = toks
	}
	part, label := partAndLabel(rest, "")
	if len(rest) == 0 || rest[0].kind != tDash {
		label = ""
	}
	return joinToks(title), part, label
}
