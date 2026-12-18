// Package mediatest synthesizes real audio and inspects encoder output for
// the real-ffmpeg tests. It depends only on the standard library.
package mediatest

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Tools locates the ffmpeg and ffprobe under test (the server runs them):
// MEDIAVAULT_TEST_AUDIO_FFMPEG and MEDIAVAULT_TEST_AUDIO_FFPROBE, else PATH. In the Linux toolbox those
// name the production static build. When a tool or a component the server
// needs is missing the test is skipped loudly, or fails when
// MEDIAVAULT_TEST_REQUIRE_FFMPEG=1 (set in the Linux reference run).
func Tools(t testing.TB) (ffmpeg, ffprobe string) {
	t.Helper()
	ffmpeg, ffprobe = find(t, "MEDIAVAULT_TEST_AUDIO_FFMPEG", "ffmpeg"), find(t, "MEDIAVAULT_TEST_AUDIO_FFPROBE", "ffprobe")
	need(t, ffmpeg, []string{"libopus", " aac ", " flac "}, []string{" mp4 ", " ogg ", " flac ", " caf "})
	return ffmpeg, ffprobe
}

// Lab locates the ffmpeg and ffprobe that synthesize and analyse test media
// (MEDIAVAULT_TEST_AUDIO_LAB_FFMPEG and MEDIAVAULT_TEST_AUDIO_LAB_FFPROBE, else PATH). They need source
// encoders the production build leaves out (MP3, Vorbis, ALAC, 24-bit PCM).
func Lab(t testing.TB) (ffmpeg, ffprobe string) {
	t.Helper()
	ffmpeg, ffprobe = find(t, "MEDIAVAULT_TEST_AUDIO_LAB_FFMPEG", "ffmpeg"), find(t, "MEDIAVAULT_TEST_AUDIO_LAB_FFPROBE", "ffprobe")
	need(t, ffmpeg, []string{"libopus", " aac ", " flac ", "libmp3lame", " alac ", "libvorbis", "pcm_s24le"},
		[]string{" mp4 ", " ipod ", " ogg ", " flac ", " wav ", " mp3 "})
	return ffmpeg, ffprobe
}

func missing(t testing.TB, format string, args ...any) {
	t.Helper()
	msg := "SKIPPING REAL-FFMPEG TEST: " + fmt.Sprintf(format, args...)
	if os.Getenv("MEDIAVAULT_TEST_REQUIRE_FFMPEG") == "1" {
		t.Fatal(msg)
	}
	t.Skip(msg)
}

func find(t testing.TB, env, name string) string {
	t.Helper()
	if p := os.Getenv(env); p != "" {
		return p
	}
	p, e := exec.LookPath(name)
	if e != nil {
		missing(t, "%s not found (set %s)", name, env)
	}
	p, _ = filepath.Abs(p)
	if r, e := filepath.EvalSymlinks(p); e == nil {
		p = r
	}
	return p
}

func need(t testing.TB, ffmpeg string, encoders, muxers []string) {
	t.Helper()
	out := func(args ...string) string {
		b, _ := exec.Command(ffmpeg, append([]string{"-hide_banner"}, args...)...).Output()
		return string(b)
	}
	enc, mux := out("-encoders"), out("-muxers")
	for _, c := range encoders {
		if !strings.Contains(enc, c) {
			missing(t, "%s lacks encoder %q", ffmpeg, strings.TrimSpace(c))
		}
	}
	for _, m := range muxers {
		if !strings.Contains(mux, m) {
			missing(t, "%s lacks muxer %q", ffmpeg, strings.TrimSpace(m))
		}
	}
}

// Marks are the tone bursts in every synthesized source: 200 ms of 1 kHz at
// these offsets over silence, so positions can be measured after decoding.
var Marks = []float64{5.0, 12.0}

// Chapters of a synthesized source with chapters (ms).
var Chapters = []int64{0, 7000, 14000}

