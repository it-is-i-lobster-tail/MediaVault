package mediaworker

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

func parse(t *testing.T, js, rel string) *worker.ProbeResult {
	t.Helper()
	p, err := parseFFprobe([]byte(js))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return toResult(p, rel)
}

func TestParseNumbersAndNA(t *testing.T) {
	r := parse(t, `{"format":{"format_name":"matroska,webm","duration":"12.3456","size":"1000","bit_rate":"N/A"},
	  "streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":"1920","height":1080,"level":"-99","avg_frame_rate":"24000/1001","r_frame_rate":"0/0",
	    "bits_per_raw_sample":"N/A","pix_fmt":"yuv420p10le","field_order":"tt","bit_rate":"N/A","tags":{"BPS":"123456","LANGUAGE":"eng","language":"und"},
	    "disposition":{"default":1}}]}`, "x.mkv")
	if r.Container != "mkv" || r.DurationMS != 12346 || r.Size != 1000 || r.BitRate != 0 {
		t.Errorf("%+v", r)
	}
	v := r.Video[0]
	if v.Width != 1920 || v.Height != 1080 || v.Level != 0 || v.FrameRate != 23.976 || v.BitDepth != 10 || !v.Interlaced || v.BitRate != 123456 {
		t.Errorf("%+v", v)
	}
	if !v.Default {
		t.Error("disposition default given as the number 1 not recognised")
	}
}

func TestParseMissingAndHostileTypes(t *testing.T) {
	for _, js := range []string{
		`{}`, `{"streams":null,"format":null,"chapters":null}`, `{"streams":[{}]}`, `{"streams":[null]}`,
		`{"streams":[{"codec_type":"video","width":[1],"height":{"a":1},"tags":"x","side_data_list":"x","disposition":5}]}`,
		`{"streams":[{"codec_type":"video","width":1e400,"height":-1,"level":9223372036854775807}]}`,
		`{"streams":[{"codec_type":"audio","channels":"NaN","sample_rate":"1e999","bit_rate":"-5"}]}`,
		`{"format":{"duration":"NaN","size":"-1","bit_rate":"Infinity","tags":[1]}}`,
		`{"format":{"duration":1e30}}`, `{"chapters":[{"start_time":"x","end_time":null,"tags":{"title":5}}]}`,
		`{"streams":[{"codec_type":"video","side_data_list":[{"side_data_type":"Display Matrix","rotation":"abc"},{"side_data_type":5}]}]}`,
	} {
		p, err := parseFFprobe([]byte(js))
		if err != nil {
			t.Errorf("%s: parse error %v", js, err)
			continue
		}
		r := toResult(p, "x.mkv")
		b, err := json.Marshal(r)
		if err != nil || !utf8.Valid(b) {
			t.Errorf("%s: marshal %v", js, err)
		}
		if r.DurationMS < 0 || r.Size < 0 || r.BitRate < 0 {
			t.Errorf("%s: negative numbers %+v", js, r)
		}
	}
	for _, js := range []string{``, `[`, `nonsense`, `[]`, `"x"`} {
		if _, err := parseFFprobe([]byte(js)); err == nil {
			t.Errorf("%q: want error", js)
		}
	}
}

