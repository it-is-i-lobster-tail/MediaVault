package main

import (
	"context"
	"fmt"
	"hash/fnv"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/tools/fixtures/manifest"
)

func itoa(i int) string { return strconv.Itoa(i) }

// aud is one audio track of a clip.
type aud struct {
	Codec      string // key of audioPresets; default "aac"
	Lang       string // ISO 639-2; default "eng"
	Title      string
	Default    bool
	Commentary bool
}

// sub is one embedded subtitle track of a clip.
type sub struct {
	Codec   string // key of subPresets
	Lang    string // ISO 639-2
	Title   string
	Forced  bool
	Default bool
	SDH     bool
}

// clip describes one synthetic media file. Zero values mean defaults.
type clip struct {
	Video       string  // key of videoPresets; default "h264"
	W, H        int     // default 320x180
	Dur         float64 // seconds; default 3
	Audio       []aud   // default: one AAC stereo track
	Silent      bool    // no audio at all
	Subs        []sub
	Chapters    []string // titles; chapter i starts at i*Dur/len
	Cover       string   // "", "attached_pic" (MP4) or "attachment" (MKV)
	Tags        map[string]string
	NoFaststart bool // MP4 only
	Truncate    bool // cut the written file in half (MP4 without faststart)
}

const (
	coverRel = "codecs/cover.jpg"
	// workDir holds scratch files during a run; it is removed at the end.
	workDir = ".fixtures-work"
)

func (c clip) norm() clip {
	if c.Video == "" {
		c.Video = "h264"
	}
	if c.W == 0 {
		c.W, c.H = 320, 180
	}
	if c.Dur == 0 {
		c.Dur = 3
	}
	if !c.Silent {
		if len(c.Audio) == 0 {
			c.Audio = []aud{{}}
		}
		c.Audio = append([]aud(nil), c.Audio...)
		hasDefault := false
		for i := range c.Audio {
			if c.Audio[i].Codec == "" {
				c.Audio[i].Codec = "aac"
			}
			if c.Audio[i].Lang == "" {
				c.Audio[i].Lang = "eng"
			}
			hasDefault = hasDefault || c.Audio[i].Default
		}
		if !hasDefault {
			c.Audio[0].Default = true
		}
	}
	return c
}

var containers = map[string]string{".mp4": "mp4", ".mkv": "mkv", ".webm": "webm", ".avi": "avi", ".ts": "ts"}

// facts is the manifest description of the file the clip produces.
func (c clip) facts(rel string) manifest.MediaFile {
	c = c.norm()
	vp := videoPresets[c.Video]
	f := manifest.MediaFile{
		Path:       rel,
		Container:  containers[strings.ToLower(path.Ext(rel))],
		DurationMS: int64(c.Dur * 1000),
		Video: manifest.VideoStream{Codec: vp.codec, BitDepth: vp.bitDepth, HDR: vp.hdr, Width: c.W, Height: c.H,
			ColorSpace: vp.space, ColorPrimaries: vp.primaries, ColorTransfer: vp.transfer},
		Cover: c.Cover,
	}
	for _, a := range c.Audio {
		ap := audioPresets[a.Codec]
		lang := a.Lang
		if f.Container == "avi" {
			lang = "" // AVI has nowhere to store a stream language
		}
		f.Audio = append(f.Audio, manifest.AudioStream{Codec: ap.codec, Channels: ap.channels, Language: lang,
			Title: a.Title, Default: a.Default, Commentary: a.Commentary})
	}
	for _, s := range c.Subs {
		f.Subtitles = append(f.Subtitles, manifest.SubStream{Codec: s.Codec, Language: s.Lang, Title: s.Title,
			Forced: s.Forced, Default: s.Default, SDH: s.SDH})
	}
	for i, t := range c.Chapters {
		f.Chapters = append(f.Chapters, manifest.Chapter{Title: t, StartMS: int64(float64(i) * c.Dur * 1000 / float64(len(c.Chapters)))})
	}
	if len(c.Tags) > 0 {
		f.Tags = c.Tags
	}
	if f.Container == "mp4" {
		fs := !c.NoFaststart
		f.Faststart = &fs
	}
	return f
}

