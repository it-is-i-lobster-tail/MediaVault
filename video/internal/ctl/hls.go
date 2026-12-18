package ctl

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// A deliberately small HLS playlist reader: enough to walk MediaVault's own
// playlists from the multivariant playlist to every rendition, init
// segment, media segment and subtitle file, and to check the tags the
// server promises. It is not a general-purpose parser.

// hlsMedia is an #EXT-X-MEDIA rendition of a multivariant playlist.
type hlsMedia struct {
	Type, GroupID, Name, Language, URI string
	Default, Autoselect, Forced        bool
	Attrs                              map[string]string
}

// hlsVariant is an #EXT-X-STREAM-INF entry.
type hlsVariant struct {
	URI   string
	Attrs map[string]string
}

// hlsMaster is a multivariant playlist.
type hlsMaster struct {
	Version  int
	Variants []hlsVariant
	Media    []hlsMedia
}

// hlsSegment is one media segment of a media playlist.
type hlsSegment struct {
	URI      string
	Duration float64 // seconds, from #EXTINF
}

// hlsMediaPlaylist is a media playlist.
type hlsMediaPlaylist struct {
	Version        int
	TargetDuration int
	PlaylistType   string
	MapURI         string // #EXT-X-MAP URI, empty when none
	Independent    bool
	EndList        bool
	Segments       []hlsSegment
}

// Duration is the sum of the segments' durations.
func (p *hlsMediaPlaylist) Duration() float64 {
	var d float64
	for _, s := range p.Segments {
		d += s.Duration
	}
	return d
}

// Caps on a playlist mediavaultctl will read: its size and the length of one
// line. MediaVault's lines are well under a kilobyte.
const (
	maxPlaylist     = 8 << 20
	maxPlaylistLine = 64 << 10
	// maxSegments is the most segments a media playlist may list: the
	// worker contract's own bound on an HLS job's segment count.
	maxSegments = 100_000
)

func hlsLines(b []byte) ([]string, error) {
	if len(b) > maxPlaylist {
		return nil, fmt.Errorf("playlist over %d bytes", maxPlaylist)
	}
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 4096), maxPlaylistLine)
	for sc.Scan() {
		out = append(out, strings.TrimRight(sc.Text(), " \t\r"))
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, fmt.Errorf("playlist line over %d bytes", maxPlaylistLine)
		}
		return nil, err
	}
	if len(out) == 0 || out[0] != "#EXTM3U" {
		return nil, fmt.Errorf("not a playlist: first line is not #EXTM3U")
	}
	return out, nil
}

// parseAttrs reads an attribute list (RFC 8216 4.2): KEY=value pairs,
// comma-separated, values optionally double-quoted (quotes removed).
func parseAttrs(s string) (map[string]string, error) {
	out := map[string]string{}
	for s != "" {
		eq := strings.IndexByte(s, '=')
		if eq <= 0 {
			return nil, fmt.Errorf("bad attribute list near %q", truncateText(s, 30))
		}
		key := s[:eq]
		if !attrKeyRE.MatchString(key) {
			return nil, fmt.Errorf("bad attribute name %q", truncateText(key, 30))
		}
		s = s[eq+1:]
		var val string
		if strings.HasPrefix(s, `"`) {
			end := strings.IndexByte(s[1:], '"')
			if end < 0 {
				return nil, fmt.Errorf("unterminated quoted attribute %s", key)
			}
			val, s = s[1:end+1], s[end+2:]
		} else {
			end := strings.IndexByte(s, ',')
			if end < 0 {
				end = len(s)
			}
			val, s = s[:end], s[end:]
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("attribute %s repeated", key)
		}
		out[key] = val
		if s != "" {
			if s[0] != ',' {
				return nil, fmt.Errorf("bad attribute list after %s", key)
			}
			s = s[1:]
			if s == "" {
				return nil, fmt.Errorf("attribute list ends with a comma")
			}
		}
	}
	return out, nil
}

// attrKeyRE is an attribute name (RFC 8216 4.2).
var attrKeyRE = regexp.MustCompile(`^[A-Z0-9-]+$`)

func tagValue(line, tag string) (string, bool) {
	if !strings.HasPrefix(line, tag) {
		return "", false
	}
	rest := line[len(tag):]
	if rest == "" {
		return "", true
	}
	if rest[0] != ':' {
		return "", false
	}
	return rest[1:], true
}

