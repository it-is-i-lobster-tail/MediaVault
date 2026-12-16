package mediaworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Image subtitle tracks (see internal/worker/subimage.go for the contract).

// maxVobSubListing caps ffprobe's JSON listing of a VobSub track: the hex
// dump is about 4.5 times the packets' size.
const maxVobSubListing = 512 << 20

// subImage is a finished image subtitle: the index in memory and the data
// in a file that stays readable after the job directory is removed.
type subImage struct {
	format string
	index  []byte
	data   *os.File
	size   int64
}

func (s *Server) handleSubtitleImage(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	extendWriteDeadline(w, s.cfg.QueueWait+max(s.cfg.SubtitleTimeout, s.cfg.KeyframesTimeout)+5*time.Minute)
	var req worker.SubtitleImageRequest
	res, err := func() (*subImage, error) {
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
		var res *subImage
		err := s.runInteractive(r.Context(), timeout, func(ctx context.Context, dir string) error {
			var err error
			res, err = s.subtitleImage(ctx, dir, req)
			return err
		})
		return res, err
	}()
	s.logRequest(r, start, req.Root, req.Path, err, "embedded", req.Stream != nil)
	if err == nil {
		defer res.data.Close()
	}
	if clientGone(r, err) {
		return
	}
	if err != nil {
		writeError(w, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set(worker.HeaderSubtitleImageFormat, res.format)
	h.Set(worker.HeaderIndexLength, strconv.Itoa(len(res.index)))
	h.Set("Content-Length", strconv.FormatInt(int64(len(res.index))+res.size, 10))
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(res.index); err != nil {
		return
	}
	_, _ = io.Copy(w, io.LimitReader(res.data, res.size))
}

func (s *Server) subtitleImage(ctx context.Context, dir string, req worker.SubtitleImageRequest) (*subImage, error) {
	if req.Stream == nil {
		return s.subtitleImageFile(req)
	}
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
		if p.Streams[i].Index.str() != "" && p.Streams[i].Index.int() == int64(*req.Stream) {
			st = &p.Streams[i]
			break
		}
	}
	if st == nil {
		return nil, &jobError{code: worker.CodeNotFound, msg: "no such stream"}
	}
	if st.CodecType.str() != "subtitle" {
		return nil, badRequest("stream is not a subtitle stream")
	}
	startUS, _ := p.Format.StartTime.micros()
	switch st.CodecName.str() {
	case "hdmv_pgs_subtitle":
		return s.extractPGS(ctx, dir, f, *req.Stream, startUS)
	case "dvd_subtitle":
		return s.extractVobSub(ctx, dir, f, *req.Stream)
	}
	return nil, &jobError{code: worker.CodeUnsupported, msg: "not a PGS or VobSub subtitle stream"}
}

// extractPGS copies a PGS stream into a .sup on the protocol timeline.
func (s *Server) extractPGS(ctx context.Context, dir string, f *os.File, stream int, startUS int64) (*subImage, error) {
	out := filepath.Join(dir, strings.TrimPrefix(pgsOutput, "file:"))
	args := pgsArgs(pgsOptions{Input: inputURL, Formats: mediaFormats, Threads: s.threads, Stream: stream, OffsetUS: -startUS})
	res, err := run(ctx, s.cfg.FFmpegPath, args, runOpts{Dir: dir, Input: f, Outputs: []string{out}, MaxOutputBytes: worker.MaxSubtitleImageBytes})
	if errors.Is(err, errOutputTooLarge) {
		return nil, &jobError{code: worker.CodeUnsupported, msg: "subtitle too large", err: err}
	}
	if err != nil {
		return nil, s.childError(ctx, "ffmpeg", res, err)
	}
	data, size, err := openOutput(out, worker.MaxSubtitleImageBytes)
	if err != nil {
		return nil, err
	}
	head := make([]byte, 2)
	if _, err := data.ReadAt(head, 0); err != nil || string(head) != "PG" {
		data.Close()
		return nil, &jobError{code: worker.CodeFailed, msg: "ffmpeg wrote an invalid .sup"}
	}
	return &subImage{format: worker.SubtitleImagePGS, data: data, size: size}, nil
}

// vobsubListing is the part of ffprobe's JSON the VobSub writer reads.
type vobsubListing struct {
	Format struct {
		StartTime flex `json:"start_time"`
	} `json:"format"`
	Streams []struct {
		CodecName flex   `json:"codec_name"`
		TimeBase  string `json:"time_base"`
		Width     flex   `json:"width"`
		Height    flex   `json:"height"`
		Extradata string `json:"extradata"`
	} `json:"streams"`
	Packets []struct {
		PTS  flex   `json:"pts"`
		Data string `json:"data"`
	} `json:"packets"`
}

// extractVobSub lists a dvd_subtitle stream's packets and writes them as a
// .sub with a .idx.
func (s *Server) extractVobSub(ctx context.Context, dir string, f *os.File, stream int) (*subImage, error) {
	listing := &limitBuffer{max: maxVobSubListing}
	args := vobsubPacketsArgs(vobsubPacketsOptions{Input: inputURL, Formats: mediaFormats, Threads: s.threads, Stream: stream})
	res, err := run(ctx, s.cfg.FFprobePath, args, runOpts{Dir: dir, Input: f, Stdout: listing})
	if errors.Is(err, errOutputTooLarge) {
		return nil, &jobError{code: worker.CodeUnsupported, msg: "subtitle too large", err: err}
	}
	if err != nil {
		return nil, s.childError(ctx, "ffprobe", res, err)
	}
	var l vobsubListing
	if err := json.Unmarshal(listing.Bytes(), &l); err != nil {
		return nil, &jobError{code: worker.CodeFailed, msg: "unreadable ffprobe output", err: err}
	}
	if len(l.Streams) != 1 || l.Streams[0].CodecName.str() != "dvd_subtitle" {
		return nil, &jobError{code: worker.CodeFailed, msg: "ffprobe listed another stream"}
	}
	st := l.Streams[0]
	num, den, ok := parseTimeBase(st.TimeBase)
	if !ok {
		return nil, &jobError{code: worker.CodeFailed, msg: "stream has no usable time base"}
	}
	extra, err := parseHexdump(st.Extradata)
	if err != nil {
		return nil, &jobError{code: worker.CodeUnsupported, msg: "unreadable codec private data", err: err}
	}
	header, err := vobsubIndexHeader(extra, int(st.Width.int()), int(st.Height.int()))
	if err != nil {
		return nil, &jobError{code: worker.CodeUnsupported, msg: "VobSub track without a palette", err: err}
	}
	if len(l.Packets) > maxVobSubPackets {
		return nil, &jobError{code: worker.CodeUnsupported, msg: "too many subtitles"}
	}
	startUS, _ := l.Format.StartTime.micros()
	packets := make([]vobsubPacket, 0, len(l.Packets))
	for _, p := range l.Packets {
		if p.PTS.str() == "" {
			continue // a unit without a time cannot be placed
		}
		us, ok := scaleToMicros(p.PTS.int(), num, den)
		if !ok || us-startUS < 0 {
			continue
		}
		data, err := parseHexdump(p.Data)
		if err != nil {
			return nil, &jobError{code: worker.CodeFailed, msg: "unreadable packet data", err: err}
		}
		packets = append(packets, vobsubPacket{ptsUS: us - startUS, data: data})
	}
	if len(packets) == 0 {
		return nil, &jobError{code: worker.CodeUnsupported, msg: "subtitle stream has no subtitles"}
	}
	slices.SortStableFunc(packets, func(a, b vobsubPacket) int { return int(a.ptsUS - b.ptsUS) })

	var sub, idx bytes.Buffer
	idx.Write(header)
	if err := writeVobSub(&sub, &idx, packets); err != nil {
		return nil, &jobError{code: worker.CodeUnsupported, msg: "subtitle unit too large", err: err}
	}
	if sub.Len() > worker.MaxSubtitleImageBytes || idx.Len() > worker.MaxSubtitleIndexBytes {
		return nil, &jobError{code: worker.CodeUnsupported, msg: "subtitle too large"}
	}
	name := filepath.Join(dir, "sub.sub")
	if err := os.WriteFile(name, sub.Bytes(), 0o600); err != nil {
		return nil, &jobError{code: worker.CodeInternal, msg: "scratch dir unavailable", err: err}
	}
	data, size, err := openOutput(name, worker.MaxSubtitleImageBytes)
	if err != nil {
		return nil, err
	}
	return &subImage{format: worker.SubtitleImageVobSub, index: idx.Bytes(), data: data, size: size}, nil
}

// subtitleImageFile returns an external .sup, or an external .sub with its
// .idx, as it is, after checking that each looks like what its name says.
func (s *Server) subtitleImageFile(req worker.SubtitleImageRequest) (*subImage, error) {
	ext := strings.ToLower(path.Ext(req.Path))
	if ext != ".sup" && ext != ".sub" {
		return nil, &jobError{code: worker.CodeUnsupported, msg: "not an image subtitle file (sup, sub)"}
	}
	f, size, err := s.openInput(req.Root, req.Path)
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			f.Close()
		}
	}()
	if size > worker.MaxSubtitleImageBytes {
		return nil, &jobError{code: worker.CodeUnsupported, msg: "subtitle file too large"}
	}
	head := make([]byte, 4)
	if _, err := f.ReadAt(head, 0); err != nil {
		return nil, &jobError{code: worker.CodeUnsupported, msg: "subtitle file too short", err: err}
	}
	if ext == ".sup" {
		if string(head[:2]) != "PG" {
			return nil, &jobError{code: worker.CodeUnsupported, msg: "not a PGS .sup file"}
		}
		keep = true
		return &subImage{format: worker.SubtitleImagePGS, data: f, size: size}, nil
	}
	if !bytes.Equal(head, []byte{0, 0, 1, 0xBA}) {
		return nil, &jobError{code: worker.CodeUnsupported, msg: "not a VobSub .sub file"}
	}
	idx, err := s.readVobSubIndex(req.Root, req.Path)
	if err != nil {
		return nil, err
	}
	keep = true
	return &subImage{format: worker.SubtitleImageVobSub, index: idx, data: f, size: size}, nil
}