func TestHDRClassification(t *testing.T) {
	mk := func(transfer, side string) worker.VideoStream {
		sd := ""
		if side != "" {
			sd = `,"side_data_list":[` + side + `]`
		}
		r := parse(t, fmt.Sprintf(`{"streams":[{"codec_type":"video","codec_name":"hevc","width":160,"height":90,"color_transfer":%q%s}]}`, transfer, sd), "x.mkv")
		return r.Video[0]
	}
	if v := mk("bt709", ""); v.HDR != worker.HDRNone {
		t.Errorf("sdr: %q", v.HDR)
	}
	if v := mk("", ""); v.HDR != worker.HDRNone {
		t.Errorf("unspecified: %q", v.HDR)
	}
	if v := mk("smpte2084", ""); v.HDR != worker.HDR10 {
		t.Errorf("hdr10: %q", v.HDR)
	}
	if v := mk("arib-std-b67", ""); v.HDR != worker.HDRHLG {
		t.Errorf("hlg: %q", v.HDR)
	}
	if v := mk("smpte2084", `{"side_data_type":"HDR Dynamic Metadata SMPTE2094-40 (HDR10+)"}`); v.HDR != worker.HDR10Plus {
		t.Errorf("hdr10+: %q", v.HDR)
	}
	if v := mk("bt709", `{"side_data_type":"HDR Dynamic Metadata SMPTE2094-40 (HDR10+)"}`); v.HDR != worker.HDRNone {
		t.Errorf("hdr10+ metadata on sdr must not classify: %q", v.HDR)
	}
	dv := `{"side_data_type":"DOVI configuration record","dv_version_major":1,"dv_profile":8,"dv_level":6,"rpu_present_flag":1,"dv_bl_signal_compatibility_id":1}`
	v := mk("smpte2084", dv)
	if v.HDR != worker.HDRDolbyVision || v.DVProfile != 8 || v.DVLevel != 6 || v.DVBLCompatID != 1 {
		t.Errorf("dv: %+v", v)
	}
	v = mk("smpte2084", `{"side_data_type":"DOVI configuration record","dv_profile":"5","dv_level":"N/A"}`)
	if v.HDR != worker.HDRDolbyVision || v.DVProfile != 5 || v.DVLevel != 0 {
		t.Errorf("dv strings: %+v", v)
	}
	// DV with HDR10+ metadata: DV wins regardless of order.
	for _, sd := range []string{dv + `,{"side_data_type":"HDR Dynamic Metadata SMPTE2094-40 (HDR10+)"}`, `{"side_data_type":"HDR Dynamic Metadata SMPTE2094-40 (HDR10+)"},` + dv} {
		if v := mk("smpte2084", sd); v.HDR != worker.HDRDolbyVision {
			t.Errorf("dv + hdr10+: %q", v.HDR)
		}
	}
	if v := mk("smpte2084", `{"side_data_type":"Mastering display metadata"}`); v.HDR != worker.HDR10 {
		t.Errorf("mastering display: %q", v.HDR)
	}
}

func TestLanguageAndTags(t *testing.T) {
	cases := map[string]string{"": "", "und": "", "UND": "", "eng": "eng", "ENG": "eng", strings.Repeat("x", 17): "", "fra ": "fra "}
	for in, want := range cases {
		if got := language(in); got != want {
			t.Errorf("language(%q) = %q, want %q", in, got, want)
		}
	}
	// 70 tags, one with a 10 KB value, upper-case keys, invalid UTF-8, a duplicate by case.
	var sb strings.Builder
	sb.WriteString(`{"format":{"tags":{`)
	for i := 0; i < 70; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, `"KEY%02d":"v%d"`, i, i)
	}
	sb.WriteString(`,"BIG":"` + strings.Repeat("é", 5000) + `","key00":"dup","BAD":"a\udc00b","":"emptykey","TITLE":"T"}}}`)
	r := parse(t, sb.String(), "x.mp4")
	if len(r.Tags) > worker.MaxTags {
		t.Errorf("%d tags", len(r.Tags))
	}
	for k, v := range r.Tags {
		if k != strings.ToLower(k) {
			t.Errorf("key %q not lower-case", k)
		}
		if len(v) > worker.MaxTagValueLen || !utf8.ValidString(v) {
			t.Errorf("tag %q: %d bytes valid=%v", k, len(v), utf8.ValidString(v))
		}
	}
	if _, ok := r.Tags[""]; ok {
		t.Error("empty key kept")
	}
	if r.Tags["big"] == "" || len(r.Tags["big"]) > worker.MaxTagValueLen {
		t.Errorf("big tag %d bytes", len(r.Tags["big"]))
	}
	// Deterministic selection.
	r2 := parse(t, sb.String(), "x.mp4")
	if fmt.Sprint(r.Tags) != fmt.Sprint(r2.Tags) {
		t.Error("tag selection is not deterministic")
	}
	// A string value is truncated at a rune boundary.
	if v := truncUTF8("aé", 2); v != "a" {
		t.Errorf("truncUTF8 = %q", v)
	}
	// ffprobe tag values containing NUL / control bytes survive JSON.
	r = parse(t, `{"format":{"tags":{"comment":"a\u0000b\u001b[31m"}}}`, "x.mp4")
	if _, err := json.Marshal(r); err != nil {
		t.Error(err)
	}
}

