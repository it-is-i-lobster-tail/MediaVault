package ctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

func cmdPlay(c *cmdCtx, args []string) error {
	if len(args) > 0 && args[0] == "fetch" {
		return cmdPlayFetch(c, args[1:])
	}
	fs := c.flags("play")
	prof := fs.String("device-profile", defaultProfile, "capabilities to claim: "+strings.Join(profileNames(), "|"))
	prefer := fs.String("prefer", "auto", "auto|direct|hls")
	audio := fs.Int("audio", -1, "audio stream index to select")
	file := fs.String("media-file", "", "media file ID (version or part) to play")
	start := fs.String("start", "", "start position (milliseconds or a duration such as 1m30s)")
	maxRate := fs.Int64("max-video-bit-rate", 0, "lower the profile's video bit rate cap (bits per second; 0: the profile's)")
	maxHeight := fs.Int("max-height", 0, "lower the profile's largest video height (0: the profile's)")
	pos, err := parse(fs, args, 1, 1)
	if err != nil {
		return err
	}
	req, err := playRequest(pos[0], *prof, *prefer, *audio, *file, *start)
	if err != nil {
		return err
	}
	if err := limitCapabilities(&req.Capabilities, *maxRate, *maxHeight); err != nil {
		return err
	}
	cl, err := c.client()
	if err != nil {
		return err
	}
	r, err := cl.CreatePlaySessionWithResponse(c.ctx, nil, req)
	if err := check(r, err); err != nil {
		return err
	}
	if r, err = replaceGoneGPU(c, cl, req, r, func(s string) { fmt.Fprintln(c.env.Stderr, "mediavaultctl: "+s) }); err != nil {
		return err
	}
	if err := c.emit(r, nil, func() { c.playSession(r.JSON201) }); err != nil {
		return err
	}
	// A preference other than auto is a demand: the server must meet it
	// or refuse (422), never answer with the other mode.
	if p := *req.Prefer; p != apigen.PlaybackPreferenceAuto && string(r.JSON201.Mode) != string(p) {
		return fmt.Errorf("asked for %s, the server answered with mode %s", p, r.JSON201.Mode)
	}
	return nil
}

// playRequest builds a createPlaySession body from command-line values.
func playRequest(item, profile, prefer string, audio int, file, start string) (apigen.PlaySessionRequest, error) {
	caps, ok := capabilities(profile)
	if !ok {
		return apigen.PlaySessionRequest{}, usagef("unknown device profile %q (%s)", profile, strings.Join(profileNames(), ", "))
	}
	p := apigen.PlaybackPreference(prefer)
	if !p.Valid() {
		return apigen.PlaySessionRequest{}, usagef("--prefer must be auto, direct or hls")
	}
	req := apigen.PlaySessionRequest{ItemID: item, Capabilities: caps, Prefer: &p}
	if audio >= 0 {
		req.AudioStream = ptr(int32(audio))
	}
	if file != "" {
		req.MediaFileID = &file
	}
	if start != "" {
		ms, err := parsePosition(start)
		if err != nil {
			return req, err
		}
		req.StartPositionMs = &ms
	}
	return req, nil
}

// limitCapabilities lowers a profile's video bit rate cap and largest
// height; zero leaves a limit as the profile has it. A limit can only be
// lowered: the profile describes what the device can play at all.
func limitCapabilities(c *apigen.Capabilities, maxRate int64, maxHeight int) error {
	if maxRate < 0 || maxHeight < 0 {
		return usagef("--max-video-bit-rate and --max-height must not be negative")
	}
	if maxRate > 0 && (c.MaxVideoBitRate == nil || *c.MaxVideoBitRate <= 0 || maxRate < *c.MaxVideoBitRate) {
		c.MaxVideoBitRate = &maxRate
	}
	// 0 in a profile, as in the API, is no limit: any height lowers it.
	if h := int32(min(maxHeight, 1<<30)); h > 0 && (c.MaxHeight <= 0 || h < c.MaxHeight) {
		c.MaxHeight = h
	}
	return nil
}

// parsePosition reads milliseconds ("90000") or a Go duration ("1m30s").
func parsePosition(s string) (int64, error) {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n < 0 {
			return 0, usagef("position %q is negative", s)
		}
		return n, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, usagef("position %q is neither milliseconds nor a duration such as 1m30s", s)
	}
	return d.Milliseconds(), nil
}

