package mediaworker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Start-up check of the ffmpeg build. Production uses a minimal custom
// build, so a missing piece must be reported when the worker starts, one
// line per piece, not on the first job that needs it.

// componentKinds are the ffmpeg component listings the check reads, each
// with the singular word used in its error line.
var componentKinds = []struct{ kind, noun string }{
	{"encoders", "encoder"},
	{"decoders", "decoder"},
	{"muxers", "muxer"},
	{"demuxers", "demuxer"},
	{"filters", "filter"},
	{"protocols", "protocol"},
}

// requiredComponent is one piece of ffmpeg the worker cannot do without.
type requiredComponent struct {
	kind, name, use string
}

// requiredComponents lists what every job type relies on. Demuxers for
// media containers are not here: a build without one makes such files
// unsupported, which New only logs.
var requiredComponents = []requiredComponent{
	{"protocols", "file", "every job"},
	{"encoders", "mjpeg", "image jobs"},
	{"filters", "scale", "image jobs"},
	{"filters", "split", "image jobs"},
	{"filters", "format", "image jobs"},
	{"filters", "setsar", "image jobs"},
	{"filters", "transpose", "image jobs"},
	{"filters", "hflip", "image jobs"},
	{"filters", "vflip", "image jobs"},
	{"filters", "crop", "every video decode of a file with container cropping (fftools inserts it)"},
	{"muxers", "segment", "HLS jobs"},
	{"muxers", "mp4", "HLS jobs"},
	{"muxers", "framecrc", "HLS jobs (first-packet probe)"},
	{"encoders", "aac", "HLS audio conversion to AAC"},
	{"encoders", "eac3", "HLS audio conversion to E-AC-3"},
	{"encoders", "flac", "HLS audio conversion to FLAC (TrueHD, DTS, PCM)"},
	{"filters", "atrim", "HLS audio conversion"},
	{"filters", "aresample", "HLS audio conversion (silence where the audio has gaps)"},
	{"filters", "aformat", "HLS audio conversion"},
	{"filters", "anullsrc", "HLS audio conversion (silence after the audio ends)"},
	{"filters", "asetpts", "HLS audio conversion"},
	{"filters", "amix", "HLS audio conversion"},
	{"encoders", "libx264", "HLS video transcoding"},
	{"filters", "setpts", "HLS video transcoding"},
	{"filters", "trim", "HLS video transcoding"},
	{"filters", "bwdif", "HLS video transcoding (deinterlacing)"},
	{"demuxers", "srt", "SubRip subtitle files"},
	{"demuxers", "ass", "ASS/SSA subtitle files"},
	{"demuxers", "webvtt", "WebVTT subtitle files"},
	{"decoders", "subrip", "SubRip subtitles"},
	{"decoders", "ass", "ASS subtitles"},
	{"decoders", "ssa", "SSA subtitles"},
	{"decoders", "webvtt", "WebVTT subtitles"},
	{"decoders", "mov_text", "MP4 text subtitles"},
	{"decoders", "text", "plain text subtitles"},
	{"encoders", "webvtt", "subtitle conversion"},
	{"muxers", "webvtt", "subtitle conversion"},
}

// transcodeDecoders lists, for every source codec (as ffprobe names it) a
// transcoding job may take, the software decoders that can decode it, in
// order of preference. AV1 lists no native decoder: ffmpeg's own needs a
// hardware accelerator.
var transcodeDecoders = map[string][]string{
	"h264":       {"h264"},
	"hevc":       {"hevc"},
	"av1":        {decoderDav1d, decoderAOM},
	"vp9":        {"vp9", "libvpx-vp9"},
	"vp8":        {"vp8", "libvpx"},
	"mpeg2video": {"mpeg2video"},
	"mpeg1video": {"mpeg1video"},
	"mpeg4":      {"mpeg4"},
	"msmpeg4v3":  {"msmpeg4"},
	"vc1":        {"vc1"},
	"wmv3":       {"wmv3"},
	"theora":     {"theora"},
	"prores":     {"prores"},
}

// forcedDecoders are the decoders a job names before its input, because
// ffmpeg would not pick them by itself (it prefers its native decoder, or
// for AV1 may pick one that needs hardware). Everything else is left to
// ffmpeg's default for the codec.
var forcedDecoders = map[string]bool{decoderDav1d: true, decoderAOM: true, "libvpx-vp9": true, "libvpx": true}

// buildDecoderTable maps each codec of transcodeDecoders that has an
// available decoder to the decoder a job forces ("" for ffmpeg's choice).
func buildDecoderTable(have map[string]bool) map[string]string {
	t := map[string]string{}
	for codec, names := range transcodeDecoders {
		for _, n := range names {
			if have[n] {
				if forcedDecoders[n] {
					t[codec] = n
				} else {
					t[codec] = ""
				}
				break
			}
		}
	}
	return t
}

