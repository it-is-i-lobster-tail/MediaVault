package ctl

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

func cmdDownload(c *cmdCtx, args []string) error {
	return sub(c, "download", args, map[string]func(*cmdCtx, []string) error{
		"options": downloadOptions,
		"create":  downloadCreate,
		"list":    downloadList,
		"get":     downloadGet,
		"delete":  downloadDelete,
		"renew":   downloadRenew,
		"fetch":   downloadFetch,
	})
}

func downloadOptions(c *cmdCtx, args []string) error {
	fs := c.flags("download options")
	prof := fs.String("device-profile", defaultProfile, "capabilities to claim: "+strings.Join(profileNames(), "|"))
	file := fs.String("media-file", "", "media file ID (version or part)")
	pos, cl, err := c.start(fs, args, 1, 1)
	if err != nil {
		return err
	}
	caps, ok := capabilities(*prof)
	if !ok {
		return usagef("unknown device profile %q (%s)", *prof, strings.Join(profileNames(), ", "))
	}
	req := apigen.DownloadOptionsRequest{ItemID: pos[0], Capabilities: caps}
	if *file != "" {
		req.MediaFileID = file
	}
	r, err := cl.GetDownloadOptionsWithResponse(c.ctx, req)
	return c.emit(r, err, func() {
		o := r.JSON200
		part := ""
		if o.PartCount > 1 {
			part = fmt.Sprintf("%d of %d", o.PartIndex+1, o.PartCount)
		}
		c.kv("item", o.ItemID, "media file", o.MediaFileID, "duration", dur(&o.DurationMs), "part", part)
		fmt.Fprintln(c.env.Stdout, "\n== Levels")
		var rows [][]string
		for _, l := range o.Levels {
			video := ""
			if v := l.Video; v != nil {
				video = fmt.Sprintf("%s %dx%d %s %s", v.Codec, v.Width, v.Height, v.Hdr, v.Delivery)
			}
			rows = append(rows, []string{string(l.Level), strconv.FormatBool(l.Available), str(l.Reason), video, size(l.EstimatedBytes)})
		}
		c.table([]string{"LEVEL", "AVAILABLE", "REASON", "VIDEO", "ESTIMATE"}, rows)
		if len(o.Audio) > 0 {
			fmt.Fprintln(c.env.Stdout, "\n== Audio")
			rows = nil
			for _, a := range o.Audio {
				var modes []string
				for _, m := range a.Modes {
					modes = append(modes, fmt.Sprintf("%s=%s %s %dch", m.Mode, m.Delivery, m.Codec, m.Channels))
				}
				rows = append(rows, []string{strconv.Itoa(int(a.Stream)), str(a.Language), a.SourceCodec, fmt.Sprintf("%dch", a.Channels), a.Name, strings.Join(modes, ", ")})
			}
			c.table([]string{"STREAM", "LANG", "SOURCE", "CH", "NAME", "MODES"}, rows)
		}
		if len(o.SubtitleTracks) > 0 {
			fmt.Fprintln(c.env.Stdout, "\n== Subtitles")
			rows = nil
			for _, s := range o.SubtitleTracks {
				kind := "text"
				if s.Image != nil && *s.Image {
					kind = "image"
				} else if !s.Deliverable {
					kind = "not-deliverable"
				}
				rows = append(rows, []string{s.Key, str(s.Language), string(s.Format), s.Name, kind})
			}
			c.table([]string{"KEY", "LANG", "FORMAT", "NAME", "KIND"}, rows)
		}
	})
}

// downloadSettingsText summarises the server's download settings.
func downloadSettingsText(d apigen.DownloadSettings) string {
	if !d.Enabled {
		return "off"
	}
	levels := make([]string, len(d.Levels))
	for i, l := range d.Levels {
		levels[i] = string(l)
	}
	return fmt.Sprintf("%s; lossy HDR %t; %d per device", strings.Join(levels, ", "), d.Hdr, d.MaxPerDevice)
}

