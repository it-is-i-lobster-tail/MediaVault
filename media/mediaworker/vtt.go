package mediaworker

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"
)

// sanitizeVTT rewrites the WebVTT document ffmpeg wrote into one MediaVault
// can hand to players as is. ffmpeg copies subtitle text into cue payloads
// without escaping, so text from the file could otherwise add markup, end a
// cue early or forge blocks. The document is rebuilt cue by cue:
//
//   - The header is a bare "WEBVTT"; header text, NOTE, STYLE and REGION
//     blocks and cue identifiers are dropped.
//   - Cue timings are parsed and written again from the parsed values, with
//     only allowlisted cue settings; a cue whose timing does not parse, or
//     that ends before it starts, is dropped.
//   - In a payload only <b>, <i>, <u> and their closing tags survive as
//     markup. Timestamp tags (<00:01.200>, what ffmpeg makes of karaoke
//     timing) are dropped, as they carry no text. Every other '<', '>' and
//     '&' is escaped, which also leaves no "-->" in a payload.
//   - A block without a timing line that follows a cue is the rest of that
//     cue's payload, split off by a blank line ffmpeg copied from the text
//     (an ASS "\N\N"); it is joined back. Blank lines inside a payload are
//     removed, so no payload line can start a block of its own.
//   - A cue whose whole payload is ASS drawing commands (the path of a
//     {\p1} vector drawing, which ffmpeg passes on as text) is dropped.
//   - Control characters other than tab are removed.
//
// The result is at most limit bytes, else errOutputTooLarge.
func sanitizeVTT(in []byte, limit int) ([]byte, error) {
	in = bytes.TrimPrefix(in, []byte{0xEF, 0xBB, 0xBF})
	if !utf8.Valid(in) {
		return nil, errors.New("not UTF-8")
	}
	text := strings.ReplaceAll(string(in), "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	if rest, ok := strings.CutPrefix(lines[0], "WEBVTT"); !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t') {
		return nil, errors.New("no WEBVTT header")
	}
	// The header block runs to the first blank line.
	i := 1
	for i < len(lines) && lines[i] != "" {
		i++
	}

	var out strings.Builder
	out.WriteString("WEBVTT\n")
	var cur *vttCue
	flush := func() {
		if cur != nil {
			cur.write(&out)
		}
		cur = nil
	}
	for i < len(lines) {
		for i < len(lines) && lines[i] == "" {
			i++
		}
		start := i
		for i < len(lines) && lines[i] != "" {
			i++
		}
		block := lines[start:i]
		if len(block) == 0 {
			break
		}
		timing := -1
		var c vttCue
		for k := 0; k < min(2, len(block)); k++ {
			if parseVTTTiming(block[k], &c) {
				timing = k
				break
			}
		}
		if timing < 0 {
			// Not a cue: the rest of the previous cue's payload, or a
			// block before any cue (NOTE, STYLE, REGION), or the rest of a
			// dropped cue, which are dropped.
			if cur != nil {
				cur.payload = append(cur.payload, block...)
			}
			continue
		}
		flush()
		if c.end <= c.start {
			continue
		}
		c.payload = append([]string(nil), block[timing+1:]...)
		cur = &c
		if out.Len() > limit {
			return nil, errOutputTooLarge
		}
	}
	flush()
	if out.Len() > limit {
		return nil, errOutputTooLarge
	}
	return []byte(out.String()), nil
}

// vttCue is one parsed cue.
type vttCue struct {
	start, end int64 // milliseconds
	settings   []string
	payload    []string // raw lines, sanitised when written
}

func (c *vttCue) write(out *strings.Builder) {
	var lines []string
	for _, l := range c.payload {
		l = sanitizeCueText(l)
		if strings.TrimSpace(l) == "" {
			continue
		}
		lines = append(lines, l)
	}
	if len(lines) == 0 || isASSDrawing(lines) {
		return
	}
	out.WriteString("\n")
	out.WriteString(formatVTTTime(c.start))
	out.WriteString(" --> ")
	out.WriteString(formatVTTTime(c.end))
	for _, s := range c.settings {
		out.WriteString(" ")
		out.WriteString(s)
	}
	out.WriteString("\n")
	for _, l := range lines {
		out.WriteString(l)
		out.WriteString("\n")
	}
}

// allowedCueTags are the only tags kept in a payload.
var allowedCueTags = []string{"<b>", "</b>", "<i>", "</i>", "<u>", "</u>"}

// sanitizeCueText escapes one payload line, keeping allowedCueTags and
// dropping timestamp tags and control characters.
func sanitizeCueText(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '<':
			if tag := keptTag(s[i:]); tag != "" {
				b.WriteString(tag)
				i += len(tag)
				continue
			}
			if n := timestampTagLen(s[i:]); n > 0 {
				i += n
				continue
			}
			b.WriteString("&lt;")
		case c == '>':
			b.WriteString("&gt;")
		case c == '&':
			b.WriteString("&amp;")
		case c < 0x20 && c != '\t', c == 0x7f:
		default:
			r, n := utf8.DecodeRuneInString(s[i:])
			if r >= 0x80 && r < 0xa0 || r == ' ' || r == ' ' {
				// C1 controls and Unicode line separators.
				i += n
				continue
			}
			b.WriteString(s[i : i+n])
			i += n
			continue
		}
		i++
	}
	return b.String()
}

