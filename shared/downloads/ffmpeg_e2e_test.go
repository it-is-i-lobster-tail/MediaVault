package downloads

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/httprange"
	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode"
	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode/mediatest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// addRealBook copies a real audio file into the library as a one-track book.
func (f *fx) addRealBook(src string, durationMS int64, codec string) (string, string) {
	f.t.Helper()
	b, e := os.ReadFile(src)
	if e != nil {
		f.t.Fatal(e)
	}
	rel := audiocore.NewID() + filepath.Ext(src)
	p := filepath.Join(f.x.Config.MediaRoots["demo"], rel)
	if e := os.WriteFile(p, b, 0600); e != nil {
		f.t.Fatal(e)
	}
	st, _ := os.Stat(p)
	sum := sha256.Sum256(b)
	book, track := audiocore.NewID(), audiocore.NewID()
	if e := f.app.Write(f.t.Context(), func(tx *sql.Tx) error {
		if _, e := tx.Exec("INSERT INTO books(id,library_id,title,author,narrator,series,available) VALUES(?,?,?,?,?,?,1)", book, "demo", "Real", "Author", "", ""); e != nil {
			return e
		}
		_, e := tx.Exec("INSERT INTO tracks VALUES(?,?,?,?,?,?,?,?,?,?,1)", track, book, rel, hex.EncodeToString(sum[:]), st.Size(), st.ModTime().UnixNano(), durationMS, codec, 0, []byte("[]"))
		return e
	}); e != nil {
		f.t.Fatal(e)
	}
	return book, track
}

