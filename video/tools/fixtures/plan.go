package main

import (
	"context"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/tools/fixtures/manifest"
)

// job is one file the generator writes.
type job struct {
	rel      string
	kind     string // video, image, text
	phase    int    // 0: images and text (inputs), 1: video encodes
	desc     string
	optional bool     // failure becomes "skipped" instead of an error
	deps     []string // rel paths that must exist first (covers)
	check    func(e *env) string
	run      func(ctx context.Context, e *env, out, dst string) error
	// allowEmpty: an existing 0-byte file counts as present.
	allowEmpty bool
}

// plan is the full declarative result: jobs plus the manifest skeleton.
type plan struct {
	jobs   []*job
	byRel  map[string]*job
	files  map[string]manifest.MediaFile
	images map[string]manifest.Image
	m      manifest.Manifest
	notes  map[string]bool
}

func newPlan() *plan {
	return &plan{byRel: map[string]*job{}, files: map[string]manifest.MediaFile{}, images: map[string]manifest.Image{}, notes: map[string]bool{}}
}

func (p *plan) add(j *job) {
	if _, dup := p.byRel[j.rel]; dup {
		panic("fixtures: duplicate path in specs: " + j.rel)
	}
	p.byRel[j.rel] = j
	p.jobs = append(p.jobs, j)
}

func (p *plan) addClip(rel string, c clip, optional bool) {
	c = c.norm()
	p.files[rel] = c.facts(rel)
	j := &job{rel: rel, kind: "video", phase: 1, optional: optional,
		desc:  fmt.Sprintf("%s %dx%d %gs", c.Video, c.W, c.H, c.Dur),
		check: c.unmakable,
		run: func(ctx context.Context, e *env, out, dst string) error {
			return e.encodeClip(ctx, out, rel, c, dst)
		}}
	if c.Cover == "attached_pic" || c.Cover == "attachment" {
		j.deps = []string{coverRel}
	}
	p.add(j)
}

var imageEncoders = map[string]string{".jpg": "mjpeg", ".png": "png", ".webp": "libwebp"}

func (p *plan) addImage(rel string, w, h int) {
	ext := strings.ToLower(path.Ext(rel))
	p.images[rel] = manifest.Image{Path: rel, Format: strings.TrimPrefix(ext, "."), Width: w, Height: h}
	p.add(&job{rel: rel, kind: "image", phase: 0, desc: fmt.Sprintf("%dx%d", w, h),
		check: func(e *env) string {
			if enc := imageEncoders[ext]; !e.encoders[enc] {
				return "no encoder available (need " + enc + ")"
			}
			return ""
		},
		run: func(ctx context.Context, e *env, out, dst string) error {
			src, vf := e.videoSource(rel, w, h)
			args := []string{"-f", "lavfi", "-i", src, "-vf", vf, "-frames:v", "1", "-update", "1"}
			switch ext {
			case ".jpg":
				args = append(args, "-q:v", "12")
			case ".webp":
				args = append(args, "-c:v", "libwebp", "-quality", "40")
			}
			return e.ffmpegRun(ctx, append(args, dst)...)
		}})
}

func (p *plan) addText(rel string, b []byte) {
	p.add(&job{rel: rel, kind: "text", phase: 0, desc: fmt.Sprintf("%d bytes", len(b)), allowEmpty: true,
		check: func(*env) string { return "" },
		run: func(_ context.Context, _ *env, _, dst string) error {
			return os.WriteFile(dst, b, 0o644)
		}})
}

func (p *plan) note(list *[]manifest.Note, n manifest.Note) {
	key := fmt.Sprintf("%p|%s", list, n.Path)
	if p.notes[key] {
		return
	}
	p.notes[key] = true
	*list = append(*list, n)
}

func (p *plan) addImages(dir string, imgs []imgSpec) []manifest.Artwork {
	var out []manifest.Artwork
	for _, im := range imgs {
		rel := path.Join(dir, im.Name)
		p.addImage(rel, im.W, im.H)
		out = append(out, manifest.Artwork{Path: rel, Kind: im.Kind})
	}
	return out
}

