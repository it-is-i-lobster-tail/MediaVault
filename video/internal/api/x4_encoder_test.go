package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/ctl"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// TestX4SessionEncoderJSON: the video member names the session's encoder,
// a VideoEncoder, exactly for transcodes, on create and on get alike.
func TestX4SessionEncoderJSON(t *testing.T) {
	s := loadSpec(t)
	if got := x3Enum(s, "VideoEncoder"); !slices.Equal(got, []string{"software", "nvenc", "vaapi", "videotoolbox"}) {
		t.Fatalf("VideoEncoder enum %v", got)
	}
	if _, ok := asMap(asMap(s.schemas["PlaybackVideo"])["properties"])["encoder"]; !ok {
		t.Fatal("PlaybackVideo has no encoder")
	}
	for _, c := range []struct {
		name   string
		file   int
		health worker.HealthVideo
		want   string // "" = no encoder member
	}{
		{"transcode without a GPU", 0, worker.HealthVideo{}, "software"},
		{"transcode with a free GPU", 0, worker.HealthVideo{NVENC: true, NVENCSlots: 2}, "nvenc"},
		{"transcode with a full GPU", 0, worker.HealthVideo{NVENC: true}, "software"},
		{"copy", 1, worker.HealthVideo{NVENC: true, NVENCSlots: 2}, ""},
		{"transcode with a free VA-API GPU", 0, worker.HealthVideo{HWEncoder: "vaapi", HWSlots: 2}, "vaapi"},
		{"transcode with a free VideoToolbox GPU", 0, worker.HealthVideo{HWEncoder: "videotoolbox", HWSlots: 1}, "videotoolbox"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, envOpts{limits: noLimits()})
			e.makePlayable()
			e.pw.SetHealth(c.health)
			_, alice, _ := e.personas()
			caps := capsJSON()
			if c.want != "" {
				caps["max_video_bit_rate"] = 4_500_000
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
			video := asMap(raw["video"])
			x3CheckObject(t, s, "video", video, "PlaybackVideo")
			got, present := video["encoder"]
			switch {
			case c.want == "" && present:
				t.Errorf("a copy has encoder %v", got)
			case c.want != "" && got != c.want:
				t.Errorf("encoder %v, want %s", got, c.want)
			}
			id, _ := raw["id"].(string)
			g := e.do("GET", "/api/v1/playback/sessions/"+id, alice.AccessToken, nil)
			var again map[string]any
			if err := json.Unmarshal(g.body, &again); err != nil || g.status != http.StatusOK {
				t.Fatalf("get: %d %s", g.status, g.body)
			}
			if a := asMap(again["video"])["encoder"]; a != got {
				t.Errorf("get says encoder %v, create %v", a, got)
			}
			if c.want != "" && e.pw.Counts().Health != 1 {
				t.Errorf("%d health calls for one transcode create", e.pw.Counts().Health)
			}
			if c.want == "" && e.pw.Counts().Health != 0 {
				t.Errorf("a copy create asked the worker's health %d times", e.pw.Counts().Health)
			}
		})
	}
}

// TestX4CtlNewSessionWhenNVENCGone: cuemarkdctl play shows the encoder,
// and when the video of the nvenc session it was given is refused as
// unsupported (the GPU went after the worker's offer was cached) it
// starts one new session, says so, and shows that one, which is software.
func TestX4CtlNewSessionWhenNVENCGone(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	e.personas() // alice can see the films
	cfgDir := t.TempDir()
	browser := func(authURL string) error {
		cb, err := e.is.Authorize(authURL)
		if err != nil {
			return err
		}
		resp, err := noRedirect.Get(cb.String())
		if err != nil {
			return err
		}
		resp.Body.Close()
		resp, err = http.Get(resp.Header.Get("Location"))
		if err != nil {
			return err
		}
		resp.Body.Close()
		return nil
	}
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		env := ctl.Env{Stdout: &out, Stderr: &errb, ConfigDir: cfgDir, OpenBrowser: browser, Getenv: func(string) string { return "" }}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		code := ctl.Run(ctx, append([]string{"--server", e.ts.URL}, args...), env)
		return code, out.String(), errb.String()
	}
	e.is.SetIdentity(map[string]any{"sub": "sub-alice", "name": "Alice"})
	if code, out, errOut := run("login", "--device-name", "ctl test"); code != 0 {
		t.Fatalf("login: exit %d\n%s\n%s", code, out, errOut)
	}
	play := []string{"play", "--media-file", e.f.MatrixFileIDs[0], "--max-video-bit-rate", "4500000", e.f.MatrixID}

	e.pw.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 1})
	code, out, errOut := run(play...)
	if code != 0 || !strings.Contains(out, "video encoder:") || !strings.Contains(out, "nvenc") || strings.Contains(errOut, "new session") {
		t.Fatalf("play with a GPU: exit %d\n%s\n%s", code, out, errOut)
	}

	// The GPU goes; the worker's earlier offer is still cached, so the
	// next session is pinned to nvenc and its video refused.
	e.pw.SetHealth(worker.HealthVideo{})
	before := len(e.pw.Counts().Created)
	code, out, errOut = run(play...)
	if code != 0 {
		t.Fatalf("play after the GPU went: exit %d\n%s\n%s", code, out, errOut)
	}
	if strings.Count(errOut, "started new session") != 1 || !strings.Contains(errOut, "(encoder software)") {
		t.Errorf("stderr does not report the one new session:\n%s", errOut)
	}
	// The note says what is known: the video could not be served, not
	// why (the GPU may be there and refuse the file).
	if !strings.Contains(errOut, "could not be served") || strings.Contains(errOut, "GPU") {
		t.Errorf("stderr claims more than is known:\n%s", errOut)
	}
	if !strings.Contains(out, "software") || strings.Contains(out, "nvenc") {
		t.Errorf("the session shown is not the new software one:\n%s", out)
	}
	if n := len(e.pw.Counts().Created) - before; n != 0 {
		t.Errorf("%d jobs created for the refused session", n)
	}

	// No GPU from the start: no preflight, no new session.
	code, out, errOut = run(play...)
	if code != 0 || !strings.Contains(out, "software") || errOut != "" {
		t.Fatalf("play without a GPU: exit %d\n%s\n%s", code, out, errOut)
	}
	// A copy shows no encoder.
	code, out, _ = run("play", "--media-file", e.f.MatrixFileIDs[0], e.f.MatrixID)
	if code != 0 || strings.Contains(out, "video encoder:") {
		t.Fatalf("copy play: exit %d\n%s", code, out)
	}
}
