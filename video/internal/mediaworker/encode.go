package mediaworker

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// hdrMetadata reads the HDR10 static metadata of a PQ video stream from its
// first frame: what the decoder reports, which is the bitstream's SEI or,
// failing that, the container's boxes the demuxer attaches to frames. A
// stream without any gets none (and so does the encode); unreadable values
// are left out rather than guessed.
func (s *Server) hdrMetadata(ctx context.Context, dir string, f *os.File, stream int) (hdrMetadata, error) {
	res, err := run(ctx, s.cfg.FFprobePath, encodeProbeArgs(inputURL, mediaFormats, s.threads, stream), runOpts{Dir: dir, Input: f})
	if err != nil {
		return hdrMetadata{}, s.childError(ctx, "ffprobe", res, err)
	}
	return parseHDRMetadata(res.Stdout), nil
}

// parseHDRMetadata reads encodeProbeArgs' output.
func parseHDRMetadata(out []byte) hdrMetadata {
	type entry struct {
		Type         string   `json:"type"`
		SideDataList sideData `json:"side_data_list"`
	}
	// ffprobe nests the frame's side data entries only when the reading
	// also lists packets, so the frame comes among them.
	var doc struct {
		Frames []entry `json:"frames"`
		Both   []entry `json:"packets_and_frames"`
	}
	var md hdrMetadata
	if json.Unmarshal(out, &doc) != nil {
		return md
	}
	frames := doc.Frames
	for _, e := range doc.Both {
		if e.Type == "frame" {
			frames = append(frames, e)
		}
	}
	if len(frames) == 0 {
		return md
	}
	for _, sd := range frames[0].SideDataList {
		switch typ := strings.ToLower(sd.get("side_data_type")); {
		case strings.Contains(typ, "mastering display"):
			keys := []string{"green_x", "green_y", "blue_x", "blue_y", "red_x", "red_y", "white_point_x", "white_point_y"}
			ok := true
			for i, k := range keys {
				v, good := scaledRational(sd.get(k), 50000, 50000)
				ok = ok && good
				md.Display[i] = v
			}
			hi, good1 := scaledRational(sd.get("max_luminance"), 10000, 100_000_000)
			lo, good2 := scaledRational(sd.get("min_luminance"), 10000, 100_000_000)
			md.Display[8], md.Display[9] = hi, lo
			md.HasDisplay = ok && good1 && good2 && hi > 0 && lo < hi
			if !md.HasDisplay {
				md.Display = [10]int64{}
			}
		case strings.Contains(typ, "content light level"):
			cll, fall := sd["max_content"].int(), sd["max_average"].int()
			if cll > 0 && cll <= 65535 && fall >= 0 && fall <= 65535 {
				md.MaxCLL, md.MaxFALL, md.HasLight = cll, fall, true
			}
		}
	}
	return md
}

// scaledRational reads "num/den" (or a plain number) times scale, rounded
// down, and reports whether it lies in [0, limit].
func scaledRational(v string, scale, limit int64) (int64, bool) {
	r, ok := new(big.Rat).SetString(v)
	if !ok || r.Sign() < 0 {
		return 0, false
	}
	r.Mul(r, new(big.Rat).SetInt64(scale))
	n := new(big.Int).Quo(r.Num(), r.Denom())
	if !n.IsInt64() || n.Int64() > limit {
		return 0, false
	}
	return n.Int64(), true
}

// downloadHealth is the worker's download encoding as health reports it;
// nil when this ffmpeg cannot encode downloads.
func (s *Server) downloadHealth() *worker.HealthDownloads {
	if !s.x265 {
		return nil
	}
	c := &s.cfg
	return &worker.HealthDownloads{
		Preset:         c.DownloadX265Preset,
		CRF:            map[string]int{"high": c.DownloadCRFHigh, "medium": c.DownloadCRFMedium, "low": c.DownloadCRFLow},
		MaxRate:        map[string]int{"high": c.DownloadMaxRateHigh, "medium": c.DownloadMaxRateMedium, "low": c.DownloadMaxRateLow},
		RunningEncodes: int(s.hls.encodes.Load()),
		MaxEncodes:     c.MaxDownloadEncodes,
		CacheBytes:     s.hls.cache.Load(),
		CacheMaxBytes:  c.DownloadCacheBytes,
	}
}

// Defaults and bounds of the download encode settings.
const (
	defaultMaxDownloadEncodes  = 1
	maxDownloadEncodesLimit    = 16
	defaultDownloadCRFHigh     = 20
	defaultDownloadCRFMedium   = 19
	defaultDownloadCRFLow      = 19
	defaultDownloadMaxRateHigh = 25_000_000
	defaultDownloadMaxRateMed  = 10_000_000
	defaultDownloadMaxRateLow  = 5_000_000
)

