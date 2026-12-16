package audiotranscode

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func src(container, codec string, kbps, rate, ch, bits int) SourceInfo {
	return SourceInfo{Digest: strings.Repeat("a", 64), Size: 1 << 20, Container: container, Codec: codec, BitRate: int64(kbps) * 1000,
		SampleRate: rate, Channels: ch, Bits: bits, DurationMS: 60_000}
}

func names(plan []Representation) []string {
	var out []string
	for _, r := range plan {
		out = append(out, r.Profile)
	}
	return out
}

var lossless, _ = LookupLossless("")

func TestPlanMatrix(t *testing.T) {
	opus, _ := LookupEncoder("opus-mp4")
	aac, _ := LookupEncoder("aac")
	cases := []struct {
		name  string
		src   SourceInfo
		class Class
		enc   Encoder
		want  []string
	}{
		{"flac 16/44.1", src("flac", "flac", 900, 44100, 2, 16), Music, opus, []string{"original", "flac", "320", "160", "96", "24"}},
		{"flac 24/96", src("flac", "flac", 3000, 96000, 2, 24), Music, opus, []string{"original", "flac", "320", "160", "96", "24"}},
		{"wav", src("wav", "pcm_s16le", 1411, 44100, 2, 16), Music, opus, []string{"original", "flac", "320", "160", "96", "24"}},
		{"wav 24", src("wav", "pcm_s24le", 2116, 44100, 2, 24), Music, opus, []string{"original", "flac", "320", "160", "96", "24"}},
		{"alac", src("mov", "alac", 1000, 44100, 2, 16), Music, opus, []string{"original", "flac", "320", "160", "96", "24"}},
		{"mp3 320", src("mp3", "mp3", 320, 44100, 2, 0), Music, opus, []string{"original", "160", "96", "24"}},
		{"mp3 192", src("mp3", "mp3", 192, 44100, 2, 0), Music, opus, []string{"original", "160", "96", "24"}},
		{"mp3 128", src("mp3", "mp3", 128, 44100, 2, 0), Music, opus, []string{"original", "96", "24"}},
		{"mp3 64", src("mp3", "mp3", 64, 44100, 2, 0), Music, opus, []string{"original", "24"}},
		{"aac 256", src("mov", "aac", 256, 44100, 2, 0), Music, opus, []string{"original", "160", "96", "24"}},
		{"vorbis 160", src("ogg", "vorbis", 160, 44100, 2, 0), Music, opus, []string{"original", "96", "24"}},
		{"opus 128", src("ogg", "opus", 128, 48000, 2, 0), Music, opus, []string{"original", "96", "24"}},
		{"opus 96 exact", src("ogg", "opus", 96, 48000, 2, 0), Music, opus, []string{"original", "24"}},
		{"spoken mp3 64", src("mp3", "mp3", 64, 44100, 1, 0), Spoken, opus, []string{"original", "32", "24"}},
		{"spoken mp3 32", src("mp3", "mp3", 32, 22050, 1, 0), Spoken, opus, []string{"original", "24"}},
		{"spoken mp3 26", src("mp3", "mp3", 26, 22050, 1, 0), Spoken, opus, []string{"original"}},
		{"m4b 64", src("mov", "aac", 64, 44100, 2, 0), Spoken, opus, []string{"original", "32", "24"}},
		{"m4b 128", src("mov", "aac", 128, 44100, 2, 0), Spoken, opus, []string{"original", "64", "32", "24"}},
		{"spoken wav", src("wav", "pcm_s16le", 705, 44100, 1, 16), Spoken, opus, []string{"original", "64", "32", "24"}},
		{"spoken flac", src("flac", "flac", 400, 44100, 1, 16), Spoken, opus, []string{"original", "64", "32", "24"}},
		// AAC-LC floor: 24 becomes 32 kbps and collapses into 32 for spoken.
		{"aac spoken m4b 128", src("mov", "aac", 128, 44100, 2, 0), Spoken, aac, []string{"original", "64", "32"}},
		{"aac spoken mp3 32", src("mp3", "mp3", 32, 22050, 1, 0), Spoken, aac, []string{"original"}},
		{"aac music mp3 64", src("mp3", "mp3", 64, 44100, 2, 0), Music, aac, []string{"original", "24"}},
		{"aac music flac", src("flac", "flac", 900, 44100, 2, 16), Music, aac, []string{"original", "flac", "320", "160", "96", "24"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			enc := c.enc
			plan := Plan(c.src, c.class, &enc, &lossless)
			if got := names(plan); !slices.Equal(got, c.want) {
				t.Fatalf("offered %v, want %v", got, c.want)
			}
			for _, r := range plan {
				if r.Passthrough {
					if r.ExactBytes == nil || *r.ExactBytes != c.src.Size || !r.Ready || *r.SHA256 != c.src.Digest {
						t.Fatalf("passthrough %s lacks exact size/digest", r.Profile)
					}
					continue
				}
				if r.Ready || r.ExactBytes != nil {
					t.Fatalf("%s claims to be cached", r.Profile)
				}
				if !c.src.Lossless() && float64(r.BitRate) > upscaleMargin*float64(c.src.BitRate) {
					t.Fatalf("%s upscales: %d over %d", r.Profile, r.BitRate, c.src.BitRate)
				}
				if r.EstimatedBytes <= 0 {
					t.Fatalf("%s has no estimate", r.Profile)
				}
				if c.class == Spoken && kbps(r.Profile) <= 32 && r.Channels != 1 {
					t.Fatalf("spoken %s not mono", r.Profile)
				}
				if c.class == Music && r.Profile != FLAC && r.Channels > 2 {
					t.Fatalf("music %s keeps %d channels", r.Profile, r.Channels)
				}
			}
		})
	}
}