func (c *cmdCtx) playSession(p *apigen.PlaySession) {
	v := p.Video
	video := fmt.Sprintf("%s %dx%d %s", v.Codec, v.Width, v.Height, v.Hdr)
	if v.FrameRate != nil {
		video += fmt.Sprintf(" %.3gfps", *v.FrameRate)
	}
	expires := ""
	if p.ExpiresAt != nil {
		expires = ms(*p.ExpiresAt)
	}
	part := ""
	if p.PartCount > 1 {
		part = fmt.Sprintf("%d of %d (starts at %dms)", p.PartIndex+1, p.PartCount, p.PartOffsetMs)
	}
	source, encoder := "", ""
	if v.Delivery == apigen.VideoDeliveryTranscode {
		source = fmt.Sprintf("%s %dx%d", v.SourceCodec, v.SourceWidth, v.SourceHeight)
	}
	if v.Encoder != nil {
		encoder = string(*v.Encoder)
	}
	c.kv("id", p.ID, "item", p.ItemID, "media file", p.MediaFileID, "device", p.DeviceID, "mode", string(p.Mode),
		"state", string(p.State), "url", str(p.URL), "expires", expires, "duration", dur(&p.DurationMs),
		"resume at", fmt.Sprintf("%dms", p.ResumePositionMs), "part", part, "next part", str(p.NextMediaFileID),
		"video", video, "video delivery", string(v.Delivery), "video encoder", encoder, "transcoded from", source, "next item", str(p.NextItemID))
	if len(v.Variants) > 0 {
		fmt.Fprintln(c.env.Stdout, "\n== Variants")
		var rows [][]string
		for _, r := range v.Variants {
			fps := ""
			if r.FrameRate > 0 {
				fps = fmt.Sprintf("%.3g", r.FrameRate)
			}
			rows = append(rows, []string{r.Name, fmt.Sprintf("%dx%d", r.Width, r.Height), fmt.Sprintf("%d", r.BitRate), fmt.Sprintf("%d", r.MaxBitRate), fps, r.Codecs})
		}
		c.table([]string{"NAME", "SIZE", "BIT RATE", "PEAK", "FPS", "CODECS"}, rows)
	}
	if len(p.AudioTracks) > 0 {
		fmt.Fprintln(c.env.Stdout, "\n== Audio")
		var rows [][]string
		for _, a := range p.AudioTracks {
			sel := ""
			if a.Selected {
				sel = "selected"
			}
			rows = append(rows, []string{strconv.Itoa(int(a.Stream)), str(a.Language), string(a.Codec), fmt.Sprintf("%dch", a.Channels), string(a.Delivery), a.Name, sel})
		}
		c.table([]string{"STREAM", "LANG", "CODEC", "CH", "DELIVERY", "NAME", ""}, rows)
	}
	if len(p.SubtitleTracks) > 0 {
		fmt.Fprintln(c.env.Stdout, "\n== Subtitles")
		var rows [][]string
		for _, s := range p.SubtitleTracks {
			var flags []string
			for _, f := range []struct {
				on   bool
				name string
			}{{s.Default, "default"}, {s.Forced, "forced"}, {s.SDH, "sdh"}, {s.External, "external"}, {!s.Deliverable, "not-deliverable"}} {
				if f.on {
					flags = append(flags, f.name)
				}
			}
			rows = append(rows, []string{s.Key, str(s.Language), string(s.Format), s.Name, strings.Join(flags, ",")})
		}
		c.table([]string{"KEY", "LANG", "FORMAT", "NAME", "FLAGS"}, rows)
	}
}

