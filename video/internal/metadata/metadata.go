// Package metadata reads local metadata sidecars: Kodi NFO files, yt-dlp
// .info.json files and the tags a container carries. It is pure: it takes
// bytes or readers, never opens files, and imports nothing from MediaVault.
//
// Every input is treated as hostile (sidecars sit next to downloaded media):
// inputs are size-capped, every list is bounded, every string is trimmed,
// stripped of control characters and length-capped, and problems that do
// not prevent a result are returned as warnings for the scan report.
package metadata

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Input size caps. Callers should read at most this many bytes; the parsers
// enforce the caps themselves as well.
const (
	MaxNFOSize      = 4 << 20
	MaxInfoJSONSize = 16 << 20
)

// Per-field limits, in runes for strings.
const (
	maxTitle    = 500
	maxOverview = 20000
	maxTagline  = 1000
	maxName     = 200
	maxShort    = 100 // genres, studios, tags, ratings, status
	maxID       = 128
	maxURL      = 2048

	maxPeople = 200
	// Actors and crew are capped separately so a long cast never crowds
	// out directors and writers; maxActors+maxCrew == maxPeople.
	maxActors   = 150
	maxCrew     = 50
	maxGenres   = 50
	maxStudios  = 50
	maxTags     = 100
	maxEpisodes = 100
	maxWarnings = 50
	// maxRawList bounds lists while decoding, before de-duplication and
	// the final per-field caps.
	maxRawList = 500
)

// Errors returned by the parsers.
var (
	ErrTooLarge   = errors.New("metadata: input exceeds size cap")
	ErrNoMetadata = errors.New("metadata: no usable metadata found")
)

// Role is a person's credit; the values are exactly the schema's set.
//
// RoleGuest is produced only for an <actor> inside <episodedetails> that
// carries <type>GuestStar</type>, the marker Jellyfin and Emby write. Kodi
// itself has no guest marker, so actors in Kodi-written episode files are
// RoleActor; no other heuristic is applied.
type Role string

// Person roles.
const (
	RoleActor    Role = "actor"
	RoleDirector Role = "director"
	RoleWriter   Role = "writer"
	RoleProducer Role = "producer"
	RoleCreator  Role = "creator"
	RoleGuest    Role = "guest"
)

// Keys of Item.IDs.
const (
	IDIMDb    = "imdb"
	IDTMDb    = "tmdb"
	IDTVDb    = "tvdb"
	IDYouTube = "youtube"
)

// Person is a credit on an item.
type Person struct {
	Name      string
	Role      Role
	Character string // RoleActor and RoleGuest only
	Order     int
}

// Item is the common output model, shaped after the items table.
type Item struct {
	Title          string
	OriginalTitle  string
	SortTitle      string
	Overview       string
	Tagline        string
	Year           int
	Premiered      string // YYYY-MM-DD
	Ended          string // YYYY-MM-DD, shows only
	RuntimeMS      int64
	OfficialRating string
	// CommunityRating is on a 0–10 scale; 0 means none.
	CommunityRating float64
	Genres          []string
	Studios         []string
	Tags            []string
	People          []Person
	IDs             map[string]string // keys IDIMDb, IDTMDb, IDTVDb, IDYouTube
	Season          *int
	Episode         *int
	ShowTitle       string
	Status          string
	Set             string // collection name; returned but not yet used
}

