// Package transcode plans, produces, caches and serves transcoded
// representations of authorized media for every media kind. It reaches
// module audio only through core's MediaResolver dispatch and the confined,
// digest-verified opens; it owns no routes (internal/downloads registers
// them) and no media tables.
package audiotranscode

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// Class groups media kinds that share a profile ladder.
type Class int

const (
	Music  Class = iota // music: original, flac, 320, 160, 96, 24
	Spoken              // audiobooks and podcasts: original, 64, 32, 24
)

// ClassOf maps a core media kind to its profile class.
func ClassOf(kind string) (Class, bool) {
	switch kind {
	case audiocore.KindMusic:
		return Music, true
	case audiocore.KindAudiobook, audiocore.KindPodcast:
		return Spoken, true
	}
	return 0, false
}

// Profile names. Lossy names are target kilobits per second.
const (
	Original = "original"
	FLAC     = "flac"
)

var ladders = map[Class][]string{
	Music:  {Original, FLAC, "320", "160", "96", "24"},
	Spoken: {Original, "64", "32", "24"},
}

// Profiles lists the profile names of a class, best first.
func Profiles(c Class) []string { return slices.Clone(ladders[c]) }

// ParseProfile validates a profile query value for a class. It accepts only
// the exact ladder names (no whitespace, case or leading zeros).
func ParseProfile(c Class, s string) (string, error) {
	if s == "" {
		return Original, nil
	}
	if len(s) > 8 || !slices.Contains(ladders[c], s) {
		return "", errors.New("unknown profile")
	}
	return s, nil
}

// kbps is a lossy profile's target bitrate, or 0 for original/flac.
func kbps(profile string) int {
	n, e := strconv.Atoi(profile)
	if e != nil || n <= 0 {
		return 0
	}
	return n
}

// SourceInfo is what planning needs to know about a source file. It comes
// from a confined ffprobe of the stored file (see probe.go).
type SourceInfo struct {
	Digest     string `json:"digest"`
	Size       int64  `json:"size"`
	Container  string `json:"container"` // mp3, mov, flac, wav, ogg
	Codec      string `json:"codec"`     // ffprobe codec_name
	BitRate    int64  `json:"bit_rate"`  // audio bits per second (stream, else format)
	SampleRate int    `json:"sample_rate"`
	Channels   int    `json:"channels"`
	Bits       int    `json:"bits"` // bits per raw sample for lossless sources, else 0
	DurationMS int64  `json:"duration_ms"`
	Chapters   int    `json:"chapters"`
}

// lossless codecs accepted as sources.
var losslessCodecs = map[string]bool{"flac": true, "alac": true, "pcm_s16le": true, "pcm_s24le": true, "pcm_s32le": true, "pcm_f32le": true}

// Lossless reports whether the source codec is lossless.
func (s SourceInfo) Lossless() bool { return losslessCodecs[s.Codec] }

// upscaleMargin: a lossy source offers a lossy profile only when the profile
// is at most 90% of the source bitrate ("strictly below", with headroom so a
// nominal 160 kbps MP3 measured at 163 kbps does not offer 160).
const upscaleMargin = 0.9

// Representation is one entry of a representations list. It marshals to
// the API contract's Representation schema.
type Representation struct {
	Profile        string
	Codec          string // ffprobe codec name
	Container      string // API container name (mp3, m4a, ogg, flac, wav, caf)
	MIME           string
	BitRate        int64 // bits per second (target; average for original)
	Channels       int
	SampleRate     int
	Bits           int // lossless bit depth
	Lossless       bool
	EstimatedBytes int64
	ExactBytes     *int64
	SHA256         *string
	Ready          bool
	URL            string
	// Note explains a substitution, e.g. "aac_lc_floor_32k".
	Note string

	// Passthrough means the stored file is served unchanged (original, or
	// flac for a FLAC source when the lossless row is native flac).
	Passthrough bool
	Encoder     Encoder
	spec        encodeSpec
	ruleTarget  bool // single conversion selected by a source-codec rule
}

// apiCodec maps ffprobe codec names to the contract's Codec values.
func apiCodec(c string) string {
	if strings.HasPrefix(c, "pcm_") {
		return "pcm"
	}
	return c
}

func (r Representation) MarshalJSON() ([]byte, error) {
	var bits *int
	if r.Lossless && r.Bits > 0 {
		b := r.Bits
		bits = &b
	}
	return json.Marshal(struct {
		Profile        string  `json:"profile"`
		Codec          string  `json:"codec"`
		Container      string  `json:"container"`
		MIME           string  `json:"mime_type"`
		Kbps           int64   `json:"bitrate_kbps"`
		SampleRate     int     `json:"sample_rate_hz"`
		Bits           *int    `json:"bit_depth"`
		Channels       int     `json:"channels"`
		Lossless       bool    `json:"lossless"`
		EstimatedBytes int64   `json:"estimated_bytes"`
		Bytes          *int64  `json:"bytes"`
		SHA256         *string `json:"sha256"`
		Ready          bool    `json:"ready"`
		URL            string  `json:"url"`
		Note           string  `json:"note,omitempty"`
	}{r.Profile, apiCodec(r.Codec), r.Container, r.MIME, (r.BitRate + 500) / 1000, r.SampleRate, bits, r.Channels, r.Lossless, r.EstimatedBytes,
		r.ExactBytes, r.SHA256, r.Ready, r.URL, r.Note})
}

