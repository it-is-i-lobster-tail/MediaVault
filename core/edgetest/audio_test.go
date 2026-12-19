package edgetest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestSharedAudioRouteThroughTheEdge: on the real binaries, a route that
// spans the audio services (the caller's libraries and /v1/me) shows
// through the edge only the libraries and features of the services that
// are on there, and everything directly.
func TestSharedAudioRouteThroughTheEdge(t *testing.T) {
	h := New(t)
	audio := filepath.Join(h.dir, "core", "audio")
	dirs := map[string]string{}
	for _, d := range []string{"state", "exchange", "scratch", "books", "tunes"} {
		dirs[d] = filepath.Join(audio, d)
		if err := os.MkdirAll(dirs[d], 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, lib := range []string{"books", "tunes"} {
		if err := os.WriteFile(filepath.Join(dirs[lib], ".mediavault-library"), []byte(lib), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, _ := json.Marshal(map[string]any{
		"state_dir": dirs["state"], "exchange_dir": dirs["exchange"], "scratch_dir": dirs["scratch"],
		"media_roots": map[string]string{"books": dirs["books"], "tunes": dirs["tunes"]},
	})
	path := filepath.Join(audio, "audio.json")
	if err := os.WriteFile(path, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	h.StopCore()
	h.coreEnv = append(h.coreEnv, "MEDIAVAULT_AUDIO_CONFIG="+path)
	h.StartCore()
	tok := h.Admin.Token
	for root, kind := range map[string]string{"books": "audiobooks", "tunes": "music"} {
		h.Direct().Call("POST", "/core/v1/libraries", tok, map[string]any{"name": root, "kind": kind, "native_folder": map[string]string{"root": root, "path": "."}}).Want(t, 201, nil)
	}
	h.Enrol()

	type me struct {
		Libraries []struct{ Name string } `json:"libraries"`
		Features  []string                `json:"features"`
	}
	check := func(c *Client, label string, libs []string, music bool) {
		t.Helper()
		var l struct {
			Libraries []struct{ Name string } `json:"libraries"`
		}
		c.Call("GET", "/v1/libraries", tok, nil).Want(t, 200, &l)
		var got []string
		for _, x := range l.Libraries {
			got = append(got, x.Name)
		}
		slices.Sort(got)
		if !slices.Equal(got, libs) {
			t.Errorf("%s: libraries %v, want %v", label, got, libs)
		}
		var m me
		c.Call("GET", "/v1/me", tok, nil).Want(t, 200, &m)
		got = got[:0]
		for _, g := range m.Libraries {
			got = append(got, g.Name)
		}
		slices.Sort(got)
		if !slices.Equal(got, libs) || slices.Contains(m.Features, "music") != music {
			t.Errorf("%s: /v1/me libraries %v features %v", label, got, m.Features)
		}
		// Music's own route that the route table counts as spanning
		// services: as on a server without music.
		want := 200
		if !music {
			want = 404
		}
		c.Call("GET", "/v1/me/favourites", tok, nil).Want(t, want, nil)
	}

	on := map[string]any{"mode": "pass", "search": "core"}
	h.SetPolicy(func(p map[string]any) {
		p["services"] = map[string]any{"music": on, "audiobooks": on}
	})
	check(h.ThroughEdge(), "both on", []string{"books", "tunes"}, true)
	h.SetPolicy(func(p map[string]any) {
		p["services"] = map[string]any{"audiobooks": on}
	})
	check(h.ThroughEdge(), "music off", []string{"books"}, false)
	check(h.Direct(), "direct", []string{"books", "tunes"}, true)
	h.SetPolicy(func(p map[string]any) {
		p["services"] = map[string]any{"music": on}
	})
	check(h.ThroughEdge(), "audiobooks off", []string{"tunes"}, true)
}