// Spec describes a synthesized source.
type Spec struct {
	Name       string
	Format     string   // ffmpeg muxer: mp3, ipod, mp4, flac, wav, ogg
	Codec      []string // encoder arguments
	Rate       int
	Channels   int
	Seconds    float64
	Chapters   bool // add Chapters (and Tags)
	Tags       bool // add title/artist/ReplayGain tags
	Cover      bool // attach a PNG cover
	Ext        string
	ExtraInput []string
}

// Synth writes a source file into dir and returns its path.
func Synth(t testing.TB, ffmpeg, dir string, s Spec) string {
	t.Helper()
	var expr []string
	for _, m := range Marks {
		if m+0.2 <= s.Seconds {
			expr = append(expr, fmt.Sprintf("between(t,%g,%g)", m, m+0.2))
		}
	}
	cond := "0"
	if len(expr) > 0 {
		cond = strings.Join(expr, "+")
	}
	// Low-level noise gives VBR sources a realistic bitrate.
	ch := "0.5*sin(2*PI*1000*t)*(" + cond + ")+0.02*(2*random(0)-1)"
	layout := strings.TrimSuffix(strings.Repeat(ch+"|", s.Channels), "|")
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("aevalsrc='%s':s=%d:d=%g", layout, s.Rate, s.Seconds)}
	maps := []string{"-map", "0:a"}
	next := 1
	if s.Chapters || s.Tags {
		meta := filepath.Join(dir, s.Name+".meta")
		var b strings.Builder
		b.WriteString(";FFMETADATA1\ntitle=Synth " + s.Name + "\nartist=MediaVault Test\nREPLAYGAIN_TRACK_GAIN=-6.50 dB\n")
		for i, c := range Chapters {
			if !s.Chapters {
				break
			}
			end := int64(s.Seconds * 1000)
			if i+1 < len(Chapters) {
				end = Chapters[i+1]
			}
			fmt.Fprintf(&b, "[CHAPTER]\nTIMEBASE=1/1000\nSTART=%d\nEND=%d\ntitle=Chapter %d\n", c, end, i+1)
		}
		if e := os.WriteFile(meta, []byte(b.String()), 0600); e != nil {
			t.Fatal(e)
		}
		args = append(args, "-f", "ffmetadata", "-i", meta)
		maps = append(maps, "-map_metadata", strconv.Itoa(next))
		if s.Chapters {
			maps = append(maps, "-map_chapters", strconv.Itoa(next))
		}
		next++
	}
	if s.Cover {
		png := filepath.Join(dir, s.Name+"-cover.png")
		if b, e := exec.Command(ffmpeg, "-nostdin", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "color=c=red:s=64x64", "-frames:v", "1", png).CombinedOutput(); e != nil {
			t.Fatalf("cover: %v %s", e, b)
		}
		args = append(args, "-i", png)
		maps = append(maps, "-map", strconv.Itoa(next)+":v", "-c:v", "copy", "-disposition:v:0", "attached_pic")
	}
	out := filepath.Join(dir, s.Name+"."+s.Ext)
	args = append(args, maps...)
	args = append(args, s.Codec...)
	args = append(args, "-ar", strconv.Itoa(s.Rate), "-ac", strconv.Itoa(s.Channels), "-f", s.Format, out)
	if b, e := exec.Command(ffmpeg, args...).CombinedOutput(); e != nil {
		t.Fatalf("synth %s: %v\n%s", s.Name, e, b)
	}
	return out
}

// ConcatMP3 writes n copies of a CBR MP3 (without tags) back to back: a
// long, valid source made in milliseconds.
func ConcatMP3(t testing.TB, src, out string, n int) {
	t.Helper()
	b, e := os.ReadFile(src)
	if e != nil {
		t.Fatal(e)
	}
	f, e := os.Create(out)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	for range n {
		if _, e := f.Write(b); e != nil {
			t.Fatal(e)
		}
	}
}

