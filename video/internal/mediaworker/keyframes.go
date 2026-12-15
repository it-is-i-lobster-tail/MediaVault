package mediaworker

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

func (s *Server) handleKeyframes(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	extendWriteDeadline(w, s.cfg.QueueWait+s.cfg.KeyframesTimeout+time.Minute)
	var req worker.KeyframesRequest
	res, err := func() (*worker.KeyframesResult, error) {
		if err := s.decodeJSON(w, r, &req); err != nil {
			return nil, err
		}
		if req.Stream < 0 || req.Stream > 100_000 {
			return nil, badRequest("stream out of range")
		}
		runOn := s.runJob
		switch req.Priority {
		case "":
		case worker.PriorityInteractive:
			runOn = s.runInteractive
		default:
			return nil, badRequest("priority must be absent or interactive")
		}
		var res *worker.KeyframesResult
		err := runOn(r.Context(), s.cfg.KeyframesTimeout, func(ctx context.Context, dir string) error {
			var err error
			res, err = s.keyframes(ctx, dir, req)
			return err
		})
		return res, err
	}()
	s.logRequest(r, start, req.Root, req.Path, err, "stream", req.Stream, "interactive", req.Priority != "")
	if clientGone(r, err) {
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) keyframes(ctx context.Context, dir string, req worker.KeyframesRequest) (*worker.KeyframesResult, error) {
	f, _, err := s.openInput(req.Root, req.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	p, err := s.ffprobe(ctx, dir, f, mediaFormats)
	if err != nil {
		return nil, err
	}
	var st *ffStream
	for i := range p.Streams {
		if p.Streams[i].Index.str() != "" && p.Streams[i].Index.int() == int64(req.Stream) {
			st = &p.Streams[i]
			break
		}
	}
	switch {
	case st == nil:
		return nil, &jobError{code: worker.CodeNotFound, msg: "no such stream"}
	case st.CodecType.str() != "video" || st.Disposition.get("attached_pic") == "1":
		return nil, badRequest("stream is not a video stream")
	}
	startUS, _ := p.Format.StartTime.micros()

	kp := &keyframeParser{}
	args := keyframesArgs(keyframesOptions{Input: inputURL, Formats: mediaFormats, Threads: s.threads, Stream: req.Stream})
	res, err := run(ctx, s.cfg.FFprobePath, args, runOpts{Dir: dir, Input: f, Stdout: kp})
	switch {
	case errors.Is(err, errTooManyKeyframes):
		return nil, &jobError{code: worker.CodeUnsupported, msg: "too many keyframes"}
	case errors.Is(err, errKeyframeLine):
		return nil, &jobError{code: worker.CodeFailed, msg: "unreadable ffprobe output", err: err}
	case err != nil:
		return nil, s.childError(ctx, "ffprobe", res, err)
	}
	if err := kp.flush(); err != nil {
		return nil, &jobError{code: worker.CodeFailed, msg: "unreadable ffprobe output", err: err}
	}

	// Protocol timeline, whole milliseconds rounded down: a keyframe
	// planned at t lies in [t, t+1ms), which is what HLS runs rely on
	// when they seek to it.
	times, gop := keyframeTimes(kp.times, kp.gopBytes, startUS)

	dur := st.Duration.ms()
	if dur <= 0 {
		dur = p.Format.Duration.ms()
	}
	// A file without a declared duration (Matroska written to a pipe, a
	// live capture), or one whose declaration ends before its own last
	// keyframe, gets the end of the last packet the scan saw: the segment
	// plan needs to know where the stream ends, and cuemarkd refuses a
	// keyframe after it.
	if kp.sawEnd {
		end := ceilDiv(kp.endUS-startUS, 1000)
		if dur <= 0 || (len(times) > 0 && dur < times[len(times)-1]) {
			dur = max(dur, end)
		}
	}
	return &worker.KeyframesResult{TimesMS: times, DurationMS: max(dur, 0), GOPBytes: gop}, nil
}

// keyframeTimes turns keyframe times (µs, decode order) into the
// protocol's sorted, distinct milliseconds, carrying each keyframe's byte
// count along; keyframes falling on the same millisecond pool their bytes.
func keyframeTimes(us, bytes []int64, startUS int64) ([]int64, []int64) {
	type kf struct{ ms, bytes int64 }
	all := make([]kf, len(us))
	for i, u := range us {
		all[i] = kf{max(floorDiv(u-startUS, 1000), 0), bytes[i]}
	}
	slices.SortStableFunc(all, func(a, b kf) int { return cmp.Compare(a.ms, b.ms) })
	times := make([]int64, 0, len(all))
	gop := make([]int64, 0, len(all))
	for _, k := range all {
		if n := len(times); n > 0 && times[n-1] == k.ms {
			gop[n-1] += k.bytes
			continue
		}
		times, gop = append(times, k.ms), append(gop, k.bytes)
	}
	return times, gop
}

func ceilDiv(a, b int64) int64 { return -floorDiv(-a, b) }

func floorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && (a < 0) != (b < 0) {
		q--
	}
	return q
}

var (
	errTooManyKeyframes = errors.New("too many keyframes")
	errKeyframeLine     = errors.New("bad packet line")
)

// maxKeyframeLine caps one line of ffprobe's packet listing.
const maxKeyframeLine = 4096

// maxPacketDurationUS ignores absurd packet durations (an hour) when
// working out where a stream ends.
const maxPacketDurationUS = 3600 * 1_000_000

// keyframeParser reads ffprobe's compact packet listing as it streams
// ("packet|pts_time=1.234000|dts_time=1.200000|duration_time=0.041667|flags=K__")
// and keeps the times of keyframes and the end of the latest packet, so the
// whole listing (one line per packet) is never held in memory.
type keyframeParser struct {
	line  []byte
	times []int64
	// gopBytes[i] sums the packet sizes from keyframe i (in decode order)
	// up to the next one; lead counts those before the first keyframe.
	gopBytes []int64
	lead     int64
	// endUS is the latest packet end (time plus duration) seen, on the
	// file's own timeline; sawEnd says there was one.
	endUS  int64
	sawEnd bool
}

func (k *keyframeParser) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			k.line = append(k.line, p...)
			if len(k.line) > maxKeyframeLine {
				return 0, errKeyframeLine
			}
			break
		}
		k.line = append(k.line, p[:i]...)
		p = p[i+1:]
		if err := k.parse(k.line); err != nil {
			return 0, err
		}
		k.line = k.line[:0]
	}
	return n, nil
}

