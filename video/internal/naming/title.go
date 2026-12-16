package naming

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Provider keys used in IDs.
const (
	ProviderIMDb = "imdb"
	ProviderTMDb = "tmdb"
	ProviderTVDb = "tvdb"
)

// IDs maps a provider key (ProviderIMDb, ProviderTMDb, ProviderTVDb) to the id
// found in a name. It is nil when no id tag was present.
type IDs map[string]string

// Title is a cleaned media name.
type Title struct {
	Title      string // human title, never empty for a non-empty input
	Year       int    // release year, 0 when absent
	IDs        IDs    // provider ids from tags such as [imdbid-tt0133093]
	Edition    string // edition label such as "Director's Cut", "Extended"
	Resolution string // resolution tag as written, such as "1080p" or "4K"
}

type tokKind uint8

const (
	tWord   tokKind = iota
	tDash           // a standalone "-" separator
	tParen          // (...)
	tSquare         // [...]
	tCurly          // {...}
)

type token struct {
	kind tokKind
	text string // word text, or the trimmed content of a bracket group
	glue bool   // written directly after a closing bracket, as "²" in "[REC]²"
}

// tagKey is the form of a word used to look it up among release tags:
// ASCII-folded, without trailing punctuation ("WEBDL," is a tag).
func tagKey(w string) string { return lowerASCII(strings.TrimRight(w, ",;:!?.")) }

func (t token) isGroup() bool { return t.kind >= tParen }

func (t token) String() string {
	switch t.kind {
	case tParen:
		return "(" + t.text + ")"
	case tSquare:
		return "[" + t.text + "]"
	case tCurly:
		return "{" + t.text + "}"
	}
	return t.text
}

// maxTokens bounds the token list; MaxElemBytes already bounds it in
// practice, this keeps the quadratic suffix scan obviously cheap.
const maxTokens = 160

// tokenize splits a name into words, dashes and bracket groups. Dots and
// underscores act as word separators except inside acronyms ("S.W.A.T."),
// abbreviations followed by a space ("Mr. Robot") and decimals ("5.1").
func tokenize(s string) []token {
	s = unFullwidthRaw(clip(s))
	var out []token
	seg := 0
	afterGroup := false
	flush := func(end int) {
		if end > seg {
			out = appendWords(out, s[seg:end], afterGroup)
		}
		afterGroup = false
	}
	for i := 0; i < len(s) && len(out) < maxTokens; i++ {
		c := s[i]
		var closer byte
		var kind tokKind
		switch c {
		case '(':
			closer, kind = ')', tParen
		case '[':
			closer, kind = ']', tSquare
		case '{':
			closer, kind = '}', tCurly
		default:
			continue
		}
		flush(i)
		seg = i + 1
		j := strings.IndexByte(s[i+1:], closer)
		if j < 0 {
			continue // unbalanced: the bracket is just a separator
		}
		inner := strings.TrimSpace(strings.Map(sepToSpace, s[i+1:i+1+j]))
		if inner != "" {
			out = append(out, token{kind: kind, text: strings.Join(strings.Fields(inner), " ")})
			afterGroup = true
		}
		i += j + 1
		seg = i + 1
	}
	flush(len(s))
	if len(out) > maxTokens {
		out = out[:maxTokens]
	}
	return out
}

// sepToSpace maps underscores to spaces; used for bracket contents, where
// dots are kept because ids and labels may contain them.
func sepToSpace(r rune) rune {
	if r == '_' {
		return ' '
	}
	return r
}

// appendWords splits one bracket-free segment into words. glue says the
// segment follows a bracket group directly; its first word, when not set off
// by a separator, is then marked as glued to that group.
func appendWords(out []token, seg string, glue bool) []token {
	seg = strings.Map(func(r rune) rune {
		switch r {
		case '_', ')', ']', '}', '\t':
			return ' '
		}
		return r
	}, seg)
	glue = glue && seg != "" && !strings.ContainsRune(" .-", rune(seg[0]))
	spaced := strings.ContainsRune(strings.TrimSpace(seg), ' ')
	fields := strings.Fields(seg)
	if !spaced && len(fields) == 1 && hyphenScene(fields[0]) {
		fields = strings.Split(fields[0], "-")
	}
	for _, f := range fields {
		for _, w := range dotSplit(f, spaced) {
			n := len(out)
			out = appendWord(out, w)
			if glue && len(out) > n && out[n].kind == tWord {
				out[n].glue = true
			}
			glue = false
		}
	}
	return out
}

