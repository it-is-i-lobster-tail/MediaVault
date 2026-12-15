package mediaworker

import (
	"bytes"
	"encoding/json"
	"math"
	"path"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// ffprobe's JSON is decoded loosely: numbers arrive as strings or numbers,
// any field may be missing or "N/A", and tags are free-form. Nothing here
// may fail on unexpected types; the worst case is a zero value.

// flex holds a JSON scalar of any type as text.
type flex string

func (f *flex) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*f = ""
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			*f = ""
			return nil
		}
		*f = flex(s)
		return nil
	}
	if b[0] == '{' || b[0] == '[' {
		*f = ""
		return nil
	}
	*f = flex(b)
	return nil
}

func (f flex) str() string {
	s := strings.TrimSpace(string(f))
	if s == "N/A" || s == "unknown" {
		return ""
	}
	return s
}

func (f flex) int() int64 {
	s := f.str()
	if s == "" {
		return 0
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	if x, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(x) && !math.IsInf(x, 0) &&
		x < math.MaxInt64 && x > math.MinInt64 {
		return int64(x)
	}
	return 0
}

// ms parses seconds ("12.345000") as milliseconds.
func (f flex) ms() int64 {
	x, err := strconv.ParseFloat(f.str(), 64)
	if err != nil || math.IsNaN(x) || math.IsInf(x, 0) || x < 0 || x > 1e12 {
		return 0
	}
	return int64(math.Round(x * 1000))
}

// micros parses signed seconds ("-0.021000") as microseconds. ok is false
// for a missing, non-numeric or absurd value.
func (f flex) micros() (us int64, ok bool) {
	x, err := strconv.ParseFloat(f.str(), 64)
	if err != nil || math.IsNaN(x) || math.IsInf(x, 0) || x < -1e9 || x > 1e9 {
		return 0, false
	}
	return int64(math.Round(x * 1e6)), true
}

// flexMap is a JSON object whose values are kept as text.
type flexMap map[string]flex

func (m *flexMap) UnmarshalJSON(b []byte) error {
	var raw map[string]flex
	if err := json.Unmarshal(b, &raw); err != nil {
		*m = nil
		return nil
	}
	*m = raw
	return nil
}

// get looks a key up case-insensitively (Matroska tags are upper case,
// MP4 tags lower case).
func (m flexMap) get(key string) string {
	if v, ok := m[key]; ok {
		return v.str()
	}
	for k, v := range m {
		if strings.EqualFold(k, key) {
			return v.str()
		}
	}
	return ""
}

type sideData []flexMap

func (s *sideData) UnmarshalJSON(b []byte) error {
	var raw []flexMap
	if err := json.Unmarshal(b, &raw); err != nil {
		*s = nil
		return nil
	}
	*s = raw
	return nil
}

type ffStream struct {
	Index              flex     `json:"index"`
	CodecName          flex     `json:"codec_name"`
	CodecType          flex     `json:"codec_type"`
	CodecTagString     flex     `json:"codec_tag_string"`
	Profile            flex     `json:"profile"`
	Level              flex     `json:"level"`
	Width              flex     `json:"width"`
	Height             flex     `json:"height"`
	SampleAspectRatio  flex     `json:"sample_aspect_ratio"`
	DisplayAspectRatio flex     `json:"display_aspect_ratio"`
	PixFmt             flex     `json:"pix_fmt"`
	FieldOrder         flex     `json:"field_order"`
	ColorPrimaries     flex     `json:"color_primaries"`
	ColorTransfer      flex     `json:"color_transfer"`
	ColorSpace         flex     `json:"color_space"`
	ColorRange         flex     `json:"color_range"`
	AvgFrameRate       flex     `json:"avg_frame_rate"`
	RFrameRate         flex     `json:"r_frame_rate"`
	BitsPerRawSample   flex     `json:"bits_per_raw_sample"`
	HasBFrames         flex     `json:"has_b_frames"`
	BitRate            flex     `json:"bit_rate"`
	Channels           flex     `json:"channels"`
	ChannelLayout      flex     `json:"channel_layout"`
	SampleRate         flex     `json:"sample_rate"`
	SampleFmt          flex     `json:"sample_fmt"`
	Disposition        flexMap  `json:"disposition"`
	Tags               flexMap  `json:"tags"`
	SideDataList       sideData `json:"side_data_list"`
	StartTime          flex     `json:"start_time"`
	StartPTS           flex     `json:"start_pts"`
	TimeBase           flex     `json:"time_base"`
	InitialPadding     flex     `json:"initial_padding"`
	Duration           flex     `json:"duration"`
}

// ffPacket is one of the file's first packets (probeLeadPackets).
type ffPacket struct {
	StreamIndex flex `json:"stream_index"`
	PTS         flex `json:"pts"`
	Flags       flex `json:"flags"`
}

type ffFormat struct {
	FormatName     flex    `json:"format_name"`
	FormatLongName flex    `json:"format_long_name"`
	StartTime      flex    `json:"start_time"`
	Duration       flex    `json:"duration"`
	Size           flex    `json:"size"`
	BitRate        flex    `json:"bit_rate"`
	Tags           flexMap `json:"tags"`
}

type ffChapter struct {
	StartTime flex    `json:"start_time"`
	EndTime   flex    `json:"end_time"`
	Tags      flexMap `json:"tags"`
}

type ffProbe struct {
	Streams  []ffStream  `json:"streams"`
	Format   ffFormat    `json:"format"`
	Chapters []ffChapter `json:"chapters"`
	Packets  []ffPacket  `json:"packets"`
}

func parseFFprobe(b []byte) (*ffProbe, error) {
	var p ffProbe
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, err
	}
	p.fixStarts()
	return &p, nil
}

