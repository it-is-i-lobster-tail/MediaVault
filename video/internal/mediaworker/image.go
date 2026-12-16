package mediaworker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Source picture bounds, checked from the probe before any decoding.
const (
	maxSourceSide   = 16384
	maxSourcePixels = 100_000_000
	maxJPEGBytes    = 32 << 20
	maxFrameAtMS    = 1000 * 60 * 60 * 24 * 7
)

func validateImageRequest(req *worker.ImageRequest) error {
	switch req.Source {
	case worker.SourceFile, worker.SourceEmbedded, worker.SourceFrame:
	default:
		return &jobError{code: worker.CodeBadRequest, msg: "source must be file, embedded or frame"}
	}
	if n := len(req.Widths); n < 1 || n > worker.MaxImageWidths {
		return &jobError{code: worker.CodeBadRequest, msg: fmt.Sprintf("widths must have 1 to %d entries", worker.MaxImageWidths)}
	}
	for _, w := range req.Widths {
		if w < worker.MinImageWidth || w > worker.MaxImageWidth {
			return &jobError{code: worker.CodeBadRequest, msg: fmt.Sprintf("each width must be %d..%d", worker.MinImageWidth, worker.MaxImageWidth)}
		}
	}
	if req.FrameAtMS < 0 || req.FrameAtMS > maxFrameAtMS {
		return &jobError{code: worker.CodeBadRequest, msg: "frame_at_ms out of range"}
	}
	return nil
}

