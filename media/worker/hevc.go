package worker

import (
	"fmt"
	"math"
	"math/bits"
	"strings"
)

// The HEVC level of an encoded download is chosen here, for the same
// reason as the H.264 level of a transcode (h264.go): the worker writes it
// into the stream (x265's level-idc) and MediaVault names it in the
// multivariant playlist's CODECS before any segment exists.

// HEVCLevel is one row of ITU-T H.265 Table A.8 (general tier and level
// limits) with Table A.9's luma sample rate, Main tier.
type HEVCLevel struct {
	// IDC is general_level_idc: thirty times the level number (123 is 4.1).
	IDC int
	// MaxLumaPs is the picture size limit and MaxLumaSr the sample rate
	// limit, in luma samples.
	MaxLumaPs int64
	MaxLumaSr int64
	// MaxBR and MaxCPB are the Main tier's bit rate (kbit/s) and coded
	// picture buffer (kbit) limits, which hevcVclFactor turns into bits for
	// the Main and Main 10 profiles.
	MaxBR, MaxCPB int64
}

// HEVCLevels starts at 3.0; every device that takes HEVC takes it.
var HEVCLevels = []HEVCLevel{
	{90, 552_960, 16_588_800, 6_000, 6_000},
	{93, 983_040, 33_177_600, 10_000, 10_000},
	{120, 2_228_224, 66_846_720, 12_000, 12_000},
	{123, 2_228_224, 133_693_440, 20_000, 20_000},
	{150, 8_912_896, 267_386_880, 25_000, 25_000},
	{153, 8_912_896, 534_773_760, 40_000, 40_000},
	{156, 8_912_896, 1_069_547_520, 60_000, 60_000},
	{180, 35_651_584, 1_069_547_520, 60_000, 60_000},
	{183, 35_651_584, 2_139_095_040, 120_000, 120_000},
	{186, 35_651_584, 4_278_190_080, 240_000, 240_000},
}

// hevcVclFactor is CpbBrVclFactor of the Main and Main 10 profiles: the
// limits in bits are 1000 times the table's kbit values. x265 checks its
// VBV settings against the same numbers.
const hevcVclFactor = 1000

// HEVCLevelFrameRateFallback is the frame rate the level assumes when the
// probe gives none.
const HEVCLevelFrameRateFallback = 60

// EncodeBufSize is the VBV buffer (bits) of an encoded download whose
// bit-rate ceiling is maxRate (bits per second): one and a half seconds of
// it. A segment of d seconds then holds at most maxRate*(d+1.5) bits. Not
// two seconds: at the high level's default 25 Mb/s that would be 50 Mbit,
// over level 5.1's 40 Mbit coded picture buffer, and 2160p would need level
// 5.2, which players built for 2160p60 (5.1) may refuse.
func EncodeBufSize(maxRate int) int { return maxRate + maxRate/2 }

// Container overhead an encoded download's segments carry beyond the coded
// pictures: a fragment's boxes per segment, and a sample entry in the trun
// box plus NAL length prefixes per frame.
const (
	encodedSegmentOverhead = 1024
	encodedFrameOverhead   = 64
	// encodedVBVSlack is how far, as a fraction, x265's VBV may let a span
	// exceed what its model allows (its rate control works on estimates
	// and corrects after the fact).
	encodedVBVSlack = 0.03
	// encodedOverheadFPS is the frame rate the overhead assumes when the
	// probe gives none.
	encodedOverheadFPS = 120
)

// EncodedMaxBytes bounds the bytes of an encoded download's video of durMS
// milliseconds cut into segments segments, at fps frames per second, with
// the bit-rate ceiling maxRate. The VBV lets an encode put at most
// maxRate*d + EncodeBufSize(maxRate) bits into any span of d seconds, so a
// segment of d seconds holds at most that; and since any segment may be
// the first of a run (a restart after a pause, a seek, a worker restart),
// whose buffer starts full, the whole video holds at most
// maxRate*duration + segments*EncodeBufSize(maxRate) bits, plus x265's VBV
// slack and the container's boxes. The average over the whole video can
// thus exceed the ceiling (by the buffer per segment at most: a quarter of
// it with 6-second segments), by design.
func EncodedMaxBytes(maxRate int, durMS int64, segments int, fps float64) int64 {
	if maxRate <= 0 || durMS <= 0 || segments <= 0 {
		return 0
	}
	if fps <= 0 || math.IsNaN(fps) || math.IsInf(fps, 0) {
		fps = encodedOverheadFPS
	}
	bits := float64(maxRate)*float64(durMS)/1000 + float64(segments)*float64(EncodeBufSize(maxRate))
	frames := math.Ceil(fps * float64(durMS) / 1000)
	return int64(math.Ceil(bits/8*(1+encodedVBVSlack))) + int64(segments)*encodedSegmentOverhead + int64(frames)*encodedFrameOverhead
}

// EncodedSegmentMaxBytes is EncodedMaxBytes of one segment of durMS
// milliseconds.
func EncodedSegmentMaxBytes(maxRate int, durMS int64, fps float64) int64 {
	return EncodedMaxBytes(maxRate, durMS, 1, fps)
}