// End to end with the real encoder: an M4B with chapters and cover is
// downloaded at 32 kbps (Opus in faststart MP4), fetched resumably and
// verified, then streamed live from an offset.
func TestRealFFmpegDownloadAndStream(t *testing.T) {
	ffmpeg, ffprobe := mediatest.Tools(t)
	lab, _ := mediatest.Lab(t)
	run, e := audiotranscode.NewFFmpeg(context.Background(), ffmpeg, ffprobe)
	if e != nil {
		t.Fatal(e)
	}
	f := newFx(t, func(c *audiocore.TranscodeConfig) { c.FFmpeg, c.FFprobe = ffmpeg, ffprobe; c.Workers = 2 }, run)
	dir := t.TempDir()
	src := mediatest.Synth(t, lab, dir, mediatest.Spec{Name: "book", Format: "ipod", Codec: []string{"-c:a", "aac", "-b:a", "128k"}, Rate: 44100, Channels: 2,
		Seconds: 20, Chapters: true, Cover: true, Ext: "m4b"})
	book, track := f.addRealBook(src, 20_000, "aac")

	reps := decode[bookView](t, f.mustStatus(f.as("GET", "/v1/books/"+book+"/representations", "", nil), 200))
	if got := profiles(reps.Tracks[0]); len(got) != 4 || got[1] != "64" {
		t.Fatalf("offered %v", got)
	}
	if r := reps.Tracks[0].Representations[2]; r.Codec != "opus" || r.Container != "m4a" || r.MIME != "audio/mp4; codecs=opus" {
		t.Fatalf("32 kbps representation %+v", r)
	}

	// Download.
	v := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "32"), nil), 201))
	deadline := time.Now().Add(60 * time.Second)
	for v.State != "ready" {
		if time.Now().After(deadline) || v.State == "failed" {
			t.Fatalf("download %+v", v)
		}
		w := f.as("GET", "/v1/me/downloads/"+v.ID+"?wait=5", "", map[string]string{"If-None-Match": v.ETag()})
		if w.Code == 200 {
			v = decode[Download](t, w)
		}
	}
	file := v.Files[0]
	sha := str(file.SHA256)
	url := "/v1/me/downloads/" + v.ID + "/files/" + file.FileID
	part1 := f.mustStatus(f.as("GET", url, "", map[string]string{"Range": "bytes=0-9999"}), 206).Body.Bytes()
	part2 := f.mustStatus(f.as("GET", url, "", map[string]string{"Range": "bytes=10000-", "If-Range": httprange.ETag(sha)}), 206).Body.Bytes()
	body := append(append([]byte{}, part1...), part2...)
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != sha || int64(len(body)) != *file.Bytes {
		t.Fatal("resumed download does not match bytes/sha256")
	}
	out := filepath.Join(dir, "download.m4a")
	_ = os.WriteFile(out, body, 0600)
	if e := audiotranscode.CheckFaststart(out); e != nil {
		t.Fatal(e)
	}
	p := mediatest.FFprobe(t, ffprobe, out)
	if len(p.Chapters) != 3 || p.Tag("title") != "Synth book" {
		t.Fatalf("chapters/tags lost: %+v", p)
	}
	audio := 0
	for _, s := range p.Streams {
		if s.Type == "audio" {
			audio++
			if s.Codec != "opus" || s.Channels != 1 {
				t.Fatalf("stream %+v", s)
			}
		} else if s.Type != "data" {
			t.Fatalf("unexpected stream %+v", s)
		}
	}
	if audio != 1 {
		t.Fatal("audio streams")
	}
	onsets := mediatest.Onsets(t, lab, out)
	if len(onsets) != 2 || math.Abs(onsets[0]-5) > 0.01 || math.Abs(onsets[1]-12) > 0.01 {
		t.Fatalf("download marks %v", onsets)
	}
	// The cached representation is now served with ranges on the audio route.
	w := f.mustStatus(f.as("GET", "/v1/tracks/"+track+"/audio?profile=32", "", nil), 200)
	if w.Header().Get("ETag") != httprange.ETag(sha) || w.Header().Get(audiotranscode.HeaderState) != "cached" {
		t.Fatalf("cached audio %v", w.Header())
	}

	// Live stream from 10 s at another profile.
	srv := f.server(f.leaf)
	resp, e := http.Get(srv.URL + "/v1/tracks/" + track + "/audio?profile=24&t=10")
	if e != nil {
		t.Fatal(e)
	}
	live, e := io.ReadAll(resp.Body)
	resp.Body.Close()
	if e != nil || resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode, e)
	}
	if h := resp.Header; h.Get(audiotranscode.HeaderState) != "streaming" || h.Get(audiotranscode.HeaderStart) != "10.000" || h.Get("Content-Length") != "" ||
		h.Get("Content-Type") != "audio/mp4; codecs=opus" {
		t.Fatalf("live headers %v", h)
	}
	lp := filepath.Join(dir, "live.m4a")
	_ = os.WriteFile(lp, live, 0600)
	if got := mediatest.Onsets(t, lab, lp); len(got) != 1 || math.Abs(got[0]-2) > 0.03 {
		t.Fatalf("live marks %v (want one at 2.0 s)", got)
	}
}

