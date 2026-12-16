// Package playback owns play sessions: the direct-play / HLS decision, the
// HLS segment plan and playlists, signed media URLs, progress reporting and
// the bridge to the media worker's keyframe, subtitle and HLS jobs.
//
// It depends on library (items, media files, user data), auth (only the
// Principal type), worker (protocol types) and db. It never imports the API
// or events packages: the wiring layer subscribes to the Service's hooks.
package playback

import (
	"fmt"
	"slices"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Playback modes.
const (
	ModeDirect = "direct"
	ModeHLS    = "hls"
)

// Values of Options.Prefer.
const (
	PreferAuto   = "auto"
	PreferDirect = "direct"
	PreferHLS    = "hls"
)

// Audio deliveries in HLS mode (direct play always copies).
const (
	DeliveryCopy = "copy"
	DeliveryFLAC = "flac"
	DeliveryEAC3 = "eac3"
	DeliveryAAC  = "aac"
)

// Limits on client capabilities, so the stored JSON stays small.
const (
	maxCapsListLen = 32
	maxCapsNameLen = 32
)

// Capabilities describe what a client can play. Codec and container names
// are ffprobe's (h264, hevc, av1, vp9; aac, ac3, eac3, alac, flac, mp3,
// opus...), lower case.
type Capabilities struct {
	VideoCodecs []string `json:"video_codecs"`
	// HDR lists accepted dynamic ranges: sdr, hdr10, hdr10plus, hlg,
	// dolby_vision. SDR is always accepted.
	HDR       []string `json:"hdr"`
	MaxWidth  int      `json:"max_width"`  // 0 = no limit
	MaxHeight int      `json:"max_height"` // 0 = no limit
	// MaxVideoBitRate in bits per second; 0 = no limit.
	MaxVideoBitRate int64    `json:"max_video_bit_rate"`
	AudioCodecs     []string `json:"audio_codecs"`
	// MaxAudioChannels; 0 means 2.
	MaxAudioChannels int `json:"max_audio_channels"`
	// Containers accepted for direct play; nil means mp4 and mov, an
	// empty (non-nil) list means never direct.
	Containers []string `json:"containers"`
}

// Validate checks the shape of client-supplied capabilities.
func (c Capabilities) Validate() error {
	for _, l := range [][]string{c.VideoCodecs, c.HDR, c.AudioCodecs, c.Containers} {
		if len(l) > maxCapsListLen {
			return invalid(fmt.Sprintf("capability lists hold at most %d entries", maxCapsListLen))
		}
		for _, s := range l {
			if s == "" || len(s) > maxCapsNameLen {
				return invalid("capability names must be 1 to 32 characters")
			}
		}
	}
	if c.MaxWidth < 0 || c.MaxHeight < 0 || c.MaxVideoBitRate < 0 || c.MaxAudioChannels < 0 {
		return invalid("capability limits must not be negative")
	}
	return nil
}

// normalized lower-cases names and fills defaults.
func (c Capabilities) normalized() Capabilities {
	low := func(l []string) []string {
		out := make([]string, 0, len(l))
		for _, s := range l {
			out = append(out, strings.ToLower(strings.TrimSpace(s)))
		}
		return out
	}
	n := c
	n.VideoCodecs, n.HDR, n.AudioCodecs = low(c.VideoCodecs), low(c.HDR), low(c.AudioCodecs)
	if c.Containers == nil {
		n.Containers = []string{"mp4", "mov"}
	} else {
		n.Containers = []string{}
		for _, s := range low(c.Containers) {
			n.Containers = append(n.Containers, normContainer(s))
		}
	}
	if !slices.Contains(n.HDR, worker.HDRNone) {
		n.HDR = append(n.HDR, worker.HDRNone)
	}
	if n.MaxAudioChannels == 0 {
		n.MaxAudioChannels = 2
	}
	return n
}

func normContainer(s string) string {
	if s == "m4v" {
		return "mp4"
	}
	return s
}

// Options are the client's choices for one playback.
type Options struct {
	// AudioStream is the chosen source audio stream index; nil picks the
	// stream flagged default, else the first.
	AudioStream *int
	// Prefer is PreferAuto (or empty), PreferDirect or PreferHLS.
	Prefer string
	// Encoders is what the worker offers a transcode (see EncoderOffer);
	// the zero value is software only. Copy plans ignore it.
	Encoders EncoderOffer
}

// Plan is the outcome of Decide, stored with the play session.
type Plan struct {
	Mode       string    `json:"mode"`
	Container  string    `json:"container"`
	DurationMs int64     `json:"duration_ms"`
	Video      VideoPlan `json:"video"`
	// Audio has one entry per source audio stream, in source order.
	Audio []AudioPlan `json:"audio"`
	// SelectedAudio is the chosen source audio stream index, -1 for none.
	SelectedAudio int `json:"selected_audio"`
	// Subtitles lists embedded then external subtitles; filled by the
	// service (see SubtitleTracks).
	Subtitles []SubtitlePlan `json:"subtitles"`
	// Variants is the ladder of a transcoded video, highest first; empty
	// when the video is copied.
	Variants []VideoVariant `json:"variants,omitempty"`
	// Jobs maps an HLS rendition name ("v" for copied video, "v<n>" for
	// ladder rung n of transcoded video, "a<stream>") to the worker job id
	// minted for it. Empty in direct mode.
	Jobs map[string]string `json:"jobs,omitempty"`
	// Part places the played file among the parts of its item's version;
	// filled by the service.
	Part PartPlan `json:"part"`
	// Chapters are the file's chapter markers.
	Chapters []ChapterPlan `json:"chapters,omitempty"`
	// Segments is a download grant's segment plan, stored when the grant
	// becomes ready, so that its cut points, and with them every segment
	// URI and the bytes behind it, stay the same for the grant's whole
	// life (Apple's downloader resumes by re-requesting the same URIs).
	// Play sessions leave it nil and follow the keyframe index.
	Segments *SegmentPlan `json:"segments,omitempty"`
}

// SegmentPlan is a stored Segments.
type SegmentPlan struct {
	StartsMS   []int64 `json:"starts_ms"`
	DurationMs int64   `json:"duration_ms"`
}

// PartPlan places one media file among the parts of a multi-part version.
// A single-file version is part 0 of 1 at offset 0.
type PartPlan struct {
	// Index is the file's 0-based position among Count parts.
	Index int `json:"index"`
	Count int `json:"count"`
	// OffsetMs is the sum of the earlier parts' durations: the item
	// position of this file's start.
	OffsetMs int64 `json:"offset_ms"`
	// ItemDurationMs is the sum of every part's duration, 0 when one of
	// them is unknown.
	ItemDurationMs int64 `json:"item_duration_ms"`
	// NextMediaFileID is the next part, empty on the last.
	NextMediaFileID string `json:"next_media_file_id,omitempty"`
}

// ChapterPlan is one chapter marker of the played file.
type ChapterPlan struct {
	StartMs int64  `json:"start_ms"`
	Title   string `json:"title"`
}

// VideoPlan describes the delivered video stream: the source copied, or, for
// a transcode, the top ladder rung (Plan.Variants) as delivered.
type VideoPlan struct {
	Stream    int     `json:"stream"`
	Codec     string  `json:"codec"`
	Profile   string  `json:"profile"`
	Width     int     `json:"width"`
	Height    int     `json:"height"`
	FrameRate float64 `json:"frame_rate"`
	BitDepth  int     `json:"bit_depth"`
	// HDR is the dynamic range the client gets: sdr, hdr10, hdr10plus,
	// hlg or dolby_vision (a Dolby Vision profile 8 stream played on a
	// device without Dolby Vision is its base layer's range).
	HDR string `json:"hdr"`
	// VideoRange is the HLS VIDEO-RANGE: SDR, PQ or HLG.
	VideoRange string `json:"video_range"`
	// BitRate is the stream's (else an estimated) average bit rate; 0 when
	// unknown.
	BitRate int64 `json:"bit_rate"`
	// Codecs is the RFC 6381 codec string for HLS CODECS.
	Codecs string `json:"codecs"`
	// SupplementalCodecs is the HLS SUPPLEMENTAL-CODECS value (Dolby Vision
	// profile 8 on a device that accepts it), else empty.
	SupplementalCodecs string `json:"supplemental_codecs,omitempty"`
	// TagHVC1 asks the worker for the hvc1 sample entry (HEVC in HLS).
	TagHVC1 bool `json:"tag_hvc1,omitempty"`
	// Delivery is DeliveryCopy or DeliveryTranscode; empty (a plan stored
	// before transcoding existed) is a copy.
	Delivery string `json:"delivery,omitempty"`
	// SourceCodec, SourceWidth and SourceHeight describe the source stream
	// (the stored picture size, before aspect ratio and rotation).
	SourceCodec  string `json:"source_codec,omitempty"`
	SourceWidth  int    `json:"source_width,omitempty"`
	SourceHeight int    `json:"source_height,omitempty"`
	// Deinterlace is set when a transcoded source is interlaced.
	Deinterlace bool `json:"deinterlace,omitempty"`
	// EndMs is where a transcode's segment plan ends: the video stream's
	// end (videoEndMs). 0 for copy, whose plan follows the keyframe index.
	EndMs int64 `json:"end_ms,omitempty"`
	// Encoder is a transcode's encoder, EncoderSoftware or EncoderNVENC,
	// fixed for the session (see encoder.go); empty for a copy, and in a
	// transcode plan stored before the field existed, which is software.
	Encoder string `json:"encoder,omitempty"`
	// Encode is set for an encoded download level (HEVC from libx265):
	// the settings every run of its job uses, fixed when the grant is
	// made. Nil for everything else.
	Encode *EncodePlan `json:"encode,omitempty"`
}

// AudioPlan describes one source audio stream and how it is delivered.
type AudioPlan struct {
	Stream   int    `json:"stream"`
	Codec    string `json:"codec"` // source codec
	Profile  string `json:"profile"`
	Channels int    `json:"channels"` // source channels
	Language string `json:"language"`
	Title    string `json:"title"`
	Default  bool   `json:"default"`
	Selected bool   `json:"selected"`
	// Delivery is DeliveryCopy, DeliveryFLAC, DeliveryEAC3 or DeliveryAAC.
	Delivery    string `json:"delivery"`
	OutCodec    string `json:"out_codec"`
	OutChannels int    `json:"out_channels"`
	// Atmos is set when the delivered track carries Dolby Atmos: only a
	// copied E-AC-3 JOC track. Decoding (TrueHD to FLAC) keeps the bed and
	// loses the objects.
	Atmos bool `json:"atmos,omitempty"`
	// BitRate is the delivered bit rate (source, or an estimate).
	BitRate int64 `json:"bit_rate"`
	// Codecs is the RFC 6381 codec string of the delivered audio.
	Codecs string `json:"codecs"`
	// Name is the rendition's NAME in the multivariant playlist, unique
	// among the session's audio tracks.
	Name string `json:"name"`
}

// Rendition names. A rendition name appears in signed URLs as
// hls/<name>/...; only names present in the session's plan are served.
const VideoRendition = "v"

// AudioRendition is the rendition name of source audio stream idx.
func AudioRendition(idx int) string { return fmt.Sprintf("a%d", idx) }

// SubtitleRendition is the rendition name of subtitle key.
func SubtitleRendition(key string) string { return "s" + key }

// Audio codecs that can be copied into fMP4 HLS. MP3 is not one of them,
// although the muxer writes it: AVFoundation refuses to load an fMP4
// rendition of copied MP3 (CoreMedia -16170), so MP3 is converted like
// any other codec outside this list.
var hlsCopyAudio = []string{"aac", "ac3", "eac3", "alac", "flac", "opus"}

// Decide chooses how media described by probe plays on a client with caps.
// It is pure. The video is copied when it can be; else, unless direct play
// is demanded, it is transcoded when it can be (see planTranscode), always
// in HLS. An *UnsupportedError means neither is possible (or direct play
// was demanded but is impossible); an *InvalidError means bad options.
func Decide(probe *worker.ProbeResult, caps Capabilities, opts Options) (Plan, error) {
	if probe == nil {
		return Plan{}, unsupported(ReasonNotProbed, "the media file has not been probed")
	}
	if err := caps.Validate(); err != nil {
		return Plan{}, err
	}
	caps = caps.normalized()
	prefer := opts.Prefer
	switch prefer {
	case "":
		prefer = PreferAuto
	case PreferAuto, PreferDirect, PreferHLS:
	default:
		return Plan{}, invalid("prefer must be auto, direct or hls")
	}
	if len(probe.Video) == 0 {
		return Plan{}, unsupported(ReasonNoVideo, "the file has no video stream")
	}
	v := pickVideo(probe.Video)
	vp, err := planVideo(v, probe, caps)
	var variants []VideoVariant
	if err != nil {
		if prefer == PreferDirect {
			return Plan{}, err
		}
		if vp, variants, err = planTranscode(v, probe, caps, err); err != nil {
			return Plan{}, err
		}
		vp.Encoder = opts.Encoders.encoder(variants)
	}

	sel := -1
	if opts.AudioStream != nil {
		if !slices.ContainsFunc(probe.Audio, func(a worker.AudioStream) bool { return a.Index == *opts.AudioStream }) {
			return Plan{}, invalid("audio_stream is not an audio stream of this file")
		}
		sel = *opts.AudioStream
	} else if len(probe.Audio) > 0 {
		sel = probe.Audio[0].Index
		for _, a := range probe.Audio {
			if a.Default {
				sel = a.Index
				break
			}
		}
	}

	p := Plan{
		Container: normContainer(strings.ToLower(probe.Container)), DurationMs: probe.DurationMS,
		Video: vp, Variants: variants, SelectedAudio: sel, Subtitles: []SubtitlePlan{},
	}
	why := directBlocker(p.Container, v, probe.Audio, sel, caps)
	switch {
	case p.Transcoded():
		p.Mode = ModeHLS
	case prefer == PreferDirect && why != "":
		return Plan{}, unsupported(ReasonDirectNotPossible, "direct play is not possible: %s", why)
	case prefer != PreferHLS && why == "":
		p.Mode = ModeDirect
	default:
		p.Mode = ModeHLS
	}

	p.Audio = make([]AudioPlan, 0, len(probe.Audio))
	for _, a := range probe.Audio {
		ap := AudioPlan{
			Stream: a.Index, Codec: a.Codec, Profile: a.Profile, Channels: a.Channels,
			Language: a.Language, Title: a.Title, Default: a.Default, Selected: a.Index == sel,
		}
		if p.Mode == ModeDirect {
			ap.Delivery, ap.OutCodec, ap.OutChannels = DeliveryCopy, a.Codec, a.Channels
		} else {
			ap.Delivery, ap.OutCodec, ap.OutChannels = audioDelivery(a, caps)
			if ap.Delivery == DeliveryCopy && !coversVideo(a, v) {
				ap.Delivery, ap.OutCodec, ap.OutChannels = convertingDelivery(a.Codec, a.Channels, caps)
			}
		}
		ap.Atmos = ap.Delivery == DeliveryCopy && ap.OutCodec == "eac3" && a.Atmos
		ap.BitRate = audioBitRate(ap, a.BitRate)
		ap.Codecs = audioCodecString(ap.OutCodec, ap.Delivery, a.Profile)
		p.Audio = append(p.Audio, ap)
	}
	if p.Mode == ModeHLS && p.Video.Codec == "hevc" {
		p.Video.TagHVC1 = true
	}
	nameAudio(p.Audio)
	for _, c := range probe.Chapters {
		p.Chapters = append(p.Chapters, ChapterPlan{StartMs: max(c.StartMS, 0), Title: c.Title})
	}
	return p, nil
}

// pickVideo returns the stream flagged default, else the first.
func pickVideo(vs []worker.VideoStream) worker.VideoStream {
	for _, v := range vs {
		if v.Default {
			return v
		}
	}
	return vs[0]
}

// planVideo checks that the video can be copied for this client.
func planVideo(v worker.VideoStream, probe *worker.ProbeResult, caps Capabilities) (VideoPlan, error) {
	codec := strings.ToLower(v.Codec)
	if !slices.Contains(caps.VideoCodecs, codec) {
		return VideoPlan{}, unsupported(ReasonVideoCodec, "the client does not accept %s video", codec)
	}
	if codec == "mpeg4" && (v.BFrames == nil || *v.BFrames) {
		// AVFoundation fails on MPEG-4 Part 2 with B-frames in fMP4 and
		// MP4 alike (CoreMedia -8969), unpacked or not; unknown counts as
		// having them.
		return VideoPlan{}, unsupported(ReasonVideoCodec, "MPEG-4 Part 2 video with B-frames cannot be copied")
	}
	if v.Width <= 0 || v.Height <= 0 {
		// No picture size: nothing to put in RESOLUTION, and no way to
		// check it against the client's limits.
		return VideoPlan{}, unsupported(ReasonResolution, "the video stream has no valid picture size")
	}
	if !fits(v.Width, v.Height, caps.MaxWidth, caps.MaxHeight) {
		return VideoPlan{}, unsupported(ReasonResolution, "%dx%d exceeds the client's maximum", v.Width, v.Height)
	}
	if v.Interlaced {
		return VideoPlan{}, unsupported(ReasonInterlaced, "interlaced video needs deinterlacing")
	}
	depth := v.BitDepth
	if depth == 0 {
		depth = 8 // unknown: ffprobe reports a depth for every pixel format a client can decode
	}
	if depth != 8 && depth != 10 {
		return VideoPlan{}, unsupported(ReasonBitDepth, "%d-bit video", depth)
	}
	if (codec == "h264" || codec == "hevc") && !chroma420(v.PixFmt) {
		// High 4:2:2 and 4:4:4 (and HEVC RExt) are outside what Apple's
		// decoders take; the pixel format is the bit depth's sibling.
		return VideoPlan{}, unsupported(ReasonBitDepth, "%s video is %s, not 4:2:0", codec, v.PixFmt)
	}
	br := videoBitRate(v, probe)
	if caps.MaxVideoBitRate > 0 && br > caps.MaxVideoBitRate {
		return VideoPlan{}, unsupported(ReasonVideoBitRate, "video bit rate %d exceeds the client's maximum", br)
	}
	hdr, vrange, dv, err := deliveredRange(v, caps)
	if err != nil {
		return VideoPlan{}, err
	}
	vp := VideoPlan{
		Stream: v.Index, Codec: codec, Profile: v.Profile, Width: v.Width, Height: v.Height,
		FrameRate: v.FrameRate, BitDepth: depth, HDR: hdr, VideoRange: vrange, BitRate: br,
		Delivery: DeliveryCopy, SourceCodec: codec, SourceWidth: v.Width, SourceHeight: v.Height,
	}
	vp.Codecs, vp.SupplementalCodecs = videoCodecStrings(v, depth, dv)
	return vp, nil
}

// chroma420 reports whether a pixel format is 4:2:0. An unknown one (a
// probe stored before pix_fmt was kept) counts as 4:2:0, as before.
func chroma420(pixFmt string) bool {
	switch {
	case pixFmt == "", strings.Contains(pixFmt, "420"):
		return true
	}
	for _, p := range []string{"nv12", "nv21", "p010", "p012", "p016"} {
		if strings.HasPrefix(pixFmt, p) {
			return true
		}
	}
	return false
}

// fits accepts a picture within the limits in either orientation: decoders
// limit the coded size, and portrait video is the landscape limit turned.
func fits(w, h, maxW, maxH int) bool {
	ok := func(w, h int) bool { return (maxW == 0 || w <= maxW) && (maxH == 0 || h <= maxH) }
	return ok(w, h) || ok(h, w)
}

// deliveredRange works out which dynamic range the client gets and whether
// it accepts it. dv reports that Dolby Vision is signalled.
func deliveredRange(v worker.VideoStream, caps Capabilities) (hdr, vrange string, dv bool, err error) {
	has := func(k string) bool { return slices.Contains(caps.HDR, k) }
	switch v.HDR {
	case "", worker.HDRNone:
		return worker.HDRNone, "SDR", false, nil
	case worker.HDR10:
		if has(worker.HDR10) {
			return worker.HDR10, "PQ", false, nil
		}
	case worker.HDR10Plus:
		// HDR10+ carries an HDR10 base: a device without HDR10+ plays it
		// as HDR10.
		if has(worker.HDR10Plus) {
			return worker.HDR10Plus, "PQ", false, nil
		}
		if has(worker.HDR10) {
			return worker.HDR10, "PQ", false, nil
		}
	case worker.HDRHLG:
		if has(worker.HDRHLG) {
			return worker.HDRHLG, "HLG", false, nil
		}
	case worker.HDRDolbyVision:
		// Profile 5 has no backward-compatible base layer. Other profiles
		// play their base layer (by compatibility id) on devices without
		// Dolby Vision; Dolby Vision itself is signalled only for the
		// single-layer HEVC profiles 5 and 8.
		base, baseRange := "", ""
		switch v.DVBLCompatID {
		case 1, 6:
			base, baseRange = worker.HDR10, "PQ"
		case 2:
			base, baseRange = worker.HDRNone, "SDR"
		case 4:
			base, baseRange = worker.HDRHLG, "HLG"
		}
		if v.DVProfile == 5 {
			base = ""
		}
		if has(worker.HDRDolbyVision) && (v.DVProfile == 5 || v.DVProfile == 8) {
			r := baseRange
			if r == "" {
				r = "PQ"
			}
			return worker.HDRDolbyVision, r, true, nil
		}
		if base != "" && has(base) {
			return base, baseRange, false, nil
		}
		return "", "", false, unsupported(ReasonHDR, "Dolby Vision profile %d needs a device that accepts it", v.DVProfile)
	default:
		return "", "", false, unsupported(ReasonHDR, "unknown dynamic range %q", v.HDR)
	}
	return "", "", false, unsupported(ReasonHDR, "the client does not accept %s", v.HDR)
}

// directBlocker returns why direct play is impossible, or "" if it is
// possible.
func directBlocker(container string, v worker.VideoStream, audio []worker.AudioStream, sel int, caps Capabilities) string {
	if container != "mp4" && container != "mov" {
		return fmt.Sprintf("container %s is not mp4 or mov", container)
	}
	if !slices.Contains(caps.Containers, container) {
		return fmt.Sprintf("the client does not accept %s for direct play", container)
	}
	if strings.EqualFold(v.Codec, "hevc") {
		if tag := strings.ToLower(v.CodecTag); tag != "hvc1" && tag != "dvh1" {
			return "HEVC is not tagged hvc1 or dvh1"
		}
	}
	if len(audio) == 0 {
		return ""
	}
	if sel != audio[0].Index {
		return "the chosen audio is not the file's first audio stream"
	}
	a := audio[0]
	if !slices.Contains(caps.AudioCodecs, strings.ToLower(a.Codec)) {
		return fmt.Sprintf("the client does not accept %s audio", a.Codec)
	}
	if a.Channels > caps.MaxAudioChannels {
		return fmt.Sprintf("%d audio channels exceed the client's maximum", a.Channels)
	}
	return ""
}

// audioDelivery applies the HLS audio rules to one source stream.
func audioDelivery(a worker.AudioStream, caps Capabilities) (delivery, codec string, channels int) {
	c := strings.ToLower(a.Codec)
	if slices.Contains(caps.AudioCodecs, c) && a.Channels <= caps.MaxAudioChannels && slices.Contains(hlsCopyAudio, c) {
		return DeliveryCopy, c, a.Channels
	}
	return convertingDelivery(c, a.Channels, caps)
}

// coverSlackMs is how far audio may start after or end before the video
// and still be copied into an HLS rendition.
const coverSlackMs = 500

// coversVideo reports whether audio a may be copied alongside video v: false
// when the probe shows it starting more than coverSlackMs after the video
// or ending more than coverSlackMs before it. The worker refuses to copy
// audio missing from the first or last segment (AVFoundation rejects empty
// copied fragments), and converting fills the gap with silence. Timing a
// probe does not carry (stored before it was recorded, or unknown to
// ffprobe) counts as covering; the refusal then switches the rendition
// before the multivariant playlist is served.
func coversVideo(a worker.AudioStream, v worker.VideoStream) bool {
	if a.StartMS == nil || v.StartMS == nil {
		return true
	}
	if *a.StartMS-*v.StartMS > coverSlackMs {
		return false
	}
	if a.DurationMS > 0 && v.DurationMS > 0 && (*v.StartMS+v.DurationMS)-(*a.StartMS+a.DurationMS) > coverSlackMs {
		return false
	}
	return true
}

// convertingDelivery is the converting mode for a source codec with
// channels: FLAC for a lossless or DTS source when the client takes FLAC,
// unless that would fold surround down to stereo (nothing lossless is left
// to keep then, and AAC is a tenth of the size); else E-AC-3 for surround
// when the client takes it, else AAC.
func convertingDelivery(codec string, channels int, caps Capabilities) (delivery, c string, out int) {
	if slices.Contains(caps.AudioCodecs, "flac") && flacSource(codec) && (channels <= 2 || caps.MaxAudioChannels > 2) {
		ch := channels
		if ch <= 0 {
			ch = 2
		}
		return DeliveryFLAC, "flac", min(ch, maxFLACChannels, caps.MaxAudioChannels)
	}
	if slices.Contains(caps.AudioCodecs, "eac3") && caps.MaxAudioChannels >= 6 && channels > 2 {
		return DeliveryEAC3, "eac3", min(channels, 6, caps.MaxAudioChannels)
	}
	// Stereo at most, mono for a mono source or a mono-only client.
	ch := min(2, caps.MaxAudioChannels)
	if channels == 1 {
		ch = 1
	}
	return DeliveryAAC, "aac", max(ch, 1)
}

// maxFLACChannels is FLAC's own limit (7.1).
const maxFLACChannels = 8

// flacSources are the codecs worth keeping lossless when they cannot be
// copied: AVPlayer decodes neither TrueHD, MLP nor DTS, and decoded and
// re-encoded as FLAC they lose nothing but object metadata (TrueHD Atmos,
// DTS:X). Lossy DTS core is included too: one decoder handles every DTS
// profile, and E-AC-3 would be lossy on lossy and drop 6.1 and 7.1
// layouts. FLAC and ALAC are here for when they cannot be copied (a client
// without ALAC, audio that does not cover the video, more channels than
// the client takes).
var flacSources = []string{"truehd", "mlp", "dts", "flac", "alac"}

// flacSource reports whether source codec c is delivered as FLAC when the
// client accepts FLAC (PCM of any sample format included).
func flacSource(c string) bool {
	c = strings.ToLower(c)
	return slices.Contains(flacSources, c) || strings.HasPrefix(c, "pcm_")
}

// convertAudio switches a copied audio rendition to its converting mode
// (the worker refused to copy it: its audio does not cover the video, which
// the probe did not show; see coversVideo).
func convertAudio(ap *AudioPlan, caps Capabilities) {
	ap.Delivery, ap.OutCodec, ap.OutChannels = convertingDelivery(ap.Codec, ap.Channels, caps.normalized())
	ap.Atmos = false
	ap.BitRate = audioBitRate(*ap, 0)
	ap.Codecs = audioCodecString(ap.OutCodec, ap.Delivery, ap.Profile)
}

// videoBitRate is the stream's bit rate, else the container's less the
// audio, else size over duration less the audio; 0 when unknown.
func videoBitRate(v worker.VideoStream, p *worker.ProbeResult) int64 {
	if v.BitRate > 0 {
		return v.BitRate
	}
	total := p.BitRate
	if total <= 0 && p.Size > 0 && p.DurationMS > 0 {
		total = p.Size * 8 * 1000 / p.DurationMS
	}
	if total <= 0 {
		return 0
	}
	for _, a := range p.Audio {
		total -= a.BitRate
	}
	if total <= 0 {
		return 0
	}
	return total
}

// audioBitRate is the delivered bit rate: the source's for a copy when
// known, else a typical rate for the codec and channel count.
func audioBitRate(ap AudioPlan, source int64) int64 {
	if ap.Delivery == DeliveryCopy && source > 0 {
		return source
	}
	if ap.Delivery == DeliveryFLAC && source > 0 && ap.OutChannels >= ap.Channels {
		// TrueHD, DTS-HD MA and PCM sources are already lossless (or, for
		// DTS core, far above FLAC's rate for the same audio): FLAC of the
		// same samples lands near the source rate.
		return source + source/10
	}
	ch := int64(max(ap.OutChannels, 1))
	switch ap.OutCodec {
	case "aac":
		return 96_000 * min(ch, 2) // 192 kb/s stereo
	case "ac3":
		return 448_000
	case "eac3":
		if ch > 2 {
			return 640_000
		}
		return 256_000
	case "flac", "alac":
		return 700_000 * ch
	case "mp3":
		return 192_000
	}
	return 128_000 * ch
}
