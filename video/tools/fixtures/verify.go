package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/tools/fixtures/manifest"
)

type probeStream struct {
	CodecType      string            `json:"codec_type"`
	CodecName      string            `json:"codec_name"`
	PixFmt         string            `json:"pix_fmt"`
	Width          int               `json:"width"`
	Height         int               `json:"height"`
	Channels       int               `json:"channels"`
	ColorTransfer  string            `json:"color_transfer"`
	ColorPrimaries string            `json:"color_primaries"`
	ColorSpace     string            `json:"color_space"`
	Tags           map[string]string `json:"tags"`
	Disposition    map[string]int    `json:"disposition"`
}

type probeResult struct {
	Format struct {
		FormatName string            `json:"format_name"`
		Duration   string            `json:"duration"`
		Tags       map[string]string `json:"tags"`
	} `json:"format"`
	Streams  []probeStream `json:"streams"`
	Chapters []struct {
		StartTime string            `json:"start_time"`
		Tags      map[string]string `json:"tags"`
	} `json:"chapters"`
}

func lower(m map[string]string) map[string]string {
	o := map[string]string{}
	for k, v := range m {
		o[strings.ToLower(k)] = v
	}
	return o
}

var containerNames = map[string]string{"mp4": "mp4", "mkv": "matroska", "webm": "webm", "avi": "avi", "ts": "mpegts"}

// verify compares ffprobe's view of every generated media file with the
// manifest and returns an error listing the differences.
func verify(ctx context.Context, e *env, out string, m *manifest.Manifest, stdout io.Writer) error {
	if e.ffprobe == "" {
		return fmt.Errorf("-verify needs ffprobe")
	}
	var bad []string
	for _, f := range m.Files {
		raw, err := exec.CommandContext(ctx, e.ffprobe, "-v", "error", "-show_format", "-show_streams", "-show_chapters",
			"-of", "json", filepath.Join(out, filepath.FromSlash(f.Path))).Output()
		if err != nil {
			bad = append(bad, f.Path+": ffprobe: "+err.Error())
			continue
		}
		var pr probeResult
		if err := json.Unmarshal(raw, &pr); err != nil {
			bad = append(bad, f.Path+": ffprobe json: "+err.Error())
			continue
		}
		for _, d := range diffFile(f, pr) {
			bad = append(bad, f.Path+": "+d)
		}
	}
	for _, b := range bad {
		fmt.Fprintln(stdout, "MISMATCH", b)
	}
	if len(bad) > 0 {
		return fmt.Errorf("verify: %d mismatches", len(bad))
	}
	fmt.Fprintf(stdout, "verify: %d media files match the manifest\n", len(m.Files))
	return nil
}

func diffFile(f manifest.MediaFile, pr probeResult) []string {
	var d []string
	ne := func(what string, got, want any) {
		if fmt.Sprint(got) != fmt.Sprint(want) {
			d = append(d, fmt.Sprintf("%s: got %v want %v", what, got, want))
		}
	}
	if !strings.Contains(pr.Format.FormatName, containerNames[f.Container]) {
		d = append(d, fmt.Sprintf("container: got %s want %s", pr.Format.FormatName, f.Container))
	}
	if secs, err := strconv.ParseFloat(pr.Format.Duration, 64); err != nil || abs(int64(secs*1000)-f.DurationMS) > 700 {
		d = append(d, fmt.Sprintf("duration: got %s want %dms", pr.Format.Duration, f.DurationMS))
	}
	var vids, auds, subs []probeStream
	cover := ""
	for _, s := range pr.Streams {
		switch {
		case s.CodecType == "video" && s.Disposition["attached_pic"] == 1:
			cover = "attached_pic"
		case s.CodecType == "video":
			vids = append(vids, s)
		case s.CodecType == "audio":
			auds = append(auds, s)
		case s.CodecType == "subtitle":
			subs = append(subs, s)
		case s.CodecType == "attachment":
			cover = "attachment"
		}
	}
	if f.Cover == "attachment" && cover == "attached_pic" {
		cover = "attachment" // ffprobe presents an MKV image attachment as an attached picture
	}
	ne("cover", cover, f.Cover)
	if len(vids) != 1 {
		return append(d, fmt.Sprintf("video streams: got %d want 1", len(vids)))
	}
	v := vids[0]
	ne("video codec", v.CodecName, f.Video.Codec)
	ne("width", v.Width, f.Video.Width)
	ne("height", v.Height, f.Video.Height)
	depth := 8
	if strings.Contains(v.PixFmt, "10") {
		depth = 10
	}
	ne("bit depth", depth, f.Video.BitDepth)
	if f.Video.ColorTransfer != "" {
		ne("color_transfer", v.ColorTransfer, f.Video.ColorTransfer)
		ne("color_primaries", v.ColorPrimaries, f.Video.ColorPrimaries)
		ne("color_space", v.ColorSpace, f.Video.ColorSpace)
	}
	if len(auds) != len(f.Audio) {
		d = append(d, fmt.Sprintf("audio streams: got %d want %d", len(auds), len(f.Audio)))
	} else {
		for i, a := range f.Audio {
			t := lower(auds[i].Tags)
			ne(fmt.Sprintf("audio[%d] codec", i), auds[i].CodecName, a.Codec)
			ne(fmt.Sprintf("audio[%d] channels", i), auds[i].Channels, a.Channels)
			ne(fmt.Sprintf("audio[%d] language", i), t["language"], a.Language)
			ne(fmt.Sprintf("audio[%d] title", i), t["title"], a.Title)
			if f.Container != "ts" && f.Container != "avi" { // these carry no dispositions
				ne(fmt.Sprintf("audio[%d] default", i), auds[i].Disposition["default"] == 1, a.Default)
				ne(fmt.Sprintf("audio[%d] commentary", i), auds[i].Disposition["comment"] == 1, a.Commentary)
			}
		}
	}
	if len(subs) != len(f.Subtitles) {
		d = append(d, fmt.Sprintf("subtitle streams: got %d want %d", len(subs), len(f.Subtitles)))
	} else {
		for i, s := range f.Subtitles {
			t := lower(subs[i].Tags)
			ne(fmt.Sprintf("sub[%d] codec", i), subs[i].CodecName, s.Codec)
			ne(fmt.Sprintf("sub[%d] language", i), t["language"], s.Language)
			ne(fmt.Sprintf("sub[%d] forced", i), subs[i].Disposition["forced"] == 1, s.Forced)
			ne(fmt.Sprintf("sub[%d] default", i), subs[i].Disposition["default"] == 1, s.Default)
			ne(fmt.Sprintf("sub[%d] sdh", i), subs[i].Disposition["hearing_impaired"] == 1, s.SDH)
		}
	}
	ne("chapters", len(pr.Chapters), len(f.Chapters))
	for i, c := range f.Chapters {
		if i < len(pr.Chapters) {
			ne(fmt.Sprintf("chapter[%d] title", i), lower(pr.Chapters[i].Tags)["title"], c.Title)
		}
	}
	ft := lower(pr.Format.Tags)
	for k, want := range f.Tags {
		ne("tag "+k, ft[k], want)
	}
	return d
}

func abs(i int64) int64 {
	if i < 0 {
		return -i
	}
	return i
}