// parseMaster reads a multivariant playlist.
func parseMaster(b []byte) (*hlsMaster, error) {
	lines, err := hlsLines(b)
	if err != nil {
		return nil, err
	}
	m := &hlsMaster{}
	var pending map[string]string
	for i, line := range lines[1:] {
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXT-X-VERSION:"):
			m.Version, _ = strconv.Atoi(strings.TrimPrefix(line, "#EXT-X-VERSION:"))
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			if pending != nil {
				return nil, fmt.Errorf("line %d: #EXT-X-STREAM-INF without a URI", i+2)
			}
			if pending, err = parseAttrs(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:")); err != nil {
				return nil, fmt.Errorf("line %d: %w", i+2, err)
			}
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			a, err := parseAttrs(strings.TrimPrefix(line, "#EXT-X-MEDIA:"))
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", i+2, err)
			}
			m.Media = append(m.Media, hlsMedia{
				Type: a["TYPE"], GroupID: a["GROUP-ID"], Name: a["NAME"], Language: a["LANGUAGE"], URI: a["URI"],
				Default: a["DEFAULT"] == "YES", Autoselect: a["AUTOSELECT"] == "YES", Forced: a["FORCED"] == "YES", Attrs: a,
			})
		case strings.HasPrefix(line, "#EXTINF") || strings.HasPrefix(line, "#EXT-X-TARGETDURATION"):
			return nil, fmt.Errorf("line %d: a media playlist tag in a multivariant playlist", i+2)
		case strings.HasPrefix(line, "#"):
			// Other tags and comments.
		default:
			if pending == nil {
				return nil, fmt.Errorf("line %d: URI %q without #EXT-X-STREAM-INF", i+2, truncateText(line, 40))
			}
			m.Variants = append(m.Variants, hlsVariant{URI: line, Attrs: pending})
			pending = nil
		}
	}
	if pending != nil {
		return nil, fmt.Errorf("#EXT-X-STREAM-INF without a URI at the end")
	}
	if len(m.Variants) == 0 {
		return nil, fmt.Errorf("no variant streams")
	}
	return m, nil
}

// parseMediaPlaylist reads a media playlist.
func parseMediaPlaylist(b []byte) (*hlsMediaPlaylist, error) {
	lines, err := hlsLines(b)
	if err != nil {
		return nil, err
	}
	p := &hlsMediaPlaylist{}
	var dur float64
	haveInf := false
	for i, line := range lines[1:] {
		n := i + 2
		if v, ok := tagValue(line, "#EXTINF"); ok {
			if haveInf {
				return nil, fmt.Errorf("line %d: #EXTINF twice without a URI", n)
			}
			ds, _, _ := strings.Cut(v, ",")
			d, err := strconv.ParseFloat(ds, 64)
			if err != nil || d < 0 || math.IsInf(d, 0) || math.IsNaN(d) {
				return nil, fmt.Errorf("line %d: bad #EXTINF duration %q", n, ds)
			}
			dur, haveInf = d, true
			continue
		}
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXT-X-VERSION:"):
			p.Version, _ = strconv.Atoi(strings.TrimPrefix(line, "#EXT-X-VERSION:"))
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
			if p.TargetDuration, err = strconv.Atoi(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:")); err != nil {
				return nil, fmt.Errorf("line %d: bad #EXT-X-TARGETDURATION", n)
			}
		case strings.HasPrefix(line, "#EXT-X-PLAYLIST-TYPE:"):
			p.PlaylistType = strings.TrimPrefix(line, "#EXT-X-PLAYLIST-TYPE:")
		case line == "#EXT-X-INDEPENDENT-SEGMENTS":
			p.Independent = true
		case line == "#EXT-X-ENDLIST":
			p.EndList = true
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			a, err := parseAttrs(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", n, err)
			}
			if p.MapURI != "" || len(p.Segments) > 0 {
				return nil, fmt.Errorf("line %d: #EXT-X-MAP after segments or repeated", n)
			}
			p.MapURI = a["URI"]
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF") || strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			return nil, fmt.Errorf("line %d: a multivariant tag in a media playlist", n)
		case strings.HasPrefix(line, "#"):
		default:
			if !haveInf {
				return nil, fmt.Errorf("line %d: segment URI without #EXTINF", n)
			}
			if len(p.Segments) >= maxSegments {
				return nil, fmt.Errorf("more than %d segments", maxSegments)
			}
			p.Segments = append(p.Segments, hlsSegment{URI: line, Duration: dur})
			haveInf = false
		}
	}
	if haveInf {
		return nil, fmt.Errorf("#EXTINF without a URI at the end")
	}
	return p, nil
}

// lint checks a media playlist against what MediaVault promises: VOD, version
// 7, independent segments, an init segment, an end list, and a target
// duration no shorter than any segment (rounded to the nearest second, as
// RFC 8216 4.3.3.1 allows).
func (p *hlsMediaPlaylist) lint(wantMap bool) []string {
	var probs []string
	if p.PlaylistType != "VOD" {
		probs = append(probs, fmt.Sprintf("playlist type %q, want VOD", p.PlaylistType))
	}
	if p.Version != 7 {
		probs = append(probs, fmt.Sprintf("version %d, want 7", p.Version))
	}
	if !p.EndList {
		probs = append(probs, "no #EXT-X-ENDLIST")
	}
	if wantMap && p.MapURI == "" {
		probs = append(probs, "no #EXT-X-MAP")
	}
	if wantMap && !p.Independent {
		probs = append(probs, "no #EXT-X-INDEPENDENT-SEGMENTS")
	}
	if len(p.Segments) == 0 {
		probs = append(probs, "no segments")
	}
	for i, s := range p.Segments {
		if int(math.Round(s.Duration)) > p.TargetDuration {
			probs = append(probs, fmt.Sprintf("segment %d lasts %.3fs, over the target duration %d", i, s.Duration, p.TargetDuration))
			break
		}
	}
	return probs
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