// fixStarts corrects the stream start times ffprobe reports, from the
// file's first packets (probeLeadPackets, the same ffprobe call), and moves
// the file's start with them.
//
// Audio starts at its first kept sample, after the encoder's priming
// (initial_padding, which the decoder discards). ffprobe versions disagree
// here: 7.x and later report a Matroska AAC or Opus stream from its first
// kept sample, 6.1 from its priming packet (21 ms earlier for AAC at
// 48 kHz), which put the file's start, and so the protocol timeline of
// keyframes, segments and the probe's stream times, 21 ms late on 6.1.
// Times are computed in the stream's time base, rounded as libavformat
// rounds, so a version that already skips the priming gets exactly its own
// start back.
//
// Any other stream starts no later than its earliest listed packet that is
// not marked discarded: with the probe's analyse limits ffprobe reports a
// sparse stream (a video of one frame every few seconds) from a frame
// seconds after its first. A stream without a packet among those listed
// keeps ffprobe's start.
func (p *ffProbe) fixStarts() {
	first := map[int64]int64{} // stream index -> smallest pts seen
	kept := map[int64]int64{}  // the same, of packets not discarded
	for _, pk := range p.Packets {
		if pk.StreamIndex.str() == "" || pk.PTS.str() == "" {
			continue
		}
		i, pts := pk.StreamIndex.int(), pk.PTS.int()
		if v, ok := first[i]; !ok || pts < v {
			first[i] = pts
		}
		if strings.Contains(pk.Flags.str(), "D") {
			continue
		}
		if v, ok := kept[i]; !ok || pts < v {
			kept[i] = pts
		}
	}
	later, earlier := false, false
	var low int64
	haveLow := false
	for i := range p.Streams {
		st := &p.Streams[i]
		start, ok := st.StartTime.micros()
		if !ok {
			continue
		}
		if primed(st) {
			if k, ok := keptStartUS(st, first); ok && k > start {
				start, later = k, true
				st.StartTime = flex(strconv.FormatFloat(float64(k)/1e6, 'f', 6, 64))
			}
		} else if k, ok := packetStartUS(st, kept); ok && k < start {
			start, earlier = k, true
			st.StartTime = flex(strconv.FormatFloat(float64(k)/1e6, 'f', 6, 64))
		}
		if !haveLow || start < low {
			low, haveLow = start, true
		}
	}
	fs, ok := p.Format.StartTime.micros()
	if ok && haveLow && (later && low > fs || earlier && low < fs) {
		p.Format.StartTime = flex(strconv.FormatFloat(float64(low)/1e6, 'f', 6, 64))
	}
}

