package mediaworker

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

func TestKeyframes(t *testing.T) {
	needEncoders(t, "libx264", "aac", "ac3")
	e := newEnv(t, nil)
	for _, name := range []string{"av.mkv", "av.ts", "av.mp4"} {
		e.genAV(name, 12)
		kf := e.keyframes(name, 0)
		t.Logf("%s: %v (duration %d)", name, kf.TimesMS, kf.DurationMS)
		if len(kf.TimesMS) != 6 {
			t.Errorf("%s: %d keyframes, want 6 (GOP 2 s over 12 s): %v", name, len(kf.TimesMS), kf.TimesMS)
			continue
		}
		// Shifted so the file starts at 0: the first keyframe is at the
		// video's own start, within a frame or two of the file's.
		if kf.TimesMS[0] < 0 || kf.TimesMS[0] > 100 {
			t.Errorf("%s: first keyframe at %d ms", name, kf.TimesMS[0])
		}
		for i := 1; i < len(kf.TimesMS); i++ {
			if d := kf.TimesMS[i] - kf.TimesMS[i-1]; d < 1999 || d > 2001 {
				t.Errorf("%s: keyframes %d apart", name, d)
			}
		}
		if kf.DurationMS < 11_900 || kf.DurationMS > 12_200 {
			t.Errorf("%s: duration %d", name, kf.DurationMS)
		}
		// Bytes per keyframe interval add up to the video stream's packets.
		var sum int64
		for _, b := range kf.GOPBytes {
			if b <= 0 {
				t.Errorf("%s: interval of %d bytes", name, b)
			}
			sum += b
		}
		out := mustOutput(t, "ffprobe", "-v", "error", "-select_streams", "0", "-show_entries", "packet=size", "-of", "csv=p=0", filepath.Join(e.root, name))
		// The size is a line's first field: packets from MPEG-TS carry
		// side data (their PES stream id), which csv adds as an empty
		// field ("4458,").
		var want int64
		for _, line := range strings.Fields(string(out)) {
			size, _, _ := strings.Cut(line, ",")
			n, err := strconv.ParseInt(size, 10, 64)
			if err != nil {
				t.Fatalf("%s: ffprobe packet line %q: %v", name, line, err)
			}
			want += n
		}
		if len(kf.GOPBytes) != len(kf.TimesMS) || sum != want {
			t.Errorf("%s: gop bytes %v (sum %d), stream packets %d bytes", name, kf.GOPBytes, sum, want)
		}
	}
	// Errors.
	wantCode(t, "audio stream", e.jsonDo("POST", worker.PathKeyframes, worker.KeyframesRequest{Root: "films", Path: "av.mkv", Stream: 1}), 400, worker.CodeBadRequest)
	wantCode(t, "no such stream", e.jsonDo("POST", worker.PathKeyframes, worker.KeyframesRequest{Root: "films", Path: "av.mkv", Stream: 7}), 404, worker.CodeNotFound)
	wantCode(t, "negative stream", e.jsonDo("POST", worker.PathKeyframes, worker.KeyframesRequest{Root: "films", Path: "av.mkv", Stream: -1}), 400, worker.CodeBadRequest)
	wantCode(t, "unknown root", e.jsonDo("POST", worker.PathKeyframes, worker.KeyframesRequest{Root: "x", Path: "av.mkv"}), 404, worker.CodeNotFound)
	wantCode(t, "unknown field", e.do("POST", worker.PathKeyframes, "application/json", []byte(`{"root":"films","path":"av.mkv","stream":0,"evil":1}`)), 400, worker.CodeBadRequest)
	e.write("junk.mkv", []byte("not a video at all"))
	wantCode(t, "junk", e.jsonDo("POST", worker.PathKeyframes, worker.KeyframesRequest{Root: "films", Path: "junk.mkv"}), 422, "")
	if err := os.Symlink(filepath.Join(e.outside, "secret.txt"), filepath.Join(e.root, "link.mkv")); err != nil {
		t.Fatal(err)
	}
	for p, status := range map[string]int{"../outside/secret.txt": 400, "/etc/passwd": 400, "link.mkv": 404, "a/../../x": 400} {
		r := e.jsonDo("POST", worker.PathKeyframes, worker.KeyframesRequest{Root: "films", Path: p})
		if r.Code != status {
			t.Errorf("path %q: %d %.200s, want %d", p, r.Code, r.Body, status)
		}
		assertNoLeak(t, "keyframes "+p, r.Body)
	}
	e.assertScratchEmpty()
}