func keptTag(s string) string {
	for _, t := range allowedCueTags {
		if strings.HasPrefix(s, t) {
			return t
		}
	}
	return ""
}

// timestampTagLen returns the length of a WebVTT timestamp tag at the start
// of s ("<00:01.200>" or "<01:00:01.200>"), or 0.
func timestampTagLen(s string) int {
	end := strings.IndexByte(s, '>')
	if end < 0 {
		return 0
	}
	if _, ok := parseVTTTime(s[1:end]); !ok {
		return 0
	}
	return end + 1
}

// parseVTTTiming parses a cue timing line into c.
func parseVTTTiming(line string, c *vttCue) bool {
	f := strings.Fields(line)
	if len(f) < 3 || f[1] != "-->" {
		return false
	}
	start, ok1 := parseVTTTime(f[0])
	end, ok2 := parseVTTTime(f[2])
	if !ok1 || !ok2 {
		return false
	}
	c.start, c.end, c.settings = start, end, nil
	for _, s := range f[3:] {
		if validCueSetting(s) {
			c.settings = append(c.settings, s)
		}
	}
	return true
}

// validCueSetting keeps the positioning settings of a cue, with values of
// a restricted alphabet. Regions are not kept (their blocks are dropped).
func validCueSetting(s string) bool {
	k, v, ok := strings.Cut(s, ":")
	if !ok || v == "" || len(v) > 32 {
		return false
	}
	switch k {
	case "vertical", "line", "position", "size", "align":
	default:
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if !('a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '.' || c == '%' || c == ',' || c == '-') {
			return false
		}
	}
	return true
}

// maxVTTHours bounds a cue time (well past any real subtitle).
const maxVTTHours = 1000

// parseVTTTime parses "[hh:]mm:ss.ttt" into milliseconds.
func parseVTTTime(s string) (int64, bool) {
	parts := strings.Split(s, ":")
	if len(parts) != 2 && len(parts) != 3 {
		return 0, false
	}
	sec, frac, ok := strings.Cut(parts[len(parts)-1], ".")
	if !ok || len(sec) != 2 || len(frac) != 3 {
		return 0, false
	}
	num := func(t string, max int64) (int64, bool) {
		if t == "" || len(t) > 4 {
			return 0, false
		}
		for i := 0; i < len(t); i++ {
			if t[i] < '0' || t[i] > '9' {
				return 0, false
			}
		}
		n, err := strconv.ParseInt(t, 10, 64)
		return n, err == nil && n <= max
	}
	var h int64
	if len(parts) == 3 {
		var ok bool
		if h, ok = num(parts[0], maxVTTHours); !ok || len(parts[0]) < 2 {
			return 0, false
		}
	}
	m, ok1 := num(parts[len(parts)-2], 59)
	ss, ok2 := num(sec, 59)
	ms, ok3 := num(frac, 999)
	if !ok1 || !ok2 || !ok3 || len(parts[len(parts)-2]) != 2 {
		return 0, false
	}
	return ((h*60+m)*60+ss)*1000 + ms, true
}

// formatVTTTime writes milliseconds as ffmpeg does: "mm:ss.ttt", with an
// "hh:" prefix only from the first hour on.
func formatVTTTime(ms int64) string {
	h, m, s, t := ms/3_600_000, ms/60_000%60, ms/1000%60, ms%1000
	pad := func(n int64, w int) string {
		x := strconv.FormatInt(n, 10)
		for len(x) < w {
			x = "0" + x
		}
		return x
	}
	out := pad(m, 2) + ":" + pad(s, 2) + "." + pad(t, 3)
	if h > 0 {
		out = pad(h, 2) + ":" + out
	}
	return out
}

// isASSDrawing reports whether a cue's whole payload (markup aside) is
// ASS drawing commands: m, n, l, b, s, p, c each followed by numbers, the
// first a command, with at least two numbers in all. ffmpeg passes the
// path of a {\p1} drawing on as text; it has no text form.
func isASSDrawing(lines []string) bool {
	text := strings.Join(lines, " ")
	for _, t := range allowedCueTags {
		text = strings.ReplaceAll(text, t, " ")
	}
	f := strings.Fields(text)
	if len(f) == 0 || !isDrawCommand(f[0]) {
		return false
	}
	numbers := 0
	for _, w := range f {
		switch {
		case isDrawCommand(w):
		case isDrawNumber(w):
			numbers++
		default:
			return false
		}
	}
	return numbers >= 2
}

func isDrawCommand(w string) bool {
	return len(w) == 1 && strings.Contains("mnlbspc", w)
}

func isDrawNumber(w string) bool {
	w = strings.TrimPrefix(w, "-")
	if w == "" {
		return false
	}
	dot := false
	for i := 0; i < len(w); i++ {
		switch c := w[i]; {
		case '0' <= c && c <= '9':
		case c == '.' && !dot:
			dot = true
		default:
			return false
		}
	}
	return w != "."
}