// size prints a byte estimate.
func size(n *int64) string {
	if n == nil {
		return ""
	}
	return fmt.Sprintf("%.1f MB", float64(*n)/1e6)
}

func downloadCreate(c *cmdCtx, args []string) error {
	fs := c.flags("download create")
	prof := fs.String("device-profile", defaultProfile, "capabilities to claim: "+strings.Join(profileNames(), "|"))
	file := fs.String("media-file", "", "media file ID (version or part)")
	level := fs.String("level", "highest", "highest|high|medium|low")
	mode := fs.String("audio-mode", "", "lossless|surround|stereo (default: the level's)")
	audio := fs.String("audio", "", "comma-separated audio stream indexes to include (default: all)")
	subs := fs.String("subtitles", "", "comma-separated subtitle track keys to include, or none (default: all)")
	rng := fs.String("dynamic-range", "", "source|sdr (default: source)")
	pos, err := parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	req, err := downloadRequest(pos[0], *prof, *file, *level, *mode, *audio, *subs, *rng)
	if err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	r, err := cl.CreateDownloadWithResponse(c.ctx, req)
	return c.emit(r, err, func() { c.download(r.JSON201) })
}

// downloadRequest builds a createDownload body from command-line values.
func downloadRequest(item, profile, file, level, mode, audio, subs, rng string) (apigen.DownloadRequest, error) {
	caps, ok := capabilities(profile)
	if !ok {
		return apigen.DownloadRequest{}, usagef("unknown device profile %q (%s)", profile, strings.Join(profileNames(), ", "))
	}
	req := apigen.DownloadRequest{ItemID: item, Capabilities: caps, Level: apigen.DownloadLevel(level)}
	if !req.Level.Valid() {
		return req, usagef("--level must be highest, high, medium or low")
	}
	if file != "" {
		req.MediaFileID = &file
	}
	if mode != "" || audio != "" {
		req.Audio = &apigen.DownloadAudioRequest{}
	}
	if mode != "" {
		m := apigen.DownloadAudioMode(mode)
		if !m.Valid() {
			return req, usagef("--audio-mode must be lossless, surround or stereo")
		}
		req.Audio.Mode = &m
	}
	if audio != "" {
		var streams []int32
		for f := range strings.SplitSeq(audio, ",") {
			n, err := strconv.ParseInt(strings.TrimSpace(f), 10, 32)
			if err != nil || n < 0 {
				return req, usagef("--audio wants stream indexes, not %q", f)
			}
			streams = append(streams, int32(n))
		}
		req.Audio.Streams = &streams
	}
	switch subs {
	case "":
	case "none":
		req.Subtitles = &[]string{}
	default:
		keys := strings.Split(subs, ",")
		req.Subtitles = &keys
	}
	if rng != "" {
		dr := apigen.DownloadDynamicRange(rng)
		if !dr.Valid() {
			return req, usagef("--dynamic-range must be source or sdr")
		}
		req.DynamicRange = &dr
	}
	return req, nil
}