// primed says an audio stream has encoder priming (fixStarts).
func primed(st *ffStream) bool {
	return st.CodecType.str() == "audio" && st.InitialPadding.int() > 0
}

// packetStartUS returns when the stream's earliest listed packet is
// presented, in microseconds; ok is false if none was listed.
func packetStartUS(st *ffStream, first map[int64]int64) (int64, bool) {
	if st.Index.str() == "" {
		return 0, false
	}
	pts, seen := first[st.Index.int()]
	num, den, okTB := parseTimeBase(st.TimeBase.str())
	if !seen || !okTB || pts < -1<<53 || pts > 1<<53 {
		return 0, false
	}
	us := float64(pts) * float64(num) * 1e6 / float64(den)
	if math.IsNaN(us) || us < -1e15 || us > 1e15 {
		return 0, false
	}
	return int64(math.Round(us)), true
}

// keptStartUS returns when an audio stream's first kept sample is
// presented, in microseconds, if the stream has priming and its first
// packet was seen; ok is false otherwise.
func keptStartUS(st *ffStream, first map[int64]int64) (int64, bool) {
	if st.CodecType.str() != "audio" || st.Index.str() == "" || st.StartPTS.str() == "" {
		return 0, false
	}
	pts, seen := first[st.Index.int()]
	pad, rate := st.InitialPadding.int(), st.SampleRate.int()
	num, den, okTB := parseTimeBase(st.TimeBase.str())
	// Priming is a frame or two; anything above a second is not priming.
	if !seen || !okTB || rate <= 0 || rate > 1_000_000 || pad <= 0 || pad > rate || pts < -1<<53 || pts > 1<<53 {
		return 0, false
	}
	// pad samples in time-base units, rounded to nearest (half away from
	// zero), as av_rescale_q does.
	padTB := (2*pad*den + rate*num) / (2 * rate * num)
	keptTB := pts + padTB
	if keptTB <= st.StartPTS.int() {
		return 0, false
	}
	us := float64(keptTB) * float64(num) * 1e6 / float64(den)
	if math.IsNaN(us) || us < -1e15 || us > 1e15 {
		return 0, false
	}
	return int64(math.Round(us)), true
}

// parseTimeBase reads ffprobe's "num/den" with bounds that keep the
// arithmetic above from overflowing.
func parseTimeBase(s string) (num, den int64, ok bool) {
	a, b, found := strings.Cut(s, "/")
	if !found {
		return 0, 0, false
	}
	n, err1 := strconv.ParseInt(a, 10, 64)
	d, err2 := strconv.ParseInt(b, 10, 64)
	if err1 != nil || err2 != nil || n <= 0 || d <= 0 || n > 1_000_000 || d > 1_000_000_000 {
		return 0, 0, false
	}
	return n, d, true
}

// Caps on what one probe result may carry, against files with absurd
// stream or chapter counts.
const (
	maxStreamsPerKind = 128
	maxChapters       = 512
	maxStringLen      = 256
)