// TestKeyframesCap: a stream with more than MaxKeyframes keyframes is
// unsupported; the listing is cut off as soon as the cap is passed.
func TestKeyframesCap(t *testing.T) {
	needTools(t)
	bins := t.TempDir()
	probeJSON := `{"format":{"format_name":"matroska,webm","duration":"10.0","start_time":"0.000000"},"streams":[{"index":0,"codec_type":"video","codec_name":"h264"}]}`
	body := fmt.Sprintf(`case "$*" in
  *show_entries*) awk 'BEGIN { for (i = 0; i <= %d; i++) printf "packet|pts_time=%%d.000000|dts_time=N/A|flags=K__\n", i }';;
  *) echo '%s';;
esac
`, worker.MaxKeyframes, probeJSON)
	e := newEnv(t, func(c *Config) { c.FFprobePath = fakeFFprobe(t, bins, body) })
	realFile(t, e)
	r := e.jsonDo("POST", worker.PathKeyframes, worker.KeyframesRequest{Root: "films", Path: "any.mkv"})
	wantCode(t, "over the cap", r, 422, worker.CodeUnsupported)
	e.assertScratchEmpty()
}

func TestKeyframeParser(t *testing.T) {
	in := strings.Join([]string{
		"packet|pts_time=-0.5|dts_time=-0.5|size=7|flags=___",
		"packet|pts_time=0.021000|dts_time=-0.020000|size=100|flags=K__",
		"packet|pts_time=0.104000|dts_time=0.021000|size=10|flags=___",
		"side_data|side_data_type=whatever",
		"packet|pts_time=N/A|dts_time=2.000000|size=50|flags=K__",
		"packet|pts_time=3.000000|dts_time=3.000000|size=5|flags=K_D",
		"garbage",
		"packet|pts_time=4.5|dts_time=4.5|size=x|flags=K__",
	}, "\n")
	var k keyframeParser
	// Feed in awkward pieces to exercise line reassembly.
	for i := 0; i < len(in); i += 7 {
		if _, err := k.Write([]byte(in[i:min(i+7, len(in))])); err != nil {
			t.Fatal(err)
		}
	}
	if err := k.flush(); err != nil {
		t.Fatal(err)
	}
	want := []int64{21_000, 2_000_000, 4_500_000}
	if fmt.Sprint(k.times) != fmt.Sprint(want) {
		t.Errorf("times %v, want %v", k.times, want)
	}
	// Bytes before the first keyframe count with it; a discarded keyframe's
	// with the interval it falls in; an unreadable size is zero.
	if wantB := []int64{117, 55, 0}; fmt.Sprint(k.gopBytes) != fmt.Sprint(wantB) {
		t.Errorf("gop bytes %v, want %v", k.gopBytes, wantB)
	}
	// Keyframes on one millisecond pool their bytes.
	times, gop := keyframeTimes([]int64{2_000_400, 0, 2_000_900}, []int64{5, 1, 7}, 0)
	if fmt.Sprint(times, gop) != "[0 2000] [1 12]" {
		t.Errorf("keyframeTimes: %v %v", times, gop)
	}
	var long keyframeParser
	if _, err := long.Write([]byte(strings.Repeat("x", maxKeyframeLine+1))); !errors.Is(err, errKeyframeLine) {
		t.Errorf("overlong line: %v", err)
	}
}