// componentListArgs asks ffmpeg for one of the componentKinds listings.
func componentListArgs(kind string) []string { return []string{"-hide_banner", "-" + kind} }

// Files of the character set check, inside the check's own directory.
const (
	charsetCheckFile  = "startup-check.srt"
	charsetCheckInput = "file:" + charsetCheckFile
)

// charsetCheckSRT is a one-cue SubRip file in Windows-1252 ("caf\xe9" is
// "café"), the fallback charset of subtitle jobs.
var charsetCheckSRT = []byte("1\n00:00:01,000 --> 00:00:02,000\ncaf\xe9\n\n")

// charsetCheckArgs converts charsetCheckSRT exactly as a subtitle job
// converts a legacy SubRip file: -sub_charenc needs ffmpeg built with
// iconv, which no component listing shows.
func charsetCheckArgs() []string {
	return subtitleArgs(subtitleOptions{
		Input:       charsetCheckInput,
		Threads:     1,
		Formats:     []string{"srt"},
		ForceFormat: "srt",
		Charset:     subtitleCharsetFallback,
	})
}

// checkTools runs both binaries and verifies the components the jobs rely
// on. Every missing piece is its own *ToolError, joined.
func (s *Server) checkTools(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp(s.cfg.ScratchDir, "start-")
	if err != nil {
		return fmt.Errorf("mediaworker: scratch dir: %w", err)
	}
	defer os.RemoveAll(dir)
	if s.ffmpegVersion, err = s.toolVersion(ctx, s.cfg.FFmpegPath); err != nil {
		return err
	}
	if s.ffprobeVersion, err = s.toolVersion(ctx, s.cfg.FFprobePath); err != nil {
		return err
	}
	toolErr := func(err error) error { return &ToolError{Tool: "ffmpeg", Path: s.cfg.FFmpegPath, Err: err} }
	have := map[string]map[string]bool{}
	noun := map[string]string{}
	for _, k := range componentKinds {
		res, err := run(ctx, s.cfg.FFmpegPath, componentListArgs(k.kind), runOpts{Dir: dir})
		if err != nil {
			return toolErr(fmt.Errorf("-%s: %w", k.kind, err))
		}
		have[k.kind] = parseComponentList(res.Stdout)
		noun[k.kind] = k.noun
	}
	var errs []error
	for _, c := range requiredComponents {
		if !have[c.kind][c.name] {
			errs = append(errs, toolErr(fmt.Errorf("lacks the %s %s (needed for %s)", c.name, noun[c.kind], c.use)))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	s.decoders = buildDecoderTable(have["decoders"])
	var noDecoder []string
	for codec := range transcodeDecoders {
		if _, ok := s.decoders[codec]; !ok {
			noDecoder = append(noDecoder, codec)
		}
	}
	if len(noDecoder) > 0 {
		sort.Strings(noDecoder)
		s.log.Warn("ffmpeg lacks decoders for some codecs; such video cannot be transcoded", "codecs", noDecoder)
	}
	if err := s.checkCharset(ctx, dir); err != nil {
		return toolErr(err)
	}
	if err := s.checkX265(ctx, dir, have); err != nil {
		return err
	}
	if err := s.gpu.start(ctx, dir, have); err != nil {
		return err
	}
	var absent []string
	for _, d := range append(append([]string{}, mediaFormats...), imageFormats...) {
		if !have["demuxers"][d] {
			absent = append(absent, d)
		}
	}
	if len(absent) > 0 {
		s.log.Warn("ffmpeg lacks some allowlisted demuxers; such files will be unsupported", "demuxers", absent)
	}
	return nil
}

// checkCharset runs charsetCheckArgs and verifies the conversion.
func (s *Server) checkCharset(ctx context.Context, dir string) error {
	if err := os.WriteFile(filepath.Join(dir, charsetCheckFile), charsetCheckSRT, 0o600); err != nil {
		return fmt.Errorf("charset check: %w", err)
	}
	out := filepath.Join(dir, "sub.vtt")
	_, err := run(ctx, s.cfg.FFmpegPath, charsetCheckArgs(), runOpts{Dir: dir, Outputs: []string{out}, MaxOutputBytes: 4096})
	if err == nil {
		var vtt []byte
		vtt, err = readCapped(out, 4096)
		if err == nil && !bytes.Contains(vtt, []byte("café")) {
			err = errors.New("output not converted")
		}
	}
	if err != nil {
		return fmt.Errorf("cannot convert subtitle character sets (-sub_charenc, which needs ffmpeg built with iconv): %w", err)
	}
	return nil
}
