package audiotranscode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Source demuxers and the decoder allowed for each (container, codec) pair.
// FFmpeg gets the demuxer with -f and -format_whitelist, and the decoder with
// -c:a and -codec_whitelist, so a file can never select other code paths.
var (
	demuxers = map[string]bool{"mp3": true, "mov": true, "flac": true, "wav": true, "ogg": true}
	decoders = map[string]map[string]string{
		"mp3":  {"mp3": "mp3float"},
		"mov":  {"aac": "aac", "alac": "alac"},
		"flac": {"flac": "flac"},
		"wav":  {"pcm_s16le": "pcm_s16le", "pcm_s24le": "pcm_s24le", "pcm_s32le": "pcm_s32le", "pcm_f32le": "pcm_f32le"},
		"ogg":  {"vorbis": "vorbis", "opus": "opus", "flac": "flac"},
	}
	probeFormats  = "mov,mp3,flac,wav,ogg"
	outputFormats = "mov,ogg,flac,caf"
)

// ErrNoSpace marks an encode that failed because the cache filesystem is full.
var ErrNoSpace = errors.New("no space left on device")

// ErrUnsupported marks a source the planner cannot transcode.
var ErrUnsupported = errors.New("unsupported source format")

// EncodeRequest is one ffmpeg run. Src is the confined, opened source; it
// is passed as descriptor 3 and named /proc/self/fd/3 (/dev/fd/3 off Linux),
// never by its library path.
type EncodeRequest struct {
	Src     *os.File
	Info    SourceInfo
	Rep     Representation
	Out     string // server-generated cache temp path; "" for live (stdout)
	StartMS int64  // live only: input seek
	Timeout time.Duration
	// Background encodes run niced; live encodes run at normal priority.
	Background bool
	MaxBytes   int64 // RLIMIT_FSIZE for file output
}

// OutputInfo is the verification probe of a produced file.
type OutputInfo struct {
	Container  string
	Codec      string
	Channels   int
	SampleRate int
	BitRate    int64
	Bits       int
	DurationMS int64
	Chapters   []int64 // start times in ms
	MoovFirst  bool    // MP4: moov precedes mdat (faststart)
}

// Runner runs the external tools. The production runner is FFmpeg; tests
// substitute a fake.
type Runner interface {
	Probe(ctx context.Context, src *os.File) (SourceInfo, error)
	Encode(ctx context.Context, req EncodeRequest) error
	Live(ctx context.Context, req EncodeRequest, out io.Writer) error
	Check(ctx context.Context, path string) (OutputInfo, error)
	Version() string
}

// FFmpeg is the production Runner.
type FFmpeg struct {
	FFmpegPath, FFprobePath string
	version                 string
}

