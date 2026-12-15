package playback

import (
	"fmt"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// TargetSegmentMs is the segment length the planner aims for.
const TargetSegmentMs = 6000

// Segments is an HLS segment plan: segment n covers [StartsMS[n],
// StartsMS[n+1]) and the last runs to DurationMs. Audio renditions use the
// same start times as video.
type Segments struct {
	StartsMS   []int64
	DurationMs int64
}

// PlanSegments cuts at the first keyframe at least TargetSegmentMs after the
// previous cut; long GOPs simply make long segments. The first segment
// starts at 0 even when the first keyframe is a little later (the worker's
// timeline puts the file's start at 0). Keyframes at or past the duration
// are ignored. An empty or unordered keyframe list is an error.
func PlanSegments(keyframesMS []int64, durationMs int64) (Segments, error) {
	if len(keyframesMS) == 0 {
		return Segments{}, unsupported(ReasonNoKeyframes, "the video stream has no keyframes")
	}
	for i, k := range keyframesMS {
		if k < 0 || (i > 0 && k <= keyframesMS[i-1]) {
			return Segments{}, fmt.Errorf("playback: keyframe times are not strictly increasing at %d", i)
		}
	}
	starts := []int64{0}
	last := int64(0)
	for _, k := range keyframesMS {
		if durationMs > 0 && k >= durationMs {
			break
		}
		if k >= last+TargetSegmentMs {
			starts = append(starts, k)
			last = k
		}
	}
	if len(starts) > worker.MaxHLSSegments {
		return Segments{}, unsupported(ReasonMedia, "the file would need more than %d segments", worker.MaxHLSSegments)
	}
	if durationMs <= last {
		// Unknown or inconsistent duration: give the last segment a nominal
		// length rather than none.
		durationMs = last + TargetSegmentMs
	}
	return Segments{StartsMS: starts, DurationMs: durationMs}, nil
}

// fmp4Overhead pads a measured video peak for the fragments' own boxes
// (moof, trun entries), about 1-3% of a segment at typical rates.
const fmp4Overhead = 1.03

// SegmentPeakBitRate measures the highest bit rate of any planned segment
// of copied video from the keyframe index's bytes per keyframe interval,
// padded for fMP4 boxes; 0 when the index has no byte counts. Segments are
// counted as lasting at least a second, so a short tail cannot inflate it.
func SegmentPeakBitRate(idx library.KeyframeIndex, seg Segments) int64 {
	if len(idx.GOPBytes) != len(idx.TimesMS) || len(idx.GOPBytes) == 0 || len(seg.StartsMS) == 0 {
		return 0
	}
	var peak float64
	k := 0
	for n, start := range seg.StartsMS {
		end := seg.DurationMs
		if n+1 < len(seg.StartsMS) {
			end = seg.StartsMS[n+1]
		}
		var bytes int64
		for ; k < len(idx.TimesMS) && (idx.TimesMS[k] < end || n+1 == len(seg.StartsMS)); k++ {
			bytes += idx.GOPBytes[k]
		}
		ms := max(end-start, 1000)
		peak = max(peak, float64(bytes)*8000/float64(ms))
	}
	return int64(peak * fmp4Overhead)
}

// minTailMs is the shortest last segment of a fixed plan with more than one
// segment; a shorter tail is folded into the segment before it, so every
// segment of such a plan lasts from minTailMs to under TargetSegmentMs +
// minTailMs. BANDWIDTH is a bound over the shortest segment, so a short tail
// would inflate it for the whole session.
const minTailMs = 3000

// FixedSegments is the plan of a transcoded session: segment n starts at
// n * TargetSegmentMs, up to the duration, with a tail shorter than
// minTailMs folded into the previous segment. The worker forces a keyframe
// at every start, so no keyframe index is needed. Every rendition of the
// session (each ladder rung, audio, subtitles) uses it.
func FixedSegments(durationMs int64) (Segments, error) {
	if durationMs <= 0 {
		return Segments{}, unsupported(ReasonMedia, "the file has no known duration")
	}
	// Checked before any arithmetic: the duration comes from a probe of an
	// untrusted file and may be near the int64 limit.
	if durationMs > int64(worker.MaxHLSSegments)*TargetSegmentMs+minTailMs-1 {
		return Segments{}, unsupported(ReasonMedia, "the file would need more than %d segments", worker.MaxHLSSegments)
	}
	n := (durationMs + TargetSegmentMs - 1) / TargetSegmentMs
	if n > 1 && durationMs-(n-1)*TargetSegmentMs < minTailMs {
		n--
	}
	starts := make([]int64, n)
	for i := range starts {
		starts[i] = int64(i) * TargetSegmentMs
	}
	return Segments{StartsMS: starts, DurationMs: durationMs}, nil
}

// Len is the number of segments.
func (s Segments) Len() int { return len(s.StartsMS) }

// SegmentDurationMs is the length of segment n.
func (s Segments) SegmentDurationMs(n int) int64 {
	if n+1 < len(s.StartsMS) {
		return s.StartsMS[n+1] - s.StartsMS[n]
	}
	return s.DurationMs - s.StartsMS[n]
}

// TargetDuration is EXT-X-TARGETDURATION: the longest segment in whole
// seconds, rounded up.
func (s Segments) TargetDuration() int64 {
	var longest int64
	for n := range s.StartsMS {
		longest = max(longest, s.SegmentDurationMs(n))
	}
	return max((longest+999)/1000, 1)
}