func (p *plan) version(dir string, v verSpec) manifest.Version {
	mv := manifest.Version{Label: v.Label, Edition: v.Edition}
	for _, f := range v.Files {
		rel := path.Join(dir, f.Rel)
		p.addClip(rel, f.Clip, false)
		mv.Paths = append(mv.Paths, rel)
	}
	return mv
}

func stem(rel string) string { return strings.TrimSuffix(rel, path.Ext(rel)) }

func subFormat(rel string) string { return strings.TrimPrefix(path.Ext(rel), ".") }

func (p *plan) movie(ms movieSpec) manifest.Movie {
	dir := path.Join(moviesRoot, ms.Dir)
	mv := manifest.Movie{Title: ms.Title, OriginalTitle: ms.Orig, Year: ms.Year, IDs: ms.IDs}
	if ms.Dir != "" {
		mv.Dir = dir
	}
	for _, v := range ms.Versions {
		mv.Versions = append(mv.Versions, p.version(dir, v))
	}
	base := stem(mv.Versions[0].Paths[0])
	for _, s := range ms.Subs {
		rel := base + s.Suffix
		p.addText(rel, subtitleBytes(subFormat(rel), s.Lang))
		mv.Subtitles = append(mv.Subtitles, manifest.ExternalSub{Path: rel, Language: s.Lang, Forced: s.Forced, SDH: s.SDH, Format: subFormat(rel)})
	}
	mv.Artwork = p.addImages(dir, ms.Images)
	for _, x := range ms.Extras {
		rel := path.Join(dir, x.Rel)
		p.addClip(rel, x.Clip, false)
		mv.Extras = append(mv.Extras, manifest.Extra{Path: rel, Kind: x.Kind, Title: x.Title})
	}
	if ms.NFO != "" {
		rel := path.Join(dir, ms.NFO)
		mv.NFO = rel
		if ms.NFOData != nil {
			mv.NFOKind, mv.NFOData = "full", ms.NFOData
			orig := ms.Orig
			if orig == "" {
				orig = ms.Title
			}
			p.addText(rel, movieNFO(ms.Title, orig, ms.Year, ms.IDs, ms.NFOData))
		} else {
			mv.NFOKind = "url"
			p.addText(rel, []byte(ms.NFOURL+"\n"))
		}
	}
	return mv
}

func (p *plan) show(ss showSpec) manifest.Series {
	dir := path.Join(showsRoot, ss.Dir)
	s := manifest.Series{Title: ss.Title, Year: ss.Year, Dir: dir, IDs: ss.IDs, Numbering: ss.Numbering}
	if ss.NFOData != nil {
		s.NFO = path.Join(dir, "tvshow.nfo")
		s.NFOData = ss.NFOData
		p.addText(s.NFO, showNFO(ss.Title, ss.Year, ss.IDs, ss.NFOData))
	}
	s.Artwork = p.addImages(dir, ss.Images)
	for _, se := range ss.Seasons {
		s.Seasons = append(s.Seasons, manifest.Season{Number: se.Number, Dir: path.Join(dir, se.Dir), Artwork: p.addImages(dir, se.Images)})
	}
	for _, es := range ss.Episodes {
		ep := manifest.Episode{Season: es.Season, Numbers: es.Numbers, Absolute: es.Absolute, Title: es.Title, Titles: es.Titles, AirDate: es.AirDate}
		for _, v := range es.Versions {
			ep.Versions = append(ep.Versions, p.version(dir, v))
		}
		first := stem(ep.Versions[0].Paths[0])
		if es.NFO {
			titles := es.Titles
			if len(titles) == 0 {
				titles = []string{es.Title}
			}
			ep.NFO = first + ".nfo"
			p.addText(ep.NFO, episodeNFO(es.Season, es.Numbers, titles, es.AirDate))
		}
		if es.Thumb {
			ep.Thumb = first + "-thumb.jpg"
			p.addImage(ep.Thumb, 640, 360)
		}
		s.Episodes = append(s.Episodes, ep)
	}
	return s
}

