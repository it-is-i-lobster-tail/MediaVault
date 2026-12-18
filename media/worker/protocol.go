// Package worker defines the protocol between MediaVault and the media worker
// (mediavault-media) and the HTTP client MediaVault uses to call it.
//
// The worker is the only process that opens untrusted media. Requests name a
// file by a configured root name and a relative path, never by an absolute
// path. This package is imported by both sides and depends on nothing in
// MediaVault.
package worker

// API paths served by the worker.
const (
	PathProbe  = "/v1/probe"
	PathImage  = "/v1/image"
	PathHealth = "/healthz"
)

// Limits shared by the client and the server so both validate the same way.
const (
	MaxImageWidths = 4
	MinImageWidth  = 16
	MaxImageWidth  = 3840
	// MaxTags is the most container tags a ProbeResult carries.
	MaxTags = 64
	// MaxTagValueLen caps each tag value in bytes.
	MaxTagValueLen = 1024
)

// ProbeRequest asks the worker to describe a media file.
type ProbeRequest struct {
	// Root is the name of a configured media root.
	Root string `json:"root"`
	// Path is relative to the root, slash-separated.
	Path string `json:"path"`
}

// ProbeResult describes a media file's container and streams.
type ProbeResult struct {
	// Container is a short normalised name: mp4, mov, mkv, webm, avi, ts,
	// mpeg, flv, asf, ogg, ...
	Container      string `json:"container"`
	FormatLongName string `json:"format_long_name"`
	DurationMS     int64  `json:"duration_ms"`
	Size           int64  `json:"size"`
	BitRate        int64  `json:"bit_rate"`

	Video     []VideoStream    `json:"video"`
	Audio     []AudioStream    `json:"audio"`
	Subtitles []SubtitleStream `json:"subtitles"`
	Chapters  []Chapter        `json:"chapters"`

	// Tags are container-level tags with lower-cased keys, values capped at
	// MaxTagValueLen bytes, at most MaxTags entries.
	Tags map[string]string `json:"tags"`

	// HasCover reports an embedded cover (attached picture or cover
	// attachment), retrievable with an image request of source "embedded".
	HasCover bool `json:"has_cover"`

	// FastStart reports for mp4/mov whether the moov atom precedes the media
	// data. Nil when unknown or not applicable.
	FastStart *bool `json:"fast_start,omitempty"`
}

// HDR formats reported in VideoStream.HDR.
const (
	HDRNone        = "sdr"
	HDR10          = "hdr10"
	HDR10Plus      = "hdr10plus"
	HDRHLG         = "hlg"
	HDRDolbyVision = "dolby_vision"
)

// VideoStream describes one video stream. Attached pictures (cover art) are
// not listed; see ProbeResult.HasCover.
type VideoStream struct {
	Index         int     `json:"index"`
	Codec         string  `json:"codec"`
	Profile       string  `json:"profile"`
	Level         int     `json:"level"`
	Width         int     `json:"width"`
	Height        int     `json:"height"`
	DisplayAspect string  `json:"display_aspect"`
	FrameRate     float64 `json:"frame_rate"`
	Interlaced    bool    `json:"interlaced"`
	BitDepth      int     `json:"bit_depth"`
	PixFmt        string  `json:"pix_fmt"`

	ColorPrimaries string `json:"color_primaries"`
	ColorTransfer  string `json:"color_transfer"`
	ColorSpace     string `json:"color_space"`
	// HDR is one of the HDR* constants.
	HDR string `json:"hdr"`
	// Dolby Vision configuration; zero when not Dolby Vision.
	DVProfile    int `json:"dv_profile"`
	DVLevel      int `json:"dv_level"`
	DVBLCompatID int `json:"dv_bl_compat_id"`

	// Rotation is the display rotation in degrees (0, 90, 180, 270) from
	// the display matrix; Width and Height are the stored dimensions.
	Rotation int `json:"rotation"`

	BitRate  int64  `json:"bit_rate"`
	Default  bool   `json:"default"`
	Title    string `json:"title"`
	Language string `json:"language"`
	// CodecTag is the container's codec tag (hvc1, hev1, dvh1, avc1, ...),
	// empty when the container has none.
	CodecTag string `json:"codec_tag"`

	// StartMS and DurationMS place the stream on the file's timeline (the
	// file's start is 0, as in the HLS contract). StartMS is nil and
	// DurationMS 0 when ffprobe does not know them, and in probes stored
	// before these fields existed. For Matroska the duration comes from
	// the stream's DURATION tag, read as the stream's end.
	StartMS    *int64 `json:"start_ms,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`

	// BFrames reports frame reordering (ffprobe's has_b_frames above 0);
	// nil when ffprobe did not say, and in probes stored before it.
	BFrames *bool `json:"b_frames,omitempty"`

	// HEVC is an HEVC stream's profile, tier and level as a copy's hvcC
	// carries them, read from the stream's configuration (the
	// container's hvcC, else its VPS and SPS); nil for other codecs, when
	// the configuration could not be read, and in probes stored before
	// it existed (migration 0007 has the next scan probe those again).
	HEVC *HEVCConfig `json:"hevc,omitempty"`
}

