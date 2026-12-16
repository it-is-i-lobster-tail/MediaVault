package catalog

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"math"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// Tags holds every value of every tag key, keys folded to lower case. ffprobe
// repeats a key for multi-value ID3v2.4 frames and may join Vorbis comments
// with ';'; NUL-separated values are split here.
type Tags map[string][]string

type probeStream struct {
	CodecType   string
	CodecName   string
	SampleRate  int
	Channels    int
	BitsSample  int
	BitsRaw     int
	BitRate     int
	AttachedPic bool
	Tags        Tags
}

type MusicProbe struct {
	FormatName string
	Duration   string
	BitRate    int
	Tags       Tags
	Streams    []probeStream
}

func readTags(d *jsontext.Decoder, into Tags) error {
	t, e := d.ReadToken()
	if e != nil {
		return e
	}
	if t.Kind() != '{' {
		return errors.New("tags must be an object")
	}
	for d.PeekKind() != '}' {
		tok, e := d.ReadToken()
		if e != nil {
			return e
		}
		k := tok.String()
		v, e := d.ReadValue()
		if e != nil {
			return e
		}
		var s string
		if v.Kind() == '"' {
			if e = json.Unmarshal(v, &s); e != nil {
				return e
			}
		} else if v.Kind() == '0' {
			s = string(v)
		} else {
			continue
		}
		key := strings.ToLower(k)
		if len(into) >= 256 || len(into[key]) >= 64 {
			continue
		}
		for _, part := range strings.Split(s, "\x00") {
			into[key] = append(into[key], part)
		}
	}
	_, e = d.ReadToken()
	return e
}

func atoi(v jsontext.Value) int {
	var s string
	if v.Kind() == '"' {
		_ = json.Unmarshal(v, &s)
	} else if v.Kind() == '0' {
		s = string(v)
	}
	n, e := strconv.Atoi(s)
	if e != nil || n < 0 {
		return 0
	}
	return n
}

// readObject calls member for each name, leaving the value unread.
func readObject(d *jsontext.Decoder, member func(name string) error) error {
	t, e := d.ReadToken()
	if e != nil {
		return e
	}
	if t.Kind() != '{' {
		return errors.New("expected object")
	}
	for d.PeekKind() != '}' {
		tok, e := d.ReadToken()
		if e != nil {
			return e
		}
		if e = member(tok.String()); e != nil {
			return e
		}
	}
	_, e = d.ReadToken()
	return e
}

func skip(d *jsontext.Decoder) error { _, e := d.ReadValue(); return e }