func TestAudioSubtitlesAndCover(t *testing.T) {
	r := parse(t, `{"streams":[
	 {"index":0,"codec_type":"video","codec_name":"h264","width":160,"height":90},
	 {"index":1,"codec_type":"video","codec_name":"mjpeg","width":300,"height":300,"disposition":{"attached_pic":1}},
	 {"index":2,"codec_type":"audio","codec_name":"eac3","profile":"Dolby Digital Plus + Dolby Atmos","channels":8,"channel_layout":"7.1","sample_rate":"48000","disposition":{"default":1,"forced":0},"tags":{"language":"jpn","title":"Main"}},
	 {"index":3,"codec_type":"audio","codec_name":"aac","channels":2,"channel_layout":"stereo","sample_rate":"44100","tags":{"language":"und"}},
	 {"index":4,"codec_type":"subtitle","codec_name":"hdmv_pgs_subtitle","disposition":{"forced":1,"hearing_impaired":1}},
	 {"index":5,"codec_type":"subtitle","codec_name":"ass"},
	 {"index":6,"codec_type":"attachment","codec_name":"ttf"},
	 {"index":7,"codec_type":"data"}]}`, "x.mkv")
	if len(r.Video) != 1 || !r.HasCover {
		t.Errorf("video=%d cover=%v: attached picture must be a cover, not a video stream", len(r.Video), r.HasCover)
	}
	if len(r.Audio) != 2 || r.Audio[0].Channels != 8 || r.Audio[0].ChannelLayout != "7.1" || r.Audio[0].SampleRate != 48000 || !r.Audio[0].Atmos || r.Audio[0].Language != "jpn" || r.Audio[1].Language != "" || r.Audio[1].ChannelLayout != "stereo" {
		t.Errorf("audio %+v", r.Audio)
	}
	if len(r.Subtitles) != 2 || r.Subtitles[0].Text || !r.Subtitles[0].Forced || !r.Subtitles[0].SDH || !r.Subtitles[1].Text {
		t.Errorf("subtitles %+v", r.Subtitles)
	}
	// Dispositions are JSON numbers in real ffprobe output.
	if !r.Audio[0].Default {
		t.Error("audio default disposition (number 1) not recognised")
	}
	// Matroska cover attachment that did not surface as attached_pic.
	r = parse(t, `{"streams":[{"index":0,"codec_type":"attachment","tags":{"filename":"Cover.JPG","mimetype":"image/jpeg"}}]}`, "x.mkv")
	if !r.HasCover {
		t.Error("cover attachment")
	}
	r = parse(t, `{"streams":[{"index":0,"codec_type":"attachment","tags":{"filename":"font.ttf","mimetype":"application/x-truetype-font"}}]}`, "x.mkv")
	if r.HasCover {
		t.Error("font attachment counted as cover")
	}
}

func TestRotation(t *testing.T) {
	// ffprobe reports the counter-clockwise rotation: -90 means rotate 90 clockwise.
	for in, want := range map[string]int{"0": 0, "-90": 90, "90": 270, "180": 180, "-180": 180, "270": 90, "-270": 270, "360": 0, "-89": 0, "-91": 0, "abc": 0, "": 0} {
		js := fmt.Sprintf(`{"streams":[{"codec_type":"video","width":160,"height":90,"side_data_list":[{"side_data_type":"Display Matrix","rotation":%q}]}]}`, in)
		r := parse(t, js, "x.mp4")
		if got := r.Video[0].Rotation; got != want {
			t.Errorf("rotation %q = %d, want %d", in, got, want)
		}
	}
	// Numeric (unquoted) rotation, as real ffprobe emits.
	r := parse(t, `{"streams":[{"codec_type":"video","side_data_list":[{"side_data_type":"Display Matrix","displaymatrix":"\n00000000:\t0 65536 0","rotation":-90}]}]}`, "x.mp4")
	if r.Video[0].Rotation != 90 {
		t.Errorf("numeric rotation: %d", r.Video[0].Rotation)
	}
}