// unmakable returns why the clip cannot be generated with this ffmpeg, or "".
func (c clip) unmakable(e *env) string {
	c = c.norm()
	vp := videoPresets[c.Video]
	if vp.unmakable != "" {
		return vp.unmakable
	}
	if _, ok := e.pick(vp.encoders); !ok {
		return "no encoder available (need one of " + strings.Join(vp.encoders, ", ") + ")"
	}
	for _, a := range c.Audio {
		ap := audioPresets[a.Codec]
		if _, ok := e.pick(ap.encoders); !ok {
			return "no encoder available (need one of " + strings.Join(ap.encoders, ", ") + ")"
		}
	}
	for _, s := range c.Subs {
		sp := subPresets[s.Codec]
		if sp.unmakable != "" {
			return sp.unmakable
		}
		if !e.encoders[sp.encoder] {
			return "no encoder available (need " + sp.encoder + ")"
		}
	}
	if c.Cover != "" && !e.encoders["mjpeg"] {
		return "no encoder available (need mjpeg)"
	}
	return ""
}

func hash32(s string) uint32 {
	h := fnv.New32a()
	h.Write([]byte(s))
	return h.Sum32()
}

// labelText is the sanitised logical name burned into the picture.
func labelText(rel string) string {
	base := strings.TrimSuffix(path.Base(rel), path.Ext(rel))
	var b strings.Builder
	for _, r := range base {
		if r < 128 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == ' ' || r == '-' || r == '.') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	s := b.String()
	if len(s) > 40 {
		s = s[:40]
	}
	return s
}

// videoSource builds the lavfi input and the filter chain for a clip or image.
// Pattern and hue derive from the name so every file looks different.
func (e *env) videoSource(rel string, w, h int) (src, filter string) {
	h32 := hash32(rel)
	var pats []string
	for _, p := range sourcePatterns {
		if !e.filters[p] || (p == "mandelbrot" && w*h > 640*360) {
			continue
		}
		pats = append(pats, p)
	}
	pat := "testsrc2"
	if len(pats) > 0 {
		pat = pats[int(h32)%len(pats)]
	}
	src = fmt.Sprintf("%s=size=%dx%d:rate=24", pat, w, h)
	if pat == "gradients" {
		src += ":seed=7"
	}
	filter = fmt.Sprintf("hue=h=%d", h32%360)
	if e.font != "" {
		filter += fmt.Sprintf(",drawtext=fontfile=%s:text=%s:fontcolor=white:fontsize=%d:box=1:boxcolor=black@0.6:x=(w-tw)/2:y=h-th-%d",
			e.font, labelText(rel), max(h/16, 8), max(h/20, 4))
	}
	return src, filter
}

func fmtSecs(d float64) string { return strconv.FormatFloat(d, 'f', -1, 64) }