func TestEncoderRows(t *testing.T) {
	if e, ok := LookupEncoder(""); !ok || e.ID != "opus-mp4" || !e.Faststart || e.Container != "m4a" {
		t.Fatalf("default lossy row %+v", e)
	}
	if e, ok := LookupLossless(""); !ok || e.ID != "flac-mp4" || !e.Faststart {
		t.Fatalf("default lossless row %+v", e)
	}
	for _, id := range []string{"opus-mp4", "aac", "opus-ogg", "opus-caf"} {
		if _, ok := LookupEncoder(id); !ok {
			t.Fatalf("lossy row %s missing", id)
		}
		if _, ok := LookupLossless(id); ok {
			t.Fatalf("%s accepted as lossless", id)
		}
	}
	for _, bad := range []string{"opus", "flac", "flac-mp4", "mp3"} {
		if _, ok := LookupEncoder(bad); ok {
			t.Fatalf("%s accepted as lossy row", bad)
		}
	}
}

func TestRepresentationJSON(t *testing.T) {
	p := Plan(src("wav", "pcm_s24le", 2116, 96000, 2, 24), Music, &encOpus, &lossless)
	b, _ := json.Marshal(p)
	var got []map[string]any
	if e := json.Unmarshal(b, &got); e != nil {
		t.Fatal(e)
	}
	keys := []string{"profile", "codec", "container", "mime_type", "bitrate_kbps", "sample_rate_hz", "bit_depth", "channels", "lossless", "estimated_bytes", "bytes", "sha256", "ready", "url"}
	for _, r := range got {
		for _, k := range keys {
			if _, ok := r[k]; !ok {
				t.Fatalf("%v lacks %s", r["profile"], k)
			}
		}
	}
	if got[0]["codec"] != "pcm" || got[0]["container"] != "wav" || got[0]["bit_depth"] != float64(24) || got[0]["lossless"] != true {
		t.Fatalf("original %v", got[0])
	}
	if got[1]["profile"] != "flac" || got[1]["bit_depth"] != float64(24) || got[1]["bytes"] != nil {
		t.Fatalf("flac %v", got[1])
	}
	if got[2]["profile"] != "320" || got[2]["bitrate_kbps"] != float64(320) || got[2]["bit_depth"] != nil || got[2]["lossless"] != false {
		t.Fatalf("320 %v", got[2])
	}
}

var encOpus, _ = LookupEncoder("")

