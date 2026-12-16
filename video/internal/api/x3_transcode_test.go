package api_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// x3CheckObject holds a decoded JSON object to a spec schema: no member the
// schema does not name, every required member present.
func x3CheckObject(t *testing.T, s *spec, what string, obj map[string]any, schema string) {
	t.Helper()
	n := asMap(s.schemas[schema])
	if n == nil {
		t.Fatalf("no schema %s", schema)
	}
	props := asMap(n["properties"])
	for k := range obj {
		if _, ok := props[k]; !ok {
			t.Errorf("%s has member %q, which %s does not define", what, k, schema)
		}
	}
	for _, r := range asList(n["required"]) {
		if _, ok := obj[asStr(r)]; !ok {
			t.Errorf("%s lacks the required member %q of %s", what, asStr(r), schema)
		}
	}
}

func x3Enum(s *spec, schema string) []string {
	var out []string
	for _, v := range asList(asMap(s.schemas[schema])["enum"]) {
		out = append(out, asStr(v))
	}
	return out
}

// TestX3SessionJSONMatchesSpec: the video member of a transcoded and of a
// copied session has the spec's shape, its enum values and its types.
func TestX3SessionJSONMatchesSpec(t *testing.T) {
	s := loadSpec(t)
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	for _, c := range []struct {
		name     string
		file     int
		maxRate  int64
		delivery string
		nvar     int
	}{
		{"transcode", 0, 4_500_000, "transcode", 3},
		{"transcode over a size limit", 0, 1_000_000, "transcode", 1},
		{"copy", 1, 0, "copy", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			caps := capsJSON()
			if c.maxRate > 0 {
				caps["max_video_bit_rate"] = c.maxRate
			}
			body := map[string]any{"item_id": e.f.MatrixID, "media_file_id": e.f.MatrixFileIDs[c.file], "capabilities": caps}
			r := e.do("POST", "/api/v1/playback/sessions", alice.AccessToken, body)
			if r.status != http.StatusCreated {
				t.Fatalf("create: %d %s", r.status, r.body)
			}
			var raw map[string]any
			if err := json.Unmarshal(r.body, &raw); err != nil {
				t.Fatal(err)
			}
			x3CheckObject(t, s, "the session", raw, "PlaySession")
			video := asMap(raw["video"])
			x3CheckObject(t, s, "video", video, "PlaybackVideo")
			if d := asStr(video["delivery"]); d != c.delivery || !slices.Contains(x3Enum(s, "VideoDelivery"), d) {
				t.Errorf("delivery %q, want %q", d, c.delivery)
			}
			if h := asStr(video["hdr"]); !slices.Contains(x3Enum(s, "VideoRange"), h) {
				t.Errorf("hdr %q is not a VideoRange", h)
			}
			if c := asStr(video["codec"]); !slices.Contains(x3Enum(s, "VideoCodec"), c) {
				t.Errorf("codec %q is not a VideoCodec", c)
			}
			vars, ok := video["variants"].([]any)
			if !ok || len(vars) != c.nvar {
				t.Fatalf("variants %v, want %d of them", video["variants"], c.nvar)
			}
			prev := 1e18
			for i, v := range vars {
				vm := asMap(v)
				x3CheckObject(t, s, "a variant", vm, "VideoVariant")
				if vm["name"] != "v"+string(rune('0'+i)) {
					t.Errorf("variant %d is named %v", i, vm["name"])
				}
				for _, k := range []string{"width", "height", "bit_rate", "max_bit_rate"} {
					f, ok := vm[k].(float64)
					if !ok || f != float64(int64(f)) || f <= 0 {
						t.Errorf("variant %d %s = %v", i, k, vm[k])
					}
				}
				if w := vm["width"].(float64) * vm["height"].(float64); w >= prev {
					t.Errorf("variant %d is not smaller than the one before", i)
				} else {
					prev = w
				}
				if _, ok := vm["frame_rate"].(float64); !ok {
					t.Errorf("variant %d frame_rate = %v", i, vm["frame_rate"])
				}
				if cs, _ := vm["codecs"].(string); !strings.HasPrefix(cs, "avc1.6400") {
					t.Errorf("variant %d codecs %v", i, vm["codecs"])
				}
			}
			if c.delivery == "transcode" {
				top := asMap(vars[0])
				if video["width"] != top["width"] || video["height"] != top["height"] || video["bit_rate"] != top["bit_rate"] || video["frame_rate"] != top["frame_rate"] {
					t.Errorf("video %v does not describe the top variant %v", video, top)
				}
				if video["codec"] != "h264" || video["hdr"] != "sdr" {
					t.Errorf("transcoded video %v", video)
				}
			}
			// A get of the session says the same.
			id, _ := raw["id"].(string)
			g := e.do("GET", "/api/v1/playback/sessions/"+id, alice.AccessToken, nil)
			var again map[string]any
			if err := json.Unmarshal(g.body, &again); err != nil || g.status != 200 {
				t.Fatalf("get: %d %s", g.status, g.body)
			}
			a, _ := json.Marshal(again["video"])
			b, _ := json.Marshal(raw["video"])
			if string(a) != string(b) {
				t.Errorf("get differs from create:\n%s\n%s", a, b)
			}
		})
	}
}

// TestX3SignedVariantPaths: paths that only look like a variant are the
// uniform 404, never a worker call or a server error.
func TestX3SignedVariantPaths(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	caps := capsJSON()
	caps["max_video_bit_rate"] = 4_500_000
	body := map[string]any{"item_id": e.f.MatrixID, "media_file_id": e.f.MatrixFileIDs[0], "capabilities": caps}
	var ps struct {
		URL string `json:"url"`
	}
	e.mustJSON(e.do("POST", "/api/v1/playback/sessions", alice.AccessToken, body), http.StatusCreated, &ps)
	base := strings.TrimSuffix(ps.URL, "hls/master.m3u8")
	before := e.pw.Counts()
	for _, bad := range []string{
		"hls/V0/media.m3u8", "hls/v0/MEDIA.m3u8", "hls/v+0/media.m3u8", "hls/v-0/media.m3u8", "hls/v0x0/media.m3u8",
		"hls/v٠/media.m3u8", "hls/v0 /media.m3u8", "hls/v%30/media.m3u8x", "hls/v0/init.mp4/", "hls/v0/00.m4s", "hls/v0/+1.m4s",
		"hls/v0/-1.m4s", "hls/v0/1.0.m4s", "hls/v0/0x1.m4s", "hls/v0/99999999999999999999.m4s", "hls/v0/1.M4S", "hls/v0//media.m3u8",
		"hls/v0/../v1/media.m3u8x", "hls/v3/init.mp4", "hls/v10/init.mp4", "hls/v9999999999999999999/init.mp4", "hls/v/master.m3u8",
	} {
		r := e.do("GET", base+bad, "", nil)
		if r.status >= 500 {
			t.Errorf("%s: %d %s", bad, r.status, r.body)
			continue
		}
		if r.status == http.StatusOK {
			t.Errorf("%s: served", bad)
		}
	}
	after := e.pw.Counts()
	if after.Init != before.Init || after.Segment != before.Segment || len(after.Created) != len(before.Created) {
		t.Errorf("hostile paths reached the worker: %+v -> %+v", before, after)
	}
	// A rendition is only served by a GET.
	for _, m := range []string{"POST", "PUT", "DELETE", "PATCH"} {
		r := e.do(m, base+"hls/v0/init.mp4", "", nil)
		if r.status == http.StatusOK || r.status >= 500 {
			t.Errorf("%s of an init: %d", m, r.status)
		}
	}
}