// Every music profile with the real encoder: each lossless source (FLAC,
// 24-bit WAV, ALAC) gets FLAC-in-MP4 with identical PCM and every lossy rung;
// lossy sources (MP3, AAC, Vorbis, Opus) are never offered or encoded at a
// rung within 90% of their bitrate. Each offered profile is downloaded and
// checked with ffprobe.
func TestRealMusicProfiles(t *testing.T) {
	ffmpeg, ffprobe := mediatest.Tools(t)
	lab, _ := mediatest.Lab(t)
	run, e := audiotranscode.NewFFmpeg(context.Background(), ffmpeg, ffprobe)
	if e != nil {
		t.Fatal(e)
	}
	f := newFx(t, func(c *audiocore.TranscodeConfig) { c.FFmpeg, c.FFprobe = ffmpeg, ffprobe; c.Workers = 2 }, run)
	dir := t.TempDir()
	type source struct {
		spec          mediatest.Spec
		codec, contnr string
		rate, bits    int
		want          []string
	}
	all := []string{"original", "flac", "320", "160", "96", "24"}
	sources := []source{
		{mediatest.Spec{Name: "flac", Format: "flac", Codec: []string{"-c:a", "flac", "-sample_fmt", "s16"}, Rate: 44100, Channels: 2, Seconds: 14, Ext: "flac"}, "flac", "flac", 44100, 16, all},
		{mediatest.Spec{Name: "wav24", Format: "wav", Codec: []string{"-c:a", "pcm_s24le"}, Rate: 96000, Channels: 2, Seconds: 14, Ext: "wav"}, "pcm", "wav", 96000, 24, all},
		{mediatest.Spec{Name: "alac", Format: "ipod", Codec: []string{"-c:a", "alac"}, Rate: 48000, Channels: 2, Seconds: 14, Ext: "m4a"}, "alac", "m4a", 48000, 16, all},
		{mediatest.Spec{Name: "mp3", Format: "mp3", Codec: []string{"-c:a", "libmp3lame", "-b:a", "128k"}, Rate: 44100, Channels: 2, Seconds: 14, Ext: "mp3"}, "mp3", "mp3", 44100, 0, []string{"original", "96", "24"}},
		{mediatest.Spec{Name: "aac", Format: "ipod", Codec: []string{"-c:a", "aac", "-b:a", "256k"}, Rate: 44100, Channels: 2, Seconds: 14, Ext: "m4a"}, "aac", "m4a", 44100, 0, []string{"original", "160", "96", "24"}},
		{mediatest.Spec{Name: "vorbis", Format: "ogg", Codec: []string{"-c:a", "libvorbis", "-b:a", "160k"}, Rate: 44100, Channels: 2, Seconds: 14, Ext: "ogg"}, "vorbis", "ogg", 44100, 0, []string{"original", "96", "24"}},
		{mediatest.Spec{Name: "opus", Format: "ogg", Codec: []string{"-c:a", "libopus", "-b:a", "96k"}, Rate: 48000, Channels: 2, Seconds: 14, Ext: "opus"}, "opus", "ogg", 48000, 0, []string{"original", "24"}},
	}
	var srcs []musicSrc
	paths := map[string]string{}
	for i, s := range sources {
		p := mediatest.Synth(t, lab, dir, s.spec)
		b, e := os.ReadFile(p)
		if e != nil {
			t.Fatal(e)
		}
		rel := "Real/" + filepath.Base(p)
		paths[s.spec.Name] = rel
		srcs = append(srcs, musicSrc{path: rel, album: "Real", number: i + 1, body: b, codec: s.codec, contnr: s.contnr,
			info: audiotranscode.SourceInfo{DurationMS: 14000, SampleRate: s.rate, Channels: 2, Bits: s.bits}})
	}
	ids := f.addMusic(srcs...)

	type pending struct {
		src     source
		profile string
		id      string
	}
	var jobs []pending
	for _, s := range sources {
		track := ids[paths[s.spec.Name]]
		v := decode[trackView](t, f.mustStatus(f.as("GET", "/v1/music/tracks/"+track+"/representations", "", nil), 200))
		var got []string
		for _, r := range v.Representations {
			got = append(got, r.Profile)
		}
		if !slices.Equal(got, s.want) {
			t.Fatalf("%s: offered %v, want %v", s.spec.Name, got, s.want)
		}
		for _, prof := range s.want[1:] {
			d := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", item("music_track", track, prof), nil), 201))
			jobs = append(jobs, pending{s, prof, d.ID})
		}
	}
	for _, j := range jobs {
		name := j.src.spec.Name + "@" + j.profile
		var v Download
		f.eventuallyFor(name, 120*time.Second, func() bool {
			v = f.dl(j.id)
			if v.State == "failed" {
				t.Fatalf("%s failed: %+v", name, v)
			}
			return v.State == "ready"
		})
		file := v.Files[0]
		if file.Profile != j.profile || file.Container != "m4a" {
			t.Fatalf("%s: file %+v", name, file)
		}
		body := f.mustStatus(f.as("GET", "/v1/me/downloads/"+v.ID+"/files/"+file.FileID, "", nil), 200).Body.Bytes()
		sum := sha256.Sum256(body)
		if hex.EncodeToString(sum[:]) != str(file.SHA256) {
			t.Fatalf("%s: sha256", name)
		}
		out := filepath.Join(dir, j.src.spec.Name+"-"+j.profile+".m4a")
		if e := os.WriteFile(out, body, 0600); e != nil {
			t.Fatal(e)
		}
		if e := audiotranscode.CheckFaststart(out); e != nil {
			t.Fatalf("%s: %v", name, e)
		}
		p := mediatest.FFprobe(t, ffprobe, out)
		if len(p.Streams) < 1 || p.Streams[0].Type != "audio" || p.Streams[0].Channels != 2 {
			t.Fatalf("%s: streams %+v", name, p.Streams)
		}
		st := p.Streams[0]
		if j.profile == "flac" {
			if st.Codec != "flac" || st.SampleRate != fmt.Sprint(j.src.rate) || file.Codec != "flac" {
				t.Fatalf("%s: lossless stream %+v", name, st)
			}
			if a, b := mediatest.PCMMD5(t, lab, out), mediatest.PCMMD5(t, lab, filepath.Join(f.musicRoot, paths[j.src.spec.Name])); a != b {
				t.Fatalf("%s: PCM differs from the source", name)
			}
			continue
		}
		if st.Codec != "opus" || st.SampleRate != "48000" || file.Codec != "opus" {
			t.Fatalf("%s: lossy stream %+v", name, st)
		}
		if marks := mediatest.Onsets(t, lab, out); len(marks) != 2 || math.Abs(marks[0]-5) > 0.01 || math.Abs(marks[1]-12) > 0.01 {
			t.Fatalf("%s: marks %v", name, marks)
		}
	}
	// A rung that would upscale is refused on the audio route as well.
	f.problem(f.as("GET", "/v1/music/tracks/"+ids[paths["opus"]]+"/audio?profile=96", "", nil), 409, "profile_unavailable")
	f.problem(f.as("GET", "/v1/music/tracks/"+ids[paths["mp3"]]+"/audio?profile=flac", "", nil), 409, "profile_unavailable")
}