// downloadDefaults fills and checks the download encode settings.
func downloadDefaults(cfg *Config) error {
	if cfg.MaxDownloadEncodes <= 0 {
		cfg.MaxDownloadEncodes = defaultMaxDownloadEncodes
	}
	if cfg.MaxDownloadEncodes > maxDownloadEncodesLimit {
		return fmt.Errorf("mediaworker: at most %d download encodes", maxDownloadEncodesLimit)
	}
	if cfg.DownloadX265Preset == "" {
		cfg.DownloadX265Preset = defaultX265Preset
	}
	if !x265Presets[cfg.DownloadX265Preset] {
		return fmt.Errorf("mediaworker: x265 preset %q is not one the worker allows", cfg.DownloadX265Preset)
	}
	for _, c := range []struct {
		v   *int
		def int
	}{{&cfg.DownloadCRFHigh, defaultDownloadCRFHigh}, {&cfg.DownloadCRFMedium, defaultDownloadCRFMedium}, {&cfg.DownloadCRFLow, defaultDownloadCRFLow}} {
		if *c.v == 0 {
			*c.v = c.def
		}
		if *c.v < 1 || *c.v > worker.MaxHLSVideoCRF {
			return fmt.Errorf("mediaworker: download CRF %d is not 1..%d", *c.v, worker.MaxHLSVideoCRF)
		}
	}
	for _, c := range []struct {
		v   *int
		def int
	}{{&cfg.DownloadMaxRateHigh, defaultDownloadMaxRateHigh}, {&cfg.DownloadMaxRateMedium, defaultDownloadMaxRateMed}, {&cfg.DownloadMaxRateLow, defaultDownloadMaxRateLow}} {
		if *c.v == 0 {
			*c.v = c.def
		}
		if *c.v < 1_000_000 || *c.v > maxTranscodeRate {
			return fmt.Errorf("mediaworker: download max rate %d is not 1000000..%d", *c.v, maxTranscodeRate)
		}
	}
	if cfg.DownloadCacheBytes < 0 {
		return errors.New("mediaworker: download cache bytes must not be negative")
	}
	return nil
}

// checkX265 decides whether this ffmpeg encodes downloads. Without
// libx265 it does not (logged; the encoded levels are then unavailable);
// with it, one frame of Main and one of Main 10 must encode with the job
// encoder's options, or the worker does not start: an image that lists
// libx265 but was built without its 10-bit library would otherwise fail
// every HDR download.
func (s *Server) checkX265(ctx context.Context, dir string, have map[string]map[string]bool) error {
	if !have["encoders"]["libx265"] || !have["filters"]["color"] {
		s.log.Warn("ffmpeg lacks libx265; downloads are not encoded (only the highest level is offered)")
		return nil
	}
	for _, rng := range []string{worker.HLSRangeSDR, worker.HLSRangePQ} {
		res, err := run(ctx, s.cfg.FFmpegPath, x265CheckArgs(rng), runOpts{Dir: dir})
		if err != nil {
			if res != nil {
				s.log.Error("libx265 start-up encode failed", "stderr", sanitizeStderr(string(res.Stderr)))
			}
			return &ToolError{Tool: "ffmpeg", Path: s.cfg.FFmpegPath,
				Err: fmt.Errorf("libx265 cannot encode %s (a 10-bit build is needed for HDR): %w", encodePixFmt(rng), err)}
		}
	}
	s.x265 = true
	return nil
}

// x265CheckArgs encodes one generated frame as the download encoder
// would (the color source, which the GPU check needs too), to nothing.
// The graph's output is labelled like the other start-up checks' inputs
// (startup-check), so a test's stand-in ffmpeg can tell it apart.
func x265CheckArgs(rng string) []string {
	e := encodeOptions{CRF: 28, Range: rng}
	return []string{"-nostdin", "-hide_banner", "-v", "error",
		"-filter_complex", "color=c=gray:s=256x144:r=25:d=1,format=" + encodePixFmt(rng) + "[startup-check]",
		"-map", "[startup-check]", "-frames:v", "1",
		"-c:v", "libx265", "-preset", "ultrafast", "-profile:v", x265Profile(rng),
		"-crf", strconv.Itoa(e.CRF), "-maxrate", "1000000", "-bufsize", strconv.Itoa(worker.EncodeBufSize(1_000_000)),
		"-x265-params", x265ParamString("3.0", e),
		"-f", "null", "-",
	}
}

// x265Profile is the profile of a range.
func x265Profile(rng string) string {
	if rng == worker.HLSRangeSDR {
		return worker.HEVCMain
	}
	return worker.HEVCMain10
}

// initContainers are the boxes on the way from an init segment's top to
// a track's sample table.
var initContainers = []string{"moov", "trak", "mdia", "minf", "stbl"}

// dropEmptySdtp removes every sdtp box (sample dependency flags) from the
// sample tables of an init segment and returns the result; init is not
// changed. In a fragmented file's init the sample tables hold no samples,
// so the box says nothing, but the MP4 muxer writes it only when the first
// fragment it saw before writing the init (delay_moov) held a disposable
// picture, which libx265 marks its non-reference B-pictures as: a one-frame
// init run, or a run whose first segment has none, would otherwise write
// another init than the rest. A box with entries is kept, so a malformed
// init stays different and is refused as before.
func dropEmptySdtp(init []byte) []byte {
	out, _ := dropSdtpIn(init, 0)
	return out
}

// dropSdtpIn rewrites the boxes of b at the given depth of initContainers.
func dropSdtpIn(b []byte, depth int) ([]byte, bool) {
	var out []byte
	changed := false
	for i := 0; i < len(b); {
		if i+8 > len(b) {
			return b, false
		}
		n := int(binary.BigEndian.Uint32(b[i:]))
		if n < 8 || i+n > len(b) {
			return b, false
		}
		typ, box := string(b[i+4:i+8]), b[i:i+n]
		switch {
		case depth == len(initContainers) && typ == "sdtp" && n == 12:
			// Version, flags and no entries.
			changed = true
			box = nil
		case depth < len(initContainers) && typ == initContainers[depth]:
			if body, ok := dropSdtpIn(box[8:], depth+1); ok {
				changed = true
				box = binary.BigEndian.AppendUint32(nil, uint32(8+len(body)))
				box = append(append(box, typ...), body...)
			}
		}
		out = append(out, box...)
		i += n
	}
	if !changed {
		return b, false
	}
	return out, true
}
