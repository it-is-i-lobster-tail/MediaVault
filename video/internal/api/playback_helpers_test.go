package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// directContent is the body of The Matrix's "" version on disk.
const directContent = "0123456789abcdefghijklmnopqrstuvwxyz"

// capsJSON are capabilities that play the "" version directly and the
// "4K" version through HLS.
func capsJSON() map[string]any {
	return map[string]any{
		"video_codecs": []string{"h264", "hevc"}, "hdr": []string{"sdr", "hdr10"}, "max_width": 3840, "max_height": 2160,
		"audio_codecs": []string{"aac", "ac3", "eac3"}, "max_audio_channels": 6,
	}
}

// makePlayable gives The Matrix real probes and files: the "" version an
// mp4 (h264 + aac, a mov_text subtitle) that plays directly, the "4K"
// version an mkv (hevc + ac3 5.1, a subrip and a PGS subtitle) that plays
// through HLS. The external .srt is written too.
func (e *env) makePlayable() {
	e.t.Helper()
	ctx := context.Background()
	probes := map[string]worker.ProbeResult{
		e.f.MatrixFileIDs[0]: {
			Container: "mp4", DurationMS: 600_000,
			Video: []worker.VideoStream{{Index: 0, Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
				FrameRate: 24, BitDepth: 8, HDR: "sdr", CodecTag: "avc1", BitRate: 5_000_000, Default: true}},
			Audio:     []worker.AudioStream{{Index: 1, Codec: "aac", Profile: "LC", Channels: 2, BitRate: 160_000, Language: "en", Default: true}},
			Subtitles: []worker.SubtitleStream{{Index: 2, Codec: "mov_text", Text: true, Language: "en"}},
		},
		e.f.MatrixFileIDs[1]: {
			Container: "mkv", DurationMS: 600_000,
			Video: []worker.VideoStream{{Index: 0, Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
				FrameRate: 24, BitDepth: 10, HDR: "hdr10", CodecTag: "hev1", BitRate: 18_000_000, Default: true}},
			Audio: []worker.AudioStream{{Index: 1, Codec: "ac3", Channels: 6, BitRate: 640_000, Language: "en", Default: true}},
			Subtitles: []worker.SubtitleStream{
				{Index: 3, Codec: "subrip", Text: true, Language: "en"},
				{Index: 4, Codec: "hdmv_pgs_subtitle", Language: "en"},
			},
		},
	}
	for id, p := range probes {
		b, err := json.Marshal(p)
		if err != nil {
			e.t.Fatal(err)
		}
		d := p.DurationMS
		if err := e.f.Store.Write(ctx, func(w *library.Writer) error {
			return w.SetProbeResult(ctx, id, library.ProbeData{Container: p.Container, DurationMs: &d, Probe: b})
		}); err != nil {
			e.t.Fatal(err)
		}
	}
	for rel, content := range map[string]string{
		"The Matrix (1999)/The Matrix (1999).mkv":      directContent,
		"The Matrix (1999)/The Matrix (1999) - 4K.mkv": "4k bytes",
		"The Matrix (1999)/The Matrix (1999).en.srt":   "1\n00:00:01,000 --> 00:00:02,000\nhi\n",
	} {
		p := filepath.Join(e.films, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			e.t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			e.t.Fatal(err)
		}
	}
}

// playSession is the subset of PlaySession the tests read.
type playSession struct {
	ID           string `json:"id"`
	Mode         string `json:"mode"`
	State        string `json:"state"`
	DeviceID     string `json:"device_id"`
	PositionMs   int64  `json:"position_ms"`
	CreatedAt    int64  `json:"created_at"`
	EndedAt      *int64 `json:"ended_at"`
	URL          string `json:"url"`
	ExpiresAt    int64  `json:"expires_at"`
	PartIndex    int    `json:"part_index"`
	PartCount    int    `json:"part_count"`
	PartOffsetMs int64  `json:"part_offset_ms"`
	Video        struct {
		Codec    string `json:"codec"`
		Delivery string `json:"delivery"`
	} `json:"video"`
	SubtitleTracks []struct {
		Key           string  `json:"key"`
		Deliverable   bool    `json:"deliverable"`
		URL           string  `json:"url"`
		Image         *bool   `json:"image"`
		ImageURL      *string `json:"image_url"`
		ImageIndexURL *string `json:"image_index_url"`
	} `json:"subtitle_tracks"`
}

func (e *env) startPlay(tok string, body map[string]any) playSession {
	e.t.Helper()
	if body["capabilities"] == nil {
		body["capabilities"] = capsJSON()
	}
	if body["item_id"] == nil {
		body["item_id"] = e.f.MatrixID
	}
	var ps playSession
	e.mustJSON(e.do("POST", "/api/v1/playback/sessions", tok, body), http.StatusCreated, &ps)
	return ps
}

// sseEvent is one parsed server-sent event.
type sseEvent struct {
	id, typ, data string
}

// sseStream reads an open event stream.
type sseStream struct {
	resp   *http.Response
	events chan sseEvent
	cancel context.CancelFunc
}

// openEvents opens GET /events with tok and parses events in the
// background until the stream ends.
func (e *env) openEvents(tok string) *sseStream {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, "GET", e.ts.URL+"/api/v1/events", nil)
	if err != nil {
		cancel()
		e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		e.t.Fatal(err)
	}
	s := &sseStream{resp: resp, events: make(chan sseEvent, 64), cancel: cancel}
	e.t.Cleanup(s.close)
	if resp.StatusCode != http.StatusOK {
		return s
	}
	go func() {
		defer close(s.events)
		sc := bufio.NewScanner(resp.Body)
		var ev sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if ev.typ != "" {
					s.events <- ev
				}
				ev = sseEvent{}
			case strings.HasPrefix(line, "id: "):
				ev.id = line[4:]
			case strings.HasPrefix(line, "event: "):
				ev.typ = line[7:]
			case strings.HasPrefix(line, "data: "):
				ev.data = line[6:]
			}
		}
	}()
	return s
}

func (s *sseStream) close() {
	s.cancel()
	s.resp.Body.Close()
}

// next returns the next event of type typ, skipping others; ok is false if
// the stream ended or nothing came in time.
func (s *sseStream) next(t *testing.T, typ string) (sseEvent, bool) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, open := <-s.events:
			if !open {
				return sseEvent{}, false
			}
			if ev.typ == typ {
				return ev, true
			}
		case <-timeout:
			return sseEvent{}, false
		}
	}
}

// ended reports whether the stream closes within a few seconds.
func (s *sseStream) ended() bool {
	timeout := time.After(5 * time.Second)
	for {
		select {
		case _, open := <-s.events:
			if !open {
				return true
			}
		case <-timeout:
			return false
		}
	}
}
