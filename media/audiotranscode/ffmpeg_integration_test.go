package audiotranscode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode/mediatest"
)

// Real-encoder tests. They need ffmpeg/ffprobe with libopus, aac, flac and
// (for synthesizing sources) libmp3lame, alac and libvorbis. Without them
// they skip loudly; MEDIAVAULT_TEST_REQUIRE_FFMPEG=1 turns the skip into a failure.

type realSource struct {
	spec  mediatest.Spec
	class Class
}

var realSources = []realSource{
	{mediatest.Spec{Name: "mp3-320", Format: "mp3", Codec: []string{"-c:a", "libmp3lame", "-b:a", "320k"}, Rate: 44100, Channels: 2, Seconds: 20, Cover: true, Ext: "mp3"}, Music},
	{mediatest.Spec{Name: "mp3-128", Format: "mp3", Codec: []string{"-c:a", "libmp3lame", "-b:a", "128k"}, Rate: 44100, Channels: 2, Seconds: 20, Ext: "mp3"}, Music},
	{mediatest.Spec{Name: "aac-256", Format: "ipod", Codec: []string{"-c:a", "aac", "-b:a", "256k"}, Rate: 44100, Channels: 2, Seconds: 20, Ext: "m4a"}, Music},
	{mediatest.Spec{Name: "flac-16", Format: "flac", Codec: []string{"-c:a", "flac", "-sample_fmt", "s16"}, Rate: 44100, Channels: 2, Seconds: 20, Tags: true, Ext: "flac"}, Music},
	{mediatest.Spec{Name: "flac-24-96", Format: "flac", Codec: []string{"-c:a", "flac", "-sample_fmt", "s32", "-bits_per_raw_sample", "24"}, Rate: 96000, Channels: 2, Seconds: 20, Ext: "flac"}, Music},
	{mediatest.Spec{Name: "wav-16", Format: "wav", Codec: []string{"-c:a", "pcm_s16le"}, Rate: 44100, Channels: 2, Seconds: 20, Ext: "wav"}, Music},
	{mediatest.Spec{Name: "wav-24", Format: "wav", Codec: []string{"-c:a", "pcm_s24le"}, Rate: 48000, Channels: 2, Seconds: 20, Ext: "wav"}, Music},
	{mediatest.Spec{Name: "alac", Format: "ipod", Codec: []string{"-c:a", "alac"}, Rate: 44100, Channels: 2, Seconds: 20, Ext: "m4a"}, Music},
	{mediatest.Spec{Name: "vorbis-160", Format: "ogg", Codec: []string{"-c:a", "libvorbis", "-b:a", "160k"}, Rate: 44100, Channels: 2, Seconds: 20, Ext: "ogg"}, Music},
	{mediatest.Spec{Name: "opus-128", Format: "ogg", Codec: []string{"-c:a", "libopus", "-b:a", "128k"}, Rate: 48000, Channels: 2, Seconds: 20, Ext: "opus"}, Music},
	{mediatest.Spec{Name: "m4b-128", Format: "ipod", Codec: []string{"-c:a", "aac", "-b:a", "128k"}, Rate: 44100, Channels: 2, Seconds: 20, Chapters: true, Cover: true, Ext: "m4b"}, Spoken},
	{mediatest.Spec{Name: "mp3-64-mono", Format: "mp3", Codec: []string{"-c:a", "libmp3lame", "-b:a", "64k"}, Rate: 44100, Channels: 1, Seconds: 20, Ext: "mp3"}, Spoken},
	{mediatest.Spec{Name: "wav-mono", Format: "wav", Codec: []string{"-c:a", "pcm_s16le"}, Rate: 22050, Channels: 1, Seconds: 20, Ext: "wav"}, Spoken},
}

// Every row, not just the defaults, runs against these sources.
var allRowsFor = map[string]bool{"flac-16": true, "m4b-128": true, "alac": true}

