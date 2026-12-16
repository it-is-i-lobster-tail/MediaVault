package mediaworker

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"strconv"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// A copied HEVC rendition's init segment carries an hvcC that ffmpeg's MP4
// muxer builds from the stream's extradata, and a player compares it with
// the playlist's CODECS. Its general profile, tier and level come from the
// extradata: verbatim from an hvcC (the record's own header, which no
// ffmpeg version recomputes), or, for Annex B extradata (MPEG-TS, raw
// HEVC), combined from the VPS and SPS as the muxer combines them. The
// worker reads them here so cuemarkd can name exactly that in CODECS;
// x265 and other encoders disagree on the constraint flags, so no guess
// from the profile name is right for every file.

// hevcConfigArgs reads one stream's extradata (ffprobe prints it as a hex
// dump only with -show_data). A separate call from probeArgs because
// -show_data there would also dump every stream's extradata, attachments
// (whole font files) included.
func hevcConfigArgs(input string, formats []string, threads, stream int) []string {
	args := commonInputArgs(formats, threads)
	return append(args,
		"-print_format", "json",
		"-select_streams", strconv.Itoa(stream),
		"-show_entries", "stream=index,extradata",
		"-show_data",
		"-i", input,
	)
}

// hevcConfig reads the HEVC configuration of stream from f. A failure is
// not the file's verdict: the probe then has none and cuemarkd falls back
// to the profile's usual flags; only a cancelled or timed-out job is an
// error.
func (s *Server) hevcConfig(ctx context.Context, dir string, f *os.File, stream int) (*worker.HEVCConfig, error) {
	res, err := run(ctx, s.cfg.FFprobePath, hevcConfigArgs(inputURL, mediaFormats, s.threads, stream), runOpts{Dir: dir, Input: f})
	if err != nil {
		if ctx.Err() != nil {
			return nil, s.childError(ctx, "ffprobe", res, err)
		}
		s.log.InfoContext(ctx, "hevc configuration unreadable", "stream", stream, "err", err)
		return nil, nil
	}
	return parseHEVCConfigOutput(res.Stdout, stream), nil
}

// parseHEVCConfigOutput reads hevcConfigArgs' output for stream.
func parseHEVCConfigOutput(out []byte, stream int) *worker.HEVCConfig {
	var doc struct {
		Streams []struct {
			Index     flex   `json:"index"`
			Extradata string `json:"extradata"`
		} `json:"streams"`
	}
	if json.Unmarshal(out, &doc) != nil {
		return nil
	}
	for _, st := range doc.Streams {
		if st.Index.int() != int64(stream) {
			continue
		}
		b, err := parseHexdump(strings.TrimPrefix(st.Extradata, "\n"))
		if err != nil {
			return nil
		}
		return parseHEVCConfig(b)
	}
	return nil
}

// parseHEVCConfig reads the general profile, tier and level from HEVC
// extradata: an HEVCDecoderConfigurationRecord (first byte 1) or Annex B
// parameter sets. nil when it holds neither.
func parseHEVCConfig(b []byte) *worker.HEVCConfig {
	if len(b) >= 23 && b[0] == 1 {
		c := ptlConfig(b[1:13])
		return &c
	}
	nals := annexBUnits(b)
	if nals == nil {
		return nil
	}
	// As ffmpeg's hvcC writer: every flag only if every parameter set
	// sets it, the highest tier, profile and level, the last space.
	acc := worker.HEVCConfig{Compatibility: 0xffffffff, Constraints: 1<<48 - 1}
	found := false
	for _, typ := range []byte{hevcNALVPS, hevcNALSPS} {
		for _, n := range nals {
			if len(n) < 2 || (n[0]>>1)&0x3f != typ || (n[0]&1)<<5|n[1]>>3 != 0 {
				continue // another type, or a layer other than the base
			}
			rbsp := unescapeRBSP(n[2:])
			// VPS: vps_video_parameter_set_id .. vps_reserved_0xffff_16bits
			// take 32 bits before the profile_tier_level; SPS: its
			// sps_video_parameter_set_id, sps_max_sub_layers_minus1 and
			// sps_temporal_id_nesting_flag take 8.
			off := 4
			if typ == hevcNALSPS {
				off = 1
			}
			if len(rbsp) < off+12 {
				continue
			}
			p := ptlConfig(rbsp[off : off+12])
			acc.ProfileSpace = p.ProfileSpace
			if acc.Tier < p.Tier {
				acc.LevelIDC = p.LevelIDC
			} else {
				acc.LevelIDC = max(acc.LevelIDC, p.LevelIDC)
			}
			acc.Tier = max(acc.Tier, p.Tier)
			acc.ProfileIDC = max(acc.ProfileIDC, p.ProfileIDC)
			acc.Compatibility &= p.Compatibility
			acc.Constraints &= p.Constraints
			found = true
		}
	}
	if !found {
		return nil
	}
	return &acc
}

// HEVC NAL unit types of the parameter sets the configuration comes from.
const (
	hevcNALVPS = 32
	hevcNALSPS = 33
)

// ptlConfig reads the 12 bytes of a general profile_tier_level, which an
// hvcC stores in the same layout from its second byte.
func ptlConfig(b []byte) worker.HEVCConfig {
	return worker.HEVCConfig{
		ProfileSpace:  int(b[0] >> 6),
		Tier:          int(b[0] >> 5 & 1),
		ProfileIDC:    int(b[0] & 0x1f),
		Compatibility: binary.BigEndian.Uint32(b[1:5]),
		Constraints:   uint64(binary.BigEndian.Uint16(b[5:7]))<<32 | uint64(binary.BigEndian.Uint32(b[7:11])),
		LevelIDC:      int(b[11]),
	}
}

// annexBUnits splits Annex B bytes at their start codes; nil when b does
// not start with one.
func annexBUnits(b []byte) [][]byte {
	start := func(i int) int { // length of a start code at i, else 0
		switch {
		case i+3 <= len(b) && b[i] == 0 && b[i+1] == 0 && b[i+2] == 1:
			return 3
		case i+4 <= len(b) && b[i] == 0 && b[i+1] == 0 && b[i+2] == 0 && b[i+3] == 1:
			return 4
		}
		return 0
	}
	n := start(0)
	if n == 0 {
		return nil
	}
	var out [][]byte
	from := n
	for i := n; i < len(b); i++ {
		if k := start(i); k > 0 {
			out = append(out, b[from:i])
			from = i + k
			i += k - 1
		}
	}
	return append(out, b[from:])
}

// unescapeRBSP drops the emulation prevention bytes (the 3 of 00 00 03).
func unescapeRBSP(b []byte) []byte {
	out := make([]byte, 0, len(b))
	zeros := 0
	for _, x := range b {
		if zeros >= 2 && x == 3 {
			zeros = 0
			continue
		}
		if x == 0 {
			zeros++
		} else {
			zeros = 0
		}
		out = append(out, x)
	}
	return out
}