// PickHEVCLevel returns general_level_idc of the lowest Main tier level
// from 3.0 up whose limits hold a Main or Main 10 stream of w x h pixels
// at fps frames per second (the probe's; the fallback when unknown) with
// VBV peak maxRate (bits per second) and buffer bufSize (bits): picture
// size, each dimension at most sqrt(8 * MaxLumaPs), sample rate, MaxBR and
// MaxCPB. The highest level when none holds the stream.
func PickHEVCLevel(w, h int, fps float64, maxRate, bufSize int) int {
	if fps <= 0 || math.IsNaN(fps) || math.IsInf(fps, 0) {
		fps = HEVCLevelFrameRateFallback
	}
	ps := int64(w) * int64(h)
	for _, l := range HEVCLevels {
		side := math.Sqrt(8 * float64(l.MaxLumaPs))
		if ps <= l.MaxLumaPs && float64(w) <= side && float64(h) <= side &&
			float64(ps)*fps <= float64(l.MaxLumaSr) &&
			int64(maxRate) <= l.MaxBR*hevcVclFactor && int64(bufSize) <= l.MaxCPB*hevcVclFactor {
			return l.IDC
		}
	}
	return HEVCLevels[len(HEVCLevels)-1].IDC
}

// HEVCLevelName is the level number of a general_level_idc ("4.1" for
// 123), as x265's level-idc takes it.
func HEVCLevelName(idc int) string {
	return fmt.Sprintf("%d.%d", idc/30, (idc%30)/3)
}

// HEVC profiles of an encoded download.
const (
	HEVCMain   = "main"
	HEVCMain10 = "main10"
)

// HEVCConfig is the general profile, tier and level of an HEVC stream as
// an MP4 muxer writes them into the hvcC of its sample entry: what a
// player compares the multivariant playlist's CODECS with. The worker
// reads it from the stream's configuration (VideoStream.HEVC).
type HEVCConfig struct {
	// ProfileSpace is general_profile_space (0 for every profile in use),
	// Tier general_tier_flag (0 Main, 1 High), ProfileIDC
	// general_profile_idc.
	ProfileSpace int `json:"profile_space"`
	Tier         int `json:"tier"`
	ProfileIDC   int `json:"profile_idc"`
	// Compatibility is the 32 general_profile_compatibility_flags as they
	// are stored, flag 0 the most significant bit.
	Compatibility uint32 `json:"compatibility"`
	// Constraints is the 48 bits of general_progressive_source_flag and
	// the constraint flags that follow it, as stored, in the low 48 bits.
	Constraints uint64 `json:"constraints"`
	// LevelIDC is general_level_idc.
	LevelIDC int `json:"level_idc"`
}

// Codecs is c's RFC 6381 CODECS string (ISO/IEC 14496-15 Annex E) under
// the sample entry entry (hvc1, hev1): the profile space as a letter
// (none for 0), the profile, the compatibility flags bit-reversed in hex,
// the tier (L or H) with the level, and the six constraint bytes in hex,
// trailing zero bytes left out.
func (c HEVCConfig) Codecs(entry string) string {
	var b strings.Builder
	b.WriteString(entry)
	b.WriteByte('.')
	if c.ProfileSpace > 0 && c.ProfileSpace < 4 {
		b.WriteByte(byte('A' + c.ProfileSpace - 1))
	}
	tier := 'L'
	if c.Tier == 1 {
		tier = 'H'
	}
	fmt.Fprintf(&b, "%d.%X.%c%d", c.ProfileIDC, bits.Reverse32(c.Compatibility), tier, c.LevelIDC)
	cons := make([]byte, 6)
	for i := range cons {
		cons[i] = byte(c.Constraints >> (40 - 8*i))
	}
	for len(cons) > 0 && cons[len(cons)-1] == 0 {
		cons = cons[:len(cons)-1]
	}
	for _, x := range cons {
		fmt.Fprintf(&b, ".%X", x)
	}
	return b.String()
}

// x265Constraints is the constraint field libx265 writes for progressive
// output: general_progressive_source_flag and
// general_frame_only_constraint_flag (0x90 in the first byte); it never
// sets general_non_packed_constraint_flag.
const x265Constraints = 0x90 << 40

// HEVCCodecs is the RFC 6381 CODECS string (ISO/IEC 14496-15 Annex E) of
// an encoded download's video, as the worker's libx265 writes it: the hvc1
// sample entry; general_profile_idc 1 (Main) or 2 (Main 10); the
// compatibility flags x265 sets (Main: profiles 1 and 2, 6 once
// bit-reversed; Main 10: profile 2, 4); Main tier and the level; and the
// constraint byte 90. The worker's tests read the init segment's hvcC and
// compare it with this string.
func HEVCCodecs(profile string, levelIDC int) string {
	c := HEVCConfig{ProfileIDC: 1, Compatibility: 1<<30 | 1<<29, Constraints: x265Constraints, LevelIDC: levelIDC}
	if profile == HEVCMain10 {
		c.ProfileIDC, c.Compatibility = 2, 1<<29
	}
	return c.Codecs("hvc1")
}
