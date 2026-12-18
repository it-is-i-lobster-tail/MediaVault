package ctl

import (
	"slices"
	"sort"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// deviceProfiles are the capabilities mediavaultctl claims when it stands in
// for a device (`--device-profile`). They approximate what AVPlayer on each
// device class plays, so that `check playback` exercises the same decisions
// the app will get. `limited` is a deliberately poor client: H.264 SDR up to
// 1080p with stereo AAC, which forces HLS with audio conversion for most
// files.
var deviceProfiles = map[string]apigen.Capabilities{
	"iphone": {
		VideoCodecs: []apigen.VideoCodec{apigen.H264, apigen.Hevc},
		Hdr:         &[]apigen.VideoRange{apigen.VideoRangeSdr, apigen.VideoRangeHdr10, apigen.VideoRangeHlg, apigen.VideoRangeDolbyVision},
		MaxWidth:    3840, MaxHeight: 2160,
		AudioCodecs:      []apigen.AudioCodec{apigen.AudioCodecAac, apigen.AudioCodecAc3, apigen.AudioCodecEac3, apigen.AudioCodecAlac, apigen.AudioCodecFlac, apigen.AudioCodecMp3},
		MaxAudioChannels: 6,
		Containers:       &[]apigen.DirectPlayContainer{apigen.Mp4, apigen.Mov},
	},
	"ipad": {
		VideoCodecs: []apigen.VideoCodec{apigen.H264, apigen.Hevc},
		Hdr:         &[]apigen.VideoRange{apigen.VideoRangeSdr, apigen.VideoRangeHdr10, apigen.VideoRangeHlg, apigen.VideoRangeDolbyVision},
		MaxWidth:    3840, MaxHeight: 2160,
		AudioCodecs:      []apigen.AudioCodec{apigen.AudioCodecAac, apigen.AudioCodecAc3, apigen.AudioCodecEac3, apigen.AudioCodecAlac, apigen.AudioCodecFlac, apigen.AudioCodecMp3},
		MaxAudioChannels: 6,
		Containers:       &[]apigen.DirectPlayContainer{apigen.Mp4, apigen.Mov},
	},
	"mac": {
		VideoCodecs: []apigen.VideoCodec{apigen.H264, apigen.Hevc, apigen.Av1},
		Hdr:         &[]apigen.VideoRange{apigen.VideoRangeSdr, apigen.VideoRangeHdr10, apigen.VideoRangeHlg, apigen.VideoRangeDolbyVision},
		MaxWidth:    7680, MaxHeight: 4320,
		AudioCodecs:      []apigen.AudioCodec{apigen.AudioCodecAac, apigen.AudioCodecAc3, apigen.AudioCodecEac3, apigen.AudioCodecAlac, apigen.AudioCodecFlac, apigen.AudioCodecMp3, apigen.AudioCodecOpus},
		MaxAudioChannels: 8,
		Containers:       &[]apigen.DirectPlayContainer{apigen.Mp4, apigen.Mov},
	},
	"appletv-hd": {
		VideoCodecs: []apigen.VideoCodec{apigen.H264},
		Hdr:         &[]apigen.VideoRange{apigen.VideoRangeSdr},
		MaxWidth:    1920, MaxHeight: 1080,
		MaxVideoBitRate:  ptr(int64(40_000_000)),
		AudioCodecs:      []apigen.AudioCodec{apigen.AudioCodecAac, apigen.AudioCodecAc3, apigen.AudioCodecEac3, apigen.AudioCodecAlac, apigen.AudioCodecMp3},
		MaxAudioChannels: 6,
		Containers:       &[]apigen.DirectPlayContainer{apigen.Mp4, apigen.Mov},
	},
	"appletv-4k": {
		VideoCodecs: []apigen.VideoCodec{apigen.H264, apigen.Hevc},
		Hdr:         &[]apigen.VideoRange{apigen.VideoRangeSdr, apigen.VideoRangeHdr10, apigen.VideoRangeHdr10Plus, apigen.VideoRangeHlg, apigen.VideoRangeDolbyVision},
		MaxWidth:    3840, MaxHeight: 2160,
		AudioCodecs:      []apigen.AudioCodec{apigen.AudioCodecAac, apigen.AudioCodecAc3, apigen.AudioCodecEac3, apigen.AudioCodecAlac, apigen.AudioCodecFlac, apigen.AudioCodecMp3},
		MaxAudioChannels: 8,
		Containers:       &[]apigen.DirectPlayContainer{apigen.Mp4, apigen.Mov},
	},
	// h264-1080 is a device that plays only H.264 SDR up to 1080p but
	// otherwise what an Apple TV does: anything else is transcoded.
	"h264-1080": {
		VideoCodecs: []apigen.VideoCodec{apigen.H264},
		Hdr:         &[]apigen.VideoRange{apigen.VideoRangeSdr},
		MaxWidth:    1920, MaxHeight: 1080,
		AudioCodecs:      []apigen.AudioCodec{apigen.AudioCodecAac, apigen.AudioCodecAc3, apigen.AudioCodecEac3, apigen.AudioCodecAlac, apigen.AudioCodecFlac, apigen.AudioCodecMp3},
		MaxAudioChannels: 6,
		Containers:       &[]apigen.DirectPlayContainer{apigen.Mp4, apigen.Mov},
	},
	"limited": {
		VideoCodecs: []apigen.VideoCodec{apigen.H264},
		Hdr:         &[]apigen.VideoRange{apigen.VideoRangeSdr},
		MaxWidth:    1920, MaxHeight: 1080,
		AudioCodecs:      []apigen.AudioCodec{apigen.AudioCodecAac},
		MaxAudioChannels: 2,
		Containers:       &[]apigen.DirectPlayContainer{apigen.Mp4},
	},
}

// defaultProfile is the profile of `play` without --device-profile.
const defaultProfile = "appletv-4k"

// profileNames lists the profiles, sorted.
func profileNames() []string {
	out := make([]string, 0, len(deviceProfiles))
	for n := range deviceProfiles {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// capabilities returns a copy of a profile, safe to modify.
func capabilities(name string) (apigen.Capabilities, bool) {
	c, ok := deviceProfiles[name]
	if !ok {
		return c, false
	}
	c.VideoCodecs = slices.Clone(c.VideoCodecs)
	c.AudioCodecs = slices.Clone(c.AudioCodecs)
	if c.Hdr != nil {
		c.Hdr = ptr(slices.Clone(*c.Hdr))
	}
	if c.Containers != nil {
		c.Containers = ptr(slices.Clone(*c.Containers))
	}
	if c.MaxVideoBitRate != nil {
		c.MaxVideoBitRate = ptr(*c.MaxVideoBitRate)
	}
	return c, true
}

// obviouslyPlayable reports whether a profile can certainly play a video
// stream without transcoding: an accepted codec, SDR, 8-bit, within the size
// limits. A 422 for such a stream is a server bug; for anything else the
// server's decision is not second-guessed. (The API does not say whether a
// stream is interlaced, which the server transcodes rather than copies; a
// 422 for interlaced H.264 is still a failure here, as it should be.)
func obviouslyPlayable(c apigen.Capabilities, v apigen.VideoStream) bool {
	if !slices.Contains(c.VideoCodecs, apigen.VideoCodec(v.Codec)) {
		return false
	}
	if v.VideoRange != nil && *v.VideoRange != apigen.VideoRangeSdr {
		return false
	}
	if v.BitDepth != nil && *v.BitDepth != 8 {
		return false
	}
	if c.MaxVideoBitRate != nil && *c.MaxVideoBitRate > 0 && (v.BitRate == nil || *v.BitRate > *c.MaxVideoBitRate) {
		return false
	}
	return v.Width <= c.MaxWidth && v.Height <= c.MaxHeight
}
