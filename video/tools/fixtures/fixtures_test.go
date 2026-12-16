package main

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/tools/fixtures/manifest"
)

// referenced collects every path the manifest's library entities point at.
func referenced(m *manifest.Manifest) (media, other []string) {
	art := func(as []manifest.Artwork) {
		for _, a := range as {
			other = append(other, a.Path)
		}
	}
	vers := func(vs []manifest.Version) {
		for _, v := range vs {
			media = append(media, v.Paths...)
		}
	}
	subs := func(ss []manifest.ExternalSub) {
		for _, s := range ss {
			other = append(other, s.Path)
		}
	}
	for _, l := range m.Libraries {
		for _, mv := range l.Movies {
			vers(mv.Versions)
			subs(mv.Subtitles)
			art(mv.Artwork)
			other = append(other, mv.NFO)
			for _, x := range mv.Extras {
				media = append(media, x.Path)
			}
		}
		for _, s := range l.Series {
			art(s.Artwork)
			other = append(other, s.NFO)
			for _, se := range s.Seasons {
				art(se.Artwork)
			}
			for _, ep := range s.Episodes {
				vers(ep.Versions)
				other = append(other, ep.NFO, ep.Thumb)
			}
		}
		for _, c := range l.Channels {
			art(c.Artwork)
			other = append(other, c.InfoJSON)
			for _, v := range c.Videos {
				media = append(media, v.Path)
				other = append(other, v.InfoJSON, v.Thumb)
				subs(v.Subtitles)
			}
		}
	}
	return media, other
}

// TestPlanConsistent guards against the specs and the manifest drifting: every
// referenced path must be a planned file, and every media file described.
func TestPlanConsistent(t *testing.T) {
	p := buildPlan()
	media, other := referenced(&p.m)
	if len(media) < 40 {
		t.Fatalf("only %d media files referenced", len(media))
	}
	for _, rel := range media {
		if p.byRel[rel] == nil {
			t.Errorf("media path %q is not planned", rel)
		}
		if _, ok := p.files[rel]; !ok {
			t.Errorf("media path %q has no encoded facts", rel)
		}
	}
	for _, rel := range other {
		if rel != "" && p.byRel[rel] == nil {
			t.Errorf("path %q is not planned", rel)
		}
	}
	for _, n := range append(append([]manifest.Note(nil), p.m.Ignored...), p.m.Problems...) {
		found := false
		for rel := range p.byRel {
			if rel == n.Path || strings.HasPrefix(rel, n.Path+"/") {
				found = true
			}
		}
		if !found || n.Why == "" {
			t.Errorf("note %+v matches no planned file or has no reason", n)
		}
	}
	for rel := range p.byRel {
		if strings.Contains(rel, "..") || filepath.IsAbs(rel) {
			t.Errorf("bad path %q", rel)
		}
	}
}

func TestList(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), []string{"-list", "-only", "codecs/hevc*"}, &out, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "codecs/hevc_hdr10.mp4") {
		t.Errorf("list output missing hdr10 clip:\n%s", out.String())
	}
	if err := run(context.Background(), []string{"-list", "-only", "nothing-matches-this"}, &out, &out); err == nil {
		t.Error("expected an error for an -only glob that matches nothing")
	}
}

func TestGenerateSubset(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	_, probeErr := exec.LookPath("ffprobe")
	dir := t.TempDir()
	args := []string{"-out", dir, "-only",
		"codecs/h264_main.mp4,codecs/audio_aac_stereo.mp4,movies/Big Buck Bunny (2008)/poster.jpg,movies/Big Buck Bunny (2008)/movie.nfo"}
	if probeErr == nil {
		args = append(args, "-verify")
	}
	var out bytes.Buffer
	if err := run(context.Background(), args, &out, &out); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	m, err := manifest.Load(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !m.Partial || len(m.Files) != 2 || len(m.Images) != 1 {
		t.Errorf("partial=%v files=%d images=%d, want true/2/1", m.Partial, len(m.Files), len(m.Images))
	}
	f := m.File("codecs/h264_main.mp4")
	if f == nil || f.Video.Codec != "h264" || f.Container != "mp4" || f.Faststart == nil || !*f.Faststart {
		t.Errorf("unexpected facts: %+v", f)
	}
	lib := m.Library("movies")
	if lib == nil || lib.Kind != manifest.KindMovies || len(lib.Movies) == 0 {
		t.Fatalf("movies library missing: %+v", lib)
	}

	// A second run must leave existing files alone.
	out.Reset()
	if err := run(context.Background(), args, &out, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "0 generated, 4 existing") {
		t.Errorf("second run regenerated files:\n%s", out.String())
	}
}
