package ctl

import (
	"math"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// TestX3TranscodePicks: the segments fetched of a transcoded variant begin
// late, then the one before it, and cover the first and last.
func TestX3TranscodePicks(t *testing.T) {
	for n := 0; n <= 400; n++ {
		p := transcodePicks(n)
		seen := map[int]bool{}
		for _, i := range p {
			if i < 0 || i >= n || seen[i] {
				t.Fatalf("n=%d: picks %v", n, p)
			}
			seen[i] = true
		}
		if n == 0 {
			if len(p) != 0 {
				t.Fatalf("n=0: picks %v", p)
			}
			continue
		}
		if !seen[0] || !seen[n-1] {
			t.Fatalf("n=%d: picks %v miss the first or the last", n, p)
		}
		if n >= 3 && (p[0] == 0 || p[1] != p[0]-1) {
			t.Fatalf("n=%d: picks %v do not start late and step back", n, p)
		}
	}
}

// TestX3LimitCapabilities: the limits only lower; zero means no limit in a
// profile as in the API, so a profile without a limit takes one.
func TestX3LimitCapabilities(t *testing.T) {
	// Without a size limit in the profile (0 is no limit), a height limit
	// is a lowering.
	c := apigen.Capabilities{VideoCodecs: []apigen.VideoCodec{apigen.H264}}
	if err := limitCapabilities(&c, 0, 720); err != nil {
		t.Fatal(err)
	}
	if c.MaxHeight != 720 {
		t.Errorf("--max-height 720 on a profile with no height limit gave max_height %d", c.MaxHeight)
	}
	// The same for the bit rate, absent or 0.
	zero := int64(0)
	for _, prof := range []*int64{nil, &zero} {
		c := apigen.Capabilities{VideoCodecs: []apigen.VideoCodec{apigen.H264}, MaxVideoBitRate: prof}
		if err := limitCapabilities(&c, 2_000_000, math.MaxInt); err != nil {
			t.Fatal(err)
		}
		if c.MaxVideoBitRate == nil || *c.MaxVideoBitRate != 2_000_000 {
			t.Errorf("--max-video-bit-rate on a profile without a cap gave %v", c.MaxVideoBitRate)
		}
		if c.MaxHeight != 1<<30 {
			t.Errorf("a huge --max-height gave %d", c.MaxHeight)
		}
	}
	for _, in := range []struct {
		rate   int64
		height int
	}{{math.MaxInt64, math.MaxInt}, {1, 1}, {0, 0}, {1 << 40, 1 << 40}} {
		c, _ := capabilities("appletv-hd")
		before := c
		if err := limitCapabilities(&c, in.rate, in.height); err != nil {
			t.Fatalf("%+v: %v", in, err)
		}
		if c.MaxHeight > before.MaxHeight || c.MaxHeight <= 0 {
			t.Errorf("%+v: height %d from %d", in, c.MaxHeight, before.MaxHeight)
		}
		if c.MaxVideoBitRate == nil || *c.MaxVideoBitRate > *before.MaxVideoBitRate {
			t.Errorf("%+v: rate %v from %d", in, c.MaxVideoBitRate, *before.MaxVideoBitRate)
		}
	}
	for _, bad := range []struct {
		rate   int64
		height int
	}{{-1, 0}, {0, -1}, {math.MinInt64, 0}, {0, math.MinInt}} {
		c, _ := capabilities("appletv-hd")
		if err := limitCapabilities(&c, bad.rate, bad.height); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

// TestX3VariantOrderProblems: the order the check expects holds for portrait
// ladders (the shorter side counts) and for ladders with nothing at or
// under 720 lines.
func TestX3VariantOrderProblems(t *testing.T) {
	ps := func(sizes ...[2]int32) *apigen.PlaySession {
		p := &apigen.PlaySession{}
		for i, s := range sizes {
			p.Video.Variants = append(p.Video.Variants, apigen.VideoVariant{Name: "v" + string(rune('0'+i)), Width: s[0], Height: s[1]})
		}
		return p
	}
	master := func(order ...string) *hlsMaster {
		m := &hlsMaster{}
		for _, n := range order {
			m.Variants = append(m.Variants, hlsVariant{URI: n + "/media.m3u8"})
		}
		return m
	}
	portrait := ps([2]int32{1080, 1920}, [2]int32{720, 1280}, [2]int32{480, 854}, [2]int32{360, 640})
	if p := variantOrderProblems(master("v1", "v0", "v2", "v3"), portrait); len(p) != 0 {
		t.Errorf("portrait ladder: %v", p)
	}
	if p := variantOrderProblems(master("v0", "v1", "v2", "v3"), portrait); len(p) == 0 {
		t.Error("a portrait 1080 listed first was accepted")
	}
	big := ps([2]int32{4096, 2304}, [2]int32{2048, 1152})
	if p := variantOrderProblems(master("v0", "v1"), big); len(p) != 0 {
		t.Errorf("ladder above 720 lines: %v", p)
	}
	if p := variantOrderProblems(master("v1", "v0"), big); len(p) == 0 {
		t.Error("reordered ladder above 720 lines accepted")
	}
	if p := variantOrderProblems(master("v0"), ps()); len(p) == 0 {
		t.Error("a listed variant the session lacks was accepted")
	}
	one := ps([2]int32{640, 360})
	if p := variantOrderProblems(master("v0"), one); len(p) != 0 {
		t.Errorf("one variant: %v", p)
	}
}