// ParseMusicProbe decodes ffprobe JSON keeping repeated tag keys.
func ParseMusicProbe(b []byte) (MusicProbe, error) {
	var p MusicProbe
	if len(b) > maxProbeBytes {
		return p, errors.New("probe output exceeds limit")
	}
	d := jsontext.NewDecoder(bytes.NewReader(b), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	p.Tags = Tags{}
	e := readObject(d, func(name string) error {
		if d.StackDepth() > 3 {
			return errors.New("probe nesting")
		}
		switch name {
		case "format":
			return readObject(d, func(n string) error {
				switch n {
				case "tags":
					return readTags(d, p.Tags)
				case "format_name", "duration":
					v, e := d.ReadValue()
					if e != nil {
						return e
					}
					var s string
					if v.Kind() == '"' {
						_ = json.Unmarshal(v, &s)
					}
					if n == "duration" {
						p.Duration = s
					} else {
						p.FormatName = s
					}
					return nil
				case "bit_rate":
					v, e := d.ReadValue()
					p.BitRate = atoi(v)
					return e
				}
				return skip(d)
			})
		case "streams":
			t, e := d.ReadToken()
			if e != nil {
				return e
			}
			if t.Kind() != '[' {
				return errors.New("streams must be an array")
			}
			for d.PeekKind() != ']' {
				if len(p.Streams) >= 64 {
					return errors.New("too many streams")
				}
				s := probeStream{Tags: Tags{}}
				if e = readObject(d, func(n string) error {
					switch n {
					case "tags":
						return readTags(d, s.Tags)
					case "disposition":
						return readObject(d, func(k string) error {
							v, e := d.ReadValue()
							if k == "attached_pic" && atoi(v) == 1 {
								s.AttachedPic = true
							}
							return e
						})
					}
					v, e := d.ReadValue()
					if e != nil {
						return e
					}
					var str string
					if v.Kind() == '"' {
						_ = json.Unmarshal(v, &str)
					}
					switch n {
					case "codec_type":
						s.CodecType = str
					case "codec_name":
						s.CodecName = str
					case "sample_rate":
						s.SampleRate = atoi(v)
					case "channels":
						s.Channels = atoi(v)
					case "bits_per_sample":
						s.BitsSample = atoi(v)
					case "bits_per_raw_sample":
						s.BitsRaw = atoi(v)
					case "bit_rate":
						s.BitRate = atoi(v)
					}
					return nil
				}); e != nil {
					return e
				}
				p.Streams = append(p.Streams, s)
			}
			_, e = d.ReadToken()
			return e
		}
		return skip(d)
	})
	if e != nil {
		return MusicProbe{}, e
	}
	if _, e = d.ReadToken(); e != io.EOF {
		return MusicProbe{}, errors.New("trailing probe data")
	}
	return p, nil
}

// first returns the first non-empty normalized value of the first key present.
func (t Tags) first(names ...string) string {
	for _, n := range names {
		for _, v := range t[n] {
			if v = normalizeTag(v); v != "" {
				return v
			}
		}
	}
	return ""
}

// all returns every value of the first key that has one.
func (t Tags) all(names ...string) []string {
	for _, n := range names {
		var out []string
		for _, v := range t[n] {
			if v = normalizeTag(v); v != "" {
				out = append(out, v)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

// SplitMulti splits values on ';' and on ' / ' (spaced, so "AC/DC" stays
// whole), trims, and drops empty and case-insensitively repeated values. It
// never splits on '&', ',' or "feat." because those are part of many names.
func SplitMulti(values []string, max int) []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range values {
		for _, a := range strings.Split(v, ";") {
			for _, b := range strings.Split(a, " / ") {
				b = normalizeTag(b)
				k := strings.ToLower(b)
				if b == "" || seen[k] || len(out) >= max {
					continue
				}
				seen[k] = true
				out = append(out, b)
			}
		}
	}
	return out
}

var leadingNumber = regexp.MustCompile(`^\s*0*([0-9]{1,4})\s*(?:(?:/|of)\s*0*([0-9]{1,4}))?\s*$`)

// NumberPair parses "3", "03", "3/12", "3 of 12"; anything else is 0, 0.
func NumberPair(s string) (n, total int) {
	m := leadingNumber.FindStringSubmatch(strings.ToLower(s))
	if m == nil {
		return 0, 0
	}
	n, _ = strconv.Atoi(m[1])
	if m[2] != "" {
		total, _ = strconv.Atoi(m[2])
	}
	if n > 9999 {
		n = 0
	}
	if total > 9999 || (total != 0 && total < n) {
		total = 0
	}
	return n, total
}

var yearPrefix = regexp.MustCompile(`^([0-9]{4})(?:$|[-/. T])`)

// Year takes a leading four-digit year (1000..9999) from an ISO-like date.
func Year(s string) int {
	m := yearPrefix.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0
	}
	y, _ := strconv.Atoi(m[1])
	if y < 1000 {
		return 0
	}
	return y
}

func parseGain(s string, peak bool) *float64 {
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(strings.ToLower(s)), "db"))
	if s == "" {
		return nil
	}
	v, e := strconv.ParseFloat(s, 64)
	limit := maxReplayGainDB
	if peak {
		limit = maxReplayGainPeak
	}
	if e != nil || math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > limit || (peak && v < 0) {
		return nil
	}
	return &v
}

func mbid(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if uuidPattern.MatchString(s) {
		return s
	}
	return ""
}

func mbids(values []string) []string {
	var out []string
	for _, v := range SplitMulti(values, MaxArtists) {
		if id := mbid(v); id != "" {
			out = append(out, id)
		}
	}
	return out
}

var numericGenre = regexp.MustCompile(`^\(?[0-9]{1,3}\)?$`)

func truthy(s string) bool {
	switch strings.ToLower(s) {
	case "1", "true", "yes":
		return true
	}
	return false
}

// MusicTags fills the tag-derived fields of t from merged container tags.
func MusicTags(t *MusicTrack, tags Tags) {
	t.Title = tags.first("title")
	t.Artists = SplitMulti(tags.all("artists", "artist"), MaxArtists)
	t.ArtistSort = tags.first("artistsort", "artist-sort", "sort_artist", "artist_sort")
	t.AlbumArtist = tags.first("album_artist", "albumartist", "album artist")
	t.AlbumArtistSort = tags.first("albumartistsort", "album_artist-sort", "sort_album_artist", "album_artist_sort")
	t.Album = tags.first("album")
	t.Compilation = truthy(tags.first("compilation", "itunescompilation", "tcmp", "cpil"))
	t.Disc, t.DiscTotal = NumberPair(tags.first("disc", "discnumber", "disk", "disknumber"))
	if _, total := NumberPair(tags.first("disctotal", "totaldiscs", "disc total")); total == 0 {
		if n, _ := NumberPair(tags.first("disctotal", "totaldiscs", "disc total")); n >= t.Disc && n > 0 && t.DiscTotal == 0 {
			t.DiscTotal = n
		}
	}
	t.Number, t.TrackTotal = NumberPair(tags.first("track", "tracknumber"))
	if n, _ := NumberPair(tags.first("tracktotal", "totaltracks", "track total")); n >= t.Number && n > 0 && t.TrackTotal == 0 {
		t.TrackTotal = n
	}
	// The release date: the first date tag holding a year, then the
	// original release date when no release date is tagged.
	t.Date, t.Year = "", 0
	for _, n := range []string{"date", "year", "tdrc", "tyer", "releasedate", "release_date", "originaldate", "originalyear", "original_year", "tdor", "tory"} {
		if v := tags.first(n); Year(v) > 0 {
			if len(v) > 64 {
				v = strings.ToValidUTF8(v[:64], "")
			}
			t.Date, t.Year = v, Year(v)
			break
		}
	}
	for _, n := range []string{"originaldate", "originalyear", "original_year", "tdor", "tory"} {
		if y := Year(tags.first(n)); y > 0 {
			t.OriginalYear = y
			break
		}
	}
	t.Genres = nil
	for _, g := range SplitMulti(tags.all("genre"), MaxGenres) {
		if !numericGenre.MatchString(g) {
			t.Genres = append(t.Genres, g)
		}
	}
	rg := ReplayGain{
		TrackGain: parseGain(tags.first("replaygain_track_gain"), false),
		TrackPeak: parseGain(tags.first("replaygain_track_peak"), true),
		AlbumGain: parseGain(tags.first("replaygain_album_gain"), false),
		AlbumPeak: parseGain(tags.first("replaygain_album_peak"), true),
	}
	t.ReplayGain = nil
	if rg != (ReplayGain{}) {
		t.ReplayGain = &rg
	}
	mb := MusicBrainzIDs{
		Recording:    mbid(tags.first("musicbrainz_trackid", "musicbrainz track id", "musicbrainz_recordingid", "musicbrainz recording id")),
		Track:        mbid(tags.first("musicbrainz_releasetrackid", "musicbrainz release track id")),
		Release:      mbid(tags.first("musicbrainz_albumid", "musicbrainz album id")),
		ReleaseGroup: mbid(tags.first("musicbrainz_releasegroupid", "musicbrainz release group id")),
		Artists:      mbids(tags.all("musicbrainz_artistid", "musicbrainz artist id")),
		AlbumArtists: mbids(tags.all("musicbrainz_albumartistid", "musicbrainz album artist id")),
	}
	t.MusicBrainz = nil
	if mb.Recording != "" || mb.Track != "" || mb.Release != "" || mb.ReleaseGroup != "" || len(mb.Artists) > 0 || len(mb.AlbumArtists) > 0 {
		t.MusicBrainz = &mb
	}
}

var titleNumber = regexp.MustCompile(`^0*([0-9]{1,3})(?:\s*[-._]\s*|\s+)(.+)$`)

// FolderFallback fills missing title, number, artist, album and disc from an
// "Artist/Album/[Disc N/]NN Title.ext" layout and records which fields it set.
func FolderFallback(t *MusicTrack) {
	dir := path.Dir(t.Path)
	base := strings.TrimSuffix(path.Base(t.Path), path.Ext(t.Path))
	disc := 0
	if hit := discFolder.FindStringSubmatch(path.Base(dir)); len(hit) == 3 && dir != "." {
		disc = sequenceNumber(hit[2])
		dir = path.Dir(dir)
	}
	parts := []string{}
	if dir != "." {
		parts = strings.Split(dir, "/")
	}
	mark := func(f string) { t.Fallback = append(t.Fallback, f) }
	m := titleNumber.FindStringSubmatch(base)
	if t.Number == 0 && m != nil {
		t.Number, _ = strconv.Atoi(m[1])
		mark("number")
	}
	if t.Title == "" {
		t.Title = normalizeTag(base)
		if m != nil {
			t.Title = normalizeTag(m[2])
		}
		if t.Title == "" {
			t.Title = "Untitled"
		}
		mark("title")
	}
	if t.Disc == 0 {
		t.Disc = 1
		if disc > 0 {
			t.Disc = disc
			mark("disc")
		}
	}
	if t.Album == "" && len(parts) >= 1 {
		t.Album = normalizeTag(parts[len(parts)-1])
		mark("album")
	}
	if len(t.Artists) == 0 {
		a := ""
		if len(parts) >= 2 {
			a = normalizeTag(parts[len(parts)-2])
		}
		if a == "" {
			a = t.AlbumArtist
		}
		if a == "" {
			a = "Unknown Artist"
		}
		t.Artists = []string{a}
		mark("artist")
	}
}