func (k *keyframeParser) flush() error {
	if len(k.line) == 0 {
		return nil
	}
	err := k.parse(k.line)
	k.line = k.line[:0]
	return err
}

func (k *keyframeParser) parse(line []byte) error {
	if len(line) > maxKeyframeLine {
		return errKeyframeLine
	}
	l := strings.TrimSpace(string(line))
	rest, ok := strings.CutPrefix(l, "packet|")
	if !ok {
		return nil // side data or other sections: not ours
	}
	var pts, dts, dur, size, flags string
	for _, kv := range strings.Split(rest, "|") {
		key, val, _ := strings.Cut(kv, "=")
		switch key {
		case "pts_time":
			pts = val
		case "dts_time":
			dts = val
		case "duration_time":
			dur = val
		case "size":
			size = val
		case "flags":
			flags = val
		}
	}
	us, ok := flex(pts).micros()
	if !ok {
		if us, ok = flex(dts).micros(); !ok {
			return nil
		}
	}
	end := us
	if d, ok := flex(dur).micros(); ok && d > 0 && d < maxPacketDurationUS {
		end += d
	}
	if !k.sawEnd || end > k.endUS {
		k.endUS, k.sawEnd = end, true
	}
	n, _ := strconv.ParseInt(size, 10, 64)
	n = max(n, 0)
	// K: keyframe; D: to be discarded by the decoder.
	if !strings.Contains(flags, "K") || strings.Contains(flags, "D") {
		if len(k.gopBytes) > 0 {
			k.gopBytes[len(k.gopBytes)-1] += n
		} else {
			k.lead += n
		}
		return nil
	}
	if len(k.times) >= worker.MaxKeyframes {
		return errTooManyKeyframes
	}
	k.times = append(k.times, us)
	if len(k.gopBytes) == 0 {
		n += k.lead
	}
	k.gopBytes = append(k.gopBytes, n)
	return nil
}
