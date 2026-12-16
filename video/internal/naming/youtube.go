package naming

import "strings"

// Channel is what a YouTube channel folder name says.
type Channel struct {
	Name      string
	ChannelID string // "UC" followed by 22 characters, "" when absent
}

// YouTubeVideo is what a yt-dlp output file name says.
type YouTubeVideo struct {
	Title      string
	UploadDate string // YYYY-MM-DD, "" when absent
	VideoID    string // 11-character video id, "" when absent
}

func isIDChar(c byte) bool { return isDigit(c) || isASCIIAlpha(c) || c == '-' || c == '_' }

func allIDChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isIDChar(s[i]) {
			return false
		}
	}
	return true
}

// trailingTag returns the content of a final [..] or (..) group and the text
// before it.
func trailingTag(s string) (before, tag string, ok bool) {
	s = strings.TrimRight(s, " ")
	if len(s) < 2 {
		return s, "", false
	}
	var open byte
	switch s[len(s)-1] {
	case ']':
		open = '['
	case ')':
		open = '('
	default:
		return s, "", false
	}
	i := strings.LastIndexByte(s, open)
	if i < 0 {
		return s, "", false
	}
	return trimSepRight(s[:i]), s[i+1 : len(s)-1], true
}

// trimSepRight trims separators from the end of s but keeps an ellipsis:
// "Title - " and "Title." lose the separator, "Title..." keeps its dots.
func trimSepRight(s string) string {
	for {
		s = strings.TrimRight(s, " _-")
		if !strings.HasSuffix(s, ".") || strings.HasSuffix(s, "..") {
			return s
		}
		s = s[:len(s)-1]
	}
}

// ParseChannelFolder reads a channel folder name.
//
//	ParseChannelFolder("Some Channel [UCabcdefghijklmnopqrstuv]")
//	    -> {Name: "Some Channel", ChannelID: "UCabcdefghijklmnopqrstuv"}
//	ParseChannelFolder("Some Channel (UCabcdefghijklmnopqrstuv)") -> same
//	ParseChannelFolder("Some Channel") -> {Name: "Some Channel"}
//
// The id may be followed by a few more tags ("Name [UC…] [extra]"); the
// name is what precedes the id.
func ParseChannelFolder(name string) Channel {
	s := strings.TrimSpace(lastElem(name))
	rest := s
	for n := 0; n < 4; n++ {
		before, tag, ok := trailingTag(rest)
		if !ok {
			break
		}
		if len(tag) == 24 && strings.HasPrefix(tag, "UC") && allIDChars(tag) && before != "" {
			return Channel{Name: unFullwidth(before), ChannelID: tag}
		}
		rest = before
	}
	return Channel{Name: unFullwidth(s)}
}

// looksLikeVideoID accepts 11 id characters ([A-Za-z0-9_-]{11}) that are
// not a plain word. With a digit, "-" or "_" it is an id. An id of letters
// only is rejected when it reads like words: all one case ("compilation",
// "COMPILATION"), or capitalised words run together ("Directorcut",
// "FullEpisode", "HighQuality"), meaning at most four capitals, none of
// them adjacent and none at the end. Random ids rarely look like that; the
// few that do are lost, which beats taking tags for ids. Callers only ever
// pass the last bracket group before the extension.
func looksLikeVideoID(s string) bool {
	if len(s) != 11 || !allIDChars(s) {
		return false
	}
	upper, lower := 0, 0
	adjacent := false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= 'A' && c <= 'Z':
			upper++
			if i > 0 && s[i-1] >= 'A' && s[i-1] <= 'Z' {
				adjacent = true
			}
		case c >= 'a' && c <= 'z':
			lower++
		default:
			return true
		}
	}
	if upper == 0 || lower == 0 {
		return false
	}
	wordy := upper <= 4 && !adjacent && !(s[10] >= 'A' && s[10] <= 'Z')
	return !wordy
}

// findVideoID looks for the id in the last bracket group of s. yt-dlp's
// format suffix (".f137") and a trailing copy counter (" (1)") are
// stripped first when that reveals an id.
func findVideoID(s string) (id, before string, ok bool) {
	cands := []string{s}
	if t, ok := cutFormatSuffix(s); ok {
		cands = append(cands, t)
	}
	for _, c := range cands {
		cands = append(cands, cutCopyCounter(c))
	}
	for _, c := range cands {
		if b, tag, ok := trailingTag(c); ok && looksLikeVideoID(tag) {
			return tag, b, true
		}
	}
	return "", s, false
}

// cutFormatSuffix removes a yt-dlp format suffix such as ".f137".
func cutFormatSuffix(s string) (string, bool) {
	i := strings.LastIndexByte(s, '.')
	if i < 0 || i+2 >= len(s) || s[i+1] != 'f' || !allDigits(s[i+2:]) || len(s)-i-2 > 4 {
		return s, false
	}
	return s[:i], true
}

// cutCopyCounter removes a trailing " (1)" that file managers add to copies.
func cutCopyCounter(s string) string {
	t := strings.TrimRight(s, " ")
	if !strings.HasSuffix(t, ")") {
		return s
	}
	i := strings.LastIndexByte(t, '(')
	if i <= 0 || t[i-1] != ' ' || len(t)-i-2 < 1 || len(t)-i-2 > 3 || !allDigits(t[i+1:len(t)-1]) {
		return s
	}
	return t[:i-1]
}

