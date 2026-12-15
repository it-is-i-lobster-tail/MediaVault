package metadata

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

var reTagEpisodeID = regexp.MustCompile(`(?i)\bs(\d{1,4})[ ._-]?e(\d{1,5})\b`)

// Container titles are often not the work's title: encoders, muxers and
// release groups write their own. junkTitle rejects a title when any of
// these holds (case-insensitively):
//
//  1. it is empty;
//  2. it is a URL: contains "://" or starts with "www.";
//  3. it is a placeholder ("untitled", "title", "video", "movie", "new
//     project", release-site names such as "RARBG"), an encoder or app
//     signature (an app name alone or followed by a version, such as
//     "Lavf58.76.100" or "HandBrake 1.5"), or starts with "encoded by";
//  4. it is a file name: ends in a media extension (".mkv", ".mp4" ...);
//  5. it has a release-name shape: no spaces, at least two '.' or '_'
//     separators and at least one release token (resolution such as
//     1080p or 4k; source such as bluray, web-dl, webrip, hdtv, dvdrip,
//     bdrip, remux; codec such as x264, h.265, hevc, xvid; an Sxx or
//     SxxEyy marker; a year 1900–2099);
//  6. it holds a full SxxEyy marker, or an Sxx marker glued on with '.' or
//     '_' ("Mr. Robot.S01");
//  7. it holds two or more distinct resolution, source or codec tokens
//     ("Movie (2010) 1080p BluRay x265").
//
// Acronyms and dotted titles have no release token and pass: "E.T.",
// "S.W.A.T.", "Kingdom.Come", "Startup.com", "Tom_and_Jerry", and so does a
// title with spaces and a single token, "The 1080p Generation".
func junkTitle(t string) bool {
	l := strings.ToLower(strings.TrimSpace(t))
	switch {
	case l == "",
		strings.Contains(l, "://") || strings.HasPrefix(l, "www."),
		placeholderTitles[l] || encoderSignature(l),
		reMediaExt.MatchString(l),
		reEpisodeMarker.MatchString(l):
		return true
	}
	tokens, years, markers := releaseTokens(l)
	if !strings.ContainsFunc(l, unicode.IsSpace) &&
		strings.Count(l, ".")+strings.Count(l, "_") >= 2 && tokens+years+markers > 0 {
		return true
	}
	return tokens >= 2
}

var placeholderTitles = map[string]bool{
	"untitled": true, "title": true, "video": true, "movie": true, "new project": true,
	"untitled project": true, "no title": true, "rarbg": true, "yts": true, "yify": true, "eztv": true,
}

// encoderNames are apps whose name, alone or with a version, is written
// as a title.
var encoderNames = []string{
	"lavf", "lavc", "libavformat", "ffmpeg", "handbrake", "mkvmerge", "mkvtoolnix", "makemkv",
	"x264", "x265", "avidemux", "mediacoder", "staxrip", "dvdfab",
}

var reVersion = regexp.MustCompile(`^[\s._-]*v?\d`)

func encoderSignature(l string) bool {
	if strings.HasPrefix(l, "encoded by") {
		return true
	}
	for _, n := range encoderNames {
		if rest, ok := strings.CutPrefix(l, n); ok && (rest == "" || reVersion.MatchString(rest)) {
			return true
		}
	}
	return false
}

var (
	reMediaExt      = regexp.MustCompile(`\.(?:mkv|mp4|m4v|avi|mov|wmv|ts|m2ts|webm|flv|mpg|mpeg|vob)$`)
	reEpisodeMarker = regexp.MustCompile(`\bs\d{1,2}e\d{1,3}\b|[._]s\d{1,2}(?:e\d{1,3})?\b`)
	reResolution    = regexp.MustCompile(`^(?:\d{3,4}[pi]|[48]k|uhd)$`)
	reMarkerToken   = regexp.MustCompile(`^s\d{1,2}(?:e\d{1,3})*$`)
	reYearToken     = regexp.MustCompile(`^(?:19|20)\d{2}$`)
	releaseWords    = map[string]bool{
		"bluray": true, "bdrip": true, "brrip": true, "webrip": true, "webdl": true, "hdtv": true,
		"dvdrip": true, "remux": true, "hdrip": true, "dvdscr": true, "hdcam": true, "bdremux": true,
		"x264": true, "x265": true, "h264": true, "h265": true, "hevc": true, "xvid": true, "divx": true, "avc": true,
	}
)

// releaseTokens counts the distinct resolution/source/codec tokens, the
// year tokens and the Sxx/SxxEyy tokens of lower-cased l.
func releaseTokens(l string) (tokens, years, markers int) {
	seen := map[string]bool{}
	for _, s := range []string{"web-dl", "blu-ray", "h.264", "h.265"} {
		if strings.Contains(l, s) {
			seen[s] = true
		}
	}
	for _, p := range strings.FieldsFunc(l, func(r rune) bool {
		return r == '.' || r == '_' || r == '-' || r == '[' || r == ']' || r == '(' || r == ')' || unicode.IsSpace(r)
	}) {
		switch {
		case releaseWords[p] || reResolution.MatchString(p):
			seen[p] = true
		case reYearToken.MatchString(p):
			years++
		case reMarkerToken.MatchString(p):
			markers++
		}
	}
	return len(seen), years, markers
}

// FromTags maps container format tags (lower-cased keys, as the worker's
// probe returns them) onto the common model. Only fields that are usually
// trustworthy are used: creation_time is when the file was encoded, and
// comment, artist and network are too often junk.
func FromTags(tags map[string]string) Item {
	var it Item
	get := func(k string) string { return strings.TrimSpace(tags[k]) }

	if t := cleanLine(get("title"), maxTitle); t != "" && !junkTitle(t) {
		it.Title = t
	}
	if s := cleanLine(get("show"), maxTitle); s != "" && !junkTitle(s) {
		it.ShowTitle = s
	}
	for _, k := range []string{"date", "year"} {
		date, y, ok := parseDate(get(k))
		if !ok {
			continue
		}
		it.Year, it.Premiered = y, date
		break
	}
	// synopsis is the long description in iTunes-style tags.
	for _, k := range []string{"synopsis", "description"} {
		if d := cleanText(get(k), maxOverview); d != "" {
			it.Overview = d
			break
		}
	}
	it.Genres = splitList([]string{get("genre")}, []string{"/", ";", ","}, maxShort, maxGenres)

	num := func(s string) *int {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n < 0 || n > 100000 {
			return nil
		}
		return intPtr(n)
	}
	it.Season = num(get("season_number"))
	it.Episode = num(get("episode_sort"))
	if m := reTagEpisodeID.FindStringSubmatch(get("episode_id")); m != nil {
		if it.Season == nil {
			it.Season = num(m[1])
		}
		if it.Episode == nil {
			it.Episode = num(m[2])
		}
	}
	return it
}