func (c *cmdCtx) download(d *apigen.Download) {
	segs := ""
	if d.TotalSegments != nil {
		segs = fmt.Sprintf("%s of %d", str(d.EncodedSegments), *d.TotalSegments)
	}
	v := d.Video
	source := ""
	if d.SourceMissing {
		source = "missing: the server's scan did not find the file; requests answer 503 until it is back"
	}
	c.kv("id", d.ID, "item", d.ItemID, "media file", d.MediaFileID, "device", d.DeviceID, "level", string(d.Level),
		"state", string(d.State), "revoked", str(d.RevokedReason), "failure", str(d.FailureCode), "source", source,
		"url", str(d.URL), "created", ms(d.CreatedAt), "expires", ms(d.ExpiresAt), "ended", ms(deref(d.EndedAt)),
		"duration", dur(&d.DurationMs), "segments", segs, "estimate", size(&d.EstimatedBytes),
		"video", fmt.Sprintf("%s %dx%d %s %s", v.Codec, v.Width, v.Height, v.Hdr, v.Delivery),
		"audio mode", string(d.AudioMode), "dynamic range", string(d.DynamicRange))
	if len(d.AudioTracks) > 0 {
		fmt.Fprintln(c.env.Stdout, "\n== Audio")
		var rows [][]string
		for _, a := range d.AudioTracks {
			sel := ""
			if a.Selected {
				sel = "selected"
			}
			rows = append(rows, []string{strconv.Itoa(int(a.Stream)), str(a.Language), string(a.Codec), fmt.Sprintf("%dch", a.Channels), string(a.Delivery), a.Name, sel})
		}
		c.table([]string{"STREAM", "LANG", "CODEC", "CH", "DELIVERY", "NAME", ""}, rows)
	}
	if len(d.SubtitleTracks) > 0 {
		fmt.Fprintln(c.env.Stdout, "\n== Subtitles")
		var rows [][]string
		for _, s := range d.SubtitleTracks {
			rows = append(rows, []string{s.Key, str(s.Language), string(s.Format), s.Name})
		}
		c.table([]string{"KEY", "LANG", "FORMAT", "NAME"}, rows)
	}
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func downloadList(c *cmdCtx, args []string) error {
	fs := c.flags("download list")
	limit := fs.Int("limit", 0, "page size (0: the server's default)")
	cursor := fs.String("cursor", "", "the next_cursor of the previous page")
	_, cl, err := c.start(fs, args, 0, 0)
	if err != nil {
		return err
	}
	p := &apigen.ListDownloadsParams{}
	if *limit < 0 || *limit > 1000 {
		return usagef("--limit must be between 0 and 1000")
	}
	if *limit != 0 {
		p.Limit = ptr(int32(*limit))
	}
	if *cursor != "" {
		p.Cursor = cursor
	}
	r, err := cl.ListDownloadsWithResponse(c.ctx, p)
	return c.emit(r, err, func() {
		var rows [][]string
		for _, d := range r.JSON200.Items {
			rows = append(rows, []string{d.ID, d.ItemID, string(d.Level), string(d.State), str(d.RevokedReason), ms(d.ExpiresAt)})
		}
		c.table([]string{"ID", "ITEM", "LEVEL", "STATE", "REVOKED", "EXPIRES"}, rows)
		if n := str(r.JSON200.NextCursor); n != "" {
			fmt.Fprintln(c.env.Stderr, "more: --cursor "+n)
		}
	})
}

func downloadGet(c *cmdCtx, args []string) error {
	pos, cl, err := c.start(c.flags("download get"), args, 1, 1)
	if err != nil {
		return err
	}
	r, err := cl.GetDownloadWithResponse(c.ctx, pos[0])
	return c.emit(r, err, func() { c.download(r.JSON200) })
}

func downloadDelete(c *cmdCtx, args []string) error {
	pos, cl, err := c.start(c.flags("download delete"), args, 1, 1)
	if err != nil {
		return err
	}
	r, err := cl.DeleteDownloadWithResponse(c.ctx, pos[0])
	if err := check(r, err); err != nil {
		return err
	}
	if c.g.json {
		return c.printValue(map[string]any{"download_id": pos[0], "deleted": true})
	}
	fmt.Fprintln(c.env.Stdout, "Deleted.")
	return nil
}

func downloadRenew(c *cmdCtx, args []string) error {
	pos, cl, err := c.start(c.flags("download renew"), args, 1, 1)
	if err != nil {
		return err
	}
	r, err := cl.RenewDownloadWithResponse(c.ctx, pos[0])
	return c.emit(r, err, func() { c.download(r.JSON200) })
}

// downloadFetch fetches a grant's whole download as a downloader does:
// the multivariant playlist, every media playlist, every init section and
// segment of every rendition, and every subtitle file, checking each, and
// optionally keeps them in a directory. It then reads the multivariant
// playlist again and wants it unchanged: a grant's URLs are stable.
func downloadFetch(c *cmdCtx, args []string) error {
	fs := c.flags("download fetch")
	out := fs.String("out", "", "write the fetched files below this directory")
	noMedia := fs.Bool("no-media-check", false, "do not check that init sections and segments are fMP4 and subtitles WebVTT")
	pos, cl, err := c.start(fs, args, 1, 1)
	if err != nil {
		return err
	}
	r, err := cl.GetDownloadWithResponse(c.ctx, pos[0])
	if err := check(r, err); err != nil {
		return err
	}
	d := r.JSON200
	if d.URL == nil {
		return fmt.Errorf("the download is %s and has no url", d.State)
	}
	if !strings.HasPrefix(*d.URL, dlPrefix+d.ID+"/") {
		return fmt.Errorf("url %q is not below %s%s/", truncateText(redactPlayPath(*d.URL), 60), dlPrefix, d.ID)
	}
	m, u, err := newMediaFetcher(c, c.sess.base, d.URL)
	if err != nil {
		return err
	}
	var root *os.Root
	if *out != "" {
		if err := os.MkdirAll(*out, 0o755); err != nil {
			return err
		}
		if root, err = os.OpenRoot(*out); err != nil {
			return err
		}
		defer root.Close()
	}
	f := &dlFetch{c: c, m: m, root: root, seen: map[string]bool{}, media: !*noMedia}
	if err := f.run(u, d); err != nil {
		return err
	}
	if c.g.json {
		return c.printValue(map[string]any{"download_id": d.ID, "resources": f.resources, "bytes": f.bytes, "renditions": f.rends})
	}
	var rows [][]string
	for _, rd := range f.rends {
		rows = append(rows, []string{rd.Kind, rd.Name, strconv.Itoa(rd.Segments), strconv.FormatInt(rd.Bytes, 10)})
	}
	c.table([]string{"KIND", "NAME", "SEGMENTS", "BYTES"}, rows)
	fmt.Fprintf(c.env.Stdout, "Fetched %d resources, %d bytes.\n", f.resources, f.bytes)
	return nil
}

// dlFetch is one run of `download fetch`.
type dlFetch struct {
	c     *cmdCtx
	m     *mediaFetcher
	root  *os.Root
	seen  map[string]bool
	media bool // check the media's container
	rends []dlRendition

	resources int
	bytes     int64
}

type dlRendition struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Segments int    `json:"segments"`
	Bytes    int64  `json:"bytes"`
}