// toResult converts parsed ffprobe output to the protocol type. rel is the
// request path, used only for its extension (mkv vs webm).
func toResult(p *ffProbe, rel string) *worker.ProbeResult {
	r := &worker.ProbeResult{
		Container:      normaliseContainer(p.Format.FormatName.str(), p.Format.Tags.get("major_brand"), rel),
		FormatLongName: capStr(p.Format.FormatLongName.str()),
		DurationMS:     p.Format.Duration.ms(),
		Size:           nonNeg(p.Format.Size.int()),
		BitRate:        nonNeg(p.Format.BitRate.int()),
		Tags:           capTags(p.Format.Tags),
		Video:          []worker.VideoStream{},
		Audio:          []worker.AudioStream{},
		Subtitles:      []worker.SubtitleStream{},
		Chapters:       []worker.Chapter{},
	}
	fileStartUS, _ := p.Format.StartTime.micros()
	for _, s := range p.Streams {
		switch s.CodecType.str() {
		case "video":
			if s.Disposition.get("attached_pic") == "1" {
				r.HasCover = true
				continue
			}
			if len(r.Video) < maxStreamsPerKind {
				v := videoStream(s)
				v.StartMS, v.DurationMS = streamTiming(s, fileStartUS)
				r.Video = append(r.Video, v)
			}
		case "audio":
			if len(r.Audio) < maxStreamsPerKind {
				a := audioStream(s)
				a.StartMS, a.DurationMS = streamTiming(s, fileStartUS)
				r.Audio = append(r.Audio, a)
			}
		case "subtitle":
			if len(r.Subtitles) < maxStreamsPerKind {
				st := subtitleStream(s)
				st.StartMS, st.DurationMS = streamTiming(s, fileStartUS)
				r.Subtitles = append(r.Subtitles, st)
			}
		case "attachment":
			// Matroska image attachments normally surface as attached_pic
			// video streams; count a cover-named one that did not.
			if strings.HasPrefix(s.Tags.get("mimetype"), "image/") &&
				strings.Contains(strings.ToLower(s.Tags.get("filename")), "cover") {
				r.HasCover = true
			}
		}
	}
	for _, c := range p.Chapters {
		if len(r.Chapters) >= maxChapters {
			break
		}
		r.Chapters = append(r.Chapters, worker.Chapter{
			StartMS: c.StartTime.ms(),
			EndMS:   c.EndTime.ms(),
			Title:   capStr(c.Tags.get("title")),
		})
	}
	return r
}

// streamTiming places a stream on the file's timeline, on which the
// format's start time is 0 (an unknown format start counts as 0, as in the
// HLS jobs). start is nil when ffprobe gives the stream no start time.
// The duration is ffprobe's, else the end in Matroska's DURATION tag less
// the start, the same end checkCopyCoverage uses; 0 when unknown.
func streamTiming(s ffStream, fileStartUS int64) (start *int64, durMS int64) {
	sUS, ok := s.StartTime.micros()
	if !ok {
		return nil, 0
	}
	rel := max(sUS-fileStartUS, 0)
	ms := usToMS(rel)
	start = &ms
	if d, ok := s.Duration.micros(); ok && d > 0 {
		return start, usToMS(d)
	}
	if end, ok := parseClockUS(s.Tags.get("DURATION")); ok && end-fileStartUS > rel {
		return start, usToMS(end - fileStartUS - rel)
	}
	return start, 0
}

// usToMS rounds non-negative microseconds to milliseconds.
func usToMS(us int64) int64 { return (us + 500) / 1000 }