func realRunner(t *testing.T) (*FFmpeg, string, string) {
	t.Helper()
	bin, probe := mediatest.Tools(t)
	ffmpeg, ffprobe := mediatest.Lab(t)
	r, e := NewFFmpeg(context.Background(), bin, probe)
	if e != nil {
		t.Fatal(e)
	}
	return r, ffmpeg, ffprobe
}

func probeSource(t *testing.T, r *FFmpeg, path string) (SourceInfo, *os.File) {
	t.Helper()
	f, e := os.Open(path)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { f.Close() })
	info, e := r.Probe(context.Background(), f)
	if e != nil {
		t.Fatalf("probe %s: %v", path, e)
	}
	b, _ := os.ReadFile(path)
	sum := sha256.Sum256(b)
	info.Digest, info.Size = hex.EncodeToString(sum[:]), int64(len(b))
	return info, f
}

func encodeFile(t *testing.T, r *FFmpeg, src *os.File, info SourceInfo, rep Representation, dir string) string {
	t.Helper()
	out := filepath.Join(dir, rep.Profile+"-"+rep.Encoder.ID+"."+rep.Encoder.Ext)
	if _, e := src.Seek(0, io.SeekStart); e != nil {
		t.Fatal(e)
	}
	e := r.Encode(context.Background(), EncodeRequest{Src: src, Info: info, Rep: rep, Out: out, Timeout: 2 * time.Minute, Background: true, MaxBytes: 1 << 30})
	if e != nil {
		t.Fatalf("encode %s/%s: %v", rep.Profile, rep.Encoder.ID, e)
	}
	return out
}

// pcmMD5 hashes the decoded audio of the first audio stream.

func TestRealEncodeMatrix(t *testing.T) {
	r, ffmpeg, ffprobe := realRunner(t)
	dir := t.TempDir()
	t.Logf("using %s", r.Version())
	var mu sync.Mutex
	gaps := map[string]float64{} // worst duration delta per row
	for _, rs := range realSources {
		t.Run(rs.spec.Name, func(t *testing.T) {
			t.Parallel()
			sdir := filepath.Join(dir, rs.spec.Name)
			_ = os.MkdirAll(sdir, 0700)
			path := mediatest.Synth(t, ffmpeg, sdir, rs.spec)
			info, src := probeSource(t, r, path)
			if d := info.DurationMS - int64(rs.spec.Seconds*1000); d < -60 || d > 60 {
				t.Fatalf("source duration %d ms", info.DurationMS)
			}
			if rs.spec.Chapters && info.Chapters != len(mediatest.Chapters) {
				t.Fatalf("source chapters %d", info.Chapters)
			}
			srcProbe := mediatest.FFprobe(t, ffprobe, path)
			type row struct{ lossy, lossless string }
			rows := []row{{DefaultCodec, DefaultLossless}}
			if allRowsFor[rs.spec.Name] {
				rows = append(rows, row{"aac", "flac"}, row{"opus-ogg", ""})
				// opus-caf is optional: FFmpeg 9.1 refuses Opus in CAF, and the
				// startup self-test then leaves the service original-only.
				caf, _ := LookupEncoder("opus-caf")
				if e := selfTest(context.Background(), r, &caf, nil); e != nil {
					t.Logf("opus-caf unavailable in this ffmpeg: %v", e)
				} else {
					rows = append(rows, row{"opus-caf", ""})
				}
			}
			done := map[string]bool{}
			for _, rw := range rows {
				enc, _ := LookupEncoder(rw.lossy)
				var ll *Encoder
				if rw.lossless != "" {
					l, _ := LookupLossless(rw.lossless)
					ll = &l
				}
				plan := Plan(info, rs.class, &enc, ll)
				if len(plan) < 2 && rs.spec.Name != "mp3-64-mono" {
					t.Fatalf("%s offers only %v", rw.lossy, plan)
				}
				for _, rep := range plan {
					id := rep.Profile + "/" + rep.Encoder.ID
					if rep.Passthrough || done[id] {
						continue
					}
					done[id] = true
					t.Run(strings.ReplaceAll(id, "/", "-"), func(t *testing.T) {
						out := encodeFile(t, r, src, info, rep, sdir)
						checkOutput(t, r, ffmpeg, ffprobe, path, out, info, srcProbe, rs.spec, rep)
						o, _ := r.Check(context.Background(), out)
						mu.Lock()
						d := math.Abs(float64(o.DurationMS - info.DurationMS))
						if d > gaps[rep.Encoder.ID] {
							gaps[rep.Encoder.ID] = d
						}
						mu.Unlock()
					})
				}
			}
		})
	}
	t.Cleanup(func() { t.Logf("worst duration delta (ms) by row: %v", gaps) })
}

