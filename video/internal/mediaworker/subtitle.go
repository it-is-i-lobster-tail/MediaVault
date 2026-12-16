package mediaworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// maxSubtitleFileBytes caps an external subtitle file. Text subtitles of
// a feature film are well under a megabyte.
const maxSubtitleFileBytes = 32 << 20

// maxSubtitleLineBytes caps one line of an external subtitle file. ffmpeg's
// text subtitle readers take time quadratic in the length of a line (about
// 16 s for 1 MiB), so a file with a longer line is refused before ffmpeg
// starts; no real caption line comes near it.
const maxSubtitleLineBytes = 64 << 10

// defaultSubtitleTimeout limits converting a standalone subtitle file.
// Embedded streams get KeyframesTimeout: ffmpeg reads the whole container
// to collect their cues, which for a large file takes minutes.
const defaultSubtitleTimeout = 30 * time.Second

// convertibleSubtitleCodecs are the embedded text formats the worker turns
// into WebVTT. Other text formats probe as text but are not delivered.
var convertibleSubtitleCodecs = map[string]bool{
	"subrip": true, "srt": true, "ass": true, "ssa": true, "webvtt": true, "mov_text": true, "text": true,
}

func (s *Server) handleSubtitle(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	extendWriteDeadline(w, s.cfg.QueueWait+max(s.cfg.SubtitleTimeout, s.cfg.KeyframesTimeout)+time.Minute)
	var req worker.SubtitleRequest
	res, err := func() (*worker.SubtitleResult, error) {
		if err := s.decodeJSON(w, r, &req); err != nil {
			return nil, err
		}
		timeout := s.cfg.SubtitleTimeout
		if req.Stream != nil {
			if *req.Stream < 0 || *req.Stream > 100_000 {
				return nil, badRequest("stream out of range")
			}
			timeout = s.cfg.KeyframesTimeout
		}
		var res *worker.SubtitleResult
		err := s.runInteractive(r.Context(), timeout, func(ctx context.Context, dir string) error {
			var err error
			res, err = s.subtitle(ctx, dir, req)
			return err
		})
		return res, err
	}()
	s.logRequest(r, start, req.Root, req.Path, err, "embedded", req.Stream != nil)
	if clientGone(r, err) {
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeVTTJSON(w, res)
}

// writeVTTJSON answers with a JSON body holding WebVTT. WebVTT is full of
// '<' and '>' (cue tags, arrows); without HTML escaping they stay one byte
// each in the JSON string.
func writeVTTJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func (s *Server) handleSubtitles(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	extendWriteDeadline(w, s.cfg.QueueWait+s.cfg.KeyframesTimeout+time.Minute)
	var req worker.SubtitlesRequest
	res, err := func() (*worker.SubtitlesResult, error) {
		if err := s.decodeJSON(w, r, &req); err != nil {
			return nil, err
		}
		if len(req.Streams) == 0 || len(req.Streams) > worker.MaxSubtitleStreams {
			return nil, badRequest(fmt.Sprintf("streams must have 1 to %d entries", worker.MaxSubtitleStreams))
		}
		seen := map[int]bool{}
		for _, st := range req.Streams {
			if st < 0 || st > 100_000 {
				return nil, badRequest("stream out of range")
			}
			if seen[st] {
				return nil, badRequest("a stream is listed twice")
			}
			seen[st] = true
		}
		var res *worker.SubtitlesResult
		err := s.runInteractive(r.Context(), s.cfg.KeyframesTimeout, func(ctx context.Context, dir string) error {
			var err error
			res, err = s.subtitles(ctx, dir, req)
			return err
		})
		return res, err
	}()
	s.logRequest(r, start, req.Root, req.Path, err, "streams", len(req.Streams))
	if clientGone(r, err) {
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeVTTJSON(w, res)
}

// subtitles converts every requested stream of one file in a single ffmpeg
// run, one output file per stream.
func (s *Server) subtitles(ctx context.Context, dir string, req worker.SubtitlesRequest) (*worker.SubtitlesResult, error) {
	f, _, err := s.openInput(req.Root, req.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	p, err := s.ffprobe(ctx, dir, f, mediaFormats)
	if err != nil {
		return nil, err
	}
	for _, st := range req.Streams {
		if err := checkSubtitleStream(p, st); err != nil {
			return nil, err
		}
	}
	startUS, _ := p.Format.StartTime.micros()
	outs := make([]string, len(req.Streams))
	for i := range req.Streams {
		outs[i] = filepath.Join(dir, strings.TrimPrefix(subtitlesOutput(i), "file:"))
	}
	args := subtitlesArgs(subtitlesOptions{Input: inputURL, Formats: mediaFormats, Threads: s.threads, Streams: req.Streams, OffsetUS: -startUS})
	res, err := run(ctx, s.cfg.FFmpegPath, args, runOpts{Dir: dir, Input: f, Outputs: outs, MaxOutputBytes: worker.MaxSubtitleBytes})
	if errors.Is(err, errOutputTooLarge) {
		return nil, &jobError{code: worker.CodeUnsupported, msg: "subtitle too large", err: err}
	}
	if err != nil {
		return nil, s.childError(ctx, "ffmpeg", res, err)
	}
	out := &worker.SubtitlesResult{Subtitles: make([]worker.SubtitleTrack, 0, len(req.Streams))}
	total := 0
	for i, st := range req.Streams {
		vtt, err := readVTT(outs[i])
		if err != nil {
			return nil, err
		}
		if total += len(vtt); total > worker.MaxSubtitlesBytes {
			return nil, &jobError{code: worker.CodeUnsupported, msg: "subtitles too large together"}
		}
		out.Subtitles = append(out.Subtitles, worker.SubtitleTrack{Stream: st, VTT: string(vtt)})
	}
	return out, nil
}

// checkSubtitleStream verifies that stream idx of the probed file is a text
// subtitle stream the worker converts.
func checkSubtitleStream(p *ffProbe, idx int) error {
	var st *ffStream
	for i := range p.Streams {
		if p.Streams[i].Index.str() != "" && p.Streams[i].Index.int() == int64(idx) {
			st = &p.Streams[i]
			break
		}
	}
	switch {
	case st == nil:
		return &jobError{code: worker.CodeNotFound, msg: "no such stream"}
	case st.CodecType.str() != "subtitle":
		return badRequest("stream is not a subtitle stream")
	case !convertibleSubtitleCodecs[st.CodecName.str()]:
		return &jobError{code: worker.CodeUnsupported, msg: "subtitle format cannot be converted to WebVTT"}
	}
	return nil
}

// readVTT reads and sanitises one WebVTT file ffmpeg wrote.
func readVTT(path string) ([]byte, error) {
	vtt, err := readCapped(path, worker.MaxSubtitleBytes)
	switch {
	case errors.Is(err, errOutputTooLarge):
		return nil, &jobError{code: worker.CodeUnsupported, msg: "subtitle too large", err: err}
	case errors.Is(err, fs.ErrNotExist):
		return nil, &jobError{code: worker.CodeFailed, msg: "ffmpeg wrote no subtitle"}
	case err != nil:
		return nil, &jobError{code: worker.CodeInternal, msg: "reading output", err: err}
	}
	clean, err := sanitizeVTT(vtt, worker.MaxSubtitleBytes)
	switch {
	case errors.Is(err, errOutputTooLarge):
		return nil, &jobError{code: worker.CodeUnsupported, msg: "subtitle too large", err: err}
	case err != nil:
		return nil, &jobError{code: worker.CodeFailed, msg: "ffmpeg wrote an invalid WebVTT file", err: err}
	}
	return clean, nil
}

func (s *Server) subtitle(ctx context.Context, dir string, req worker.SubtitleRequest) (*worker.SubtitleResult, error) {
	f, size, err := s.openInput(req.Root, req.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	o := subtitleOptions{Input: inputURL, Threads: s.threads}
	if req.Stream == nil {
		format, ok := subtitleFileFormats[strings.ToLower(path.Ext(req.Path))]
		if !ok {
			return nil, &jobError{code: worker.CodeUnsupported, msg: "not a subtitle file (srt, ass, ssa, vtt)"}
		}
		if size > maxSubtitleFileBytes {
			return nil, &jobError{code: worker.CodeUnsupported, msg: "subtitle file too large"}
		}
		text, err := io.ReadAll(io.LimitReader(f, maxSubtitleFileBytes+1))
		if err != nil {
			return nil, &jobError{code: worker.CodeFailed, msg: "subtitle file unreadable", err: err}
		}
		if longestLine(text) > maxSubtitleLineBytes {
			return nil, &jobError{code: worker.CodeUnsupported, msg: "subtitle file has a line longer than 64 KiB"}
		}
		o.Formats, o.ForceFormat = []string{format}, format
		if !utf8.Valid(text) && !bytes.HasPrefix(text, []byte{0xFF, 0xFE}) && !bytes.HasPrefix(text, []byte{0xFE, 0xFF}) {
			o.Charset = subtitleCharsetFallback
		}
	} else {
		p, err := s.ffprobe(ctx, dir, f, mediaFormats)
		if err != nil {
			return nil, err
		}
		if err := checkSubtitleStream(p, *req.Stream); err != nil {
			return nil, err
		}
		startUS, _ := p.Format.StartTime.micros()
		o.Formats, o.Stream, o.OffsetUS = mediaFormats, *req.Stream, -startUS
	}

	out := filepath.Join(dir, strings.TrimPrefix(subtitleOutput, "file:"))
	res, err := run(ctx, s.cfg.FFmpegPath, subtitleArgs(o), runOpts{Dir: dir, Input: f, Outputs: []string{out}, MaxOutputBytes: worker.MaxSubtitleBytes})
	if errors.Is(err, errOutputTooLarge) {
		return nil, &jobError{code: worker.CodeUnsupported, msg: "subtitle too large", err: err}
	}
	if err != nil {
		return nil, s.childError(ctx, "ffmpeg", res, err)
	}
	clean, err := readVTT(out)
	if err != nil {
		return nil, err
	}
	return &worker.SubtitleResult{VTT: string(clean)}, nil
}

// longestLine returns the length in bytes of the longest line of b, lines
// ending at '\n' or '\r'. For UTF-16 text a line's bytes are counted, which
// only makes the cap stricter.
func longestLine(b []byte) int {
	longest := 0
	for len(b) > 0 {
		i := bytes.IndexAny(b, "\r\n")
		if i < 0 {
			i = len(b)
		}
		longest = max(longest, i)
		if i == len(b) {
			break
		}
		b = b[i+1:]
	}
	return longest
}
