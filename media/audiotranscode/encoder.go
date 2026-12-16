package audiotranscode

import (
	"strconv"
)

// Encoder is one row of the encoder table. Switching the lossy codec is a
// configuration change (transcode.codec) that selects a row; every row's
// arguments are part of the cache key, so changing a row invalidates its
// cached entries instead of serving stale bytes.
type Encoder struct {
	ID        string // configuration name and cache-key component
	Codec     string // ffprobe codec_name of the output (and API codec)
	Encoder   string // ffmpeg encoder
	Container string // API container name: m4a, ogg, flac, caf
	probe     string // container as ffprobe reports it (verification)
	Ext       string
	MIME      string
	Muxer     string   // ffmpeg -f for the cached file
	MuxArgs   []string // extra muxer flags for the cached file
	// LiveMuxer/LiveArgs produce a non-seekable, progressively playable
	// stream on a pipe. Empty means the row cannot stream uncached output and
	// uncached profile requests answer 409 representation_not_ready.
	LiveMuxer string
	LiveArgs  []string
	LiveMIME  string
	MinBPS    int // lowest sane bitrate; lower targets are raised and noted
	// MaxBPSPerChannel caps the target for the output channel count (libopus
	// refuses more than 256 kbps per channel); 0 means the AAC frame limit,
	// 6144 bits per 1024-sample frame per channel, which depends on the rate.
	MaxBPSPerChannel int
	Chapters         bool // container keeps chapters
	Faststart        bool // cached file must have moov before mdat
	Lossless         bool
}

// Fragmented MP4 for live output: a sample-less moov, then ~1 s fragments.
// delay_moov holds the moov until the first fragment is cut so it carries
// the edit list (AAC priming, Opus pre-skip); without it live AAC plays
// 1024 samples late.
var fmp4 = []string{"-movflags", "+empty_moov+delay_moov+default_base_moof", "-frag_duration", "1000000"}
var faststart = []string{"-movflags", "+faststart+use_metadata_tags"}

var encoders = map[string]Encoder{
	// Default lossy row: Opus in MP4, moov first. AVPlayer seeks accurately
	// in it; the encoder delay (pre-skip, 312 samples) is in dOps and in the
	// edit list, so decoded position 0 is source position 0.
	"opus-mp4": {ID: "opus-mp4", Codec: "opus", Encoder: "libopus", Container: "m4a", probe: "mov", Ext: "m4a", MIME: "audio/mp4; codecs=opus", Muxer: "mp4",
		MuxArgs: faststart, LiveMuxer: "mp4", LiveArgs: fmp4, LiveMIME: "audio/mp4; codecs=opus", MinBPS: 6000, MaxBPSPerChannel: 256000, Chapters: true, Faststart: true},
	// AAC-LC in M4A (native aac encoder); priming (1024 samples) is in the
	// edit list.
	"aac": {ID: "aac", Codec: "aac", Encoder: "aac", Container: "m4a", probe: "mov", Ext: "m4a", MIME: "audio/mp4; codecs=mp4a.40.2", Muxer: "mp4",
		MuxArgs: faststart, LiveMuxer: "mp4", LiveArgs: fmp4, LiveMIME: "audio/mp4; codecs=mp4a.40.2", MinBPS: 32000, Chapters: true, Faststart: true},
	// Opus in Ogg: not for AVPlayer (seeks land late, duration misreported).
	"opus-ogg": {ID: "opus-ogg", Codec: "opus", Encoder: "libopus", Container: "ogg", probe: "ogg", Ext: "opus", MIME: "audio/ogg; codecs=opus", Muxer: "ogg",
		LiveMuxer: "ogg", LiveMIME: "audio/ogg; codecs=opus", MinBPS: 6000, MaxBPSPerChannel: 256000, Chapters: true},
	// Opus in CAF. FFmpeg's CAF muxer cannot write variable-size packets to a
	// pipe, so this row has no live form and no chapters.
	"opus-caf": {ID: "opus-caf", Codec: "opus", Encoder: "libopus", Container: "caf", probe: "caf", Ext: "caf", MIME: "audio/x-caf", Muxer: "caf", MinBPS: 6000, MaxBPSPerChannel: 256000},
	// Lossless rows. Default: FLAC in MP4 (stream copy from a FLAC source,
	// encode from WAV/ALAC). AVPlayer seeks accurately in it; native .flac
	// seeks about 0.9 s early.
	"flac-mp4": {ID: "flac-mp4", Codec: "flac", Encoder: "flac", Container: "m4a", probe: "mov", Ext: "m4a", MIME: "audio/mp4; codecs=flac", Muxer: "mp4",
		MuxArgs: faststart, LiveMuxer: "mp4", LiveArgs: fmp4, LiveMIME: "audio/mp4; codecs=flac", Chapters: true, Faststart: true, Lossless: true},
	"flac": {ID: "flac", Codec: "flac", Encoder: "flac", Container: "flac", probe: "flac", Ext: "flac", MIME: "audio/flac", Muxer: "flac",
		LiveMuxer: "flac", LiveMIME: "audio/flac", Lossless: true},
}

