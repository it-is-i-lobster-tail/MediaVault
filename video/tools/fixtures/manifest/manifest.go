// Package manifest defines the description of the generated fixture library
// (manifest.json) and loads it. It says what the generator wrote and what a
// correct scan of that library should conclude, so scan, naming, metadata and
// end-to-end tests can assert against one source of truth.
//
// Conventions: every path is relative to the fixture output directory, uses
// forward slashes, and starts with the library root name ("movies/...",
// "shows/...", "youtube/..."). Clips that are not part of a library live under
// "codecs/" and appear only in Manifest.Files. Dates are "YYYY-MM-DD".
// Subtitle languages of external files are the tag as written in the file name
// ("en", "pt-BR"); languages of embedded streams are ISO 639-2 ("eng", "jpn").
package manifest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
)

// SchemaVersion is the manifest schema version.
const SchemaVersion = 1

// Library kinds.
const (
	KindMovies  = "movies"
	KindShows   = "shows"
	KindYouTube = "youtube"
)

// Artwork kinds.
const (
	ArtPoster        = "poster"
	ArtFanart        = "fanart"
	ArtThumb         = "thumb"
	ArtSeasonPoster  = "season_poster"
	ArtChannelPoster = "channel_poster"
)

// Extra kinds.
const (
	ExtraTrailer         = "trailer"
	ExtraBehindTheScenes = "behind_the_scenes"
	ExtraGeneric         = "extra"
)

// HDR kinds for VideoStream.HDR ("" is SDR).
const (
	HDR10       = "hdr10"
	HLG         = "hlg"
	DolbyVision = "dolby_vision"
)

// Numbering styles for Series.Numbering.
const (
	NumberingSxxExx   = "sxxexx"   // S01E02 in the file name
	NumberingNxN      = "nxn"      // 1x02
	NumberingDate     = "date"     // 2023-01-15
	NumberingAbsolute = "absolute" // anime style, one running number
)

// Manifest is the root of manifest.json.
type Manifest struct {
	Version   int    `json:"version"`
	Generator string `json:"generator"`
	FFmpeg    string `json:"ffmpeg"`
	// Partial is true when some planned files do not exist (a -only run into
	// an empty directory); library entities still describe the complete
	// library but Files and Images list only what exists.
	Partial   bool      `json:"partial,omitempty"`
	Only      string    `json:"only,omitempty"`
	Libraries []Library `json:"libraries"`
	// Files holds the encoded facts of every generated media file.
	Files []MediaFile `json:"files"`
	// Images lists generated image files.
	Images []Image `json:"images"`
	// Ignored are paths a scan must silently ignore.
	Ignored []Note `json:"ignored"`
	// Problems are paths a scan must report as problems.
	Problems []Note `json:"problems"`
	// Skipped are clips not generated on this machine, with the reason.
	Skipped []Skipped `json:"skipped"`
}

// Library is one library root under the output directory.
type Library struct {
	Name     string    `json:"name"`
	Kind     string    `json:"kind"`
	Path     string    `json:"path"`
	Movies   []Movie   `json:"movies,omitempty"`
	Series   []Series  `json:"series,omitempty"`
	Channels []Channel `json:"channels,omitempty"`
}

// Version is one playable version of a movie or episode. More than one path
// means the version is split into parts, in order.
type Version struct {
	Label   string   `json:"label,omitempty"`
	Edition string   `json:"edition,omitempty"`
	Paths   []string `json:"paths"`
}

// ExternalSub is a subtitle file next to a media file.
type ExternalSub struct {
	Path     string `json:"path"`
	Language string `json:"language"`
	Forced   bool   `json:"forced,omitempty"`
	SDH      bool   `json:"sdh,omitempty"`
	Format   string `json:"format"`
}

// Artwork is a local image file attached to an item.
type Artwork struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