// encodeClip writes the clip to dst (whose extension selects the container).
func (e *env) encodeClip(ctx context.Context, out, rel string, c clip, dst string) error {
	c = c.norm()
	ext := strings.ToLower(path.Ext(rel))
	if err := os.MkdirAll(filepath.Join(out, workDir), 0o755); err != nil {
		return err
	}
	work, err := os.MkdirTemp(filepath.Join(out, workDir), "clip-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	vp := videoPresets[c.Video]
	venc, _ := e.pick(vp.encoders)
	src, vf := e.videoSource(rel, c.W, c.H)
	dur := fmtSecs(c.Dur)

	args := []string{"-t", dur, "-f", "lavfi", "-i", src}
	maps := []string{"-map", "0:v:0"}
	n := 1
	for i, a := range c.Audio {
		var asrc string
		if a.Commentary {
			asrc = "anoisesrc=color=pink:amplitude=0.1:sample_rate=48000"
		} else {
			asrc = fmt.Sprintf("sine=frequency=%d:sample_rate=48000", 330+110*(int(hash32(rel))%5+i))
		}
		args = append(args, "-t", dur, "-f", "lavfi", "-i", asrc)
		maps = append(maps, "-map", fmt.Sprintf("%d:a:0", n))
		n++
	}
	for i, s := range c.Subs {
		sp := subPresets[s.Codec]
		p := filepath.Join(work, fmt.Sprintf("sub%d.%s", i, sp.srcFormat))
		if err := os.WriteFile(p, subtitleBytes(sp.srcFormat, s.Lang), 0o644); err != nil {
			return err
		}
		args = append(args, "-i", p)
		maps = append(maps, "-map", fmt.Sprintf("%d:s:0", n))
		n++
	}
	chapIn := -1
	if len(c.Chapters) > 0 {
		p := filepath.Join(work, "chapters.ffmeta")
		if err := os.WriteFile(p, chapterMeta(c.Chapters, c.Dur), 0o644); err != nil {
			return err
		}
		args = append(args, "-f", "ffmetadata", "-i", p)
		chapIn = n
		n++
	}
	if c.Cover == "attached_pic" {
		args = append(args, "-i", filepath.Join(out, coverRel))
		maps = append(maps, "-map", fmt.Sprintf("%d:v:0", n))
	}
	args = append(args, maps...)
	if chapIn >= 0 {
		args = append(args, "-map_chapters", itoa(chapIn))
	} else {
		args = append(args, "-map_chapters", "-1")
	}

	args = append(args, "-filter:v:0", vf)
	args = append(args, perStream(vp.args[venc], "v", 0)...)
	if ext == ".mp4" && vp.mp4Tag != "" {
		args = append(args, "-tag:v:0", vp.mp4Tag)
	}
	for i, a := range c.Audio {
		ap := audioPresets[a.Codec]
		aenc, _ := e.pick(ap.encoders)
		layout := "stereo"
		if ap.channels == 6 {
			layout = "5.1"
		}
		args = append(args, fmt.Sprintf("-filter:a:%d", i), "aformat=channel_layouts="+layout+":sample_rates=48000")
		args = append(args, perStream(ap.args[aenc], "a", i)...)
		args = append(args, fmt.Sprintf("-metadata:s:a:%d", i), "language="+a.Lang)
		if a.Title != "" {
			args = append(args, fmt.Sprintf("-metadata:s:a:%d", i), "title="+a.Title)
		}
		disp := "0"
		switch {
		case a.Default:
			disp = "default"
		case a.Commentary:
			disp = "comment"
		}
		args = append(args, fmt.Sprintf("-disposition:a:%d", i), disp)
	}
	for i, s := range c.Subs {
		sp := subPresets[s.Codec]
		args = append(args, fmt.Sprintf("-c:s:%d", i), sp.encoder)
		args = append(args, fmt.Sprintf("-metadata:s:s:%d", i), "language="+s.Lang)
		if s.Title != "" {
			args = append(args, fmt.Sprintf("-metadata:s:s:%d", i), "title="+s.Title)
		}
		var disp []string
		if s.Default {
			disp = append(disp, "default")
		}
		if s.Forced {
			disp = append(disp, "forced")
		}
		if s.SDH {
			disp = append(disp, "hearing_impaired")
		}
		d := "0"
		if len(disp) > 0 {
			d = strings.Join(disp, "+")
		}
		args = append(args, fmt.Sprintf("-disposition:s:%d", i), d)
	}
	switch c.Cover {
	case "attached_pic":
		args = append(args, "-c:v:1", "copy", "-disposition:v:1", "attached_pic")
	case "attachment":
		args = append(args, "-attach", filepath.Join(out, coverRel),
			"-metadata:s:t", "mimetype=image/jpeg", "-metadata:s:t", "filename=cover.jpg")
	}
	keys := make([]string, 0, len(c.Tags))
	for k := range c.Tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "-metadata", k+"="+c.Tags[k])
	}
	if ext == ".mp4" && !c.NoFaststart {
		args = append(args, "-movflags", "+faststart")
	}
	args = append(args, dst)
	if err := e.ffmpegRun(ctx, args...); err != nil {
		return err
	}
	if c.Truncate {
		st, err := os.Stat(dst)
		if err != nil {
			return err
		}
		return os.Truncate(dst, st.Size()*6/10)
	}
	return nil
}
