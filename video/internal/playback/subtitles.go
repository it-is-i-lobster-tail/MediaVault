package playback

import (
	"fmt"
	"slices"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// SubtitlePlan is one subtitle track of a play session.
type SubtitlePlan struct {
	// Key names the track in URLs: "e<stream index>" for an embedded
	// stream, "x<subtitles.id>" for an external file.
	Key string `json:"key"`
	// Stream is the embedded stream index; nil for an external file.
	Stream *int `json:"stream,omitempty"`
	// SubtitleID is the subtitles row of an external file.
	SubtitleID string `json:"subtitle_id,omitempty"`
	Language   string `json:"language"`
	Title      string `json:"title"`
	// Format is the embedded codec (subrip, ass, mov_text, hdmv_pgs_subtitle...)
	// or the external file's format (srt, ass, ssa, vtt, sub, sup).
	Format   string `json:"format"`
	Forced   bool   `json:"forced"`
	SDH      bool   `json:"sdh"`
	Default  bool   `json:"default"`
	External bool   `json:"external"`
	// Deliverable reports a text format the worker converts to WebVTT.
	Deliverable bool `json:"deliverable"`
	// Name is the rendition's NAME in the multivariant playlist (for a
	// deliverable track), unique among the session's subtitle tracks.
	Name string `json:"name"`
}

// ExternalSubtitle is an external subtitle file found next to the media
// file (library.Subtitle).
type ExternalSubtitle struct {
	ID       string
	Format   string
	Language string
	Title    string
	Forced   bool
	SDH      bool
	Default  bool
}

var (
	textSubtitleCodecs  = []string{"subrip", "ass", "ssa", "webvtt", "mov_text", "text"}
	textSubtitleFormats = []string{"srt", "ass", "ssa", "vtt"}
)

// SubtitleTracks lists the embedded subtitle streams of probe, then the
// external files, as play-session tracks. Bitmap formats are listed with
// Deliverable false, and so are embedded text tracks beyond the
// worker.MaxSubtitleStreams lowest stream indexes: the file's one
// conversion call carries at most that many, so a track past them could
// never be served.
func SubtitleTracks(probe *worker.ProbeResult, external []ExternalSubtitle) []SubtitlePlan {
	out := []SubtitlePlan{}
	if probe != nil {
		text := func(s worker.SubtitleStream) bool {
			return s.Text && slices.Contains(textSubtitleCodecs, strings.ToLower(s.Codec))
		}
		var textIdx []int
		for _, s := range probe.Subtitles {
			if text(s) {
				textIdx = append(textIdx, s.Index)
			}
		}
		slices.Sort(textIdx)
		within := func(int) bool { return true }
		if len(textIdx) > worker.MaxSubtitleStreams {
			last := textIdx[worker.MaxSubtitleStreams-1]
			within = func(idx int) bool { return idx <= last }
		}
		for _, s := range probe.Subtitles {
			idx := s.Index
			codec := strings.ToLower(s.Codec)
			out = append(out, SubtitlePlan{
				Key: fmt.Sprintf("e%d", s.Index), Stream: &idx, Language: s.Language, Title: s.Title,
				Format: codec, Forced: s.Forced, SDH: s.SDH, Default: s.Default,
				Deliverable: text(s) && within(idx),
			})
		}
	}
	for _, x := range external {
		f := strings.ToLower(x.Format)
		out = append(out, SubtitlePlan{
			Key: "x" + x.ID, SubtitleID: x.ID, Language: x.Language, Title: x.Title, Format: f,
			Forced: x.Forced, SDH: x.SDH, Default: x.Default, External: true,
			Deliverable: slices.Contains(textSubtitleFormats, f),
		})
	}
	nameSubtitles(out)
	return out
}

// subtitle returns the deliverable track with key, or false.
func (p *Plan) subtitle(key string) (SubtitlePlan, bool) {
	for _, s := range p.Subtitles {
		if s.Key == key && s.Deliverable {
			return s, true
		}
	}
	return SubtitlePlan{}, false
}

// audio returns the audio plan of source stream idx, or false.
func (p *Plan) audio(idx int) (AudioPlan, bool) {
	for _, a := range p.Audio {
		if a.Stream == idx {
			return a, true
		}
	}
	return AudioPlan{}, false
}

// SubtitleFormat maps a subtitle track's format (an embedded stream's
// ffprobe codec or an external file's extension) to the API's
// SubtitleFormat enumeration.
func SubtitleFormat(format string) string {
	switch strings.ToLower(format) {
	case "subrip", "srt":
		return "srt"
	case "ass":
		return "ass"
	case "ssa":
		return "ssa"
	case "webvtt", "vtt":
		return "vtt"
	case "mov_text":
		return "mov_text"
	case "hdmv_pgs_subtitle", "pgssub", "sup":
		return "pgs"
	case "dvd_subtitle", "dvdsub", "sub":
		return "dvd"
	case "dvb_subtitle", "dvbsub":
		return "dvb"
	}
	return "other"
}