// Extra is a trailer, featurette or similar attached to a movie.
type Extra struct {
	Path  string `json:"path"`
	Kind  string `json:"kind"`
	Title string `json:"title,omitempty"`
}

// Actor is a cast entry in an NFO.
type Actor struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

// MovieNFO holds the values a full Kodi movie NFO carries.
type MovieNFO struct {
	Plot       string   `json:"plot"`
	Tagline    string   `json:"tagline"`
	Genres     []string `json:"genres"`
	Studio     string   `json:"studio"`
	Director   string   `json:"director"`
	MPAA       string   `json:"mpaa"`
	Rating     float64  `json:"rating"`
	RuntimeMin int      `json:"runtime_min"`
	Actors     []Actor  `json:"actors"`
}

// Movie is one expected movie item.
type Movie struct {
	Title         string `json:"title"`
	OriginalTitle string `json:"original_title,omitempty"`
	Year          int    `json:"year"`
	// Dir is the movie folder; empty for a loose file in the library root.
	Dir string            `json:"dir,omitempty"`
	IDs map[string]string `json:"ids,omitempty"`
	NFO string            `json:"nfo,omitempty"`
	// NFOKind is "full" (Kodi XML) or "url" (a bare URL).
	NFOKind   string        `json:"nfo_kind,omitempty"`
	NFOData   *MovieNFO     `json:"nfo_data,omitempty"`
	Versions  []Version     `json:"versions"`
	Extras    []Extra       `json:"extras,omitempty"`
	Subtitles []ExternalSub `json:"subtitles,omitempty"`
	Artwork   []Artwork     `json:"artwork,omitempty"`
}

// ShowNFO holds the values tvshow.nfo carries.
type ShowNFO struct {
	Plot      string   `json:"plot"`
	Genres    []string `json:"genres"`
	Studio    string   `json:"studio"`
	Premiered string   `json:"premiered"`
	Status    string   `json:"status"`
}

// Season is a season folder. Number 0 is Specials.
type Season struct {
	Number  int       `json:"number"`
	Dir     string    `json:"dir,omitempty"`
	Artwork []Artwork `json:"artwork,omitempty"`
}

// Episode is one expected episode. A multi-episode file is one Episode with
// several Numbers. Date-based episodes have no Numbers and an AirDate; anime
// style ones carry Absolute.
type Episode struct {
	Season   int    `json:"season"`
	Numbers  []int  `json:"numbers,omitempty"`
	Absolute int    `json:"absolute,omitempty"`
	Title    string `json:"title,omitempty"`
	// Titles are per-number titles when the NFO has several episodedetails.
	Titles   []string  `json:"titles,omitempty"`
	AirDate  string    `json:"air_date,omitempty"`
	Versions []Version `json:"versions"`
	NFO      string    `json:"nfo,omitempty"`
	Thumb    string    `json:"thumb,omitempty"`
}

// Series is one expected series.
type Series struct {
	Title     string            `json:"title"`
	Year      int               `json:"year,omitempty"`
	Dir       string            `json:"dir"`
	IDs       map[string]string `json:"ids,omitempty"`
	Numbering string            `json:"numbering"`
	NFO       string            `json:"nfo,omitempty"`
	NFOData   *ShowNFO          `json:"nfo_data,omitempty"`
	Artwork   []Artwork         `json:"artwork,omitempty"`
	Seasons   []Season          `json:"seasons,omitempty"`
	Episodes  []Episode         `json:"episodes"`
}

// Video is one expected YouTube video.
type Video struct {
	Title      string        `json:"title"`
	UploadDate string        `json:"upload_date"`
	VideoID    string        `json:"video_id"`
	Path       string        `json:"path"`
	InfoJSON   string        `json:"info_json,omitempty"`
	Thumb      string        `json:"thumb,omitempty"`
	Subtitles  []ExternalSub `json:"subtitles,omitempty"`
}

