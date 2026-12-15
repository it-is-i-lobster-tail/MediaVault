package api_test

import (
	"encoding/json"
	"math/rand"
	"testing"
	"time"
)

// TestXCreateBodyMutations: ~10 s of random mutations of a valid create
// body (types swapped, values extreme, fields dropped or added). Every
// answer is 201, 4xx, or 503; never another 5xx, never leaked internals.
func TestXCreateBodyMutations(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	rng := rand.New(rand.NewSource(7))
	vals := []any{nil, 0, -1, 1, 1 << 31, int64(1) << 62, 1e300, -1e300, "", "x", "h264", "\x00", "\u202e", []any{}, []any{nil}, []any{"h264", "h264"}, map[string]any{}, true, false, 0.5, []any{1, 2}, e.f.MatrixID, e.f.AlienID}
	build := func() map[string]any {
		return map[string]any{
			"item_id": e.f.MatrixID, "prefer": "auto", "audio_stream": 1, "subtitle_stream": 2, "start_position_ms": 5000,
			"capabilities": map[string]any{
				"video_codecs": []string{"h264", "hevc"}, "audio_codecs": []string{"aac", "ac3"}, "hdr": []string{"sdr"},
				"max_width": 3840, "max_height": 2160, "max_audio_channels": 6, "max_video_bit_rate": 0, "containers": []string{"mp4"},
			},
		}
	}
	var mutate func(m map[string]any, depth int)
	mutate = func(m map[string]any, depth int) {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		if len(keys) == 0 {
			m["x"] = nil
			return
		}
		k := keys[rng.Intn(len(keys))]
		switch rng.Intn(4) {
		case 0:
			delete(m, k)
		case 1:
			m[k] = vals[rng.Intn(len(vals))]
		case 2:
			m["extra"+k] = vals[rng.Intn(len(vals))]
		case 3:
			if sub, ok := m[k].(map[string]any); ok && depth < 3 {
				mutate(sub, depth+1)
			} else {
				m[k] = vals[rng.Intn(len(vals))]
			}
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	n := 0
	for time.Now().Before(deadline) {
		m := build()
		for i := rng.Intn(3) + 1; i > 0; i-- {
			mutate(m, 0)
		}
		b, _ := json.Marshal(m)
		r := e.do("POST", "/api/v1/playback/sessions", alice.AccessToken, string(b))
		n++
		if r.status >= 500 && r.status != 503 {
			t.Fatalf("%d for %s: %.200s", r.status, b, r.body)
		}
		if leakRE.Match(r.body) {
			t.Fatalf("leak in %.200s for %s", r.body, b)
		}
	}
	t.Logf("%d mutated bodies", n)
}