func (s *Server) handleImage(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var req worker.ImageRequest
	res, err := func() (*worker.ImageResult, error) {
		if err := s.decodeJSON(w, r, &req); err != nil {
			return nil, err
		}
		if err := validateImageRequest(&req); err != nil {
			return nil, err
		}
		var res *worker.ImageResult
		err := s.runJob(r.Context(), s.cfg.ImageTimeout, func(ctx context.Context, dir string) error {
			var err error
			res, err = s.imageFile(ctx, dir, req)
			return err
		})
		return res, err
	}()
	s.logRequest(r, start, req.Root, req.Path, err, "source", req.Source)
	if clientGone(r, err) {
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// pickedStream is the stream an image job decodes and its display size.
type pickedStream struct {
	index         int
	width, height int // display dimensions
	rotation      int // clockwise quarter turns to apply: 0, 90, 180, 270
}

func (s *Server) imageFile(ctx context.Context, dir string, req worker.ImageRequest) (*worker.ImageResult, error) {
	f, _, err := s.openInput(req.Root, req.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	formats := mediaFormats
	if req.Source == worker.SourceFile {
		formats = imageFormats
	}
	p, err := s.ffprobe(ctx, dir, f, formats)
	if err != nil {
		return nil, err
	}
	ps, err := pickStream(p, req.Source)
	if err != nil {
		return nil, err
	}

	var seek int64
	if req.Source == worker.SourceFrame {
		seek = frameSeek(req.FrameAtMS, p.Format.Duration.ms())
	}

	outs, slot := planOutputs(req.Widths, ps.width, ps.height)

	for i := range outs {
		outs[i].Output = "file:" + filepath.Join(dir, "out"+itoa(i)+".jpg")
	}

	jpegs, err := s.renderImages(ctx, dir, f, formats, ps, seek, outs)
	if err != nil && seek > 0 && errors.Is(err, errNoFrame) {
		// Seeking past the last decodable frame yields nothing; the start
		// of the file is a better thumbnail than an error.
		jpegs, err = s.renderImages(ctx, dir, f, formats, ps, 0, outs)
	}
	if err != nil {
		return nil, err
	}

	res := &worker.ImageResult{SourceWidth: ps.width, SourceHeight: ps.height}
	for _, i := range slot {
		res.Images = append(res.Images, worker.Image{Width: outs[i].Width, Height: outs[i].Height, JPEG: jpegs[i]})
	}
	return res, nil
}

var errNoFrame = errors.New("ffmpeg produced no frame")

func (s *Server) renderImages(ctx context.Context, dir string, f *os.File, formats []string, ps pickedStream, seek int64, outs []scaleOutput) ([][]byte, error) {
	files := make([]string, len(outs))
	for i, o := range outs {
		files[i] = strings.TrimPrefix(o.Output, "file:")
		os.Remove(files[i])
	}
	args := imageArgs(imageOptions{
		Input:       inputURL,
		Formats:     formats,
		SeekMS:      seek,
		StreamIndex: ps.index,
		Rotation:    ps.rotation,
		Threads:     s.threads,
		Outputs:     outs,
	})
	res, err := run(ctx, s.cfg.FFmpegPath, args, runOpts{Dir: dir, Input: f, Outputs: files, MaxOutputBytes: maxJPEGBytes})
	if err != nil {
		return nil, s.childError(ctx, "ffmpeg", res, err)
	}
	jpegs := make([][]byte, len(outs))
	for i, name := range files {
		b, err := readCapped(name, maxJPEGBytes)
		switch {
		case errors.Is(err, fs.ErrNotExist) || (err == nil && len(b) == 0):
			return nil, &jobError{code: worker.CodeFailed, msg: "no frame could be decoded", err: errNoFrame}
		case errors.Is(err, errOutputTooLarge):
			return nil, &jobError{code: worker.CodeUnsupported, msg: "ffmpeg output too large", err: err}
		case err != nil:
			return nil, &jobError{code: worker.CodeInternal, msg: "reading output", err: err}
		}
		jpegs[i] = b
	}
	return jpegs, nil
}

// readCapped reads a child's output file, refusing one over limit bytes
// with errOutputTooLarge.
func readCapped(name string, limit int64) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s: %w (over %d bytes)", filepath.Base(name), errOutputTooLarge, limit)
	}
	return b, nil
}

// pickStream chooses the stream to decode and checks its dimensions.
func pickStream(p *ffProbe, source string) (pickedStream, error) {
	var chosen *ffStream
	for i := range p.Streams {
		st := &p.Streams[i]
		if st.CodecType.str() != "video" {
			continue
		}
		pic := st.Disposition.get("attached_pic") == "1"
		switch source {
		case worker.SourceFile:
			if chosen == nil {
				chosen = st
			}
		case worker.SourceFrame:
			if !pic && chosen == nil {
				chosen = st
			}
		case worker.SourceEmbedded:
			if !pic {
				continue
			}
			name := strings.ToLower(st.Tags.get("filename") + " " + st.Tags.get("title") + " " + st.Tags.get("comment"))
			if chosen == nil || (strings.Contains(name, "cover") && !strings.Contains(
				strings.ToLower(chosen.Tags.get("filename")+" "+chosen.Tags.get("title")+" "+chosen.Tags.get("comment")), "cover")) {
				chosen = st
			}
		}
	}
	if chosen == nil {
		switch source {
		case worker.SourceEmbedded:
			return pickedStream{}, &jobError{code: worker.CodeNotFound, msg: "no embedded cover"}
		default:
			return pickedStream{}, &jobError{code: worker.CodeUnsupported, msg: "no video stream"}
		}
	}
	w, h := chosen.Width.int(), chosen.Height.int()
	if w <= 0 || h <= 0 {
		return pickedStream{}, &jobError{code: worker.CodeUnsupported, msg: "unknown picture dimensions"}
	}
	if w > maxSourceSide || h > maxSourceSide || w*h > maxSourcePixels {
		return pickedStream{}, &jobError{code: worker.CodeUnsupported, msg: fmt.Sprintf("picture too large (%dx%d)", w, h)}
	}
	dw, dh := displaySize(int(w), int(h), chosen.SampleAspectRatio.str())
	var rot int
	for _, sd := range chosen.SideDataList {
		if strings.Contains(strings.ToLower(sd.get("side_data_type")), "display matrix") {
			rot = normaliseRotation(sd["rotation"].int())
		}
	}
	// imageArgs turns the frames itself (ffmpeg's autorotation is off), so
	// the rotation decided here is exactly the one applied.
	if rot == 90 || rot == 270 {
		dw, dh = dh, dw
	}
	return pickedStream{index: int(chosen.Index.int()), width: dw, height: dh, rotation: rot}, nil
}

// displaySize applies a sample aspect ratio ("num:den") to the stored
// width. Implausible ratios are ignored.
func displaySize(w, h int, sar string) (int, int) {
	num, den, ok := strings.Cut(sar, ":")
	if !ok {
		return w, h
	}
	n, err1 := strconv.Atoi(num)
	d, err2 := strconv.Atoi(den)
	if err1 != nil || err2 != nil || n <= 0 || d <= 0 {
		return w, h
	}
	r := float64(n) / float64(d)
	if r < 0.25 || r > 4 {
		return w, h
	}
	dw := int(math.Round(float64(w) * r))
	if dw < 1 {
		return w, h
	}
	return dw, h
}

// frameSeek picks the frame position: about 10% in when unset, clamped to
// half a second before the end when the duration is known.
func frameSeek(at, durMS int64) int64 {
	if at <= 0 {
		at = durMS / 10
	}
	if durMS > 0 && at > durMS-500 {
		at = max(0, durMS-500)
	}
	return at
}

// planOutputs turns requested widths into distinct renditions and, for
// each request entry, the index of its rendition. srcW and srcH are the
// display dimensions (after sample aspect ratio and rotation). Dimensions
// are even for yuvj420p: an odd width is rounded down (never below
// MinImageWidth unless the source itself is narrower), a width is never
// above the source's, and the height is computed here from the aspect
// ratio, rounded to the nearest even number, at least 2 and not above the
// source height. The filter graph scales to exactly these dimensions, so
// they are the true output size.
func planOutputs(widths []int, srcW, srcH int) ([]scaleOutput, []int) {
	var outs []scaleOutput
	slot := make([]int, len(widths))
	maxW, maxH := max(2, srcW&^1), max(2, srcH&^1)
	for i, w := range widths {
		w &^= 1
		if w < worker.MinImageWidth {
			w = worker.MinImageWidth
		}
		w = min(w, maxW)
		h := 2 * int(math.Round(float64(w)*float64(srcH)/float64(srcW)/2))
		h = min(max(2, h), maxH)
		idx := -1
		for j, o := range outs {
			if o.Width == w {
				idx = j
			}
		}
		if idx < 0 {
			outs = append(outs, scaleOutput{Width: w, Height: h})
			idx = len(outs) - 1
		}
		slot[i] = idx
	}
	return outs, slot
}