// Merge fills the empty fields of dst from src, so callers can layer
// sources by trust (NFO, then info.json, then tags, then file name facts).
// IDs are merged key by key. Slices are copied, never shared.
//
// When dst has a Premiered date but no Year, Year is derived from that date
// rather than taken from src. Otherwise the higher-precedence dst value
// always wins, field by field: if dst has a Year and src supplies a
// Premiered of another year, both are kept as they are (each parser keeps
// its own Item consistent; Merge does not second-guess the layering).
func Merge(dst *Item, src Item) {
	fillS := func(d *string, s string) {
		if *d == "" {
			*d = s
		}
	}
	fillS(&dst.Title, src.Title)
	fillS(&dst.OriginalTitle, src.OriginalTitle)
	fillS(&dst.SortTitle, src.SortTitle)
	fillS(&dst.Overview, src.Overview)
	fillS(&dst.Tagline, src.Tagline)
	fillS(&dst.Premiered, src.Premiered)
	fillS(&dst.Ended, src.Ended)
	fillS(&dst.OfficialRating, src.OfficialRating)
	fillS(&dst.ShowTitle, src.ShowTitle)
	fillS(&dst.Status, src.Status)
	fillS(&dst.Set, src.Set)
	if dst.Year == 0 && dst.Premiered != "" {
		if _, y, ok := parseDate(dst.Premiered); ok {
			dst.Year = y
		}
	}
	if dst.Year == 0 {
		dst.Year = src.Year
	}
	if dst.RuntimeMS == 0 {
		dst.RuntimeMS = src.RuntimeMS
	}
	if dst.CommunityRating == 0 {
		dst.CommunityRating = src.CommunityRating
	}
	if len(dst.Genres) == 0 && len(src.Genres) > 0 {
		dst.Genres = append([]string(nil), src.Genres...)
	}
	if len(dst.Studios) == 0 && len(src.Studios) > 0 {
		dst.Studios = append([]string(nil), src.Studios...)
	}
	if len(dst.Tags) == 0 && len(src.Tags) > 0 {
		dst.Tags = append([]string(nil), src.Tags...)
	}
	if len(dst.People) == 0 && len(src.People) > 0 {
		dst.People = append([]Person(nil), src.People...)
	}
	if dst.Season == nil && src.Season != nil {
		v := *src.Season
		dst.Season = &v
	}
	if dst.Episode == nil && src.Episode != nil {
		v := *src.Episode
		dst.Episode = &v
	}
	for k, v := range src.IDs {
		if v == "" {
			continue
		}
		if dst.IDs == nil {
			dst.IDs = map[string]string{}
		}
		if dst.IDs[k] == "" {
			dst.IDs[k] = v
		}
	}
}

// warnings collects non-fatal problems, bounded so a hostile file cannot
// flood the scan report.
type warnings struct{ list []string }

func (w *warnings) add(format string, args ...any) {
	if len(w.list) < maxWarnings {
		w.list = append(w.list, cleanLine(fmt.Sprintf(format, args...), 300))
	} else if len(w.list) == maxWarnings {
		w.list = append(w.list, "further warnings suppressed")
	}
}

// readCapped reads all of r, failing with ErrTooLarge past max bytes. A
// reader that knows its length (bytes.Reader, strings.Reader, bytes.Buffer)
// is read into one exactly sized buffer, so a 16 MiB info.json costs 16 MiB
// rather than the 2–3x of a doubling buffer.
func readCapped(r io.Reader, max int64) ([]byte, error) {
	size := int64(512)
	if l, ok := r.(interface{ Len() int }); ok {
		n := int64(l.Len())
		if n > max {
			return nil, ErrTooLarge
		}
		size = n + 1 // +1 so the final read can report EOF without growing
	}
	buf := make([]byte, 0, size)
	lr := io.LimitReader(r, max+1)
	for {
		if len(buf) == cap(buf) {
			buf = append(buf, 0)[:len(buf)]
		}
		n, err := lr.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("metadata: read: %w", err)
		}
	}
	if int64(len(buf)) > max {
		return nil, ErrTooLarge
	}
	return buf, nil
}

// badRune reports characters never allowed in metadata text: control
// characters, BOM/noncharacters, and invisible format characters — zero
// width spaces and joiners, directional marks, embeddings, overrides and
// isolates — which can disguise text or make two titles that look the same
// compare different.
func badRune(r rune) bool {
	switch {
	case r == utf8.RuneError, r == 0xFEFF, r == 0xFFFE, r == 0xFFFF:
		return true
	case r == 0x200B, r == 0x200E, r == 0x200F, r >= 0x202A && r <= 0x202E, r >= 0x2060 && r <= 0x2069:
		return true
	}
	return unicode.IsControl(r)
}