// hyphenScene reports whether a separator-free name uses hyphens as word
// separators ("Movie-Title-2010-1080p-BluRay"): at least three hyphens and a
// piece that is a year or a release tag. Plain hyphenated words
// ("Spider-Man", "9-1-1") stay whole.
func hyphenScene(f string) bool {
	if strings.Count(f, "-") < 3 || strings.ContainsAny(f, ".") {
		return false
	}
	for _, p := range strings.Split(f, "-") {
		if _, ok := isYear(p); ok {
			return true
		}
		if lp := lowerASCII(p); len(lp) > 2 && isStrongWord(lp) {
			return true
		}
	}
	return false
}

func appendWord(out []token, w string) []token {
	switch w {
	case "-", "–", "—", "~", "|":
		return append(out, token{kind: tDash, text: "-"})
	}
	// "Movie-cd1", "Movie-pt2" and "Movie-disk-2": split so the part marker
	// is its own word.
	if i := strings.LastIndexByte(w, '-'); i > 0 && i < len(w)-1 {
		at := -1
		if _, ok := compactPart(lowerASCII(w[i+1:])); ok {
			at = i
		} else if j := strings.LastIndexByte(w[:i], '-'); j > 0 {
			if _, ok := compactPart(lowerASCII(w[j+1:])); ok {
				at = j
			}
		} else if _, ok := compactPart(lowerASCII(w)); ok {
			return append(out, token{kind: tWord, text: w})
		}
		if at > 0 {
			out = append(out, token{kind: tWord, text: w[:at]}, token{kind: tDash, text: "-"})
			return append(out, token{kind: tWord, text: w[at+1:]})
		}
	}
	w = strings.Trim(w, "-")
	if w == "" {
		return out
	}
	return append(out, token{kind: tWord, text: w})
}

func isSingleLetter(p string) bool {
	r, n := utf8.DecodeRuneInString(p)
	return n == len(p) && n > 0 && unicode.IsLetter(r)
}

func trailingDigits(s string) int {
	n := 0
	for n < len(s) && isDigit(s[len(s)-1-n]) {
		n++
	}
	return n
}

func dotSplit(f string, spaced bool) []string {
	if !strings.Contains(f, ".") {
		return []string{f}
	}
	pieces := strings.Split(f, ".")
	// "Mr." in a spaced name keeps its dot.
	if spaced && len(pieces) == 2 && pieces[1] == "" && pieces[0] != "" {
		return []string{f}
	}
	var out []string
	for i := 0; i < len(pieces); {
		p := pieces[i]
		if p == "" {
			i++
			continue
		}
		if isSingleLetter(p) && i+1 < len(pieces) && isSingleLetter(pieces[i+1]) {
			var b strings.Builder
			for i < len(pieces) && isSingleLetter(pieces[i]) {
				b.WriteString(pieces[i])
				b.WriteByte('.')
				i++
			}
			out = append(out, b.String())
			continue
		}
		cur := p
		for i+1 < len(pieces) {
			next := pieces[i+1]
			lc := lowerASCII(cur)
			if (lc == "h" || lc == "x") && (next == "264" || next == "265") {
				cur += next
			} else if td := trailingDigits(cur); td >= 1 && td <= 2 && len(next) <= 2 && allDigits(next) {
				cur += "." + next
			} else if spaced && len(cur) <= 3 && allDigits(cur) && len(next) == 3 && allDigits(next) {
				// "10.000 BC": a thousands separator inside a spaced name.
				cur += "." + next
			} else {
				break
			}
			i++
		}
		out = append(out, cur)
		i++
	}
	return out
}