// ProbeContainer is the container name ffprobe reports for this row.
func (e Encoder) ProbeContainer() string { return e.probe }

// DefaultCodec and DefaultLossless are the rows used when unconfigured.
const (
	DefaultCodec    = "opus-mp4"
	DefaultLossless = "flac-mp4"
)

// LookupEncoder returns a lossy encoder row by configuration name.
func LookupEncoder(id string) (Encoder, bool) {
	if id == "" {
		id = DefaultCodec
	}
	e, ok := encoders[id]
	return e, ok && !e.Lossless
}

// LookupLossless returns a lossless row: flac-mp4 (default) or flac.
func LookupLossless(id string) (Encoder, bool) {
	if id == "" {
		id = DefaultLossless
	}
	e, ok := encoders[id]
	return e, ok && e.Lossless
}

// spec fixes bitrate, channels and rate for a target. Spoken profiles at or
// below 32 kbps are downmixed to mono; music keeps up to two channels.
func (e Encoder) spec(c Class, target int, src SourceInfo) (encodeSpec, string) {
	s := encodeSpec{Bitrate: target, Channels: min(max(src.Channels, 1), 2), Voice: c == Spoken}
	if c == Spoken && target <= 32000 {
		s.Channels = 1
	}
	note := ""
	if target < e.MinBPS {
		s.Bitrate = e.MinBPS
		note = "floor_" + strconv.Itoa(e.MinBPS/1000) + "k"
		if e.Codec == "aac" {
			note = "aac_lc_floor_" + strconv.Itoa(e.MinBPS/1000) + "k"
		}
	}
	switch e.Codec {
	case "opus":
		s.SampleRate = 48000
	case "aac":
		s.SampleRate = 48000
		if src.SampleRate > 0 && src.SampleRate%11025 == 0 {
			s.SampleRate = 44100
		}
		if s.Bitrate <= 48000 { // native AAC-LC low rates need a lower sample rate
			s.SampleRate /= 2
		}
	}
	// Never ask the encoder for more than it accepts for this channel count:
	// libopus refuses (the encode would fail), native AAC clamps silently.
	perChannel := e.MaxBPSPerChannel
	if perChannel == 0 && e.Codec == "aac" && s.SampleRate > 0 {
		perChannel = 6144 * s.SampleRate / 1024
	}
	if limit := perChannel * s.Channels / 1000 * 1000; perChannel > 0 && s.Bitrate > limit {
		s.Bitrate = limit
		note = "capped_" + strconv.Itoa(limit/1000) + "k"
	}
	return s, note
}

// codecArgs are the output codec options for a spec.
func (e Encoder) codecArgs(s encodeSpec) []string {
	if s.Copy {
		return []string{"-c:a", "copy"}
	}
	a := []string{"-c:a", e.Encoder}
	switch e.Encoder {
	case "libopus":
		app := "audio"
		if s.Voice && s.Bitrate <= 32000 {
			app = "voip"
		}
		a = append(a, "-b:a", strconv.Itoa(s.Bitrate), "-vbr", "constrained", "-application", app, "-compression_level", "10", "-frame_duration", "20")
	case "aac":
		a = append(a, "-profile:a", "aac_low", "-b:a", strconv.Itoa(s.Bitrate))
	case "flac":
		a = append(a, "-compression_level", "5")
	}
	if s.Channels > 0 {
		a = append(a, "-ac", strconv.Itoa(s.Channels))
	}
	if s.SampleRate > 0 {
		a = append(a, "-ar", strconv.Itoa(s.SampleRate))
	}
	return a
}