// encodeSpec is the fully determined encoding of one representation.
type encodeSpec struct {
	Bitrate    int  // bits per second; 0 for lossless
	Channels   int  // output channels
	SampleRate int  // output rate
	Voice      bool // spoken tuning
	Copy       bool // stream copy (FLAC source into FLAC-in-MP4)
}

// Plan lists the representations offered for a source in ladder order.
// enc is the configured lossy row and lossless the lossless row; nil rows
// offer nothing that needs them (a FLAC source still offers flac as itself).
func Plan(src SourceInfo, c Class, enc, lossless *Encoder) []Representation {
	orig := Representation{Profile: Original, Codec: src.Codec, Container: apiContainer(src), MIME: sourceMIME(src), BitRate: src.BitRate,
		Channels: src.Channels, SampleRate: src.SampleRate, Bits: src.Bits, Lossless: src.Lossless(), EstimatedBytes: src.Size, Ready: true, Passthrough: true}
	size, digest := src.Size, src.Digest
	orig.ExactBytes, orig.SHA256 = &size, &digest
	out := []Representation{orig}
	for _, prof := range ladders[c][1:] {
		if prof == FLAC {
			native := lossless == nil || lossless.Container == "flac"
			switch {
			case src.Codec == "flac" && src.Container == "flac" && native:
				r := orig
				r.Profile = FLAC
				out = append(out, r)
			case src.Lossless() && lossless != nil:
				f := *lossless
				r := Representation{Profile: FLAC, Codec: f.Codec, Container: f.Container, MIME: f.MIME, Channels: src.Channels, SampleRate: src.SampleRate,
					Bits: src.Bits, Lossless: true, Encoder: f, spec: encodeSpec{Channels: src.Channels, SampleRate: src.SampleRate, Copy: src.Codec == "flac"}}
				if r.spec.Copy {
					r.BitRate = src.BitRate
					r.EstimatedBytes = src.Size + 8192
				} else {
					// FLAC typically stores music at 55-65% of PCM.
					pcm := int64(src.SampleRate) * int64(src.Channels) * int64(max(src.Bits, 16))
					r.BitRate = pcm * 6 / 10
					r.EstimatedBytes = estimate(r.BitRate, src.DurationMS)
				}
				out = append(out, r)
			}
			continue
		}
		if enc == nil {
			continue
		}
		target := kbps(prof) * 1000
		if !src.Lossless() && float64(target) > upscaleMargin*float64(src.BitRate) {
			continue
		}
		spec, note := enc.spec(c, target, src)
		if !src.Lossless() && float64(spec.Bitrate) > upscaleMargin*float64(src.BitRate) {
			continue // an encoder floor would upscale
		}
		if slices.ContainsFunc(out, func(r Representation) bool {
			return !r.Passthrough && r.BitRate == int64(spec.Bitrate) && r.Encoder.ID == enc.ID
		}) {
			continue // an encoder floor collapsed two profiles; keep the better name
		}
		r := Representation{Profile: prof, Codec: enc.Codec, Container: enc.Container, MIME: enc.MIME, BitRate: int64(spec.Bitrate),
			Channels: spec.Channels, SampleRate: spec.SampleRate, Note: note, Encoder: *enc, spec: spec}
		r.EstimatedBytes = estimate(r.BitRate, src.DurationMS)
		out = append(out, r)
	}
	return out
}

func apiContainer(s SourceInfo) string {
	if s.Container == "mov" {
		return "m4a"
	}
	return s.Container
}

// estimate adds 1.5% container overhead plus a 4 KiB header allowance.
func estimate(bps int64, ms int64) int64 {
	b := bps * ms / 8000
	return b + b*15/1000 + 4096
}

func sourceMIME(s SourceInfo) string {
	switch s.Container {
	case "mp3":
		return "audio/mpeg"
	case "flac":
		return "audio/flac"
	case "wav":
		return "audio/wav"
	case "ogg":
		return "audio/ogg"
	}
	return "audio/mp4"
}

// Find returns the planned representation named profile.
func Find(plan []Representation, profile string) (Representation, bool) {
	for _, r := range plan {
		if r.Profile == profile {
			return r, true
		}
	}
	return Representation{}, false
}

// Effective picks the representation a download uses when the requested
// profile is not offered for this file. A source rule takes precedence for
// numeric requests. Otherwise never upscale (fall back to the
// original when the request is at or above the source quality), otherwise the
// best offered lossy profile at or below the request. Request names may come
// from either class ("160" for a book means "at most 160 kbps").
func Effective(plan []Representation, requested string) Representation {
	if r, ok := Find(plan, requested); ok {
		return r
	}
	want := kbps(requested)
	if want == 0 { // original or flac on a source that cannot offer it
		return plan[0]
	}
	// A rule selects the only alternative to the original. A lower numeric
	// preference should not result in downloading the entire lossless file.
	if len(plan) == 2 && plan[1].ruleTarget {
		return plan[1]
	}
	best := -1
	for i, r := range plan {
		if r.Passthrough || r.Profile == FLAC {
			continue
		}
		if k := kbps(r.Profile); k <= want && (best < 0 || k > kbps(plan[best].Profile)) {
			best = i
		}
	}
	if best >= 0 && !(plan[0].BitRate > 0 && plan[0].BitRate <= int64(want)*1000 && !losslessCodecs[plan[0].Codec]) {
		return plan[best]
	}
	return plan[0]
}

// ValidRequestProfile accepts any ladder name of any class.
func ValidRequestProfile(s string) bool {
	return slices.Contains(ladders[Music], s) || slices.Contains(ladders[Spoken], s)
}
