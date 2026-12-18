package worker

import (
	"fmt"
	"math"
)

// The H.264 level of a transcode is chosen in one place, here, because two
// processes must agree on it: the worker writes it into the stream (x264's
// -level) and MediaVault names it in the multivariant playlist's CODECS
// before any stream exists. A player that is told one level and given
// another may refuse the variant.

// H264Level is one row of ITU-T H.264 Table A-1.
type H264Level struct {
	// IDC is level_idc: ten times the level number (31 is 3.1).
	IDC int
	// MaxMBPS is the macroblock rate limit, MaxFS the frame size limit in
	// macroblocks.
	MaxMBPS float64
	MaxFS   int
	// MaxBR and MaxCPB are the bit rate (kbit/s) and coded picture buffer
	// (kbit) limits of the Baseline and Main profiles; High allows
	// h264HighFactor times as much.
	MaxBR, MaxCPB int
}

// H264Levels starts at 3.0, which every device that plays MediaVault's HLS
// takes.
var H264Levels = []H264Level{
	{30, 40500, 1620, 10000, 10000},
	{31, 108000, 3600, 14000, 14000},
	{32, 216000, 5120, 20000, 20000},
	{40, 245760, 8192, 20000, 25000},
	{41, 245760, 8192, 50000, 62500},
	{42, 522240, 8704, 50000, 62500},
	{50, 589824, 22080, 135000, 135000},
	{51, 983040, 36864, 240000, 240000},
	{52, 2073600, 36864, 240000, 240000},
	{60, 4177920, 139264, 240000, 240000},
	{61, 8355840, 139264, 480000, 480000},
	{62, 16711680, 139264, 800000, 800000},
}

// h264HighFactor is the High profile's cpbBrVclFactor (1250) over the
// Baseline/Main one (1000): the bit rate limits in bits are 1250 times the
// table's kbit values.
const h264HighFactor = 1250

// H264LevelFrameRateFallback is the frame rate the level assumes when the
// probe gives none.
const H264LevelFrameRateFallback = 60

// TranscodeBufSize is the VBV buffer (bits) of a transcode at target
// bitRate (bits per second): two seconds' worth. A segment of d seconds
// then holds at most maxRate*d + TranscodeBufSize bits.
func TranscodeBufSize(bitRate int) int { return 2 * bitRate }

// PickH264Level returns the level_idc of the lowest level from 3.0 up whose
// limits hold a High profile stream of w x h pixels at fps frames per
// second (the probe's frame rate; the fallback when it is unknown) with
// peak rate maxRate (bits per second) and VBV buffer bufSize (bits): frame
// size in macroblocks, each dimension at most sqrt(8 * MaxFS) macroblocks,
// macroblocks per second, MaxBR and MaxCPB. The highest level when none
// holds the stream.
func PickH264Level(w, h int, fps float64, maxRate, bufSize int) int {
	if fps <= 0 || math.IsNaN(fps) || math.IsInf(fps, 0) {
		fps = H264LevelFrameRateFallback
	}
	mbw, mbh := (w+15)/16, (h+15)/16
	fs := mbw * mbh
	for _, l := range H264Levels {
		side := math.Sqrt(8 * float64(l.MaxFS))
		if fs <= l.MaxFS && float64(mbw) <= side && float64(mbh) <= side &&
			float64(fs)*fps <= l.MaxMBPS &&
			int64(maxRate) <= int64(l.MaxBR)*h264HighFactor && int64(bufSize) <= int64(l.MaxCPB)*h264HighFactor {
			return l.IDC
		}
	}
	return H264Levels[len(H264Levels)-1].IDC
}

// H264LevelName is the level number of a level_idc ("3.1" for 31), as
// x264's -level takes it.
func H264LevelName(idc int) string { return fmt.Sprintf("%d.%d", idc/10, idc%10) }