// cleanLine returns s as a single trimmed line: whitespace runs collapse to
// one space, bad characters are dropped and the result has at most max
// runes and never ends in a space. It is idempotent.
func cleanLine(s string, max int) string {
	var b strings.Builder
	n, space := 0, false
	for _, r := range s {
		if unicode.IsSpace(r) {
			space = true
			continue
		}
		if badRune(r) {
			continue
		}
		sep := 0
		if space && n > 0 {
			sep = 1
		}
		if n+sep+1 > max {
			break
		}
		if sep > 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(r)
		n += sep + 1
		space = false
	}
	return b.String()
}

// cleanText is cleanLine for prose: line breaks survive (at most one blank
// line in a row), other whitespace collapses. Separators count towards max
// and are only written before a rune that fits, so the result never ends
// in whitespace and never exceeds max runes. It is idempotent.
func cleanText(s string, max int) string {
	var b strings.Builder
	n, space, nl := 0, false, 0
	for _, r := range s {
		switch {
		case r == '\n' || r == ' ' || r == ' ':
			nl++
			continue
		case unicode.IsSpace(r):
			space = true
			continue
		case badRune(r):
			continue
		}
		sep := ""
		if n > 0 {
			switch {
			case nl > 1:
				sep = "\n\n"
			case nl == 1:
				sep = "\n"
			case space:
				sep = " "
			}
		}
		if n+len(sep)+1 > max {
			break
		}
		b.WriteString(sep)
		b.WriteRune(r)
		n += len(sep) + 1
		space, nl = false, 0
	}
	return b.String()
}

var (
	reDateYMD     = regexp.MustCompile(`^(\d{4})[-/.](\d{1,2})[-/.](\d{1,2})(?:[T ].*)?$`)
	reDateCompact = regexp.MustCompile(`^(\d{4})(\d{2})(\d{2})$`)
	reDateDMY     = regexp.MustCompile(`^(\d{1,2})[-/.](\d{1,2})[-/.](\d{4})$`)
	reDateYM      = regexp.MustCompile(`^(\d{4})[-/](\d{1,2})$`)
	reYear        = regexp.MustCompile(`^\d{4}$`)
)

func validYear(y int) bool { return y >= 1800 && y <= 2200 }