// strongJunk are release tags that never appear in a title, so they end it
// wherever they appear.
var strongJunk = toSet(
	"2160p", "4k", "8k", "uhd", "fhd", "bluray", "blu-ray", "bdrip", "brrip",
	"bdremux", "remux", "webrip", "web-rip", "web-dl", "webdl", "hdtv", "hdrip",
	"dvdrip", "dvdscr", "dvd5", "dvd9", "hddvd", "tvrip", "pdtv", "sdtv",
	"hdcam", "telesync", "screener", "amzn", "dsnp", "hmax", "atvp", "pcok",
	"x264", "x265", "h264", "h265", "hevc", "avc", "xvid", "divx", "av1",
	"vp9", "mpeg2", "hi10p", "aac", "ac3", "eac3", "dts", "dts-hd", "dtshd",
	"truehd", "flac", "mp3", "ddp", "dd+", "opus", "lpcm", "hdr", "hdr10",
	"hdr10+", "hdr10plus", "dovi", "hlg", "repack", "rerip",
	"readnfo", "nfofix", "dolby", "10-bit", "8-bit", "bdmv", "vc-1", "vc1",
)

// weakJunk are tags that may also be title words ("The French Connection"),
// so they only end a title after the year or as a trailing run.
var weakJunk = toSet(
	"web", "dv", "atmos", "nf", "hulu", "complete", "multi", "multisub",
	"dubbed", "subbed", "dual", "dualaudio", "internal", "limited", "dl",
	"french", "truefrench", "vostfr", "german", "italian", "spanish",
	"english", "eng", "ita", "fre", "ger", "spa", "hc", "sub", "subs",
	"dvd", "rip", "sdr", "remastered", "proper", "bd", "dub", "vf", "vff",
	"vo", "vost", "japanese", "korean", "russian", "chinese", "hindi",
	"dutch", "swedish", "danish", "norwegian", "finnish", "polish", "nordic",
	"latino", "castellano", "portuguese", "jap", "jpn", "kor", "rus", "chi",
)