// readVobSubIndex reads the .idx next to the .sub at rel (same name, .idx
// or .IDX), through the root like any input.
func (s *Server) readVobSubIndex(root, rel string) ([]byte, error) {
	base := strings.TrimSuffix(rel, path.Ext(rel))
	var f *os.File
	var size int64
	var err error
	for _, ext := range []string{".idx", ".IDX", ".Idx"} {
		if f, size, err = s.openInput(root, base+ext); err == nil {
			break
		}
	}
	if err != nil {
		return nil, &jobError{code: worker.CodeUnsupported, msg: "VobSub .sub without its .idx"}
	}
	defer f.Close()
	if size > worker.MaxSubtitleIndexBytes {
		return nil, &jobError{code: worker.CodeUnsupported, msg: "VobSub .idx too large"}
	}
	b, err := io.ReadAll(io.LimitReader(f, worker.MaxSubtitleIndexBytes+1))
	if err != nil {
		return nil, &jobError{code: worker.CodeFailed, msg: "VobSub .idx unreadable", err: err}
	}
	if len(b) == 0 || len(b) > worker.MaxSubtitleIndexBytes || !vobsubIndexText(b) {
		return nil, &jobError{code: worker.CodeUnsupported, msg: "not a VobSub .idx file"}
	}
	return b, nil
}