// NewFFmpeg checks both binaries and records the ffmpeg version line, which
// is part of every cache key.
func NewFFmpeg(ctx context.Context, ffmpeg, ffprobe string) (*FFmpeg, error) {
	for _, b := range []string{ffmpeg, ffprobe} {
		s, e := os.Stat(b)
		if e != nil || !s.Mode().IsRegular() || s.Mode().Perm()&0111 == 0 {
			return nil, fmt.Errorf("transcode binary unavailable: %s", b)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-version")
	cmd.Env = minimalEnv
	var out bytes.Buffer
	cmd.Stdout = &limitWriter{w: &out, n: 64 << 10}
	if e := cmd.Run(); e != nil {
		return nil, errors.New("ffmpeg -version failed")
	}
	line, _, _ := strings.Cut(out.String(), "\n")
	if !strings.HasPrefix(line, "ffmpeg version ") {
		return nil, errors.New("unexpected ffmpeg version output")
	}
	return &FFmpeg{FFmpegPath: ffmpeg, FFprobePath: ffprobe, version: strings.TrimSpace(line)}, nil
}

func (f *FFmpeg) Version() string { return f.version }

var minimalEnv = []string{"LANG=C", "LC_ALL=C"}

func fdPath() string {
	if runtime.GOOS == "linux" {
		return "/proc/self/fd/3"
	}
	return "/dev/fd/3"
}

type probeJSON struct {
	Format struct {
		Name     string `json:"format_name"`
		Duration string `json:"duration"`
		BitRate  string `json:"bit_rate"`
	} `json:"format"`
	Streams []struct {
		Type        string `json:"codec_type"`
		Codec       string `json:"codec_name"`
		SampleRate  string `json:"sample_rate"`
		Channels    int    `json:"channels"`
		BitRate     string `json:"bit_rate"`
		RawBits     string `json:"bits_per_raw_sample"`
		Bits        int    `json:"bits_per_sample"`
		Disposition struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
	} `json:"streams"`
	Chapters []struct {
		Start string `json:"start_time"`
	} `json:"chapters"`
}

func (f *FFmpeg) probeJSON(ctx context.Context, formats string, path string, src *os.File) (probeJSON, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	args := []string{"-v", "error", "-protocol_whitelist", "file", "-format_whitelist", formats, "-probesize", "4194304", "-analyzeduration", "10000000",
		"-show_entries", "format=format_name,duration,bit_rate:stream=codec_type,codec_name,sample_rate,channels,bit_rate,bits_per_raw_sample,bits_per_sample:stream_disposition=attached_pic:chapter=start_time",
		"-of", "json"}
	cmd := exec.CommandContext(ctx, f.FFprobePath, append(args, path)...)
	if src != nil {
		cmd.Args[len(cmd.Args)-1] = fdPath()
		cmd.ExtraFiles = []*os.File{src}
	}
	cmd.Env = minimalEnv
	cmd.Stderr = io.Discard
	var out bytes.Buffer
	cmd.Stdout = &limitWriter{w: &out, n: 1 << 20}
	cmd.WaitDelay = time.Second
	confine(cmd)
	if e := cmd.Run(); e != nil {
		return probeJSON{}, errors.New("probe failed")
	}
	var p probeJSON
	if e := json.Unmarshal(out.Bytes(), &p); e != nil {
		return probeJSON{}, errors.New("malformed probe")
	}
	return p, nil
}

func seconds(s string) (int64, error) {
	v, e := strconv.ParseFloat(s, 64)
	if e != nil || math.IsNaN(v) || v < 0 || v > 1e7 {
		return 0, errors.New("invalid time")
	}
	return int64(math.Round(v * 1000)), nil
}

// containerOf maps an ffprobe format_name list to a demuxer name.
func containerOf(name string) string {
	for _, n := range strings.Split(name, ",") {
		if n == "mov" || n == "mp4" {
			return "mov"
		}
		if demuxers[n] || n == "caf" {
			return n
		}
	}
	return ""
}

func (f *FFmpeg) Probe(ctx context.Context, src *os.File) (SourceInfo, error) {
	p, e := f.probeJSON(ctx, probeFormats, "", src)
	if e != nil {
		return SourceInfo{}, e
	}
	return sourceFromProbe(p)
}

func sourceFromProbe(p probeJSON) (SourceInfo, error) {
	var s SourceInfo
	s.Container = containerOf(p.Format.Name)
	audio := 0
	for _, st := range p.Streams {
		if st.Type != "audio" {
			continue
		}
		audio++
		s.Codec = st.Codec
		s.SampleRate, _ = strconv.Atoi(st.SampleRate)
		s.Channels = st.Channels
		s.BitRate, _ = strconv.ParseInt(st.BitRate, 10, 64)
		raw, _ := strconv.Atoi(st.RawBits)
		if raw == 0 {
			raw = st.Bits
		}
		if losslessCodecs[st.Codec] {
			s.Bits = raw
		}
	}
	if audio != 1 || s.Container == "" || decoders[s.Container][s.Codec] == "" || s.Channels < 1 || s.Channels > 8 || s.SampleRate < 8000 || s.SampleRate > 384000 {
		return SourceInfo{}, ErrUnsupported
	}
	var e error
	if s.DurationMS, e = seconds(p.Format.Duration); e != nil || s.DurationMS == 0 {
		return SourceInfo{}, errors.New("invalid source duration")
	}
	if s.BitRate <= 0 {
		s.BitRate, _ = strconv.ParseInt(p.Format.BitRate, 10, 64)
	}
	if s.BitRate <= 0 || s.BitRate > 50_000_000 {
		return SourceInfo{}, errors.New("invalid source bitrate")
	}
	if s.Bits == 0 && losslessCodecs[s.Codec] {
		s.Bits = 16
	}
	s.Chapters = len(p.Chapters)
	return s, nil
}

func (f *FFmpeg) Check(ctx context.Context, path string) (OutputInfo, error) {
	p, e := f.probeJSON(ctx, outputFormats, path, nil)
	if e != nil {
		return OutputInfo{}, e
	}
	var o OutputInfo
	o.Container = containerOf(p.Format.Name)
	audio := 0
	for _, st := range p.Streams {
		if st.Type == "audio" {
			audio++
			o.Codec, o.Channels = st.Codec, st.Channels
			o.SampleRate, _ = strconv.Atoi(st.SampleRate)
			o.BitRate, _ = strconv.ParseInt(st.BitRate, 10, 64)
			o.Bits, _ = strconv.Atoi(st.RawBits)
		} else if st.Disposition.AttachedPic != 0 || st.Type == "video" {
			return OutputInfo{}, errors.New("artwork in output")
		}
	}
	if audio != 1 {
		return OutputInfo{}, errors.New("output must have one audio stream")
	}
	if o.DurationMS, e = seconds(p.Format.Duration); e != nil {
		return OutputInfo{}, e
	}
	if o.BitRate <= 0 {
		o.BitRate, _ = strconv.ParseInt(p.Format.BitRate, 10, 64)
	}
	for _, c := range p.Chapters {
		ms, e := seconds(c.Start)
		if e != nil {
			return OutputInfo{}, e
		}
		o.Chapters = append(o.Chapters, ms)
	}
	if o.Container == "mov" {
		o.MoovFirst = CheckFaststart(path) == nil
	}
	return o, nil
}

// inputArgs select the demuxer, decoder and descriptor input.
func inputArgs(src SourceInfo, startMS int64) ([]string, error) {
	dec := decoders[src.Container][src.Codec]
	if dec == "" {
		return nil, ErrUnsupported
	}
	a := []string{"-nostdin", "-hide_banner", "-nostats", "-loglevel", "error", "-threads", "1", "-filter_threads", "1",
		"-protocol_whitelist", "file", "-f", src.Container, "-format_whitelist", src.Container, "-codec_whitelist", dec, "-c:a", dec}
	if startMS > 0 {
		a = append(a, "-ss", strconv.FormatFloat(float64(startMS)/1000, 'f', 3, 64))
	}
	return append(a, "-i", fdPath()), nil
}

// Args returns the complete ffmpeg argument list (without the program name).
// Every element comes from the encoder table, validated numbers or a
// server-generated output path; nothing is user text.
func Args(req EncodeRequest) ([]string, error) {
	a, e := inputArgs(req.Info, req.StartMS)
	if e != nil {
		return nil, e
	}
	enc := req.Rep.Encoder
	live := req.Out == ""
	chapters := "0"
	if live || !enc.Chapters {
		chapters = "-1"
	}
	a = append(a, "-map", "0:a:0", "-map_metadata", "0", "-map_chapters", chapters, "-vn", "-sn", "-dn")
	a = append(a, enc.codecArgs(req.Rep.spec)...)
	a = append(a, "-threads", "1", "-fflags", "+bitexact", "-flags:a", "+bitexact")
	if live {
		if enc.LiveMuxer == "" {
			return nil, errors.New("encoder has no live form")
		}
		a = append(a, "-flush_packets", "1", "-f", enc.LiveMuxer)
		a = append(a, enc.LiveArgs...)
		if enc.LiveMuxer == "mp4" {
			a = append(a, movieTimescale(req.Rep)...)
		}
		return append(a, "-protocol_whitelist", "pipe", "pipe:1"), nil
	}
	a = append(a, "-f", enc.Muxer)
	a = append(a, enc.MuxArgs...)
	if enc.Muxer == "mp4" {
		a = append(a, movieTimescale(req.Rep)...)
	}
	return append(a, "-protocol_whitelist", "file", "-y", req.Out), nil
}

// movieTimescale sets the MP4 movie timescale to the output sample rate so
// the edit list trims the end padding to the exact sample (the default
// timescale of 1000 rounds it to a millisecond).
func movieTimescale(rep Representation) []string {
	if rep.spec.SampleRate <= 0 {
		return nil
	}
	return []string{"-movie_timescale", strconv.Itoa(rep.spec.SampleRate)}
}

// fingerprint is the encoder-and-arguments part of a cache key.
func fingerprint(rep Representation) string {
	enc := rep.Encoder
	a := append([]string{enc.ID, enc.Muxer}, enc.MuxArgs...)
	if enc.Muxer == "mp4" {
		a = append(a, movieTimescale(rep)...)
	}
	a = append(a, enc.codecArgs(rep.spec)...)
	return strings.Join(a, "\x1f")
}

func (f *FFmpeg) command(ctx context.Context, req EncodeRequest) (*exec.Cmd, *bytes.Buffer, error) {
	args, e := Args(req)
	if e != nil {
		return nil, nil, e
	}
	cmd := exec.CommandContext(ctx, f.FFmpegPath, args...)
	cmd.Env = minimalEnv
	cmd.ExtraFiles = []*os.File{req.Src}
	stderr := &bytes.Buffer{}
	cmd.Stderr = &limitWriter{w: stderr, n: 16 << 10}
	cmd.WaitDelay = 2 * time.Second
	confine(cmd)
	return cmd, stderr, nil
}

func (f *FFmpeg) start(cmd *exec.Cmd, req EncodeRequest) error {
	if e := cmd.Start(); e != nil {
		return e
	}
	l := limits{cpuSeconds: uint64(max(req.Timeout, time.Minute) / time.Second), fileBytes: uint64(req.MaxBytes), nice: 0}
	if req.Background {
		l.nice = 10
	}
	applyLimits(cmd.Process.Pid, l)
	return nil
}

func classify(stderr *bytes.Buffer, e error) error {
	if strings.Contains(stderr.String(), "No space left on device") {
		return ErrNoSpace
	}
	msg := strings.TrimSpace(stderr.String())
	if len(msg) > 300 {
		msg = msg[len(msg)-300:]
	}
	return fmt.Errorf("ffmpeg: %v: %s", e, msg)
}

func (f *FFmpeg) Encode(ctx context.Context, req EncodeRequest) error {
	if req.Out == "" {
		return errors.New("encode needs an output path")
	}
	cmd, stderr, e := f.command(ctx, req)
	if e != nil {
		return e
	}
	if e = f.start(cmd, req); e != nil {
		return e
	}
	if e = cmd.Wait(); e != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return classify(stderr, e)
	}
	return nil
}

// ErrLiveShort is returned by Live when ffmpeg exits cleanly but the output
// is shorter (or longer) than the source by more than the verification
// tolerance: a truncated or corrupt source the decoder skipped over. It is an
// output-verification failure, like the cached encode's duration check.
var ErrLiveShort = errors.New("live output duration mismatch")

func (f *FFmpeg) Live(ctx context.Context, req EncodeRequest, out io.Writer) error {
	req.Out = ""
	cmd, stderr, e := f.command(ctx, req)
	if e != nil {
		return e
	}
	// ffmpeg reports the output end time on stderr when it finishes; the
	// periodic reports are pushed out of the way with a long stats period.
	cmd.Args = append(cmd.Args[:1], append([]string{"-progress", "pipe:2", "-stats_period", "86400"}, cmd.Args[1:]...)...)
	prog := &progressWriter{rest: cmd.Stderr}
	cmd.Stderr = prog
	cmd.Stdout = out
	if e = f.start(cmd, req); e != nil {
		return e
	}
	if e = cmd.Wait(); e != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return classify(stderr, e)
	}
	got, ended := prog.result()
	want := req.Info.DurationMS - req.StartMS
	if !ended {
		return fmt.Errorf("%w: no final progress report", ErrLiveShort)
	}
	if d := got - want; want > 0 && (d > DurationTolerance(req.Info.DurationMS) || -d > DurationTolerance(req.Info.DurationMS)) {
		return fmt.Errorf("%w: %d ms of %d ms", ErrLiveShort, got, want)
	}
	return nil
}