func toSet(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

var audioPrefixes = []string{"ddp", "dd", "eac3", "ac3", "aac", "dts", "truehd", "atmos", "flac", "opus", "lpcm", "pcm"}

// isStrongWord reports whether a lower-cased word is a release tag.
func isStrongWord(lw string) bool {
	if strongJunk[lw] {
		return true
	}
	if isResolution(lw) {
		return true
	}
	if _, ok := compactPart(lw); ok {
		return true
	}
	// 5.1, 7.1, 2.0
	if len(lw) == 3 && isDigit(lw[0]) && lw[1] == '.' && isDigit(lw[2]) {
		return true
	}
	if n := strings.Index(lw, "bit"); n > 0 && n+3 == len(lw) && allDigits(lw[:n]) && n <= 2 {
		return true
	}
	for _, p := range audioPrefixes {
		if len(lw) > len(p) && strings.HasPrefix(lw, p) {
			rest := strings.TrimPrefix(lw[len(p):], "+")
			if rest != "" && strings.Trim(rest, "0123456789.") == "" && isDigit(rest[0]) {
				return true
			}
		}
	}
	// "x264-GROUP", "BluRay-GROUP", "WEB-DL"
	if i := strings.IndexByte(lw, '-'); i > 0 {
		head := lw[:i]
		return strongJunk[head] || isResolution(head) || head == "web"
	}
	return false
}

func isResolution(lw string) bool {
	if n := len(lw); n >= 4 && n <= 5 && (lw[n-1] == 'p' || lw[n-1] == 'i') && allDigits(lw[:n-1]) {
		return true
	}
	if i := strings.IndexByte(lw, 'x'); i >= 3 && i <= 4 && len(lw)-i-1 >= 3 && len(lw)-i-1 <= 4 {
		return allDigits(lw[:i]) && allDigits(lw[i+1:])
	}
	return lw == "4k" || lw == "8k" || lw == "uhd"
}

// compactPart parses "cd1", "disc2", "disk1", "dvd2", "part3", "pt1".
func compactPart(lw string) (int, bool) {
	for _, p := range []string{"cd", "disc", "disk", "dvd", "part", "pt"} {
		if strings.HasPrefix(lw, p) {
			rest := lw[len(p):]
			if len(rest) > 1 && rest[0] == '-' {
				rest = rest[1:] // "cd-2", "disk-2"
			}
			if len(rest) >= 1 && len(rest) <= 2 {
				if n, ok := atoi(rest); ok && n > 0 {
					return n, true
				}
			}
		}
	}
	return 0, false
}

var partWords = toSet("cd", "disc", "disk", "dvd", "part", "pt")

// partAt recognises a part marker at toks[i]: "cd1" or "cd 1". It returns the
// part number and how many tokens it spans.
func partAt(toks []token, i int) (part, n int) {
	if i >= len(toks) || toks[i].kind != tWord {
		return 0, 0
	}
	lw := lowerASCII(toks[i].text)
	if p, ok := compactPart(lw); ok {
		return p, 1
	}
	if partWords[lw] && i+1 < len(toks) && toks[i+1].kind == tWord && len(toks[i+1].text) <= 2 {
		if p, ok := atoi(toks[i+1].text); ok && p > 0 {
			return p, 2
		}
	}
	return 0, 0
}

func apostropheless(s string) string {
	return strings.NewReplacer("'", "", "’", "", "`", "").Replace(lowerASCII(s))
}

var editionFirst = toSet("directors", "director", "extended", "final", "theatrical",
	"special", "ultimate", "collectors", "anniversary", "unrated", "uncut",
	"international", "alternate", "assembly", "producers", "redux", "remastered", "imax")
var editionSecond = toSet("cut", "edition", "version")
var editionSingle = toSet("extended", "unrated", "uncut", "theatrical", "remastered", "imax", "criterion", "redux")

// editionAt recognises an edition phrase starting at toks[i] and returns its
// label as written and the number of tokens it spans.
func editionAt(toks []token, i int) (string, int) {
	if i >= len(toks) || toks[i].kind != tWord {
		return "", 0
	}
	// Trailing punctuation is the name's, not the edition's: "Cut," is
	// still "Cut" (as for weak tags, see tagKey), or the title keeps a
	// phrase that cleaning the title again would take off.
	a := apostropheless(tagKey(toks[i].text))
	if i+1 < len(toks) && toks[i+1].kind == tWord {
		b := apostropheless(tagKey(toks[i+1].text))
		if (editionFirst[a] && editionSecond[b]) || (a == "open" && b == "matte") {
			return toks[i].text + " " + strings.TrimRight(toks[i+1].text, ",;:!?."), 2
		}
	}
	if editionSingle[a] {
		return strings.TrimRight(toks[i].text, ",;:!?."), 1
	}
	return "", 0
}

// groupEdition returns the edition named by a whole bracket group.
func groupEdition(t token) string {
	if t.kind != tParen && t.kind != tSquare {
		return ""
	}
	sub := tokenize(t.text)
	if e, n := editionAt(sub, 0); n > 0 && n == len(sub) {
		return e
	}
	return ""
}

// groupIsJunk reports whether every word in a bracket group is a release tag.
// A group with a majority of release tags, at least one of them a strong
// one, is a technical block such as "(BD 1920x1080 x264 FLAC)".
func groupIsJunk(t token) bool {
	if isYearRange(t.text) {
		return true
	}
	sub := tokenize(t.text)
	if len(sub) == 0 {
		return false
	}
	strong, other := 0, 0
	for _, s := range sub {
		lw := tagKey(s.text)
		switch {
		case s.kind != tWord || weakJunk[lw]:
		case isStrongWord(lw):
			strong++
		default:
			other++
		}
	}
	return other == 0 || (strong > 0 && 2*other < len(sub))
}

// isYearRange spots "2010-2015" (a series' run), which is not a title.
func isYearRange(s string) bool {
	a, b, ok := strings.Cut(s, "-")
	if !ok {
		return false
	}
	_, ok1 := isYear(strings.TrimSpace(a))
	_, ok2 := isYear(strings.TrimSpace(b))
	return ok1 && (ok2 || strings.TrimSpace(b) == "")
}

// parseIDTag reads "imdbid-tt0133093", "imdb-tt0133093", "tmdbid=603",
// "tvdb 1234" and similar tag contents.
func parseIDTag(s string) (provider, id string, ok bool) {
	ls := lowerASCII(strings.TrimSpace(s))
	for _, p := range []string{ProviderIMDb, ProviderTMDb, ProviderTVDb} {
		if !strings.HasPrefix(ls, p) {
			continue
		}
		rest := strings.TrimPrefix(ls[len(p):], "id")
		if rest == "" || !strings.ContainsRune("-=: ", rune(rest[0])) {
			return "", "", false
		}
		rest = strings.TrimSpace(rest[1:])
		if p == ProviderIMDb {
			return p, rest, isIMDbID(rest)
		}
		return p, rest, allDigits(rest) && len(rest) <= 10
	}
	return "", "", false
}

func isIMDbID(s string) bool {
	return len(s) >= 9 && len(s) <= 10 && s[0] == 't' && s[1] == 't' && allDigits(s[2:])
}

// prepare is the shared analysis of a name: ids and edition tags pulled out,
// leading release-group brackets dropped.
func prepare(toks []token) ([]token, IDs, string) { return prepareTokens(toks, true) }

func prepareTokens(toks []token, dropLeading bool) ([]token, IDs, string) {
	var ids IDs
	edition := ""
	out := toks[:0:0]
	for _, t := range toks {
		if t.isGroup() {
			if p, id, ok := parseIDTag(t.text); ok {
				if ids == nil {
					ids = IDs{}
				}
				ids[p] = id
				continue
			}
			if t.kind == tCurly && len(t.text) > 8 && strings.EqualFold(t.text[:8], "edition-") {
				if edition == "" {
					edition = strings.TrimSpace(t.text[8:])
				}
				continue
			}
		} else if t.kind == tWord && isIMDbID(lowerASCII(t.text)) {
			if ids == nil {
				ids = IDs{}
			}
			ids[ProviderIMDb] = lowerASCII(t.text)
			continue
		}
		out = append(out, t)
	}
	// "www.Site.org - Title": a site name before a dash is not the title.
	if dropLeading && len(out) > 2 && out[0].kind == tWord && lowerASCII(out[0].text) == "www" {
		for k := 1; k < len(out) && k < 6; k++ {
			if out[k].kind == tDash {
				if titleTextAfter(out[k+1:]) {
					out = out[k+1:]
				}
				break
			}
		}
	}
	// Leading "[Group]" tags and dashes are not part of the title, but only
	// when title text follows: "[REC] (2007)" is a title.
	for dropLeading && len(out) > 1 && (out[0].kind == tSquare || out[0].kind == tDash) {
		if _, ok := isYear(out[0].text); ok {
			break
		}
		if out[0].kind == tSquare && !titleTextAfter(out[1:]) {
			break
		}
		out = out[1:]
	}
	return out, ids, edition
}

// titleTextAfter reports whether toks hold a word that can start a title: a
// word that is not glued to a bracket, not a year and not a release tag.
func titleTextAfter(toks []token) bool {
	for _, t := range toks {
		if t.kind != tWord || t.glue {
			continue
		}
		if _, y := isYear(t.text); y {
			continue
		}
		if lw := tagKey(t.text); !isStrongWord(lw) && !weakJunk[lw] {
			return true
		}
	}
	return false
}

func tokYear(t token) (int, bool) {
	if t.kind == tWord || t.kind == tParen || t.kind == tSquare {
		return isYear(t.text)
	}
	return 0, false
}

// isStrongTok reports whether a token ends a title wherever it appears.
func isStrongTok(t token) bool {
	switch t.kind {
	case tWord:
		return isStrongWord(tagKey(t.text))
	case tCurly:
		return true // "{2010}" is not a year, and curly tags are never title
	case tSquare:
		_, y := isYear(t.text)
		return !y
	case tParen:
		return groupIsJunk(t)
	}
	return false
}

// weakRunEnd returns where a run of weak tags, edition phrases, part markers
// and dashes starting at i ends.
func weakRunEnd(toks []token, i, end int) int {
	for i < end {
		if _, n := editionAt(toks, i); n > 0 {
			i += n
			continue
		}
		if _, n := partAt(toks, i); n > 0 {
			i += n
			continue
		}
		t := toks[i]
		switch {
		case t.kind == tDash:
		case t.kind == tWord && weakJunk[tagKey(t.text)]:
		case t.kind == tParen && (groupEdition(t) != "" || groupIsJunk(t)):
		default:
			return i
		}
		i++
	}
	return i
}

// weakReach marks every i from which a run of weak tags reaches end, in one
// right-to-left pass so long hostile names stay linear.
func weakReach(toks []token, end int) []bool {
	reach := make([]bool, end+1)
	reach[end] = true
	for i := end - 1; i >= 0; i-- {
		if _, n := editionAt(toks, i); n > 0 && i+n <= end && reach[i+n] {
			reach[i] = true
			continue
		}
		if _, n := partAt(toks, i); n > 0 && i+n <= end && reach[i+n] {
			reach[i] = true
			continue
		}
		if !reach[i+1] {
			continue
		}
		t := toks[i]
		reach[i] = t.kind == tDash ||
			t.kind == tWord && (weakJunk[tagKey(t.text)] || editionSingle[apostropheless(t.text)]) ||
			t.kind == tParen && (groupEdition(t) != "" || groupIsJunk(t))
	}
	return reach
}

// plainYearTail reports a name written as "Title Words (Year)" whose words
// include a release tag: "Old DivX (2001)", "The Odyssey Remux (2026)".
// Release names put the year before their tags, so words in front of a
// closing year in parentheses are the title, unless they are mostly tags or
// carry a resolution ("Movie BluRay x264 (2010)" stays a release name).
func plainYearTail(toks []token) bool {
	n := len(toks)
	if n < 2 || toks[n-1].kind != tParen {
		return false
	}
	if _, ok := isYear(toks[n-1].text); !ok {
		return false
	}
	strong := 0
	for _, t := range toks[:n-1] {
		if t.kind != tWord {
			return false
		}
		lw := tagKey(t.text)
		if isResolution(lw) {
			return false
		}
		if isStrongWord(lw) {
			strong++
		}
	}
	return 2*strong <= n-1
}

// analysis is the full result of reading a title out of tokens.
type analysis struct {
	Title
	titleToks []token
	rest      []token // tokens after the title (and year), dashes included
}

func analyse(toks []token) analysis {
	toks, ids, edition := prepare(toks)
	a := analysis{Title: Title{IDs: ids, Edition: edition}}
	firstStrong := len(toks)
	for i := 1; i < len(toks) && !plainYearTail(toks); i++ {
		if isStrongTok(toks[i]) {
			firstStrong = i
			break
		}
	}
	yearAt := -1
	for i := 1; i < firstStrong; i++ {
		if y, ok := tokYear(toks[i]); ok && !toks[i].glue && hasTitleWord(toks[:i]) {
			yearAt, a.Year = i, y
		}
	}
	if yearAt >= 0 {
		a.titleToks, a.rest = toks[:yearAt], toks[yearAt+1:]
	} else {
		cut := firstStrong
		reach := weakReach(toks, firstStrong)
		for i := 1; i < firstStrong; i++ {
			if !reach[i] || !hasTitleWord(toks[:i]) {
				continue
			}
			// A trailing run at the very end only counts after a dash, so
			// "The Extended Family" keeps its title.
			if firstStrong < len(toks) || toks[i-1].kind == tDash || toks[i].kind == tDash {
				cut = i
				break
			}
		}
		a.titleToks, a.rest = toks[:cut], toks[cut:]
	}
	// Dashes between the title and the rest belong to the rest.
	for len(a.titleToks) > 0 && a.titleToks[len(a.titleToks)-1].kind == tDash {
		a.rest = append([]token{a.titleToks[len(a.titleToks)-1]}, a.rest...)
		a.titleToks = a.titleToks[:len(a.titleToks)-1]
	}
	a.Title.Title = joinToks(a.titleToks)
	for i, t := range a.rest {
		if a.Edition == "" {
			if e, n := editionAt(a.rest, i); n > 0 {
				a.Edition = e
			} else if e := groupEdition(t); e != "" {
				a.Edition = e
			}
		}
		if a.Resolution == "" && t.kind != tDash {
			if t.kind == tWord && isResolution(lowerASCII(t.text)) {
				a.Resolution = t.text
			} else if t.isGroup() && isResolution(lowerASCII(t.text)) {
				a.Resolution = t.text
			}
		}
	}
	return a
}

// hasTitleWord reports whether toks can be a title; a square group counts
// only in front, where prepare kept it as the title ("[REC]").
func hasTitleWord(toks []token) bool {
	for i, t := range toks {
		if t.kind == tWord || t.kind == tParen || (i == 0 && t.kind == tSquare) {
			return true
		}
	}
	return false
}

// joinToks renders title tokens as text. Separators left at either end are
// trimmed, and so is a lone trailing dot unless it closes an acronym
// ("S.W.A.T.") or an ellipsis, so that cleaning a cleaned title is a no-op.
func joinToks(toks []token) string {
	var b strings.Builder
	for i, t := range toks {
		if i > 0 && !t.glue {
			b.WriteByte(' ')
		}
		b.WriteString(t.String())
	}
	return trimTitle(b.String())
}

func trimTitle(s string) string {
	// Rendering can add separators; a title never outgrows a clipped name,
	// so that cleaning it again reads the same text.
	for len(s) > MaxElemBytes {
		_, n := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-n]
	}
	for {
		s = strings.Trim(s, " -_,;:")
		// A dot standing alone at the start is a separator left over (a
		// second cleaning reads it as one); ".hack" keeps its dot.
		if s == "." || strings.HasPrefix(s, ". ") {
			s = s[1:]
			continue
		}
		if !strings.HasSuffix(s, ".") || strings.HasSuffix(s, "..") || endsWithAcronym(s) {
			return s
		}
		s = s[:len(s)-1]
	}
}