func TestPlanDetails(t *testing.T) {
	aac, _ := LookupEncoder("aac")
	plan := Plan(src("mp3", "mp3", 64, 44100, 2, 0), Music, &aac, &lossless)
	r, ok := Find(plan, "24")
	if !ok || r.BitRate != 32000 || r.Note != "aac_lc_floor_32k" || r.SampleRate != 22050 {
		t.Fatalf("aac floor representation %+v", r)
	}
	opus, _ := LookupEncoder("opus-mp4")
	r, _ = Find(Plan(src("flac", "flac", 900, 96000, 6, 24), Music, &opus, &lossless), "160")
	if r.Channels != 2 || r.SampleRate != 48000 || r.Codec != "opus" || r.Container != "m4a" || r.MIME != "audio/mp4; codecs=opus" || !r.Encoder.Faststart {
		t.Fatalf("opus music %+v", r)
	}
	f, _ := Find(Plan(src("wav", "pcm_s24le", 2116, 96000, 2, 24), Music, &opus, &lossless), "flac")
	if f.Passthrough || f.Encoder.ID != "flac-mp4" || f.SampleRate != 96000 || f.Channels != 2 || f.spec.Copy || f.MIME != "audio/mp4; codecs=flac" || f.Bits != 24 {
		t.Fatalf("flac encode %+v", f)
	}
	if args := strings.Join(f.Encoder.codecArgs(f.spec), " "); !strings.Contains(args, "-c:a flac") {
		t.Fatalf("flac encode args %s", args)
	}
	f, _ = Find(Plan(src("flac", "flac", 900, 44100, 2, 16), Music, &opus, &lossless), "flac")
	if f.Passthrough || !f.spec.Copy || f.Container != "m4a" || f.Codec != "flac" {
		t.Fatalf("flac source must be remuxed into MP4: %+v", f)
	}
	if args := strings.Join(f.Encoder.codecArgs(f.spec), " "); args != "-c:a copy" {
		t.Fatalf("flac remux args %s", args)
	}
	native, _ := LookupLossless("flac")
	f, _ = Find(Plan(src("flac", "flac", 900, 44100, 2, 16), Music, &opus, &native), "flac")
	if !f.Passthrough || f.Container != "flac" {
		t.Fatalf("flac source with the native row must pass through: %+v", f)
	}
	f, _ = Find(Plan(src("mov", "alac", 1000, 44100, 2, 16), Music, &opus, &native), "flac")
	if f.Passthrough || f.Encoder.ID != "flac" || f.MIME != "audio/flac" {
		t.Fatalf("alac with native row %+v", f)
	}
	if got := names(Plan(src("flac", "flac", 900, 44100, 2, 16), Music, nil, nil)); !slices.Equal(got, []string{"original", "flac"}) {
		t.Fatalf("without encoder %v", got)
	}
	v, _ := Find(Plan(src("mp3", "mp3", 64, 44100, 2, 0), Spoken, &opus, &lossless), "24")
	if args := strings.Join(v.Encoder.codecArgs(v.spec), " "); !strings.Contains(args, "-application voip") || !strings.Contains(args, "-ac 1") {
		t.Fatalf("spoken 24 args %s", args)
	}
	mu, _ := Find(Plan(src("flac", "flac", 900, 44100, 2, 16), Music, &opus, &lossless), "96")
	if args := strings.Join(mu.Encoder.codecArgs(mu.spec), " "); !strings.Contains(args, "-application audio") || !strings.Contains(args, "-ac 2") {
		t.Fatalf("music 96 args %s", args)
	}
}

func TestEffective(t *testing.T) {
	opus, _ := LookupEncoder("opus-mp4")
	mp3 := Plan(src("mp3", "mp3", 128, 44100, 2, 0), Music, &opus, &lossless)
	book := Plan(src("mov", "aac", 64, 44100, 2, 0), Spoken, &opus, &lossless)
	wav := Plan(src("wav", "pcm_s16le", 705, 44100, 1, 16), Spoken, &opus, &lossless)
	cases := []struct {
		plan      []Representation
		req, want string
	}{
		{mp3, "96", "96"},
		{mp3, "160", "original"}, // never upscale: the 128 kbps source is smaller
		{mp3, "320", "original"},
		{mp3, "flac", "original"},
		{mp3, "original", "original"},
		{book, "160", "original"},
		{book, "64", "original"},
		{book, "32", "32"},
		{book, "96", "original"},
		{wav, "160", "64"}, // lossless spoken: best offered at or below
		{wav, "flac", "original"},
		{wav, "24", "24"},
	}
	for _, c := range cases {
		if got := Effective(c.plan, c.req).Profile; got != c.want {
			t.Errorf("Effective(%v, %s) = %s, want %s", names(c.plan), c.req, got, c.want)
		}
	}
}

func TestParseProfile(t *testing.T) {
	for _, ok := range []string{"original", "flac", "320", "160", "96", "24"} {
		if p, e := ParseProfile(Music, ok); e != nil || p != ok {
			t.Errorf("music %q rejected", ok)
		}
	}
	for _, bad := range []string{"64", "32", "FLAC", " 96", "096", "96 ", "1e2", "-24", "24\x00", "ogg"} {
		if _, e := ParseProfile(Music, bad); e == nil {
			t.Errorf("music %q accepted", bad)
		}
	}
	for _, bad := range []string{"flac", "320", "160", "96"} {
		if _, e := ParseProfile(Spoken, bad); e == nil {
			t.Errorf("spoken %q accepted", bad)
		}
	}
	if p, _ := ParseProfile(Spoken, ""); p != Original {
		t.Fatal("empty profile is original")
	}
}

