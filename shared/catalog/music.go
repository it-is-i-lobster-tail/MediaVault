package catalog

import (
	"errors"
	"math"
	"regexp"
)

// Music manifests carry one flat record per accepted audio file. Grouping into
// albums and artists, identity matching and change tracking belong to the
// importer; the scanner only reports what the file and its folder say.
const (
	MaxArtists        = 32
	MaxGenres         = 16
	MaxArtworkBytes   = 16 << 20
	MaxSampleRate     = 768000
	MaxChannels       = 32
	maxMusicArtwork   = MaxMusicEntries
	maxReplayGainDB   = 64.0
	maxReplayGainPeak = 10.0
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// MusicCodecs are the accepted audio codecs of music roots.
var MusicCodecs = map[string]bool{"flac": true, "mp3": true, "aac": true, "alac": true, "vorbis": true, "opus": true, "pcm": true}

// MusicContainers map to their response media type.
var MusicContainers = map[string]string{"flac": "audio/flac", "mp3": "audio/mpeg", "m4a": "audio/mp4", "ogg": "audio/ogg", "wav": "audio/wav"}

type MusicTrack struct {
	Path        string `json:"path"`
	Digest      string `json:"digest"`
	Size        int64  `json:"size"`
	MTimeNS     int64  `json:"mtime_ns"`
	DurationMS  int64  `json:"duration_ms"`
	Codec       string `json:"codec"`
	Container   string `json:"container"`
	BitrateKbps int    `json:"bitrate_kbps"`
	SampleRate  int    `json:"sample_rate_hz"`
	BitDepth    int    `json:"bit_depth"`
	Channels    int    `json:"channels"`
	Lossless    bool   `json:"lossless"`

	Title           string          `json:"title"`
	Artists         []string        `json:"artists"`
	ArtistSort      string          `json:"artist_sort,omitempty"`
	AlbumArtist     string          `json:"album_artist,omitempty"`
	AlbumArtistSort string          `json:"album_artist_sort,omitempty"`
	Album           string          `json:"album,omitempty"`
	Compilation     bool            `json:"compilation,omitempty"`
	Disc            int             `json:"disc"`
	DiscTotal       int             `json:"disc_total,omitempty"`
	Number          int             `json:"number,omitempty"`
	TrackTotal      int             `json:"track_total,omitempty"`
	Year            int             `json:"year,omitempty"`
	Date            string          `json:"date,omitempty"`
	OriginalYear    int             `json:"original_year,omitempty"`
	Genres          []string        `json:"genres,omitempty"`
	ReplayGain      *ReplayGain     `json:"replaygain,omitempty"`
	MusicBrainz     *MusicBrainzIDs `json:"musicbrainz,omitempty"`
	Artwork         string          `json:"artwork,omitempty"`
	Picture         bool            `json:"picture,omitempty"`
	Fallback        []string        `json:"fallback,omitempty"`
}

type ReplayGain struct {
	TrackGain *float64 `json:"track_gain_db,omitempty"`
	TrackPeak *float64 `json:"track_peak,omitempty"`
	AlbumGain *float64 `json:"album_gain_db,omitempty"`
	AlbumPeak *float64 `json:"album_peak,omitempty"`
}

type MusicBrainzIDs struct {
	Recording    string   `json:"recording,omitempty"`
	Track        string   `json:"track,omitempty"`
	Release      string   `json:"release,omitempty"`
	ReleaseGroup string   `json:"release_group,omitempty"`
	Artists      []string `json:"artists,omitempty"`
	AlbumArtists []string `json:"album_artists,omitempty"`
}

// Artwork is one distinct picture: Hash is the SHA-256 of the image bytes.
// Embedded pictures name the audio file holding them (Digest is that file's
// digest); folder pictures name the image file (Digest equals Hash).
type Artwork struct {
	Hash     string `json:"hash"`
	Path     string `json:"path"`
	Embedded bool   `json:"embedded"`
	Digest   string `json:"digest"`
	Size     int64  `json:"size"`
	MTimeNS  int64  `json:"mtime_ns"`
}

// ManifestFile names a scan root's manifest in the exchange directory: the
// library's primary root keeps LIBRARY.json, an additional root of another
// media kind publishes LIBRARY.KIND.json.
func ManifestFile(library, kind string, primary bool) string {
	if primary || kind == "" {
		return library + ".json"
	}
	return library + "." + kind + ".json"
}

func validGain(v *float64, limit float64, nonNegative bool) bool {
	return v == nil || (!math.IsNaN(*v) && !math.IsInf(*v, 0) && math.Abs(*v) <= limit && (!nonNegative || *v >= 0))
}

func validMusic(m Manifest, add func(string) bool, tag func(string) bool) error {
	if len(m.Books) != 0 {
		return errors.New("music manifest with books")
	}
	art := map[string]Artwork{}
	trackPath := map[string]string{}
	for _, t := range m.Tracks {
		trackPath[t.Path] = t.Digest
	}
	if len(m.Artwork) > maxMusicArtwork {
		return errors.New("too much artwork")
	}
	for _, a := range m.Artwork {
		if _, dup := art[a.Hash]; dup || !sha256Hex.MatchString(a.Hash) || !sha256Hex.MatchString(a.Digest) || !ValidPath(a.Path) || a.Size <= 0 {
			return errors.New("invalid artwork")
		}
		if a.Embedded {
			if d, ok := trackPath[a.Path]; !ok || d != a.Digest {
				return errors.New("embedded artwork without its track")
			}
		} else if a.Digest != a.Hash || a.Size > MaxArtworkBytes {
			return errors.New("invalid folder artwork")
		}
		art[a.Hash] = a
	}
	strs := func(v []string, max int) bool {
		if len(v) > max {
			return false
		}
		for _, s := range v {
			if s == "" || !tag(s) {
				return false
			}
		}
		return true
	}
	ids := func(v ...string) bool {
		for _, s := range v {
			if s != "" && !uuidPattern.MatchString(s) {
				return false
			}
		}
		return true
	}
	for _, t := range m.Tracks {
		if !add(t.Path) || !sha256Hex.MatchString(t.Digest) || !MusicCodecs[t.Codec] || MusicContainers[t.Container] == "" || t.Size <= 0 ||
			t.DurationMS <= 0 || t.DurationMS > MaxDurationMS || t.BitrateKbps < 0 || t.BitrateKbps > 100000 || t.SampleRate < 0 || t.SampleRate > MaxSampleRate ||
			t.BitDepth < 0 || t.BitDepth > 64 || t.Channels < 1 || t.Channels > MaxChannels {
			return errors.New("invalid music track")
		}
		if t.Title == "" || !tag(t.Title) || len(t.Artists) == 0 || !strs(t.Artists, MaxArtists) || !strs(t.Genres, MaxGenres) || !strs(t.Fallback, 8) ||
			!tag(t.AlbumArtist) || !tag(t.Album) || !tag(t.ArtistSort) || !tag(t.AlbumArtistSort) || len(t.Date) > 64 {
			return errors.New("invalid music tags")
		}
		if t.Disc < 1 || t.Disc > 9999 || t.DiscTotal < 0 || t.DiscTotal > 9999 || t.Number < 0 || t.Number > 9999 || t.TrackTotal < 0 || t.TrackTotal > 9999 ||
			t.Year < 0 || t.Year > 9999 || t.OriginalYear < 0 || t.OriginalYear > 9999 {
			return errors.New("invalid music numbering")
		}
		if g := t.ReplayGain; g != nil && !(validGain(g.TrackGain, maxReplayGainDB, false) && validGain(g.AlbumGain, maxReplayGainDB, false) &&
			validGain(g.TrackPeak, maxReplayGainPeak, true) && validGain(g.AlbumPeak, maxReplayGainPeak, true)) {
			return errors.New("invalid replaygain")
		}
		if b := t.MusicBrainz; b != nil && !(ids(b.Recording, b.Track, b.Release, b.ReleaseGroup) && ids(b.Artists...) && ids(b.AlbumArtists...) && len(b.Artists) <= MaxArtists && len(b.AlbumArtists) <= MaxArtists) {
			return errors.New("invalid musicbrainz identifiers")
		}
		if t.Artwork != "" {
			if _, ok := art[t.Artwork]; !ok {
				return errors.New("track artwork not listed")
			}
		}
	}
	return nil
}