// Channel is one expected YouTube channel folder. ChannelID is empty when the
// folder name carries no id.
type Channel struct {
	Name      string    `json:"name"`
	ChannelID string    `json:"channel_id,omitempty"`
	Dir       string    `json:"dir"`
	InfoJSON  string    `json:"info_json,omitempty"`
	Artwork   []Artwork `json:"artwork,omitempty"`
	Videos    []Video   `json:"videos"`
}

// VideoStream is the encoded video facts of a file, using ffprobe's names.
type VideoStream struct {
	Codec          string `json:"codec"`
	BitDepth       int    `json:"bit_depth"`
	HDR            string `json:"hdr,omitempty"`
	Width          int    `json:"width"`
	Height         int    `json:"height"`
	ColorSpace     string `json:"color_space,omitempty"`
	ColorPrimaries string `json:"color_primaries,omitempty"`
	ColorTransfer  string `json:"color_transfer,omitempty"`
}

// AudioStream is one audio track.
type AudioStream struct {
	Codec      string `json:"codec"`
	Channels   int    `json:"channels"`
	Language   string `json:"language,omitempty"`
	Title      string `json:"title,omitempty"`
	Default    bool   `json:"default,omitempty"`
	Commentary bool   `json:"commentary,omitempty"`
}

// SubStream is one embedded subtitle track.
type SubStream struct {
	Codec    string `json:"codec"`
	Language string `json:"language,omitempty"`
	Title    string `json:"title,omitempty"`
	Forced   bool   `json:"forced,omitempty"`
	Default  bool   `json:"default,omitempty"`
	SDH      bool   `json:"sdh,omitempty"`
}

// Chapter is a chapter mark.
type Chapter struct {
	Title   string `json:"title"`
	StartMS int64  `json:"start_ms"`
}

// MediaFile holds the encoded facts of one generated media file.
type MediaFile struct {
	Path string `json:"path"`
	// Container is "mp4", "mkv", "webm", "avi" or "ts".
	Container  string        `json:"container"`
	DurationMS int64         `json:"duration_ms"`
	Video      VideoStream   `json:"video"`
	Audio      []AudioStream `json:"audio,omitempty"`
	Subtitles  []SubStream   `json:"subtitles,omitempty"`
	Chapters   []Chapter     `json:"chapters,omitempty"`
	// Cover is "attached_pic" (MP4), "attachment" (MKV) or empty.
	Cover string `json:"cover,omitempty"`
	// Tags are container-level tags written by the generator.
	Tags map[string]string `json:"tags,omitempty"`
	// Faststart is set for MP4 files: whether moov precedes mdat.
	Faststart *bool `json:"faststart,omitempty"`
}

// Image is a generated image file.
type Image struct {
	Path   string `json:"path"`
	Format string `json:"format"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// Note attaches a short reason to a path. Code is a stable key: for Problems
// one of corrupt, empty, truncated, unparsed_episode.
type Note struct {
	Path string `json:"path"`
	Code string `json:"code,omitempty"`
	Why  string `json:"why"`
}

// Skipped records a clip that could not be generated on this machine.
type Skipped struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Load reads and decodes a manifest file. Unknown fields are an error so the
// generator and its readers cannot drift apart.
func Load(path string) (*Manifest, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("manifest: read: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("manifest: decode %s: %w", path, err)
	}
	if m.Version != SchemaVersion {
		return nil, fmt.Errorf("manifest: %s has version %d, want %d", path, m.Version, SchemaVersion)
	}
	return &m, nil
}

// Library returns the library with the given name, or nil.
func (m *Manifest) Library(name string) *Library {
	for i := range m.Libraries {
		if m.Libraries[i].Name == name {
			return &m.Libraries[i]
		}
	}
	return nil
}

// File returns the media file facts for a path, or nil.
func (m *Manifest) File(path string) *MediaFile {
	for i := range m.Files {
		if m.Files[i].Path == path {
			return &m.Files[i]
		}
	}
	return nil
}