func TestParseStartAndRange(t *testing.T) {
	good := map[string]int64{"0": 0, "12": 12000, "12.5": 12500, "12.05": 12050, "12.005": 12005, "999999.999": 999999999}
	for s, want := range good {
		if got, e := ParseStart(s); e != nil || got != want {
			t.Errorf("ParseStart(%q) = %d, %v", s, got, e)
		}
	}
	for _, s := range []string{"", "-1", "1.2345", "1e3", " 1", "1.", ".5", "0x10", "1234567", "NaN", "1,5"} {
		if _, e := ParseStart(s); e == nil {
			t.Errorf("ParseStart(%q) accepted", s)
		}
	}
	h := func(v ...string) map[string][]string { return map[string][]string{"Range": v} }
	cases := []struct {
		h    map[string][]string
		want int64
		err  bool
	}{
		{nil, -1, false}, {h("bytes=0-"), 0, false}, {h("bytes=0-1"), 0, false}, {h("bytes=100-"), 100, false},
		{h("bytes=-500"), 1, false}, {h("items=1-2"), -1, false}, {h("bytes=x-"), -1, false},
		{h("bytes=0-1,5-6"), 0, true}, {h("bytes=0-1", "bytes=2-3"), 0, true},
		{h("bytes=-0"), 0, true}, {h("bytes=-00"), 0, true}, // zero-length suffix: 416
	}
	for _, c := range cases {
		got, e := RangeStart(c.h)
		if (e != nil) != c.err || (!c.err && got != c.want) {
			t.Errorf("RangeStart(%v) = %d, %v", c.h, got, e)
		}
	}
}

func FuzzParseQuery(f *testing.F) {
	for _, s := range []string{"96", "flac", "original", "12.5", "bytes=0-", "bytes=10-20", "bytes=-5"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, c := range []Class{Music, Spoken} {
			if p, e := ParseProfile(c, s); e == nil && !slices.Contains(Profiles(c), p) {
				t.Fatalf("accepted unknown profile %q", s)
			}
		}
		if ms, e := ParseStart(s); e == nil && (ms < 0 || ms > 999999999) {
			t.Fatalf("start %q -> %d", s, ms)
		}
		if n, e := RangeStart(map[string][]string{"Range": {s}}); e == nil && n < -1 {
			t.Fatalf("range %q -> %d", s, n)
		}
	})
}

// D1: no rung asks an encoder for more than it accepts for the output
// channel count. Mono Opus tops out at 256 kbps (libopus refuses 320 and the
// encode failed); native AAC clamps at 6144 bits per frame per channel.
func TestPlanCapsPerChannel(t *testing.T) {
	for _, row := range []string{"opus-mp4", "opus-ogg", "opus-caf", "aac"} {
		enc, _ := LookupEncoder(row)
		for _, ch := range []int{1, 2, 6} {
			for _, rate := range []int{44100, 48000, 96000} {
				plan := Plan(src("flac", "flac", 900, rate, ch, 16), Music, &enc, &lossless)
				seen := map[int64]string{}
				for _, r := range plan {
					if r.Passthrough || r.Lossless {
						continue
					}
					out := r.Channels
					if out != min(ch, 2) {
						t.Fatalf("%s %dch: output channels %d", row, ch, out)
					}
					limit := int64(enc.MaxBPSPerChannel)
					if limit == 0 {
						limit = int64(6144 * r.SampleRate / 1024)
					}
					if r.BitRate > limit*int64(out) {
						t.Fatalf("%s %dch@%d: %s asks %d bps, encoder accepts %d", row, ch, rate, r.Profile, r.BitRate, limit*int64(out))
					}
					if prev, dup := seen[r.BitRate]; dup {
						t.Fatalf("%s %dch: %s duplicates %s at %d", row, ch, r.Profile, prev, r.BitRate)
					}
					seen[r.BitRate] = r.Profile
				}
			}
		}
	}
	opus, _ := LookupEncoder("opus-mp4")
	plan := Plan(src("flac", "flac", 700, 44100, 1, 16), Music, &opus, &lossless)
	if got := names(plan); !slices.Equal(got, []string{"original", "flac", "320", "160", "96", "24"}) {
		t.Fatalf("mono ladder %v", got)
	}
	if r, _ := Find(plan, "320"); r.BitRate != 256000 || r.Note != "capped_256k" || r.Channels != 1 {
		t.Fatalf("mono 320 %+v", r)
	}
	if args := strings.Join(Effective(plan, "320").Encoder.codecArgs(Effective(plan, "320").spec), " "); !strings.Contains(args, "-b:a 256000") {
		t.Fatalf("mono 320 args %s", args)
	}
	if r, _ := Find(Plan(src("flac", "flac", 900, 44100, 2, 16), Music, &opus, &lossless), "320"); r.BitRate != 320000 || r.Note != "" {
		t.Fatalf("stereo 320 must stay %+v", r)
	}
}
