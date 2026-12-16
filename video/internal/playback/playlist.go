package playback

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Playlist builders. All are pure; URIs are relative to the playlist so the
// signed prefix (which carries the token) is inherited:
//
//	hls/master.m3u8 -> v/media.m3u8 (or v<n>/media.m3u8 for each rung of
//	                   transcoded video), a<idx>/media.m3u8, s<key>/media.m3u8
//	hls/<r>/media.m3u8 -> init.mp4, <n>.m4s
//	hls/s<key>/media.m3u8 -> ../../subs/<key>.vtt

const playlistHeader = "#EXTM3U\n#EXT-X-VERSION:7\n"

// MediaPlaylist is the VOD playlist of a video or audio rendition.
func MediaPlaylist(seg Segments) []byte {
	var b bytes.Buffer
	b.WriteString(playlistHeader)
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", seg.TargetDuration())
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	b.WriteString("#EXT-X-MAP:URI=\"init.mp4\"\n")
	for n := range seg.StartsMS {
		fmt.Fprintf(&b, "#EXTINF:%s,\n%d.m4s\n", seconds(seg.SegmentDurationMs(n)), n)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.Bytes()
}

// SubtitlePlaylist is the playlist of a subtitle rendition: one WebVTT
// segment covering the whole duration.
func SubtitlePlaylist(durationMs int64, key string) []byte {
	durationMs = max(durationMs, 1)
	var b bytes.Buffer
	b.WriteString(playlistHeader)
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", (durationMs+999)/1000)
	b.WriteString("#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	fmt.Fprintf(&b, "#EXTINF:%s,\n../../subs/%s.vtt\n", seconds(durationMs), key)
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.Bytes()
}

// MasterPlaylist is the multivariant playlist of an HLS plan: one
// EXT-X-MEDIA per audio stream, all in one group, one per deliverable
// subtitle, and one EXT-X-STREAM-INF whose CODECS lists the video and every
// distinct delivered audio codec; for transcoded video one EXT-X-STREAM-INF
// per ladder rung (see variantOrder), each with the same audio and subtitle
// groups. One group keeps every audio track in
// AVPlayer's menu: a player offers only the renditions of the group of the
// variant it chose, so a group per codec hides the others. Every delivered
// audio codec is one the client declared (copied or converted to its
// choice), so a variant listing them all is still playable.
func MasterPlaylist(p Plan) []byte { return masterPlaylist(p, 0) }

// masterPlaylist renders the multivariant playlist; videoPeak, when above
// zero, is the copied video's measured peak segment rate (bits/s).
func masterPlaylist(p Plan, videoPeak int64) []byte {
	audio := slices.Clone(p.Audio)
	if slices.ContainsFunc(audio, func(a AudioPlan) bool { return a.Name == "" }) {
		nameAudio(audio)
	}
	subs := slices.Clone(p.Subtitles)
	if slices.ContainsFunc(subs, func(s SubtitlePlan) bool { return s.Name == "" }) {
		nameSubtitles(subs)
	}

	var b bytes.Buffer
	b.WriteString(playlistHeader)
	b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	def := 0
	for i, a := range audio {
		if a.Selected {
			def = i
			break
		}
		if a.Default && !audio[def].Default {
			def = i
		}
	}
	var codecs []string
	var audioMax int64
	for i, a := range audio {
		fmt.Fprintf(&b, "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=%q,NAME=\"%s\"", audioGroupID, a.Name)
		if lang := hlsLanguage(a.Language); lang != "" {
			fmt.Fprintf(&b, ",LANGUAGE=%q", lang)
		}
		fmt.Fprintf(&b, ",DEFAULT=%s,AUTOSELECT=YES", yesNo(i == def))
		switch {
		case a.Atmos:
			// Apple's HLS authoring rules: E-AC-3 JOC is signalled as 16
			// channels with the JOC flag; a plain count makes players
			// render the 5.1 bed only.
			b.WriteString(",CHANNELS=\"16/JOC\"")
		case a.OutChannels > 0:
			fmt.Fprintf(&b, ",CHANNELS=\"%d\"", a.OutChannels)
		}
		fmt.Fprintf(&b, ",URI=\"%s/media.m3u8\"\n", AudioRendition(a.Stream))
		if !slices.Contains(codecs, a.Codecs) {
			codecs = append(codecs, a.Codecs)
		}
		audioMax = max(audioMax, a.BitRate)
	}
	hasSubs := false
	for _, s := range subs {
		if !s.Deliverable {
			continue
		}
		hasSubs = true
		fmt.Fprintf(&b, "#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",NAME=\"%s\"", s.Name)
		if lang := hlsLanguage(s.Language); lang != "" {
			fmt.Fprintf(&b, ",LANGUAGE=%q", lang)
		}
		// Subtitles are never on by default: the source's default flag is
		// unreliable, and the client turns them on from the session's
		// track list.
		fmt.Fprintf(&b, ",DEFAULT=NO,AUTOSELECT=YES,FORCED=%s", yesNo(s.Forced))
		if s.SDH {
			b.WriteString(",CHARACTERISTICS=\"public.accessibility.transcribes-spoken-dialog,public.accessibility.describes-music-and-sound\"")
		}
		fmt.Fprintf(&b, ",URI=\"%s/media.m3u8\"\n", SubtitleRendition(s.Key))
	}

	groups := ""
	if len(audio) > 0 {
		groups += fmt.Sprintf(",AUDIO=%q", audioGroupID)
	}
	if hasSubs {
		groups += ",SUBTITLES=\"subs\""
	}
	if p.Transcoded() {
		shortest := p.shortestSegmentMs()
		for _, v := range variantOrder(p.Variants) {
			fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d,AVERAGE-BANDWIDTH=%d", v.segmentPeakRate(shortest)+audioMax, v.BitRate+audioMax)
			fmt.Fprintf(&b, ",CODECS=%q", strings.Join(append([]string{v.Codecs}, codecs...), ","))
			fmt.Fprintf(&b, ",RESOLUTION=%dx%d", v.Width, v.Height)
			if v.FrameRate > 0 {
				fmt.Fprintf(&b, ",FRAME-RATE=%.3f", v.FrameRate)
			}
			rng := p.Video.VideoRange
			if rng == "" {
				rng = "SDR"
			}
			fmt.Fprintf(&b, ",VIDEO-RANGE=%s%s\n%s/media.m3u8\n", rng, groups, v.Name)
		}
		return b.Bytes()
	}

	videoAvg := p.Video.BitRate
	if videoAvg <= 0 {
		videoAvg = defaultVideoBitRate(p.Video.Height)
	}
	if videoPeak <= 0 {
		// Not measured: copied video has no rate control to speak of, so
		// allow peaks of 1.5x the average.
		videoPeak = videoAvg + videoAvg/2
	}
	videoPeak = max(videoPeak, videoAvg)
	fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d,AVERAGE-BANDWIDTH=%d", videoPeak+audioMax, videoAvg+audioMax)
	// AVFoundation refuses a variant whose CODECS names MPEG-4 Part 2
	// (mp4v) although it plays the stream; CODECS is optional, so it is
	// left out for such video.
	if !omitCodecs(p.Video.Codec) {
		fmt.Fprintf(&b, ",CODECS=%q", strings.Join(append([]string{p.Video.Codecs}, codecs...), ","))
	}
	if p.Video.SupplementalCodecs != "" {
		fmt.Fprintf(&b, ",SUPPLEMENTAL-CODECS=%q", p.Video.SupplementalCodecs)
	}
	// RESOLUTION is optional; a plan stored before sizes were checked
	// must not produce an invalid one.
	if p.Video.Width > 0 && p.Video.Height > 0 {
		fmt.Fprintf(&b, ",RESOLUTION=%dx%d", p.Video.Width, p.Video.Height)
	}
	if p.Video.FrameRate > 0 {
		fmt.Fprintf(&b, ",FRAME-RATE=%.3f", p.Video.FrameRate)
	}
	fmt.Fprintf(&b, ",VIDEO-RANGE=%s%s", p.Video.VideoRange, groups)
	fmt.Fprintf(&b, "\n%s/media.m3u8\n", VideoRendition)
	return b.Bytes()
}

// omitCodecs reports a video codec whose variant carries no CODECS.
func omitCodecs(videoCodec string) bool { return videoCodec == "mpeg4" }

// startLines is the tallest rung a player should start on: a software
// transcode of a larger picture takes longest to produce its first segments.
const startLines = 720

// variantOrder lists a ladder (highest first) in playlist order: players
// start with the first variant listed, so that is the highest rung of at
// most startLines lines (the shorter side), then the others highest first.
func variantOrder(vs []VideoVariant) []VideoVariant {
	first := slices.IndexFunc(vs, func(v VideoVariant) bool { return min(v.Width, v.Height) <= startLines })
	if first <= 0 {
		return vs
	}
	out := append([]VideoVariant{vs[first]}, vs[:first]...)
	return append(out, vs[first+1:]...)
}

// audioGroupID is the GROUP-ID of the one audio group.
const audioGroupID = "audio"

// nameAudio gives every audio track its rendition NAME, made unique: the
// language and the source format ("English (DTS-HD MA 5.1)"), or the title
// with the format added unless the title already names the codec, so two
// tracks of one language can be told apart.
func nameAudio(tracks []AudioPlan) {
	seen := map[string]bool{}
	for i := range tracks {
		a := &tracks[i]
		format := audioFormat(*a)
		base := trackName(a.Title, languageName(a.Language), "")
		switch {
		case base == "":
			base = format
		case quotedSafe(a.Title) != "" && describesFormat(base, format):
		default:
			base += " (" + format + ")"
		}
		a.Name = uniqueName(seen, quotedSafe(base), a.Stream)
	}
}

// describesFormat reports a track title that already says what the
// format does: its codec or its channel layout ("DTS-HD MA 5.1", "Stereo").
func describesFormat(title, format string) bool {
	lt := strings.ToLower(title)
	for _, w := range strings.Fields(strings.ToLower(format)) {
		if w != "atmos" && strings.Contains(lt, w) {
			return true
		}
	}
	return false
}

// nameSubtitles gives every subtitle track its rendition NAME: the title,
// else the language's name ("English"), else "Subtitles <n>", marked
// "(Forced)" or "(SDH)" when the title does not say so, made unique among
// all of them (so also among the deliverable ones the playlist lists).
func nameSubtitles(tracks []SubtitlePlan) {
	seen := map[string]bool{}
	for i := range tracks {
		s := &tracks[i]
		base := trackName(s.Title, languageName(s.Language), fmt.Sprintf("Subtitles %d", i+1))
		lb := strings.ToLower(base)
		switch {
		case s.Forced && !strings.Contains(lb, "forced"):
			base += " (Forced)"
		case s.SDH && !strings.Contains(lb, "sdh") && !strings.Contains(lb, "hearing"):
			base += " (SDH)"
		}
		s.Name = uniqueName(seen, quotedSafe(base), i+1)
	}
}

func defaultVideoBitRate(height int) int64 {
	switch {
	case height <= 480:
		return 1_500_000
	case height <= 720:
		return 4_000_000
	case height <= 1080:
		return 8_000_000
	}
	return 20_000_000
}

func seconds(ms int64) string { return fmt.Sprintf("%d.%03d", ms/1000, ms%1000) }

func yesNo(b bool) string {
	if b {
		return "YES"
	}
	return "NO"
}

// trackName is a display name: the title, else the language, else fallback,
// made safe for an HLS quoted string.
func trackName(title, lang, fallback string) string {
	if strings.EqualFold(lang, "und") {
		lang = ""
	}
	for _, s := range []string{title, lang} {
		if c := quotedSafe(s); c != "" {
			return c
		}
	}
	return fallback
}

// uniqueName makes name unique among the NAMEs of one group, as HLS
// requires.
func uniqueName(seen map[string]bool, name string, n int) string {
	if seen[name] {
		name = name + " (" + strconv.Itoa(n) + ")"
	}
	for seen[name] {
		name += "'"
	}
	seen[name] = true
	return name
}

// quotedSafe drops what an HLS quoted-string cannot hold (double quotes,
// line breaks, control characters) and caps the length.
func quotedSafe(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '"' || unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > 64 {
		s = string(r[:64])
	}
	return s
}

var languageTag = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{1,8})*$`)

// hlsLanguage returns lang if it looks like a language tag ("und" and
// anything else are omitted).
func hlsLanguage(lang string) string {
	if !languageTag.MatchString(lang) || strings.EqualFold(lang, "und") {
		return ""
	}
	return lang
}