func checkOutput(t *testing.T, r *FFmpeg, ffmpeg, ffprobe, srcPath, out string, info SourceInfo, srcProbe mediatest.Probe, spec mediatest.Spec, rep Representation) {
	t.Helper()
	o, e := r.Check(context.Background(), out)
	if e != nil {
		t.Fatalf("check: %v", e)
	}
	if e := verifyOutput(o, info, rep); e != nil {
		t.Fatalf("verify: %v (%+v)", e, o)
	}
	// Duration within 50 ms, or one codec frame when that is longer.
	tol := int64(50)
	if d := o.DurationMS - info.DurationMS; d < -tol || d > tol {
		t.Fatalf("duration %d ms vs source %d ms", o.DurationMS, info.DurationMS)
	}
	if rep.Encoder.Faststart && !o.MoovFirst {
		t.Fatal("MP4 output is not faststart")
	}
	if rep.Encoder.Faststart {
		if e := CheckFaststart(out); e != nil {
			t.Fatal(e)
		}
	}
	if !rep.Encoder.Lossless && o.SampleRate != rep.SampleRate {
		t.Fatalf("sample rate %d, planned %d", o.SampleRate, rep.SampleRate)
	}
	if rep.spec.Channels > 0 && o.Channels != rep.spec.Channels {
		t.Fatalf("channels %d, planned %d", o.Channels, rep.spec.Channels)
	}
	p := mediatest.FFprobe(t, ffprobe, out)
	audio := 0
	for _, s := range p.Streams {
		switch {
		case s.Type == "audio" && s.Disposition.AttachedPic == 0:
			audio++
		case s.Type == "data" && spec.Chapters && rep.Encoder.Container == "m4a":
			// The MP4 muxer stores chapters as a QuickTime chapter text
			// track as well as in chpl; AVPlayer reads chapters from it.
		default:
			t.Fatalf("cover art or extra stream kept: %+v", s)
		}
	}
	if audio != 1 {
		t.Fatalf("%d audio streams", audio)
	}
	// Chapters and tags.
	if spec.Chapters && rep.Encoder.Chapters {
		if len(p.Chapters) != len(mediatest.Chapters) {
			t.Fatalf("chapters %d, want %d", len(p.Chapters), len(mediatest.Chapters))
		}
		for i, c := range p.Chapters {
			var s float64
			fmt.Sscanf(c.Start, "%g", &s)
			if math.Abs(s*1000-float64(mediatest.Chapters[i])) > 50 {
				t.Fatalf("chapter %d starts at %s", i, c.Start)
			}
			if c.Tags["title"] != fmt.Sprintf("Chapter %d", i+1) {
				t.Fatalf("chapter %d title %v", i, c.Tags)
			}
		}
	}
	if (spec.Chapters || spec.Tags) && rep.Encoder.Container != "caf" {
		if got, want := p.Tag("title"), srcProbe.Tag("title"); got != want || got == "" {
			t.Fatalf("title tag %q, want %q", got, want)
		}
		if got := p.Tag("REPLAYGAIN_TRACK_GAIN"); got != srcProbe.Tag("REPLAYGAIN_TRACK_GAIN") {
			t.Fatalf("ReplayGain tag %q, source %q", got, srcProbe.Tag("REPLAYGAIN_TRACK_GAIN"))
		}
	}
	// Positions: the tone marks land where they were in the source.
	want := mediatest.Onsets(t, ffmpeg, srcPath)
	got := mediatest.Onsets(t, ffmpeg, out)
	if len(got) != len(want) {
		t.Fatalf("onsets %v, source %v", got, want)
	}
	for i := range want {
		if d := math.Abs(got[i] - want[i]); d > 0.010 {
			t.Fatalf("mark %d at %.4f s, source %.4f s", i, got[i], want[i])
		}
	}
	// Lossless rows decode to exactly the source samples.
	if rep.Encoder.Lossless {
		if mediatest.PCMMD5(t, ffmpeg, out) != mediatest.PCMMD5(t, ffmpeg, srcPath) {
			t.Fatal("lossless output differs from source samples")
		}
	}
	if rep.Encoder.Container == "m4a" {
		tr := audioTrack(t, out)
		// Opus in MP4 carries the encoder delay in dOps and the edit list.
		if rep.Encoder.ID == "opus-mp4" && (tr.preSkip == 0 || int64(tr.preSkip) != tr.mediaTime*48000/int64(tr.timescale)) {
			t.Fatalf("pre-skip %d, edit list media_time %d (timescale %d)", tr.preSkip, tr.mediaTime, tr.timescale)
		}
		if rep.Encoder.Codec == "aac" && tr.mediaTime != 1024 {
			t.Fatalf("AAC priming in edit list %d, want 1024", tr.mediaTime)
		}
		// The edit list plays the source's length: to the millisecond for
		// lossless sources (whose probed duration is exact), within the
		// duration rule for lossy ones (whose probed duration includes
		// encoder padding that decoding trims).
		if tr.movieScale != uint32(rep.spec.SampleRate) {
			t.Fatalf("movie timescale %d, want %d", tr.movieScale, rep.spec.SampleRate)
		}
		want := info.DurationMS * int64(tr.movieScale) / 1000
		slack := int64(tr.movieScale) * 50 / 1000
		if info.Lossless() {
			slack = int64(tr.movieScale) / 1000
		}
		if d := tr.segment - want; d < -slack || d > slack {
			t.Fatalf("edit list plays %d samples, source %d ms = %d samples", tr.segment, info.DurationMS, want)
		}
	}
}