func TestContainerNames(t *testing.T) {
	for _, c := range []struct{ name, brand, rel, want string }{
		{"mov,mp4,m4a,3gp,3g2,mj2", "isom", "a.mp4", "mp4"},
		{"mov,mp4,m4a,3gp,3g2,mj2", "qt  ", "a.mov", "mov"},
		{"matroska,webm", "", "a.mkv", "mkv"},
		{"matroska,webm", "", "a.WEBM", "webm"},
		{"mpegts", "", "a.ts", "ts"},
		{"avi", "", "a.avi", "avi"},
		{"", "", "a.avi", ""},
		{strings.Repeat("x", 1000), "", "a", strings.Repeat("x", 256)},
	} {
		if got := normaliseContainer(c.name, c.brand, c.rel); got != c.want {
			t.Errorf("%q: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestCaps(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`{"streams":[`)
	for i := 0; i < 1000; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(`{"codec_type":"subtitle","codec_name":"subrip"}`)
	}
	sb.WriteString(`],"chapters":[`)
	for i := 0; i < 2000; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(`{"start_time":"1.0","end_time":"2.0","tags":{"title":"` + strings.Repeat("c", 1000) + `"}}`)
	}
	sb.WriteString(`]}`)
	r := parse(t, sb.String(), "x.mkv")
	if len(r.Subtitles) != maxStreamsPerKind || len(r.Chapters) != maxChapters {
		t.Errorf("subs %d chapters %d", len(r.Subtitles), len(r.Chapters))
	}
	if len(r.Chapters[0].Title) != maxStringLen {
		t.Errorf("chapter title %d bytes", len(r.Chapters[0].Title))
	}
}

func TestPickStream(t *testing.T) {
	mkp := func(js string) *ffProbe {
		p, err := parseFFprobe([]byte(js))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	// Rotation swaps the display size; SAR widens.
	ps, err := pickStream(mkp(`{"streams":[{"index":3,"codec_type":"video","width":160,"height":90,"side_data_list":[{"side_data_type":"Display Matrix","rotation":-90}]}]}`), worker.SourceFrame)
	if err != nil || ps.index != 3 || ps.width != 90 || ps.height != 160 {
		t.Errorf("%+v %v", ps, err)
	}
	ps, err = pickStream(mkp(`{"streams":[{"index":0,"codec_type":"video","width":720,"height":480,"sample_aspect_ratio":"32:27"}]}`), worker.SourceFrame)
	if err != nil || ps.width != 853 || ps.height != 480 {
		t.Errorf("sar %+v %v", ps, err)
	}
	for _, sar := range []string{"0:1", "1:0", "-1:1", "abc", "100:1", "1:100", "N/A"} {
		ps, err = pickStream(mkp(`{"streams":[{"index":0,"codec_type":"video","width":720,"height":480,"sample_aspect_ratio":"`+sar+`"}]}`), worker.SourceFrame)
		if err != nil || ps.width != 720 {
			t.Errorf("sar %q: %+v %v", sar, ps, err)
		}
	}
	for _, js := range []string{
		`{"streams":[{"codec_type":"video","width":16385,"height":10}]}`,
		`{"streams":[{"codec_type":"video","width":16384,"height":16384}]}`,
		`{"streams":[{"codec_type":"video","width":10001,"height":10000}]}`,
		`{"streams":[{"codec_type":"video","width":0,"height":10}]}`,
		`{"streams":[{"codec_type":"video","width":-5,"height":10}]}`,
		`{"streams":[{"codec_type":"video","width":"N/A","height":10}]}`,
		`{"streams":[{"codec_type":"video","width":9223372036854775807,"height":9223372036854775807}]}`,
		`{"streams":[{"codec_type":"audio"}]}`, `{"streams":[]}`,
	} {
		if _, err := pickStream(mkp(js), worker.SourceFrame); err == nil {
			t.Errorf("%s: accepted", js)
		}
	}
	// Exactly 100M pixels is allowed.
	if _, err := pickStream(mkp(`{"streams":[{"codec_type":"video","width":10000,"height":10000}]}`), worker.SourceFrame); err != nil {
		t.Errorf("10000x10000: %v", err)
	}
	// Embedded prefers a cover-named picture; frame ignores attached pictures.
	p := mkp(`{"streams":[{"index":0,"codec_type":"video","width":100,"height":100,"disposition":{"attached_pic":1},"tags":{"filename":"banner.jpg"}},
	  {"index":1,"codec_type":"video","width":200,"height":200,"disposition":{"attached_pic":1},"tags":{"filename":"cover.jpg"}},
	  {"index":2,"codec_type":"video","width":300,"height":300}]}`)
	if ps, _ := pickStream(p, worker.SourceEmbedded); ps.index != 1 {
		t.Errorf("embedded picked %d", ps.index)
	}
	if ps, _ := pickStream(p, worker.SourceFrame); ps.index != 2 {
		t.Errorf("frame picked %d", ps.index)
	}
	if ps, _ := pickStream(p, worker.SourceFile); ps.index != 0 {
		t.Errorf("file picked %d", ps.index)
	}
}

func TestPlanOutputsAndSeek(t *testing.T) {
	outs, slot := planOutputs([]int{3840, 64, 3840, 15 + 1}, 160, 90)
	if len(slot) != 4 {
		t.Fatal(slot)
	}
	for _, o := range outs {
		if o.Width > 160 || o.Width < 2 || o.Width%2 != 0 || o.Height%2 != 0 || o.Height < 2 {
			t.Errorf("bad output %+v", o)
		}
	}
	// Extreme aspect ratios keep a valid height.
	outs, _ = planOutputs([]int{16}, 16384, 2)
	if outs[0].Height < 2 {
		t.Errorf("%+v", outs[0])
	}
	outs, _ = planOutputs([]int{3840}, 2, 16384)
	t.Logf("2x16384 source at width 3840 -> %+v", outs[0])
	if outs[0].Width > 2 {
		t.Errorf("upscaled: %+v", outs[0])
	}
	for _, c := range []struct{ at, dur, want int64 }{{0, 0, 0}, {0, 10000, 1000}, {5, 10000, 5}, {20000, 10000, 9500}, {100, 300, 0}, {20000, 0, 20000}} {
		if got := frameSeek(c.at, c.dur); got != c.want {
			t.Errorf("frameSeek(%d,%d) = %d, want %d", c.at, c.dur, got, c.want)
		}
	}
}

func TestFastStart(t *testing.T) {
	atom := func(typ string, n int) []byte {
		b := make([]byte, n)
		b[2], b[3] = byte(n>>8), byte(n)
		copy(b[4:], typ)
		return b
	}
	cat := func(parts ...[]byte) []byte {
		var o []byte
		for _, p := range parts {
			o = append(o, p...)
		}
		return o
	}
	rd := func(b []byte) (bool, bool) { return fastStart(strings.NewReader(string(b)), int64(len(b))) }
	if m, ok := rd(cat(atom("ftyp", 16), atom("moov", 20), atom("mdat", 20))); !ok || !m {
		t.Error("moov first")
	}
	if m, ok := rd(cat(atom("ftyp", 16), atom("mdat", 20), atom("moov", 20))); !ok || m {
		t.Error("moov last")
	}
	for _, bad := range [][]byte{nil, atom("ftyp", 4), {0, 0, 0, 1, 'm', 'd', 'a', 't'}, {0xff, 0xff, 0xff, 0xff, 'f', 'r', 'e', 'e', 0, 0, 0, 0}, cat(atom("ftyp", 16), []byte{0, 0, 0, 3, 'x', 'x', 'x', 'x'})} {
		if _, ok := rd(bad); ok {
			t.Errorf("%x: ok", bad)
		}
	}
	// 64-bit size with an absurd value and zero-size atoms must terminate.
	big := []byte{0, 0, 0, 1, 'f', 'r', 'e', 'e', 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	if _, ok := rd(big); ok {
		t.Error("absurd size")
	}
	var many []byte
	for i := 0; i < 1000; i++ {
		many = append(many, atom("free", 8)...)
	}
	if _, ok := rd(many); ok {
		t.Error("walk is not bounded")
	}
}

func TestStreamTiming(t *testing.T) {
	ms := func(v int64) *int64 { return &v }
	type want struct {
		start *int64
		dur   int64
	}
	check := func(name string, gotStart *int64, gotDur int64, w want) {
		t.Helper()
		if (gotStart == nil) != (w.start == nil) || (gotStart != nil && *gotStart != *w.start) || gotDur != w.dur {
			gs := "nil"
			if gotStart != nil {
				gs = fmt.Sprint(*gotStart)
			}
			t.Errorf("%s: start %s duration %d, want %v %d", name, gs, gotDur, w.start, w.dur)
		}
	}

	// MP4: stream start and duration from ffprobe.
	r := parse(t, `{"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","start_time":"0.000000","duration":"10.0"},
	  "streams":[{"index":0,"codec_type":"video","codec_name":"h264","start_time":"0.000000","duration":"10.000000"},
	    {"index":1,"codec_type":"audio","codec_name":"aac","start_time":"2.977007","duration":"4.040068"},
	    {"index":2,"codec_type":"subtitle","codec_name":"mov_text","start_time":"N/A","duration":"N/A"}]}`, "x.mp4")
	check("mp4 video", r.Video[0].StartMS, r.Video[0].DurationMS, want{ms(0), 10000})
	check("mp4 audio", r.Audio[0].StartMS, r.Audio[0].DurationMS, want{ms(2977), 4040})
	check("mp4 subtitle", r.Subtitles[0].StartMS, r.Subtitles[0].DurationMS, want{nil, 0})

	// Matroska as ffmpeg writes it: no stream duration, DURATION is where
	// the stream ends.
	r = parse(t, `{"format":{"format_name":"matroska,webm","start_time":"0.000000","duration":"10.0"},
	  "streams":[{"index":0,"codec_type":"video","codec_name":"h264","start_time":"0.000000","tags":{"DURATION":"00:00:10.000000000"}},
	    {"index":1,"codec_type":"audio","codec_name":"aac","start_time":"3.000000","duration":"N/A","tags":{"DURATION":"00:00:07.023000000"}},
	    {"index":2,"codec_type":"audio","codec_name":"aac","start_time":"0.000000","tags":{"DURATION":"garbage"}},
	    {"index":3,"codec_type":"audio","codec_name":"aac","start_time":"5.000000","tags":{"DURATION":"00:00:04.000000000"}}]}`, "x.mkv")
	check("mkv video", r.Video[0].StartMS, r.Video[0].DurationMS, want{ms(0), 10000})
	check("mkv late audio", r.Audio[0].StartMS, r.Audio[0].DurationMS, want{ms(3000), 4023})
	check("mkv bad tag", r.Audio[1].StartMS, r.Audio[1].DurationMS, want{ms(0), 0})
	check("mkv end before start", r.Audio[2].StartMS, r.Audio[2].DurationMS, want{ms(5000), 0})

	// MPEG-TS: the file's start is 0 on the worker's timeline.
	r = parse(t, `{"format":{"format_name":"mpegts","start_time":"1.400000"},
	  "streams":[{"index":0,"codec_type":"video","codec_name":"h264","start_time":"1.400000","duration":"60.0"},
	    {"index":1,"codec_type":"audio","codec_name":"aac","start_time":"1.900000","duration":"59.5"},
	    {"index":2,"codec_type":"audio","codec_name":"aac","start_time":"1.000000","duration":"-3"}]}`, "x.ts")
	check("ts video", r.Video[0].StartMS, r.Video[0].DurationMS, want{ms(0), 60000})
	check("ts audio", r.Audio[0].StartMS, r.Audio[0].DurationMS, want{ms(500), 59500})
	check("ts early audio, negative duration", r.Audio[1].StartMS, r.Audio[1].DurationMS, want{ms(0), 0})

	// Unknown timing is left out of the JSON, so results look as before.
	r = parse(t, `{"format":{"format_name":"matroska,webm"},"streams":[{"index":0,"codec_type":"video","codec_name":"h264","start_time":"NaN"},
	  {"index":1,"codec_type":"audio","codec_name":"aac"}]}`, "x.mkv")
	for _, v := range []any{r.Video[0], r.Audio[0]} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "start_ms") || strings.Contains(string(b), "duration_ms") {
			t.Errorf("unknown timing marshalled: %s", b)
		}
	}
}

// TestParseSkipsAudioPriming: the file's timeline starts at the first kept
// audio sample whichever way ffprobe reports a Matroska AAC stream with
// priming. Both inputs are real ffprobe output for the same file (video
// at 0, an AAC priming packet at -21 ms): 6.1 starts the audio stream and
// the file at the priming packet, 7.x and later at the first kept sample.
// MP4 shows the priming through an edit list instead, as negative packet
// times that the reported start already skips.
func TestParseSkipsAudioPriming(t *testing.T) {
	const streams = `"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":160,"height":90,"time_base":"1/1000","start_pts":0,"start_time":"0.000000"},
	  {"index":1,"codec_type":"audio","codec_name":"aac","sample_rate":"48000","channels":2,"initial_padding":1024,"time_base":"1/1000","start_pts":%d,"start_time":"%s"}]`
	const packets = `"packets":[{"stream_index":0,"pts":0},{"stream_index":0,"pts":167},{"stream_index":1,"pts":-21},{"stream_index":1,"pts":0}]`
	for name, js := range map[string]string{
		"ffprobe 6.1": `{` + fmt.Sprintf(streams, -21, "-0.021000") + `,` + packets + `,"format":{"format_name":"matroska,webm","start_time":"-0.021000","duration":"8.0"}}`,
		"ffprobe 9.1": `{` + fmt.Sprintf(streams, 0, "0.000000") + `,` + packets + `,"format":{"format_name":"matroska,webm","start_time":"0.000000","duration":"8.0"}}`,
		"mp4 edit list": `{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":160,"height":90,"time_base":"1/16000","start_pts":0,"start_time":"0.000000"},
		  {"index":1,"codec_type":"audio","codec_name":"aac","sample_rate":"48000","initial_padding":1008,"time_base":"1/48000","start_pts":0,"start_time":"0.000000"}],
		  "packets":[{"stream_index":0,"pts":0},{"stream_index":1,"pts":-1008},{"stream_index":1,"pts":16}],
		  "format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","start_time":"0.000000","duration":"8.0"}}`,
	} {
		p, err := parseFFprobe([]byte(js))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if us, ok := p.Format.StartTime.micros(); !ok || us != 0 {
			t.Errorf("%s: file starts at %d µs, want 0", name, us)
		}
		r := toResult(p, "x.mkv")
		if v, a := r.Video[0], r.Audio[0]; v.StartMS == nil || *v.StartMS != 0 || a.StartMS == nil || *a.StartMS != 0 {
			t.Errorf("%s: video starts %v, audio %v; want 0 and 0", name, v.StartMS, a.StartMS)
		}
	}
	// Without the first audio packet, or with an audio stream that starts
	// later than the video, nothing moves.
	for name, js := range map[string]string{
		"no packets": `{` + fmt.Sprintf(streams, -21, "-0.021000") + `,"format":{"start_time":"-0.021000"}}`,
		"late audio": `{"streams":[{"index":0,"codec_type":"video","time_base":"1/1000","start_pts":0,"start_time":"0.000000"},
		  {"index":1,"codec_type":"audio","sample_rate":"48000","initial_padding":1024,"time_base":"1/1000","start_pts":979,"start_time":"0.979000"}],
		  "packets":[{"stream_index":0,"pts":0},{"stream_index":1,"pts":979}],"format":{"start_time":"0.000000"}}`,
	} {
		p, err := parseFFprobe([]byte(js))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want := map[string]string{"no packets": "-0.021000", "late audio": "0.000000"}[name]
		if got := string(p.Format.StartTime); got != want {
			t.Errorf("%s: file starts at %s, want %s", name, got, want)
		}
	}
	p, _ := parseFFprobe([]byte(`{"streams":[{"index":1,"codec_type":"audio","sample_rate":"48000","initial_padding":1024,"time_base":"1/1000","start_pts":979,"start_time":"0.979000"}],"packets":[{"stream_index":1,"pts":979}]}`))
	if got := string(p.Streams[0].StartTime); got != "1.000000" {
		t.Errorf("late audio stream starts at %s, want its first kept sample at 1.000000", got)
	}
}