// endsWithAcronym reports whether s ends in dotted single letters, "E.R.".
func endsWithAcronym(s string) bool {
	w := s[strings.LastIndexAny(s, " ")+1:]
	r, n := utf8.DecodeRuneInString(w)
	return len(w) >= 2 && unicode.IsLetter(r) && w[n] == '.' && (len(w) == n+1 || strings.Count(w, ".") >= 2 && isAcronym(w))
}

func isAcronym(w string) bool {
	for _, p := range strings.Split(strings.TrimSuffix(w, "."), ".") {
		if !isSingleLetter(p) {
			return false
		}
	}
	return true
}

// CleanTitle reads a title, year, provider ids, edition and resolution out of
// a folder or file name. A known extension is removed first.
//
//	CleanTitle("The.Matrix.1999.1080p.BluRay.x264-GROUP")
//	    -> {Title: "The Matrix", Year: 1999, Resolution: "1080p"}
//	CleanTitle("2001 A Space Odyssey (1968)") -> {Title: "2001 A Space Odyssey", Year: 1968}
//	CleanTitle("Blade Runner 2049 (2017)")    -> {Title: "Blade Runner 2049", Year: 2017}
//	CleanTitle("1917")                        -> {Title: "1917"}
//	CleanTitle("Heat (1995) [imdbid-tt0113277]")
//	    -> {Title: "Heat", Year: 1995, IDs: {"imdb": "tt0113277"}}
//	CleanTitle("Movie.2010.Directors.Cut.720p") -> {..., Edition: "Directors Cut"}
//
// The last plausible year (1900 to next year) that leaves a non-empty title
// wins. Release tags end the title; ambiguous tags (language names,
// "Extended") end it only after the year, before other release tags, or
// after a " - ".
func CleanTitle(name string) Title {
	return cleanName(stripKnownExt(name))
}

func cleanName(s string) Title {
	a := analyse(tokenize(s))
	if a.Title.Title == "" {
		a.Title.Title = fallbackTitle(s)
	}
	return a.Title
}

// fallbackTitle keeps a name readable when everything in it looked like a tag.
func fallbackTitle(s string) string {
	var parts []string
	for _, t := range tokenize(s) {
		if t.kind == tWord || t.kind == tParen {
			parts = append(parts, t.String())
		}
	}
	if t := trimTitle(strings.Join(parts, " ")); t != "" {
		return t
	}
	return strings.TrimSpace(clip(s))
}