func (f *dlFetch) run(master string, d *apigen.Download) error {
	m := f.m
	first, err := f.get(master, resPlaylist)
	if err != nil {
		return err
	}
	mp, rends, err := m.walkHLS(master)
	if err != nil {
		return err
	}
	// The video codec each variant's CODECS claims, by playlist URL: an
	// encoded level's HEVC is checked against its init segment.
	claimed := map[string]string{}
	for _, v := range mp.Variants {
		if u, err := m.resolve(master, v.URI); err == nil {
			claimed[u], _, _ = strings.Cut(v.Attrs["CODECS"], ",")
		}
	}
	var timeline *hlsMediaPlaylist
	for _, rd := range rends {
		label := rd.kind + " " + m.short(rd.url)
		if probs := signedHeaderProblems(rd.hdr, resPlaylist); len(probs) > 0 {
			return fmt.Errorf("%s: %s", label, strings.Join(probs, "; "))
		}
		if probs := rd.pl.lint(rd.kind != "subtitles"); len(probs) > 0 {
			return fmt.Errorf("%s: %s", label, strings.Join(probs, "; "))
		}
		if !rd.pl.EndList {
			return fmt.Errorf("%s: no EXT-X-ENDLIST: a download's playlists are complete", label)
		}
		// Walked once already; fetch again to count and keep it.
		if _, err := f.get(rd.url, resPlaylist); err != nil {
			return err
		}
		out := dlRendition{Kind: rd.kind, Name: rd.name}
		if rd.kind != "subtitles" {
			if timeline == nil {
				timeline = rd.pl
			} else if !sameTimeline(timeline, rd.pl) {
				return fmt.Errorf("%s: its segments do not match the other renditions'", label)
			}
			if d.TotalSegments != nil && len(rd.pl.Segments) != int(*d.TotalSegments) {
				return fmt.Errorf("%s: %d segments, the grant says %d", label, len(rd.pl.Segments), *d.TotalSegments)
			}
			mu, err := m.resolve(rd.url, rd.pl.MapURI)
			if err != nil {
				return err
			}
			b, err := f.get(mu, resMedia)
			if err != nil {
				return err
			}
			if f.media && boxType(b) != "ftyp" {
				return fmt.Errorf("%s: init section starts with %q", label, boxType(b))
			}
			if want := claimed[rd.url]; f.media && rd.kind == "video" && strings.HasPrefix(want, "hvc1.") {
				got, err := hvcCCodecs(b)
				if err != nil {
					return fmt.Errorf("%s: %w", label, err)
				}
				if got != want {
					return fmt.Errorf("%s: CODECS says %s, the init segment is %s", label, want, got)
				}
			}
			out.Bytes += int64(len(b))
		}
		for i, s := range rd.pl.Segments {
			su, err := m.resolve(rd.url, s.URI)
			if err != nil {
				return err
			}
			b, err := f.get(su, resMedia)
			if err != nil {
				return err
			}
			if err := f.checkSegment(rd.kind, b); err != nil {
				return fmt.Errorf("%s: segment %d: %w", label, i, err)
			}
			out.Segments++
			out.Bytes += int64(len(b))
		}
		f.rends = append(f.rends, out)
	}
	if timeline == nil {
		return errors.New("the multivariant playlist names no video or audio rendition")
	}
	for _, s := range d.SubtitleTracks {
		for _, p := range []*string{s.URL, s.ImageURL} {
			if p == nil {
				continue
			}
			su, err := m.signedPath(*p)
			if err != nil {
				return err
			}
			if _, err := f.get(su, resMedia); err != nil {
				return err
			}
		}
	}
	// A grant's playlists are the same on every read.
	_, again, err := m.getOK(master, maxPlaylistBody)
	if err != nil {
		return err
	}
	if !bytes.Equal(first, again) {
		return errors.New("the multivariant playlist changed between two reads")
	}
	return nil
}