// AudioStream describes one audio stream.
type AudioStream struct {
	Index         int    `json:"index"`
	Codec         string `json:"codec"`
	Profile       string `json:"profile"`
	Channels      int    `json:"channels"`
	ChannelLayout string `json:"channel_layout"`
	SampleRate    int    `json:"sample_rate"`
	BitRate       int64  `json:"bit_rate"`
	Language      string `json:"language"`
	Title         string `json:"title"`
	Default       bool   `json:"default"`
	Forced        bool   `json:"forced"`
	// Atmos is a best-effort guess from the codec profile.
	Atmos bool `json:"atmos"`

	// StartMS and DurationMS place the stream on the file's timeline (the
	// file's start is 0, as in the HLS contract). StartMS is nil and
	// DurationMS 0 when ffprobe does not know them, and in probes stored
	// before these fields existed. For Matroska the duration comes from
	// the stream's DURATION tag, read as the stream's end.
	StartMS    *int64 `json:"start_ms,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
}

// SubtitleStream describes one embedded subtitle stream.
type SubtitleStream struct {
	Index int    `json:"index"`
	Codec string `json:"codec"`
	// Text is true for text formats (subrip, ass, webvtt, mov_text, ...),
	// false for bitmap formats (PGS, VobSub, DVB).
	Text     bool   `json:"text"`
	Language string `json:"language"`
	Title    string `json:"title"`
	Default  bool   `json:"default"`
	Forced   bool   `json:"forced"`
	SDH      bool   `json:"sdh"`

	// StartMS and DurationMS place the stream on the file's timeline (the
	// file's start is 0, as in the HLS contract). StartMS is nil and
	// DurationMS 0 when ffprobe does not know them, and in probes stored
	// before these fields existed. For Matroska the duration comes from
	// the stream's DURATION tag, read as the stream's end.
	StartMS    *int64 `json:"start_ms,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
}

// Chapter is one chapter marker.
type Chapter struct {
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Title   string `json:"title"`
}

// Image sources for ImageRequest.Source.
const (
	// SourceFile: Path is an image file (jpg, png, webp, gif, bmp, tiff).
	SourceFile = "file"
	// SourceEmbedded: the cover art embedded in the media file at Path.
	SourceEmbedded = "embedded"
	// SourceFrame: a video frame of the media file at Path.
	SourceFrame = "frame"
)

// ImageRequest asks the worker for JPEG renditions of an image.
type ImageRequest struct {
	Root   string `json:"root"`
	Path   string `json:"path"`
	Source string `json:"source"`
	// FrameAtMS is the frame position for SourceFrame; 0 lets the worker
	// pick (about 10% in). Clamped to the duration.
	FrameAtMS int64 `json:"frame_at_ms"`
	// Widths holds 1..MaxImageWidths target widths, each within
	// MinImageWidth..MaxImageWidth. An odd width is rounded down to even
	// (yuvj420p needs even dimensions), never below MinImageWidth. Images
	// are never upscaled: a width above the source's display width becomes
	// that width rounded down to even (at least 2), so a tiny source can
	// yield a rendition narrower than MinImageWidth. The height follows
	// from the source's display aspect ratio (after sample aspect ratio
	// and rotation), rounded to the nearest even number, at least 2. Each
	// Image reports its true dimensions.
	Widths []int `json:"widths"`
}