// parseDate accepts only unambiguous date forms. It returns the date as
// YYYY-MM-DD, or an empty date with a year when s is just a year or a
// year and month ("2013-09": the year is certain, the day is not).
func parseDate(s string) (date string, year int, ok bool) {
	s = strings.TrimSpace(s)
	if len(s) > 40 {
		return "", 0, false
	}
	var y, m, d int
	if reYear.MatchString(s) {
		y, _ = strconv.Atoi(s)
		return "", y, validYear(y)
	}
	if p := reDateYM.FindStringSubmatch(s); p != nil {
		y, m = atoi(p[1]), atoi(p[2])
		if !validYear(y) || m < 1 || m > 12 {
			return "", 0, false
		}
		return "", y, true
	}
	if p := reDateYMD.FindStringSubmatch(s); p != nil {
		y, m, d = atoi(p[1]), atoi(p[2]), atoi(p[3])
	} else if p := reDateCompact.FindStringSubmatch(s); p != nil {
		y, m, d = atoi(p[1]), atoi(p[2]), atoi(p[3])
	} else if p := reDateDMY.FindStringSubmatch(s); p != nil {
		a, b := atoi(p[1]), atoi(p[2])
		y = atoi(p[3])
		switch {
		case a == b, a > 12 && b <= 12:
			d, m = a, b
		case b > 12 && a <= 12:
			m, d = a, b
		default:
			return "", 0, false // 03/04/2010: day-first or month-first?
		}
	} else {
		return "", 0, false
	}
	if !validYear(y) {
		return "", 0, false
	}
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if t.Year() != y || int(t.Month()) != m || t.Day() != d {
		return "", 0, false
	}
	return t.Format("2006-01-02"), y, true
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// leadingInt parses the digits at the start of s ("2010 (re-release)" -> 2010).
func leadingInt(s string) (int, bool) {
	s = strings.TrimSpace(s)
	i := 0
	for i < len(s) && i < 9 && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(s[:i])
	return n, err == nil
}

// maxRuntimeMin bounds runtimes: nothing in a video library runs longer
// than two days, and a larger value is a unit mistake.
const maxRuntimeMin = 48 * 60

var (
	reRuntimeMin   = regexp.MustCompile(`(?i)^(\d{1,5})(?:[.,]\d{1,3})?\s*(?:m|mins?|minutes?)?\.?$`)
	reRuntimeHM    = regexp.MustCompile(`(?i)^(\d{1,2})\s*(?:h|hrs?|hours?)\.?\s*(?:([0-5]?\d)\s*(?:m|mins?|minutes?)?\.?)?$`)
	reRuntimeClock = regexp.MustCompile(`^(\d{1,2}):([0-5]\d)(?::([0-5]\d))?$`)
)

// parseRuntime reads a runtime in whole minutes. Accepted forms: plain
// minutes ("92", "92 min", "90.5" truncates), hours and minutes ("1h 30m",
// "1h30", "1 hr 30 min", "2h") and clock forms ("HH:MM:SS", "H:MM", seconds
// rounded to the nearest minute). Anything else, and anything outside
// 0 < runtime <= 48 h, is rejected.
func parseRuntime(s string) (minutes int, ok bool) {
	s = strings.TrimSpace(s)
	if len(s) > 40 {
		return 0, false
	}
	switch {
	case reRuntimeMin.MatchString(s):
		minutes = atoi(reRuntimeMin.FindStringSubmatch(s)[1])
	case reRuntimeHM.MatchString(s):
		p := reRuntimeHM.FindStringSubmatch(s)
		minutes = atoi(p[1])*60 + atoi(p[2])
	case reRuntimeClock.MatchString(s):
		p := reRuntimeClock.FindStringSubmatch(s)
		sec := atoi(p[1])*3600 + atoi(p[2])*60 + atoi(p[3])
		minutes = (sec + 30) / 60
	default:
		return 0, false
	}
	return minutes, minutes > 0 && minutes <= maxRuntimeMin
}

// parseRating parses a decimal that may use a comma ("7,5").
func parseRating(s string) (float64, bool) {
	s = strings.ReplaceAll(strings.TrimSpace(s), ",", ".")
	if s == "" || len(s) > 20 {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f != f || f < 0 {
		return 0, false
	}
	return f, true
}

func intPtr(v int) *int { return &v }

// splitList splits, cleans, de-duplicates (case-insensitively) and caps a
// list of raw values. Each value may itself hold several entries joined by
// one of seps.
func splitList(raw []string, seps []string, maxLen, maxItems int) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range raw {
		// Clean before splitting, so whitespace variants of a separator
		// ("a\t/\tb") split the same way the cleaned value would.
		parts := []string{cleanLine(r, len(r))}
		for _, sep := range seps {
			var next []string
			for _, p := range parts {
				next = append(next, strings.Split(p, sep)...)
			}
			parts = next
		}
		for _, p := range parts {
			v := cleanLine(p, maxLen)
			k := strings.ToLower(v)
			if v == "" || seen[k] {
				continue
			}
			if len(out) >= maxItems {
				return out
			}
			seen[k] = true
			out = append(out, v)
		}
	}
	return out
}

var (
	reIMDbID    = regexp.MustCompile(`^tt\d{7,10}$`)
	reNumericID = regexp.MustCompile(`^\d{1,12}$`)
	reYouTubeID = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
)

// normID validates an external id for its key and returns it, or "".
func normID(key, v string) string {
	v = strings.TrimSpace(v)
	var ok bool
	switch key {
	case IDIMDb:
		v = strings.ToLower(v)
		ok = reIMDbID.MatchString(v)
	case IDTMDb, IDTVDb:
		v = strings.TrimLeft(v, "0")
		ok = reNumericID.MatchString(v)
	case IDYouTube:
		ok = reYouTubeID.MatchString(v)
	}
	if !ok {
		return ""
	}
	return v
}

func setID(it *Item, key, v string) bool {
	v = normID(key, v)
	if v == "" {
		return false
	}
	if it.IDs == nil {
		it.IDs = map[string]string{}
	}
	if it.IDs[key] == "" {
		it.IDs[key] = v
	}
	return true
}