func (p *plan) channel(cs channelSpec) manifest.Channel {
	dir := path.Join(youtubeRoot, cs.Dir)
	ch := manifest.Channel{Name: cs.Name, ChannelID: cs.ID, Dir: dir}
	idTag := ""
	if cs.ID != "" {
		idTag = " [" + cs.ID + "]"
	}
	if cs.ChannelInfo {
		ch.InfoJSON = path.Join(dir, cs.Name+idTag+".info.json")
		p.addText(ch.InfoJSON, ytChannelInfo(cs))
	}
	ch.Artwork = p.addImages(dir, cs.Images)
	for _, vs := range cs.Videos {
		vdir := path.Join(dir, vs.Subdir)
		date := vs.Date[:4] + "-" + vs.Date[4:6] + "-" + vs.Date[6:]
		base := path.Join(vdir, fmt.Sprintf("%s - %s [%s]", vs.Date, vs.Title, vs.ID))
		v := manifest.Video{Title: vs.Title, UploadDate: date, VideoID: vs.ID, Path: base + ".mkv"}
		p.addClip(v.Path, clip{Dur: vs.Dur, Audio: []aud{{Codec: "opus"}}}, false)
		if vs.Info {
			v.InfoJSON = base + ".info.json"
			p.addText(v.InfoJSON, ytVideoInfo(cs, vs))
		}
		if vs.Thumb != "" {
			v.Thumb = base + "." + vs.Thumb
			p.addImage(v.Thumb, 640, 360)
		}
		if vs.VTT {
			rel := base + ".en.vtt"
			p.addText(rel, subtitleBytes("vtt", "en"))
			v.Subtitles = append(v.Subtitles, manifest.ExternalSub{Path: rel, Language: "en", Format: "vtt"})
		}
		ch.Videos = append(ch.Videos, v)
	}
	return ch
}

func (p *plan) junk(root string, items []extraFile) {
	for _, x := range items {
		rel := path.Join(root, x.Rel)
		if x.Clip != nil {
			p.addClip(rel, *x.Clip, false)
			delete(p.files, rel) // junk is not a described media file
		} else {
			p.addText(rel, x.Bytes)
		}
		if x.Ignore != "" {
			ip := rel
			if x.IgnorePath != "" {
				ip = path.Join(root, x.IgnorePath)
			}
			p.note(&p.m.Ignored, manifest.Note{Path: ip, Why: x.Ignore})
		}
		if x.Problem != "" {
			p.note(&p.m.Problems, manifest.Note{Path: rel, Code: x.Problem, Why: x.Why})
		}
	}
}

// buildPlan turns the spec tables into jobs and the manifest skeleton.
func buildPlan() *plan {
	p := newPlan()
	movies := manifest.Library{Name: moviesRoot, Kind: manifest.KindMovies, Path: moviesRoot}
	for _, ms := range movieSpecs {
		movies.Movies = append(movies.Movies, p.movie(ms))
	}
	p.junk(moviesRoot, movieJunk)

	shows := manifest.Library{Name: showsRoot, Kind: manifest.KindShows, Path: showsRoot}
	for _, ss := range showSpecs {
		shows.Series = append(shows.Series, p.show(ss))
	}
	p.junk(showsRoot, showJunk)

	yt := manifest.Library{Name: youtubeRoot, Kind: manifest.KindYouTube, Path: youtubeRoot}
	for _, cs := range channelSpecs {
		yt.Channels = append(yt.Channels, p.channel(cs))
	}

	p.addImage(coverRel, 600, 900)
	for _, cs := range codecSpecs {
		p.addClip(path.Join("codecs", cs.Rel), cs.Clip, true)
	}

	p.m.Libraries = []manifest.Library{movies, shows, yt}
	sort.SliceStable(p.jobs, func(i, j int) bool { return p.jobs[i].rel < p.jobs[j].rel })
	return p
}
