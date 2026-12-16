package playback

import (
	"fmt"
	"slices"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// RFC 6381 codec strings for HLS CODECS, computed from the probe.
//
// Assumptions, because ffprobe does not report everything the strings
// encode:
//   - AVC: profile_idc and the constraint byte come from ffprobe's profile
//     name (Constrained Baseline 42E0, Main 4D40, High 6400, ...); the level
//     is ffprobe's level (level_idc, e.g. 40 for 4.0).
//   - HEVC: the probe's configuration (VideoStream.HEVC: profile space,
//     tier, profile, compatibility flags, constraint bytes and level as
//     the copy's hvcC carries them), which a player compares with CODECS.
//     A probe without it (stored before it existed, or unreadable) falls
//     back to ffprobe's level (general_level_idc, e.g. 120 for 4.0), Main
//     tier, the conventional compatibility flags of the profile (Main 6,
//     Main 10 4, Range Extensions 10) and the constraint byte "90"
//     (progressive, frame-only), which x265, the encoder of most HEVC
//     files, writes; others set the non-packed flag too ("B0").
//   - Dolby Vision: dvh1.PP.LL from the configuration record; a missing
//     level is guessed from resolution and frame rate.
//   - A missing level is guessed from the resolution.
//   - AV1 and VP9 strings are best effort (main profile, guessed level).

// videoCodecStrings returns CODECS and SUPPLEMENTAL-CODECS for the video.
func videoCodecStrings(v worker.VideoStream, depth int, dv bool) (codecs, supplemental string) {
	switch strings.ToLower(v.Codec) {
	case "h264":
		return avcCodec(v), ""
	case "hevc":
		h := hevcCodec(v, depth)
		if !dv {
			return h, ""
		}
		d := fmt.Sprintf("dvh1.%02d.%02d", v.DVProfile, dvLevel(v))
		if v.DVProfile == 5 {
			return d, ""
		}
		brand := map[int]string{1: "db1p", 2: "db2g", 4: "db4h"}[v.DVBLCompatID]
		if brand != "" {
			d += "/" + brand
		}
		return h, d
	case "av1":
		prof := 0
		switch strings.ToLower(v.Profile) {
		case "high":
			prof = 1
		case "professional":
			prof = 2
		}
		lvl := v.Level
		if lvl <= 0 || lvl > 31 {
			lvl = guessByArea(v, []int{4, 5, 8, 12, 16}) // seq_level_idx 3.0 .. 6.0
		}
		return fmt.Sprintf("av01.%d.%02dM.%02d", prof, lvl, depth), ""
	case "mpeg4":
		// MPEG-4 Part 2 (RFC 6381 mp4v.20 with the profile-and-level
		// indication): Simple Profile level 1 unless it is Advanced
		// Simple (level 0). Only direct play reports it; the HLS variant
		// carries no CODECS for it.
		if strings.Contains(strings.ToLower(v.Profile), "advanced simple") {
			return "mp4v.20.240", ""
		}
		return "mp4v.20.1", ""
	case "vp9":
		prof := 0
		if depth == 10 {
			prof = 2
		}
		return fmt.Sprintf("vp09.%02d.%02d.%02d", prof, guessByArea(v, []int{30, 31, 40, 50, 51}), depth), ""
	}
	return strings.ToLower(v.Codec), ""
}

// guessByArea picks a level for 480p, 720p, 1080p, 2160p and above.
func guessByArea(v worker.VideoStream, levels []int) int {
	area := v.Width * v.Height
	switch {
	case area <= 720*576:
		return levels[0]
	case area <= 1280*720:
		return levels[1]
	case area <= 1920*1088:
		return levels[2]
	case area <= 4096*2304:
		return levels[3]
	}
	return levels[4]
}

func avcCodec(v worker.VideoStream) string {
	var idc, constraint int
	switch strings.ToLower(v.Profile) {
	case "constrained baseline":
		idc, constraint = 66, 0xE0
	case "baseline":
		idc, constraint = 66, 0x00
	case "main":
		idc, constraint = 77, 0x40
	case "extended":
		idc = 88
	case "high", "progressive high":
		idc = 100
	case "constrained high":
		idc, constraint = 100, 0x0C
	case "high 10":
		idc = 110
	case "high 10 intra":
		idc, constraint = 110, 0x10
	case "high 4:2:2":
		idc = 122
	case "high 4:2:2 intra":
		idc, constraint = 122, 0x10
	case "high 4:4:4 predictive", "high 4:4:4":
		idc = 244
	case "high 4:4:4 intra":
		idc, constraint = 244, 0x10
	default:
		idc = 100
		if v.BitDepth == 10 {
			idc = 110
		}
	}
	lvl := v.Level
	if lvl <= 0 || lvl > 255 {
		lvl = guessByArea(v, []int{30, 31, 40, 51, 52})
	}
	return fmt.Sprintf("avc1.%02X%02X%02X", idc, constraint, lvl)
}

func hevcCodec(v worker.VideoStream, depth int) string {
	if v.HEVC != nil {
		return v.HEVC.Codecs("hvc1")
	}
	var idc int
	var compat string
	switch strings.ToLower(v.Profile) {
	case "main":
		idc, compat = 1, "6"
	case "main 10":
		idc, compat = 2, "4"
	case "main still picture":
		idc, compat = 3, "8"
	case "rext", "format range extensions", "main 4:2:2 10", "main 4:4:4", "main 4:4:4 10", "main 12":
		idc, compat = 4, "10"
	default:
		idc, compat = 1, "6"
		if depth == 10 {
			idc, compat = 2, "4"
		}
	}
	lvl := v.Level
	if lvl <= 0 || lvl > 255 {
		lvl = guessByArea(v, []int{90, 93, 120, 153, 183})
	}
	return fmt.Sprintf("hvc1.%d.%s.L%d.90", idc, compat, lvl)
}

// dvLevel is the configured Dolby Vision level, else a guess from
// resolution and frame rate (the levels' nominal pixel rates).
func dvLevel(v worker.VideoStream) int {
	if v.DVLevel > 0 {
		return v.DVLevel
	}
	fps := v.FrameRate
	switch {
	case v.Width <= 1280 && v.Height <= 720:
		if fps <= 24.5 {
			return 1
		}
		return 2
	case v.Width <= 1920 && v.Height <= 1080:
		switch {
		case fps <= 24.5:
			return 3
		case fps <= 30.5:
			return 4
		}
		return 5
	}
	switch {
	case fps <= 24.5:
		return 6
	case fps <= 30.5:
		return 7
	case fps <= 48.5:
		return 8
	}
	return 9
}

// audioCodecString is the RFC 6381 string of delivered audio.
func audioCodecString(codec, delivery, sourceProfile string) string {
	switch codec {
	case "aac":
		if delivery == DeliveryCopy {
			switch strings.ToLower(sourceProfile) {
			case "he-aac":
				return "mp4a.40.5"
			case "he-aacv2":
				return "mp4a.40.29"
			}
		}
		return "mp4a.40.2"
	case "ac3":
		return "ac-3"
	case "eac3":
		return "ec-3"
	case "alac":
		return "alac"
	case "flac":
		return "fLaC"
	case "mp3":
		return "mp4a.40.34"
	case "opus":
		return "Opus"
	}
	return codec
}

// apiAudioCodecs are the audio codec names the API reports (its AudioCodec
// enumeration); anything else is reported as "other".
var apiAudioCodecs = []string{"aac", "ac3", "eac3", "alac", "flac", "mp3", "opus", "dts", "truehd"}

// AudioCodecName maps a delivered audio codec (ffprobe's name) to the API's
// AudioCodec enumeration.
func AudioCodecName(codec string) string {
	c := strings.ToLower(codec)
	if slices.Contains(apiAudioCodecs, c) {
		return c
	}
	return "other"
}