func videoStream(s ffStream) worker.VideoStream {
	v := worker.VideoStream{
		Index:          int(s.Index.int()),
		Codec:          capStr(s.CodecName.str()),
		Profile:        capStr(s.Profile.str()),
		Level:          int(s.Level.int()),
		Width:          clampDim(s.Width.int()),
		Height:         clampDim(s.Height.int()),
		DisplayAspect:  capStr(s.DisplayAspectRatio.str()),
		PixFmt:         capStr(s.PixFmt.str()),
		ColorPrimaries: capStr(s.ColorPrimaries.str()),
		ColorTransfer:  capStr(s.ColorTransfer.str()),
		ColorSpace:     capStr(s.ColorSpace.str()),
		BitRate:        streamBitRate(s),
		Default:        s.Disposition.get("default") == "1",
		Title:          capStr(s.Tags.get("title")),
		Language:       language(s.Tags.get("language")),
		CodecTag:       codecTag(s.CodecTagString.str()),
		HDR:            worker.HDRNone,
	}
	if v.Level < 0 { // ffprobe reports -99 for unknown
		v.Level = 0
	}
	if v.DisplayAspect == "0:1" {
		v.DisplayAspect = ""
	}
	v.FrameRate = parseRate(s.AvgFrameRate.str())
	if v.FrameRate == 0 {
		v.FrameRate = parseRate(s.RFrameRate.str())
	}
	switch s.FieldOrder.str() {
	case "tt", "bb", "tb", "bt":
		v.Interlaced = true
	}
	if hb := s.HasBFrames.str(); hb != "" {
		b := hb != "0"
		v.BFrames = &b
	}
	v.BitDepth = int(s.BitsPerRawSample.int())
	if v.BitDepth <= 0 || v.BitDepth > 16 {
		v.BitDepth = bitDepthFromPixFmt(v.PixFmt)
	}

	switch v.ColorTransfer {
	case "smpte2084":
		v.HDR = worker.HDR10
	case "arib-std-b67":
		v.HDR = worker.HDRHLG
	}
	for _, sd := range s.SideDataList {
		typ := strings.ToLower(sd.get("side_data_type"))
		switch {
		case strings.Contains(typ, "dovi configuration"):
			v.HDR = worker.HDRDolbyVision
			v.DVProfile = int(clampSmall(sd["dv_profile"].int()))
			v.DVLevel = int(clampSmall(sd["dv_level"].int()))
			v.DVBLCompatID = int(clampSmall(sd["dv_bl_signal_compatibility_id"].int()))
		case strings.Contains(typ, "2094-40") || strings.Contains(typ, "hdr10+"):
			if v.HDR == worker.HDR10 {
				v.HDR = worker.HDR10Plus
			}
		case strings.Contains(typ, "display matrix"):
			v.Rotation = normaliseRotation(sd["rotation"].int())
		}
	}
	return v
}

func audioStream(s ffStream) worker.AudioStream {
	a := worker.AudioStream{
		Index:         int(s.Index.int()),
		Codec:         capStr(s.CodecName.str()),
		Profile:       capStr(s.Profile.str()),
		Channels:      int(clampSmall(s.Channels.int())),
		ChannelLayout: capStr(s.ChannelLayout.str()),
		SampleRate:    int(clampDimLarge(s.SampleRate.int())),
		BitRate:       streamBitRate(s),
		Language:      language(s.Tags.get("language")),
		Title:         capStr(s.Tags.get("title")),
		Default:       s.Disposition.get("default") == "1",
		Forced:        s.Disposition.get("forced") == "1",
	}
	a.Atmos = strings.Contains(strings.ToLower(a.Profile), "atmos")
	return a
}

// textSubtitleCodecs are subtitle codecs that carry text rather than
// bitmaps.
var textSubtitleCodecs = map[string]bool{
	"subrip": true, "srt": true, "ass": true, "ssa": true, "webvtt": true,
	"mov_text": true, "text": true, "microdvd": true, "subviewer": true,
	"subviewer1": true, "sami": true, "realtext": true, "jacosub": true,
	"mpl2": true, "pjs": true, "vplayer": true, "stl": true, "ttml": true,
	"eia_608": true,
}

func subtitleStream(s ffStream) worker.SubtitleStream {
	codec := capStr(s.CodecName.str())
	return worker.SubtitleStream{
		Index:    int(s.Index.int()),
		Codec:    codec,
		Text:     textSubtitleCodecs[codec],
		Language: language(s.Tags.get("language")),
		Title:    capStr(s.Tags.get("title")),
		Default:  s.Disposition.get("default") == "1",
		Forced:   s.Disposition.get("forced") == "1",
		SDH:      s.Disposition.get("hearing_impaired") == "1",
	}
}