// cmdPlayFetch downloads the start of a play session's media to show that
// its signed URLs work: a byte range in direct mode, or the playlists, init
// segments and first segments of every rendition in HLS mode.
func cmdPlayFetch(c *cmdCtx, args []string) error {
	fs := c.flags("play fetch")
	nBytes := fs.Int64("bytes", 64<<10, "bytes to request from a direct-play file")
	nSeg := fs.Int("segments", 2, "segments to fetch per HLS rendition")
	pos, cl, err := c.start(fs, args, 1, 1)
	if err != nil {
		return err
	}
	if *nBytes < 1 || *nSeg < 0 {
		return usagef("--bytes must be positive and --segments not negative")
	}
	r, err := cl.GetPlaySessionWithResponse(c.ctx, pos[0])
	if err := check(r, err); err != nil {
		return err
	}
	ps := r.JSON200
	m, u, err := newMediaFetcher(c, c.sess.base, ps.URL)
	if err != nil {
		return err
	}
	type fetched struct {
		Resource string `json:"resource"`
		Status   int    `json:"status"`
		Bytes    int    `json:"bytes"`
		Type     string `json:"content_type,omitempty"`
		Range    string `json:"content_range,omitempty"`
	}
	var out []fetched
	note := func(u string, resp *http.Response, b []byte) {
		out = append(out, fetched{Resource: m.short(u), Status: resp.StatusCode, Bytes: len(b), Type: resp.Header.Get("Content-Type"), Range: resp.Header.Get("Content-Range")})
	}
	var failure error
	switch ps.Mode {
	case apigen.PlaybackModeDirect:
		resp, b, err := m.get("GET", u, map[string]string{"Range": fmt.Sprintf("bytes=0-%d", *nBytes-1)}, *nBytes)
		if err != nil {
			return err
		}
		note(u, resp, b)
		if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
			failure = fmt.Errorf("file: HTTP %d", resp.StatusCode)
		}
	default:
		_, rends, err := m.walkHLS(u)
		if err != nil {
			return err
		}
		out = append(out, fetched{Resource: m.short(u), Status: 200})
		for _, rd := range rends {
			out = append(out, fetched{Resource: m.short(rd.url), Status: 200})
			var refs []string
			if rd.pl.MapURI != "" {
				refs = append(refs, rd.pl.MapURI)
			}
			for i := 0; i < len(rd.pl.Segments) && i < *nSeg; i++ {
				refs = append(refs, rd.pl.Segments[i].URI)
			}
			for _, ref := range refs {
				su, err := m.resolve(rd.url, ref)
				if err != nil {
					return err
				}
				resp, b, err := m.getOK(su, maxMediaBody)
				if resp != nil {
					note(su, resp, b)
				}
				if err != nil && failure == nil {
					failure = err
				}
			}
		}
	}
	for _, s := range ps.SubtitleTracks {
		if s.URL == nil {
			continue
		}
		su, err := m.signedPath(*s.URL)
		if err != nil {
			return err
		}
		resp, b, err := m.getOK(su, maxMediaBody)
		if resp != nil {
			note(su, resp, b)
		}
		if err != nil && failure == nil {
			failure = err
		}
	}
	if c.g.json {
		if err := c.printValue(map[string]any{"play_session_id": ps.ID, "mode": ps.Mode, "fetched": out}); err != nil {
			return err
		}
	} else {
		var rows [][]string
		for _, f := range out {
			rows = append(rows, []string{f.Resource, strconv.Itoa(f.Status), strconv.Itoa(f.Bytes), f.Type, f.Range})
		}
		c.table([]string{"RESOURCE", "STATUS", "BYTES", "TYPE", "RANGE"}, rows)
	}
	return failure
}

func cmdProgress(c *cmdCtx, args []string) error {
	fs := c.flags("progress")
	paused := fs.Bool("paused", false, "report the player as paused")
	item := fs.Bool("item", false, "the ID is an item: set its resume position without a play session")
	when := fs.Int64("at", -1, "with --item: when the position was reached (unix ms), for progress made offline")
	pos, cl, err := c.start(fs, args, 2, 2)
	if err != nil {
		return err
	}
	at, err := parsePosition(pos[1])
	if err != nil {
		return err
	}
	if *item {
		if *paused {
			return usagef("--paused applies to play sessions only")
		}
		body := apigen.SetProgressRequest{PositionMs: at}
		if *when >= 0 {
			body.At = when
		}
		r, err := cl.SetItemProgressWithResponse(c.ctx, pos[0], body)
		return c.emit(r, err, func() {
			u := r.JSON200
			c.kv("played", fmt.Sprint(u.Played), "play count", fmt.Sprint(u.PlayCount), "position", fmt.Sprintf("%dms", u.PositionMs))
		})
	}
	if *when >= 0 {
		return usagef("--at applies to --item only")
	}
	state := apigen.ProgressStatePlaying
	if *paused {
		state = apigen.ProgressStatePaused
	}
	r, err := cl.ReportProgressWithResponse(c.ctx, pos[0], apigen.ProgressReport{PositionMs: at, State: state})
	if err := check(r, err); err != nil {
		return err
	}
	if c.g.json {
		return c.printValue(map[string]any{"play_session_id": pos[0], "position_ms": at, "state": state})
	}
	fmt.Fprintf(c.env.Stdout, "Reported %dms (%s).\n", at, state)
	return nil
}