// checkSegment checks a media segment's container.
func (f *dlFetch) checkSegment(kind string, b []byte) error {
	switch {
	case !f.media:
	case kind == "subtitles":
		if !isWebVTT(b) {
			return errors.New("not WebVTT")
		}
	default:
		if bt := boxType(b); bt != "moof" && bt != "styp" && bt != "sidx" {
			return fmt.Errorf("starts with %q", bt)
		}
	}
	return nil
}

// get fetches one signed resource once, checks its headers and keeps it.
func (f *dlFetch) get(u string, kind int) ([]byte, error) {
	resp, b, err := f.m.getOK(u, maxMediaBody)
	if err != nil {
		return nil, err
	}
	if probs := signedHeaderProblems(resp.Header, kind); len(probs) > 0 {
		return nil, fmt.Errorf("%s: %s", f.m.short(u), strings.Join(probs, "; "))
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", f.m.short(u), resp.StatusCode)
	}
	if f.seen[u] {
		return b, nil
	}
	f.seen[u] = true
	f.resources++
	f.bytes += int64(len(b))
	if f.root != nil {
		// The resource path is below the signed prefix and free of dot
		// segments (resolve and signedPath refuse them), and os.Root keeps
		// the write inside the directory whatever it holds.
		name := f.m.short(u)
		if dir := path.Dir(name); dir != "." {
			if err := f.root.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
		}
		if err := f.root.WriteFile(name, b, 0o644); err != nil {
			return nil, err
		}
	}
	return b, nil
}