// ImageResult carries one JPEG per requested width, in request order.
type ImageResult struct {
	// SourceWidth and SourceHeight are the display dimensions of the source
	// picture (after sample aspect ratio and rotation).
	SourceWidth  int     `json:"source_width"`
	SourceHeight int     `json:"source_height"`
	Images       []Image `json:"images"`
}

// Image is one JPEG rendition. JPEG is base64 in JSON.
type Image struct {
	Width  int    `json:"width"`
	Height int    `json:"height"`
	JPEG   []byte `json:"jpeg"`
}

// HealthInfo is the body of GET /healthz.
type HealthInfo struct {
	FFmpegVersion  string   `json:"ffmpeg_version"`
	FFprobeVersion string   `json:"ffprobe_version"`
	Roots          []string `json:"roots"`
	// Video says which hardware encoder the worker offers right now.
	Video HealthVideo `json:"video"`
	// Downloads describes the worker's encoding of download grants; nil
	// from a worker that does not encode them (one from before they
	// existed, or whose ffmpeg lacks libx265).
	Downloads *HealthDownloads `json:"downloads,omitempty"`
	// Scratch is the worker's scratch space.
	Scratch HealthScratch `json:"scratch"`
}

// HealthScratch is the worker's scratch space, which holds plaintext media
// and so belongs in memory.
type HealthScratch struct {
	// TotalBytes caps the segments all HLS jobs keep there.
	TotalBytes int64 `json:"total_bytes"`
	// Tmpfs is false only on a worker started with the override for a
	// scratch on a disk.
	Tmpfs bool `json:"tmpfs"`
}

// HealthDownloads is the worker's download encoding: its settings, which
// MediaVault copies into a grant's plan when it creates the grant (so a
// grant's every run encodes alike, whatever the worker is later configured
// with), and its state, which admin status shows.
type HealthDownloads struct {
	// Preset is the x265 preset (HLSVideo.Preset).
	Preset string `json:"preset"`
	// CRF and MaxRate are each encoded level's constant rate factor and
	// bit-rate ceiling (bits per second), keyed by level name (high,
	// medium, low).
	CRF     map[string]int `json:"crf"`
	MaxRate map[string]int `json:"max_rate"`
	// RunningEncodes and MaxEncodes are the download encodes running and
	// the pool's size; CacheBytes and CacheMaxBytes the encoded segments
	// held and the cache's limit (0: encode only while a device fetches).
	RunningEncodes int   `json:"running_encodes"`
	MaxEncodes     int   `json:"max_encodes"`
	CacheBytes     int64 `json:"cache_bytes"`
	CacheMaxBytes  int64 `json:"cache_max_bytes"`
}

// HealthVideo is the worker's hardware transcoding state. MediaVault reads
// it when it plans a transcode, to choose the play session's encoder.
type HealthVideo struct {
	// HWEncoder is the hardware encoder the worker offers right now
	// (HLSEncoderNVENC, HLSEncoderVAAPI or HLSEncoderVideoToolbox), or
	// empty while it offers none. A worker has at most one.
	HWEncoder string `json:"hw_encoder,omitempty"`
	// HWSlots is the size of the GPU transcode pool (0 while HWEncoder is
	// empty): MediaVault pins no more live play sessions to the hardware
	// encoder than this.
	HWSlots int `json:"hw_slots"`
	// HWFreeSlots is the number of GPU transcode slots not in use.
	HWFreeSlots int `json:"hw_free_slots"`
	// NVENC, NVENCSlots and NVENCFreeSlots repeat the three fields above
	// while the encoder is NVENC (and are false and 0 otherwise), for a
	// MediaVault from before other vendors existed, which reads only these
	// during a rolling upgrade.
	NVENC          bool `json:"nvenc"`
	NVENCSlots     int  `json:"nvenc_slots"`
	NVENCFreeSlots int  `json:"nvenc_free_slots"`
}

// Hardware reports the hardware encoder h offers and its pool's size,
// reading the NVENC fields of a worker from before HWEncoder existed.
func (h HealthVideo) Hardware() (encoder string, slots int) {
	switch {
	case h.HWEncoder != "":
		return h.HWEncoder, h.HWSlots
	case h.NVENC:
		return HLSEncoderNVENC, h.NVENCSlots
	}
	return "", 0
}