func cmdStop(c *cmdCtx, args []string) error {
	fs := c.flags("stop")
	at := fs.String("position", "", "final position (milliseconds or a duration)")
	pos, cl, err := c.start(fs, args, 1, 1)
	if err != nil {
		return err
	}
	var r *apigen.StopPlaySessionResponse
	if *at != "" {
		p, err := parsePosition(*at)
		if err != nil {
			return err
		}
		r, err = cl.StopPlaySessionWithResponse(c.ctx, pos[0], apigen.StopPlaybackRequest{PositionMs: &p})
		if err := check(r, err); err != nil {
			return err
		}
	} else {
		// No body at all: the server keeps the last reported position.
		r, err = cl.StopPlaySessionWithBodyWithResponse(c.ctx, pos[0], "application/json", nil)
		if err := check(r, err); err != nil {
			return err
		}
	}
	if c.g.json {
		return c.printValue(map[string]any{"play_session_id": pos[0], "stopped": true})
	}
	fmt.Fprintln(c.env.Stdout, "Stopped.")
	return nil
}

// eventStream is an open GET /events.
type eventStream struct {
	resp *http.Response
	stop func() bool // detaches the close-on-cancel hook
	*sseReader
}

func (e *eventStream) Close() {
	e.stop()
	e.resp.Body.Close()
}

// openEvents opens the signed-in profile's event stream. It uses a copy of
// the HTTP client without its overall timeout: a stream is long-lived and
// is bounded by ctx instead.
func (c *cmdCtx) openEvents(ctx context.Context) (*eventStream, error) {
	s, err := c.session()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, "GET", s.base+"/api/v1/events", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	hc := *c.env.HTTPClient
	hc.Timeout = 0
	resp, err := s.doWith(&hc, req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return nil, problemFrom(resp.StatusCode, b)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		resp.Body.Close()
		return nil, fmt.Errorf("events: Content-Type %q, want text/event-stream", ct)
	}
	// When ctx ends, the read in progress ends too: closing the body
	// unblocks it, and ctxReader stops a body that always has data ready.
	stop := context.AfterFunc(ctx, func() { resp.Body.Close() })
	return &eventStream{resp: resp, stop: stop, sseReader: newSSEReader(ctxReader{ctx: ctx, r: resp.Body})}, nil
}

func cmdEvents(c *cmdCtx, args []string) error {
	fs := c.flags("events")
	count := fs.Int("count", 0, "stop after this many events (0: no limit)")
	timeout := fs.Duration("timeout", 0, "stop after this long (0: no limit)")
	if _, err := parse(fs, args, 0, 0); err != nil {
		return err
	}
	if *count < 0 || *timeout < 0 {
		return usagef("--count and --timeout must not be negative")
	}
	ctx := c.ctx
	if *timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
	}
	st, err := c.openEvents(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	n := 0
	for *count == 0 || n < *count {
		ev, err := st.Next()
		if err != nil {
			switch {
			case ctx.Err() != nil && *count == 0:
				return nil // --timeout without --count: a normal end
			case ctx.Err() != nil:
				return fmt.Errorf("events: %d of %d events before the timeout", n, *count)
			case errors.Is(err, io.EOF) && *count == 0:
				return nil
			case errors.Is(err, io.EOF):
				return fmt.Errorf("events: the server closed the stream after %d of %d events", n, *count)
			}
			return err
		}
		n++
		if c.g.json {
			data := json.RawMessage(ev.Data)
			if !json.Valid(data) {
				b, _ := json.Marshal(string(ev.Data))
				data = b
			}
			if err := c.printValue(map[string]any{"id": ev.ID, "event": ev.Type, "data": data}); err != nil {
				return err
			}
		} else {
			fmt.Fprintf(c.env.Stdout, "%s %s %s\n", ev.ID, ev.Type, ev.Data)
		}
	}
	return nil
}