// Onsets decodes audio (a file path) to 48 kHz mono and returns the times
// (seconds) where a tone burst starts after at least 300 ms of silence.
func Onsets(t testing.TB, ffmpeg, path string) []float64 {
	t.Helper()
	path = decoded(t, path)
	cmd := exec.Command(ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-i", path, "-map", "0:a:0", "-ac", "1", "-ar", "48000", "-f", "s16le", "-")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if e := cmd.Run(); e != nil {
		t.Fatalf("decode %s: %v %s", path, e, errb.String())
	}
	n := out.Len() / 2
	samples := make([]int16, n)
	_ = binary.Read(bytes.NewReader(out.Bytes()), binary.LittleEndian, samples)
	const threshold = 0.1 * 32768
	var got []float64
	quiet := 0
	for i, s := range samples {
		if math.Abs(float64(s)) > threshold {
			if quiet >= 48000*3/10 {
				got = append(got, float64(i)/48000)
			}
			quiet = 0
		} else {
			quiet++
		}
	}
	return got
}

// PCMMD5 is the MD5 of a file's first audio stream decoded to 32-bit PCM, so
// lossless encodings of the same samples compare equal.
func PCMMD5(t testing.TB, ffmpeg, path string) string {
	t.Helper()
	path = decoded(t, path)
	b, e := exec.Command(ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-i", path, "-map", "0:a:0", "-c:a", "pcm_s32le", "-f", "md5", "-").Output()
	if e != nil {
		t.Fatalf("md5 %s: %v", path, e)
	}
	return strings.TrimSpace(string(b))
}

// Probe runs ffprobe on a file and returns its JSON.
type Probe struct {
	Format struct {
		Name     string            `json:"format_name"`
		Duration string            `json:"duration"`
		Tags     map[string]string `json:"tags"`
	} `json:"format"`
	Streams []struct {
		Type        string            `json:"codec_type"`
		Codec       string            `json:"codec_name"`
		Channels    int               `json:"channels"`
		SampleRate  string            `json:"sample_rate"`
		Tags        map[string]string `json:"tags"`
		Disposition struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
	} `json:"streams"`
	Chapters []struct {
		Start string            `json:"start_time"`
		Tags  map[string]string `json:"tags"`
	} `json:"chapters"`
}

func FFprobe(t testing.TB, ffprobe, path string) Probe {
	t.Helper()
	b, e := exec.Command(ffprobe, "-v", "error", "-print_format", "json", "-show_format", "-show_streams", "-show_chapters", path).Output()
	if e != nil {
		t.Fatalf("ffprobe %s: %v", path, e)
	}
	var p Probe
	if e := json.Unmarshal(b, &p); e != nil {
		t.Fatal(e)
	}
	return p
}

// Tag finds a tag case-insensitively in format or stream tags.
func (p Probe) Tag(name string) string {
	for k, v := range p.Format.Tags {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	for _, s := range p.Streams {
		for k, v := range s.Tags {
			if strings.EqualFold(k, name) {
				return v
			}
		}
	}
	return ""
}

// decoded returns path itself, or, when MEDIAVAULT_TEST_AUDIO_FFMPEG names the build under
// test, a FLAC of path's first audio stream decoded by that build. Analysis
// then uses the production demuxers and decoders (honouring edit lists the
// way they write them) while the lab ffmpeg only reads lossless FLAC: an
// older lab ffmpeg misreads the encoder delay of a newer build's
// fragmented MP4.
func decoded(t testing.TB, path string) string {
	t.Helper()
	bin := os.Getenv("MEDIAVAULT_TEST_AUDIO_FFMPEG")
	if bin == "" {
		return path
	}
	out := filepath.Join(t.TempDir(), "decoded.flac")
	if b, e := exec.Command(bin, "-nostdin", "-hide_banner", "-loglevel", "error", "-i", path, "-map", "0:a:0", "-c:a", "flac", "-f", "flac", out).CombinedOutput(); e != nil {
		t.Fatalf("decode %s with %s: %v %s", path, bin, e, b)
	}
	return out
}