// D7: a source that probes fine but is corrupt part-way (a truncated FLAC, an
// MP3 whose second half is garbage) never streams a clean 200: the response
// is refused before the status line or aborted, and the fill and the
// download fail with output_verification_failed.
func TestRealCorruptSources(t *testing.T) {
	ffmpeg, ffprobe := mediatest.Tools(t)
	lab, _ := mediatest.Lab(t)
	run, e := audiotranscode.NewFFmpeg(context.Background(), ffmpeg, ffprobe)
	if e != nil {
		t.Fatal(e)
	}
	f := newFx(t, func(c *audiocore.TranscodeConfig) { c.FFmpeg, c.FFprobe = ffmpeg, ffprobe; c.Workers = 2 }, run)
	dir := t.TempDir()
	flac := mediatest.Synth(t, lab, dir, mediatest.Spec{Name: "long", Format: "flac", Codec: []string{"-c:a", "flac"}, Rate: 44100, Channels: 2, Seconds: 60, Ext: "flac"})
	mp3 := mediatest.Synth(t, lab, dir, mediatest.Spec{Name: "long", Format: "mp3", Codec: []string{"-c:a", "libmp3lame", "-b:a", "128k"}, Rate: 44100, Channels: 2, Seconds: 60, Ext: "mp3"})
	corrupt := func(src, name string, garbage bool) string {
		b, e := os.ReadFile(src)
		if e != nil {
			t.Fatal(e)
		}
		cut := len(b) * 4 / 10
		if garbage {
			for i := cut; i < len(b); i++ {
				b[i] = byte(i*7919 + i>>3)
			}
		} else {
			b = b[:cut]
		}
		p := filepath.Join(dir, name)
		if e := os.WriteFile(p, b, 0600); e != nil {
			t.Fatal(e)
		}
		return p
	}
	srv := f.server(f.leaf)
	for _, tc := range []struct{ name, path, codec string }{
		{"truncated flac", corrupt(flac, "truncated.flac", false), "flac"},
		{"garbage mp3", corrupt(mp3, "garbage.mp3", true), "mp3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book, track := f.addRealBook(tc.path, 60_000, tc.codec)
			reps := decode[bookView](t, f.mustStatus(f.as("GET", "/v1/books/"+book+"/representations", "", nil), 200))
			if got := profiles(reps.Tracks[0]); len(got) < 2 {
				t.Fatalf("corrupt source offered only %v (probe must still succeed for this test)", got)
			}
			for _, profile := range []string{"64", "24"} {
				resp, e := http.Get(srv.URL + "/v1/tracks/" + track + "/audio?profile=" + profile)
				if e != nil {
					t.Fatal(e)
				}
				body, readErr := io.ReadAll(resp.Body)
				resp.Body.Close()
				t.Logf("%s: %d, %d bytes, read error %v", profile, resp.StatusCode, len(body), readErr)
				switch {
				case resp.StatusCode == 409:
					if !strings.Contains(string(body), "output_verification_failed") && !strings.Contains(string(body), "encode_failed") {
						t.Fatalf("%s: 409 %s", profile, body)
					}
				case resp.StatusCode == 200 && readErr != nil:
					if v := resp.Trailer.Get(audiotranscode.HeaderReadyFinal); v != "" {
						t.Fatalf("%s: aborted stream carried trailer %q", profile, v)
					}
				default:
					t.Fatalf("%s: corrupt source streamed %d cleanly (%d bytes, trailer %q)", profile, resp.StatusCode, len(body), resp.Trailer.Get(audiotranscode.HeaderReadyFinal))
				}
			}
			v := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "32"), nil), 201))
			f.eventuallyFor("download fails", 60*time.Second, func() bool { return f.dl(v.ID).State == "failed" })
			if got := f.dl(v.ID); str(got.FailureCode) != "output_verification_failed" {
				t.Fatalf("download failure %+v", got)
			}
		})
	}
}