// vobsubIndexText reports whether b is printable text with a palette line.
func vobsubIndexText(b []byte) bool {
	for _, c := range b {
		if (c < 0x20 || c > 0x7e) && c != '\n' && c != '\r' && c != '\t' {
			return false
		}
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "palette:") {
			return true
		}
	}
	return false
}

// openOutput opens a file a child wrote and checks its size.
func openOutput(name string, limit int64) (*os.File, int64, error) {
	f, err := os.Open(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, &jobError{code: worker.CodeFailed, msg: "no output written"}
	}
	if err != nil {
		return nil, 0, &jobError{code: worker.CodeInternal, msg: "reading output", err: err}
	}
	st, err := f.Stat()
	switch {
	case err != nil:
		f.Close()
		return nil, 0, &jobError{code: worker.CodeInternal, msg: "reading output", err: err}
	case st.Size() > limit:
		f.Close()
		return nil, 0, &jobError{code: worker.CodeUnsupported, msg: "subtitle too large"}
	case st.Size() == 0:
		f.Close()
		return nil, 0, &jobError{code: worker.CodeUnsupported, msg: "subtitle stream has no subtitles"}
	}
	return f, st.Size(), nil
}

// scaleToMicros converts a time in num/den units to microseconds, refusing
// what would overflow.
func scaleToMicros(t, num, den int64) (int64, bool) {
	if t < 0 || t > (1<<62)/(1_000_000*num) {
		return 0, false
	}
	return t * 1_000_000 * num / den, true
}

// limitBuffer collects a child's stdout up to max bytes; past that it
// fails, which kills the child.
type limitBuffer struct {
	bytes.Buffer
	max int
}

func (b *limitBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.max {
		return 0, errOutputTooLarge
	}
	return b.Buffer.Write(p)
}