type mp4Track struct {
	preSkip    uint16
	opus       bool
	audio      bool
	mediaTime  int64 // first edit: media start, in the media timescale
	segment    int64 // first edit: duration, in the movie timescale
	timescale  uint32
	movieScale uint32
}

// audioTrack reads the sound track's edit list, timescales and (for Opus)
// the dOps PreSkip from an MP4 file.
func audioTrack(t *testing.T, path string) mp4Track {
	t.Helper()
	b, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	var movie uint32
	var cur *mp4Track
	var tracks []*mp4Track
	var walk func(lo, hi int)
	walk = func(lo, hi int) {
		for o := lo; o+8 <= hi; {
			size := int(binary.BigEndian.Uint32(b[o:]))
			typ := string(b[o+4 : o+8])
			if size < 8 || o+size > hi {
				return
			}
			body := b[o+8 : o+size]
			switch typ {
			case "trak":
				cur = &mp4Track{}
				tracks = append(tracks, cur)
				walk(o+8, o+size)
			case "moov", "edts", "mdia", "minf", "stbl":
				walk(o+8, o+size)
			case "stsd":
				walk(o+16, o+size)
			case "Opus":
				walk(o+8+28, o+size)
			case "smhd":
				cur.audio = true
			case "dOps":
				cur.opus, cur.preSkip = true, binary.BigEndian.Uint16(body[2:4])
			case "mvhd":
				if body[0] == 1 {
					movie = binary.BigEndian.Uint32(body[20:24])
				} else {
					movie = binary.BigEndian.Uint32(body[12:16])
				}
			case "mdhd":
				if body[0] == 1 {
					cur.timescale = binary.BigEndian.Uint32(body[20:24])
				} else {
					cur.timescale = binary.BigEndian.Uint32(body[12:16])
				}
			case "elst":
				if body[0] == 1 {
					cur.segment = int64(binary.BigEndian.Uint64(body[8:16]))
					cur.mediaTime = int64(binary.BigEndian.Uint64(body[16:24]))
				} else {
					cur.segment = int64(binary.BigEndian.Uint32(body[8:12]))
					cur.mediaTime = int64(int32(binary.BigEndian.Uint32(body[12:16])))
				}
			}
			o += size
		}
	}
	walk(0, len(b))
	for _, tr := range tracks {
		if tr.audio {
			tr.movieScale = movie
			return *tr
		}
	}
	t.Fatal("no sound track")
	return mp4Track{}
}