// ParseYouTubeVideo reads a yt-dlp style file name.
//
//	ParseYouTubeVideo("20230115 - Title [dQw4w9WgXcQ].mkv")
//	    -> {Title: "Title", UploadDate: "2023-01-15", VideoID: "dQw4w9WgXcQ"}
//	ParseYouTubeVideo("Title [dQw4w9WgXcQ].mp4")              -> {Title: "Title", VideoID: ...}
//	ParseYouTubeVideo("2023-01-15 Title (dQw4w9WgXcQ).webm")  -> {..., UploadDate: "2023-01-15"}
//	ParseYouTubeVideo("NA - Title [dQw4w9WgXcQ].mkv")         -> {Title: "Title", VideoID: ...}
//
// Titles are kept as written (no scene-style cleaning); yt-dlp's full-width
// stand-ins for characters that are illegal in file names ("｜", "⧸", "：")
// are mapped back.
func ParseYouTubeVideo(name string) YouTubeVideo {
	s := strings.TrimSpace(stripKnownExt(name))
	var v YouTubeVideo
	if id, before, ok := findVideoID(s); ok {
		v.VideoID, s = id, before
	} else if t, _ := cutFormatSuffix(s); bareVideoID(t) {
		// TubeArchivist names files "<id>.mp4". The id doubles as the title
		// so that a title is never empty.
		return YouTubeVideo{Title: t, VideoID: t}
	}
	if date, rest, ok := leadingDate(s); ok {
		v.UploadDate, s = date, rest
	} else if len(s) > 2 && s[:2] == "NA" && strings.ContainsRune(" ._-", rune(s[2])) {
		s = s[2:]
	}
	s = trimSepRight(strings.TrimLeft(s, " ._-"))
	if s == "" && v.VideoID != "" {
		s = v.VideoID
	}
	v.Title = unFullwidth(s)
	return v
}

// bareVideoID accepts a whole base name as an id only with a letter and a
// digit, "-" or "_", so plain 11-letter words and numbers are not ids.
func bareVideoID(s string) bool {
	return looksLikeVideoID(s) && strings.IndexFunc(s, func(r rune) bool { return r < 0x80 && isASCIIAlpha(byte(r)) }) >= 0 &&
		strings.ContainsAny(s, "0123456789-_")
}

// leadingDate reads "20230115", "2023-01-15" or "2023.01.15" followed by a
// separator or the end, also in brackets: "[2023-01-15]", "(20230115)".
func leadingDate(s string) (date, rest string, ok bool) {
	if len(s) > 2 && (s[0] == '[' || s[0] == '(') {
		closer := byte(']')
		if s[0] == '(' {
			closer = ')'
		}
		if j := strings.IndexByte(s, closer); j == 9 || j == 11 {
			if d, r, ok := leadingDate(s[1:j]); ok && r == "" {
				return d, s[j+1:], true
			}
		}
		return "", s, false
	}
	var y, m, d, n int
	var ok1, ok2, ok3 bool
	switch {
	case len(s) >= 8 && allDigits(s[:8]):
		y, ok1 = atoi(s[:4])
		m, ok2 = atoi(s[4:6])
		d, ok3 = atoi(s[6:8])
		n = 8
	case len(s) >= 10 && (s[4] == '-' || s[4] == '.' || s[4] == '_') && s[7] == s[4]:
		y, ok1 = numIn(s, 0, 4, 4, 4)
		m, ok2 = numIn(s, 5, 7, 2, 2)
		d, ok3 = numIn(s, 8, 10, 2, 2)
		n = 10
	default:
		return "", s, false
	}
	if !ok1 || !ok2 || !ok3 || !validDate(y, m, d) || (n < len(s) && !strings.ContainsRune(" ._-", rune(s[n]))) {
		return "", s, false
	}
	ms := 4
	if n == 10 {
		ms = 5
	}
	return s[:4] + "-" + s[ms:ms+2] + "-" + s[n-2:n], s[n:], true
}

// fullwidth maps the stand-ins that yt-dlp, Windows tools and some NAS
// software write for characters that are illegal in file names back to the
// characters themselves.
var fullwidth = strings.NewReplacer("｜", "|", "⧸", "/", "⧹", "\\", "＂", "\"", "：", ":",
	"？", "?", "＊", "*", "＜", "<", "＞", ">", "／", "/", "＼", "\\")

func unFullwidth(s string) string { return strings.TrimSpace(fullwidth.Replace(s)) }

// titleFullwidth is fullwidth without the slashes. Parsed titles keep "／"
// and "⧸": every function in this package reads "/" as a path separator, so
// a title holding one would not survive being parsed again.
var titleFullwidth = strings.NewReplacer("｜", "|", "＂", "\"", "：", ":",
	"？", "?", "＊", "*", "＜", "<", "＞", ">", "⧹", "\\", "＼", "\\")

// unFullwidthRaw maps fullwidth stand-ins back for the tokenizer, without
// trimming and without the slashes.
func unFullwidthRaw(s string) string {
	if !strings.ContainsAny(s, "｜⧹＂：？＊＜＞＼") {
		return s
	}
	return titleFullwidth.Replace(s)
}

// YearFolder reports whether a folder below a channel groups videos by year,
// as in "Channel/2023/...". Classifiers may use it as a season-like grouping.
//
//	YearFolder("2023") -> 2023, true
//	YearFolder("Season 2023") -> 2023, true
//	YearFolder("Uploads") -> 0, false
func YearFolder(name string) (int, bool) {
	s := strings.TrimSpace(lastElem(name))
	if y, ok := isYear(s); ok {
		return y, true
	}
	if n, ok := ParseSeasonFolder(s); ok {
		if _, isY := isYear(itoa(n)); isY {
			return n, true
		}
	}
	return 0, false
}