// progressWriter takes ffmpeg's -progress key=value lines out of stderr,
// keeping the last out_time_us and whether progress=end arrived; every other
// line goes to rest.
type progressWriter struct {
	mu    sync.Mutex
	rest  io.Writer
	carry []byte
	outUS int64
	ended bool
}

func (p *progressWriter) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	data := append(p.carry, b...)
	for {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		p.line(data[:i+1])
		data = data[i+1:]
	}
	if len(data) > 4096 { // not a progress line; don't buffer without bound
		p.line(data)
		data = nil
	}
	p.carry = append(p.carry[:0], data...)
	return len(b), nil
}

func (p *progressWriter) line(l []byte) {
	t := strings.TrimSpace(string(l))
	if v, ok := strings.CutPrefix(t, "out_time_us="); ok {
		if n, e := strconv.ParseInt(v, 10, 64); e == nil {
			p.outUS = n
		}
		return
	}
	if v, ok := strings.CutPrefix(t, "progress="); ok {
		p.ended = v == "end"
		return
	}
	if k, _, ok := strings.Cut(t, "="); ok && progressKeys[k] {
		return
	}
	_, _ = p.rest.Write(l)
}

var progressKeys = map[string]bool{"bitrate": true, "total_size": true, "out_time_ms": true, "out_time": true, "dup_frames": true, "drop_frames": true,
	"speed": true, "frame": true, "fps": true, "stream_0_0_q": true}

func (p *progressWriter) result() (int64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.outUS / 1000, p.ended
}

type limitWriter struct {
	w io.Writer
	n int64
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if l.n <= 0 {
		return len(p), nil
	}
	k := min(int64(len(p)), l.n)
	l.n -= k
	_, e := l.w.Write(p[:k])
	return len(p), e
}

type limits struct {
	cpuSeconds, fileBytes uint64
	nice                  int
}