// firstWrite records when the first byte arrives.
type firstWrite struct {
	mu    sync.Mutex
	at    time.Time
	buf   bytes.Buffer
	first chan struct{}
	limit int
}

func (w *firstWrite) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.at.IsZero() && len(p) > 0 {
		w.at = time.Now()
		close(w.first)
	}
	if w.limit > 0 && w.buf.Len() >= w.limit {
		return 0, errors.New("enough")
	}
	return w.buf.Write(p)
}

func TestRealLiveSeekLandsOnMark(t *testing.T) {
	r, ffmpeg, _ := realRunner(t)
	dir := t.TempDir()
	for _, rs := range []realSource{realSources[3], realSources[10], realSources[1]} {
		t.Run(rs.spec.Name, func(t *testing.T) {
			path := mediatest.Synth(t, ffmpeg, dir, rs.spec)
			info, src := probeSource(t, r, path)
			enc, _ := LookupEncoder("")
			ll, _ := LookupLossless("")
			profile := "96"
			if rs.class == Spoken {
				profile = "32"
			}
			for _, row := range []string{"opus-mp4", "aac", "opus-ogg"} {
				e, _ := LookupEncoder(row)
				enc = e
				rep, ok := Find(Plan(info, rs.class, &enc, &ll), profile)
				if !ok {
					t.Fatalf("%s not offered", profile)
				}
				for _, start := range []int64{0, 10_000} {
					_, _ = src.Seek(0, io.SeekStart)
					w := &firstWrite{first: make(chan struct{})}
					if e := r.Live(context.Background(), EncodeRequest{Src: src, Info: info, Rep: rep, StartMS: start, Timeout: time.Minute}, w); e != nil {
						t.Fatalf("live %s t=%d: %v", row, start, e)
					}
					out := filepath.Join(dir, fmt.Sprintf("%s-%s-%d.%s", rs.spec.Name, row, start, rep.Encoder.Ext))
					_ = os.WriteFile(out, w.buf.Bytes(), 0600)
					if rep.Encoder.Container == "m4a" {
						boxes, e := TopLevelBoxes(bytes.NewReader(w.buf.Bytes()), int64(w.buf.Len()))
						if e != nil || len(boxes) < 3 || boxes[0].Type != "ftyp" || boxes[1].Type != "moov" || boxes[2].Type != "moof" {
							t.Fatalf("live MP4 layout %v %v", boxes, e)
						}
					}
					var want []float64
					for _, m := range mediatest.Marks {
						if m*1000 >= float64(start) {
							want = append(want, m-float64(start)/1000)
						}
					}
					got := mediatest.Onsets(t, ffmpeg, out)
					if len(got) != len(want) {
						t.Fatalf("%s t=%d onsets %v, want %v", row, start, got, want)
					}
					for i := range want {
						if d := math.Abs(got[i] - want[i]); d > 0.030 {
							t.Fatalf("%s t=%d mark at %.4f s, want %.4f s", row, start, got[i], want[i])
						}
					}
				}
			}
		})
	}
}