// The iOS client's live-then-cached flow with the real encoder, at 160 kbps
// on a FLAC track: HEAD says streaming and starts nothing, one plain GET
// reads the whole live stream, and then that track's 160 representation is
// listed ready and served from the cache with ranges and a strong ETag (its
// sha256), 304 on If-None-Match, and HEAD state cached. A second track with
// the same title and different audio (as the real corpus has, in another
// album) stays uncached: readiness is per track, so a client must poll the
// id it played.
func TestRealCompletedLiveStreamIsCached(t *testing.T) {
	ffmpeg, ffprobe := mediatest.Tools(t)
	lab, _ := mediatest.Lab(t)
	run, e := audiotranscode.NewFFmpeg(context.Background(), ffmpeg, ffprobe)
	if e != nil {
		t.Fatal(e)
	}
	f := newFx(t, func(c *audiocore.TranscodeConfig) { c.FFmpeg, c.FFprobe = ffmpeg, ffprobe; c.Workers = 2 }, run)
	dir := t.TempDir()
	var srcs []musicSrc
	for i, sp := range []mediatest.Spec{
		{Name: "prelude", Format: "flac", Codec: []string{"-c:a", "flac", "-sample_fmt", "s16"}, Rate: 44100, Channels: 2, Seconds: 14, Ext: "flac"},
		{Name: "prelude", Format: "flac", Codec: []string{"-c:a", "flac", "-sample_fmt", "s16"}, Rate: 48000, Channels: 2, Seconds: 14, Ext: "flac"},
	} {
		sub := filepath.Join(dir, fmt.Sprint(i))
		if e := os.Mkdir(sub, 0700); e != nil {
			t.Fatal(e)
		}
		b, e := os.ReadFile(mediatest.Synth(t, lab, sub, sp))
		if e != nil {
			t.Fatal(e)
		}
		album := []string{"Works", "Works (selection)"}[i]
		srcs = append(srcs, musicSrc{path: album + "/prelude.flac", album: album, number: 1, body: b, codec: "flac", contnr: "flac",
			info: audiotranscode.SourceInfo{DurationMS: 14000, SampleRate: sp.Rate, Channels: 2, Bits: 16}})
	}
	ids := f.addMusic(srcs...)
	track, twin := ids["Works/prelude.flac"], ids["Works (selection)/prelude.flac"]
	audio := "/v1/music/tracks/" + track + "/audio?profile=160"
	head := func(path string) http.Header { return f.mustStatus(f.as("HEAD", path, "", nil), 200).Header() }
	rep160 := func(id string) (r repView) {
		for _, x := range decode[trackView](t, f.mustStatus(f.as("GET", "/v1/music/tracks/"+id+"/representations", "", nil), 200)).Representations {
			if x.Profile == "160" {
				r = x
			}
		}
		return r
	}
	if h := head(audio); h.Get(audiotranscode.HeaderState) != "streaming" || rep160(track).Ready {
		t.Fatalf("before playing: %v", h)
	}
	time.Sleep(50 * time.Millisecond)
	if v := decode[struct{ Jobs []struct{ State string } }](t, f.mustStatus(f.op("GET", "/v1/admin/transcodes", "", nil), 200)); len(v.Jobs) != 0 {
		t.Fatalf("HEAD started work: %+v", v.Jobs)
	}
	live := f.mustStatus(f.as("GET", audio, "", nil), 200)
	if h := live.Header(); h.Get(audiotranscode.HeaderState) != "streaming" || h.Get("ETag") != "" || live.Body.Len() == 0 {
		t.Fatalf("live: %v (%d bytes)", h, live.Body.Len())
	}
	var rep repView
	f.eventuallyFor("160 cached after the live stream", 60*time.Second, func() bool { rep = rep160(track); return rep.Ready })
	tag := httprange.ETag(str(rep.SHA256))
	if h := head(audio); h.Get(audiotranscode.HeaderState) != "cached" || h.Get("ETag") != tag {
		t.Fatalf("HEAD after the fill: %v", h)
	}
	w := f.mustStatus(f.as("GET", audio, "", nil), 200)
	whole := w.Body.Bytes()
	sum := sha256.Sum256(whole)
	if h := w.Header(); h.Get("ETag") != tag || h.Get("Accept-Ranges") != "bytes" || h.Get(audiotranscode.HeaderState) != "cached" ||
		int64(len(whole)) != *rep.ExactBytes || hex.EncodeToString(sum[:]) != str(rep.SHA256) {
		t.Fatalf("cached: %v, %d bytes, rep %+v", h, len(whole), rep)
	}
	part := f.mustStatus(f.as("GET", audio, "", map[string]string{"Range": "bytes=100-4099", "If-Range": tag}), 206)
	if !slices.Equal(part.Body.Bytes(), whole[100:4100]) || part.Header().Get("Content-Range") != fmt.Sprintf("bytes 100-4099/%d", len(whole)) {
		t.Fatalf("range: %v", part.Header())
	}
	f.mustStatus(f.as("GET", audio, "", map[string]string{"If-None-Match": tag}), 304)
	out := filepath.Join(dir, "cached.m4a")
	if e := os.WriteFile(out, whole, 0600); e != nil {
		t.Fatal(e)
	}
	if e := audiotranscode.CheckFaststart(out); e != nil {
		t.Fatal(e)
	}
	if p := mediatest.FFprobe(t, ffprobe, out); len(p.Streams) < 1 || p.Streams[0].Codec != "opus" {
		t.Fatalf("cached streams %+v", p.Streams)
	}
	// The same-titled twin was never played.
	if h := head("/v1/music/tracks/" + twin + "/audio?profile=160"); h.Get(audiotranscode.HeaderState) != "streaming" || rep160(twin).Ready {
		t.Fatalf("twin: %v", h)
	}
}