// normaliseContainer maps ffprobe's demuxer name to a short container name.
func normaliseContainer(formatName, majorBrand, rel string) string {
	first, _, _ := strings.Cut(formatName, ",")
	switch {
	case strings.HasPrefix(formatName, "mov,mp4"):
		if strings.TrimSpace(majorBrand) == "qt" {
			return "mov"
		}
		return "mp4"
	case strings.HasPrefix(formatName, "matroska"):
		if strings.EqualFold(path.Ext(rel), ".webm") {
			return "webm"
		}
		return "mkv"
	case first == "mpegts":
		return "ts"
	}
	return capStr(first)
}

// language passes ISO 639-2 codes through, mapping "und" to "".
func language(s string) string {
	s = strings.ToLower(capStr(s))
	if s == "und" || len(s) > 16 {
		return ""
	}
	return s
}

// codecTag drops ffprobe's placeholder for "no tag" ("[0][0][0][0]") and
// numeric renderings of non-printable tags.
func codecTag(s string) string {
	if s == "" || strings.Contains(s, "[") {
		return ""
	}
	return capStr(s)
}

func streamBitRate(s ffStream) int64 {
	if br := s.BitRate.int(); br > 0 {
		return br
	}
	// Matroska writers (mkvmerge, ffmpeg) put statistics in tags.
	for _, k := range []string{"BPS", "BPS-eng"} {
		if v := s.Tags.get(k); v != "" {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

func parseRate(s string) float64 {
	num, den, ok := strings.Cut(s, "/")
	n, err1 := strconv.ParseFloat(num, 64)
	if !ok {
		if err1 != nil || n <= 0 || n > 1000 {
			return 0
		}
		return n
	}
	d, err2 := strconv.ParseFloat(den, 64)
	if err1 != nil || err2 != nil || d <= 0 || n <= 0 {
		return 0
	}
	r := n / d
	if r > 1000 || math.IsNaN(r) {
		return 0
	}
	return math.Round(r*1000) / 1000
}

func bitDepthFromPixFmt(p string) int {
	switch {
	case p == "":
		return 0
	case strings.Contains(p, "16"):
		return 16
	case strings.Contains(p, "12"):
		return 12
	case strings.Contains(p, "10"), p == "p010le", p == "p010be":
		return 10
	}
	return 8
}

// normaliseRotation turns ffprobe's counter-clockwise display-matrix
// rotation into the clockwise rotation a player applies. Only exact
// quarter turns (after normalising to 0..359) count; any other angle is
// treated as no rotation, and the image job applies exactly this value.
func normaliseRotation(r int64) int {
	r %= 360
	if r < 0 {
		r += 360
	}
	if r%90 != 0 {
		return 0
	}
	return int((360 - r) % 360)
}

// capTags lower-cases keys, caps values and keeps at most MaxTags entries
// (the alphabetically first, so the result is deterministic).
func capTags(m flexMap) map[string]string {
	out := map[string]string{}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if len(out) >= worker.MaxTags {
			break
		}
		lk := strings.ToLower(truncUTF8(k, maxStringLen))
		if lk == "" {
			continue
		}
		if _, dup := out[lk]; dup {
			continue
		}
		out[lk] = truncUTF8(m[k].str(), worker.MaxTagValueLen)
	}
	return out
}

func capStr(s string) string { return truncUTF8(s, maxStringLen) }

// truncUTF8 cuts s to at most n bytes without splitting a rune, and
// replaces invalid UTF-8 so the JSON encoder does not.
func truncUTF8(s string, n int) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "�")
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func nonNeg(n int64) int64 {
	if n < 0 {
		return 0
	}
	return n
}

func clampDim(n int64) int {
	if n < 0 || n > 1<<20 {
		return 0
	}
	return int(n)
}

func clampDimLarge(n int64) int64 {
	if n < 0 || n > 1<<30 {
		return 0
	}
	return n
}

func clampSmall(n int64) int64 {
	if n < 0 || n > 1<<16 {
		return 0
	}
	return n
}