// A two-hour spoken source: an uncached stream's first bytes arrive quickly,
// from the start and from deep inside the file.
func TestRealLiveFirstBytesOnLongSource(t *testing.T) {
	r, ffmpeg, _ := realRunner(t)
	dir := t.TempDir()
	chunk := mediatest.Synth(t, ffmpeg, dir, mediatest.Spec{Name: "chunk", Format: "mp3", Codec: []string{"-c:a", "libmp3lame", "-b:a", "64k", "-write_xing", "0", "-id3v2_version", "0"},
		Rate: 44100, Channels: 1, Seconds: 60, Ext: "mp3"})
	long := filepath.Join(dir, "long.mp3")
	mediatest.ConcatMP3(t, chunk, long, 120)
	info, src := probeSource(t, r, long)
	if info.DurationMS < 7_190_000 || info.DurationMS > 7_210_000 {
		t.Fatalf("long source duration %d ms", info.DurationMS)
	}
	enc, _ := LookupEncoder("")
	rep, _ := Find(Plan(info, Spoken, &enc, nil), "32")
	const limit = 5 * time.Second
	for _, start := range []int64{0, 5_400_000} {
		_, _ = src.Seek(0, io.SeekStart)
		ctx, cancel := context.WithCancel(context.Background())
		w := &firstWrite{first: make(chan struct{}), limit: 256 << 10}
		began := time.Now()
		errc := make(chan error, 1)
		go func() {
			errc <- r.Live(ctx, EncodeRequest{Src: src, Info: info, Rep: rep, StartMS: start, Timeout: time.Hour}, w)
		}()
		select {
		case <-w.first:
			t.Logf("t=%ds: first bytes after %v", start/1000, w.at.Sub(began))
		case <-time.After(limit):
			t.Fatalf("t=%ds: no bytes within %v", start/1000, limit)
		case e := <-errc:
			t.Fatalf("live ended early: %v", e)
		}
		cancel()
		<-errc
	}
}

// D1: every rung of every lossy row encodes, cached and live, for mono,
// stereo and 5.1 lossless sources. Mono Opus used to be asked for 320 kbps,
// which libopus refuses (256 kbps per channel at most).
func TestRealChannelLadder(t *testing.T) {
	r, ffmpeg, _ := realRunner(t)
	dir := t.TempDir()
	rows := []string{"opus-mp4", "aac", "opus-ogg"}
	for _, ch := range []int{1, 2, 6} {
		for _, class := range []Class{Music, Spoken} {
			name := fmt.Sprintf("flac-%dch-%d", ch, class)
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				spec := mediatest.Spec{Name: name, Format: "flac", Codec: []string{"-c:a", "flac", "-sample_fmt", "s16"}, Rate: 44100, Channels: ch, Seconds: 3, Ext: "flac"}
				path := mediatest.Synth(t, ffmpeg, dir, spec)
				info, src := probeSource(t, r, path)
				if info.Channels != ch {
					t.Fatalf("source channels %d", info.Channels)
				}
				ll, _ := LookupLossless("")
				for _, row := range rows {
					enc, _ := LookupEncoder(row)
					plan := Plan(info, class, &enc, &ll)
					for _, prof := range Profiles(class) {
						rep := Effective(plan, prof)
						if rep.Profile == "" {
							t.Fatalf("%s %s: no effective representation", row, prof)
						}
						if rep.Passthrough {
							continue
						}
						out := encodeFile(t, r, src, info, rep, t.TempDir())
						o, e := r.Check(context.Background(), out)
						if e != nil {
							t.Fatalf("%s %s: check %v", row, prof, e)
						}
						if !rep.Lossless && o.Channels != rep.Channels {
							t.Fatalf("%s %s: %d channels, planned %d", row, prof, o.Channels, rep.Channels)
						}
						if rep.Encoder.LiveMuxer == "" {
							continue
						}
						_, _ = src.Seek(0, io.SeekStart)
						w := &firstWrite{first: make(chan struct{})}
						if e := r.Live(context.Background(), EncodeRequest{Src: src, Info: info, Rep: rep, Timeout: time.Minute}, w); e != nil {
							t.Fatalf("%s %s live: %v", row, prof, e)
						}
						if w.buf.Len() == 0 {
							t.Fatalf("%s %s live: no output", row, prof)
						}
					}
				}
			})
		}
	}
}