func TestParseFirstPacket(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		ok   bool
	}{
		{"#tb 0: 1/90000\n#media_type 0: video\n0,      -5580,       1890,     3750,     4184, 0x18db9edb\n", 21_000, true},
		{"#tb 0: 1/48000\n0,      528752,     528752,     1536,      768, 0x813874d9, S=1\n", 11_015_667, true},
		{"#tb 0: 1/1000\n0, -21, -21, 21, 9, 0x1\n", -21_000, true},
		{"#tb 0: 1/90000\n0, 3000, -9223372036854775808, 1, 1, 0x1\n", 33_333, true},
		{"0, 1, 1, 1, 1, 0x1\n", 0, false},
		{"#tb 0: 1/90000\n", 0, false},
		{"#tb 0: 0/0\n0, 1, 1, 1, 1, 0x1\n", 0, false},
		{"", 0, false},
	}
	for _, c := range cases {
		got, err := parseFirstPacket([]byte(c.in))
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("parseFirstPacket(%q) = %d, %v; want %d ok=%v", c.in, got, err, c.want, c.ok)
		}
	}
}

func TestReadSegmentList(t *testing.T) {
	p := filepath.Join(t.TempDir(), "segments.csv")
	os.WriteFile(p, []byte("file:seg-3.m4s,0.000000,6.020667\nfile:seg-4.m4s,6.021000,12.020667\nfile:seg-5.m4s,12.0"), 0o644)
	got, err := readSegmentList(p)
	if err != nil || len(got) != 2 || got[0].idx != 2 || got[1].idx != 3 || got[1].startUS != 6_021_000 {
		t.Errorf("readSegmentList = %+v, %v", got, err)
	}
	for _, bad := range []string{"file:other-1.m4s,0,1\n", "file:seg-x.m4s,0,1\n", "file:seg-1.m4s,zz,1\n", "nope\n"} {
		os.WriteFile(p, []byte(bad), 0o644)
		if _, err := readSegmentList(p); err == nil {
			t.Errorf("readSegmentList accepted %q", bad)
		}
	}
	if got, err := readSegmentList(filepath.Join(t.TempDir(), "absent")); err != nil || got != nil {
		t.Errorf("absent list: %v %v", got, err)
	}
}

func TestSplitSegmentFile(t *testing.T) {
	box := func(typ string, n int) []byte {
		b := make([]byte, 8+n)
		b[0], b[1], b[2], b[3] = byte((8+n)>>24), byte((8+n)>>16), byte((8+n)>>8), byte(8+n)
		copy(b[4:], typ)
		return b
	}
	cat := func(bs ...[]byte) []byte {
		var out []byte
		for _, b := range bs {
			out = append(out, b...)
		}
		return out
	}
	dir := t.TempDir()
	write := func(b []byte) string {
		p := filepath.Join(dir, fmt.Sprint(len(b))+".m4s")
		os.WriteFile(p, b, 0o644)
		return p
	}
	good := cat(box("ftyp", 16), box("moov", 100), box("moof", 50), box("mdat", 1000))
	init, media, err := splitSegmentFile(write(good))
	if err != nil || len(init) != 24+108 || media != 58+1008 {
		t.Errorf("good: %d %d %v", len(init), media, err)
	}
	for name, b := range map[string][]byte{
		"no moof":       cat(box("ftyp", 16), box("moov", 100), box("mdat", 10)),
		"no ftyp first": cat(box("moov", 100), box("ftyp", 16), box("moof", 10)),
		"no moov":       cat(box("ftyp", 16), box("moof", 10)),
		"size zero":     cat(box("ftyp", 16), []byte{0, 0, 0, 0, 'm', 'o', 'o', 'v'}, box("moof", 10)),
		"bad size":      cat(box("ftyp", 16), []byte{0, 0, 0, 4, 'm', 'o', 'o', 'v'}, box("moof", 10)),
		"past the end":  cat(box("ftyp", 16), []byte{0, 1, 0, 0, 'm', 'o', 'o', 'v'}, box("moof", 10)),
		"huge init":     cat(box("ftyp", 16), box("moov", worker.MaxHLSInitBytes), box("moof", 10)),
		"truncated":     box("ftyp", 16)[:6],
	} {
		if _, _, err := splitSegmentFile(write(b)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
