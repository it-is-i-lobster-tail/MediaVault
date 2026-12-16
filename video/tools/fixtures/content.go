package main

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/tools/fixtures/manifest"
)

var greetings = map[string]string{
	"en": "Hello, world.", "es": "Hola, mundo.", "pt": "Olá, mundo.", "ja": "こんにちは、世界。",
	"fr": "Bonjour, le monde.", "de": "Hallo, Welt.",
}

var iso3to2 = map[string]string{"eng": "en", "spa": "es", "por": "pt", "jpn": "ja", "fra": "fr", "deu": "de"}

// cueTexts returns three cue lines for a language tag ("en", "pt-BR", "eng").
func cueTexts(lang string) [3]string {
	l := strings.ToLower(lang)
	if two, ok := iso3to2[l]; ok {
		l = two
	}
	l, _, _ = strings.Cut(l, "-")
	g, ok := greetings[l]
	if !ok {
		g = "Hello (" + lang + ")."
	}
	return [3]string{g, fmt.Sprintf("%s [2]", g), fmt.Sprintf("%s [3]", g)}
}

var cueTimes = [3][2]float64{{0.2, 0.9}, {1.0, 1.7}, {1.8, 2.5}}

func ts(sec float64, sep string) string {
	ms := int(sec*1000 + 0.5)
	return fmt.Sprintf("%02d:%02d:%02d%s%03d", ms/3600000, ms/60000%60, ms/1000%60, sep, ms%1000)
}

// subtitleBytes renders a tiny subtitle file in the given format.
func subtitleBytes(format, lang string) []byte {
	cues := cueTexts(lang)
	var b strings.Builder
	switch format {
	case "vtt":
		b.WriteString("WEBVTT\n\n")
		for i, c := range cues {
			fmt.Fprintf(&b, "%s --> %s\n%s\n\n", ts(cueTimes[i][0], "."), ts(cueTimes[i][1], "."), c)
		}
	case "ass":
		b.WriteString("[Script Info]\nScriptType: v4.00+\nPlayResX: 384\nPlayResY: 288\n\n")
		b.WriteString("[V4+ Styles]\nFormat: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\n")
		b.WriteString("Style: Default,Arial,20,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,2,2,2,10,10,10,1\n\n")
		b.WriteString("[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n")
		for i, c := range cues {
			t0, t1 := ts(cueTimes[i][0], "."), ts(cueTimes[i][1], ".")
			fmt.Fprintf(&b, "Dialogue: 0,%s,%s,Default,,0,0,0,,%s\n", t0[1:len(t0)-1], t1[1:len(t1)-1], c)
		}
	default: // srt
		for i, c := range cues {
			fmt.Fprintf(&b, "%d\n%s --> %s\n%s\n\n", i+1, ts(cueTimes[i][0], ","), ts(cueTimes[i][1], ","), c)
		}
	}
	return []byte(b.String())
}

// chapterMeta renders an ffmetadata file with evenly spaced chapters.
func chapterMeta(titles []string, dur float64) []byte {
	var b strings.Builder
	b.WriteString(";FFMETADATA1\n")
	total := int(dur * 1000)
	for i, t := range titles {
		fmt.Fprintf(&b, "[CHAPTER]\nTIMEBASE=1/1000\nSTART=%d\nEND=%d\ntitle=%s\n", total*i/len(titles), total*(i+1)/len(titles), t)
	}
	return []byte(b.String())
}

// ---- NFO ----

func esc(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func sortedKeys(m map[string]string) []string {
	k := make([]string, 0, len(m))
	for key := range m {
		k = append(k, key)
	}
	sort.Strings(k)
	return k
}

func uniqueIDs(ids map[string]string, indent string) string {
	var b strings.Builder
	for i, k := range sortedKeys(ids) {
		def := ""
		if i == 0 {
			def = ` default="true"`
		}
		fmt.Fprintf(&b, "%s<uniqueid type=%q%s>%s</uniqueid>\n", indent, k, def, esc(ids[k]))
	}
	return b.String()
}

func actorsXML(as []manifest.Actor) string {
	var b strings.Builder
	for i, a := range as {
		fmt.Fprintf(&b, "  <actor>\n    <name>%s</name>\n    <role>%s</role>\n    <order>%d</order>\n  </actor>\n", esc(a.Name), esc(a.Role), i)
	}
	return b.String()
}

func movieNFO(title, orig string, year int, ids map[string]string, d *manifest.MovieNFO) []byte {
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>\n<movie>\n")
	fmt.Fprintf(&b, "  <title>%s</title>\n  <originaltitle>%s</originaltitle>\n  <year>%d</year>\n", esc(title), esc(orig), year)
	fmt.Fprintf(&b, "  <plot>%s</plot>\n  <tagline>%s</tagline>\n", esc(d.Plot), esc(d.Tagline))
	for _, g := range d.Genres {
		fmt.Fprintf(&b, "  <genre>%s</genre>\n", esc(g))
	}
	fmt.Fprintf(&b, "  <studio>%s</studio>\n  <director>%s</director>\n  <mpaa>%s</mpaa>\n", esc(d.Studio), esc(d.Director), esc(d.MPAA))
	fmt.Fprintf(&b, "  <ratings>\n    <rating name=\"imdb\" max=\"10\" default=\"true\">\n      <value>%.1f</value>\n      <votes>1234</votes>\n    </rating>\n  </ratings>\n", d.Rating)
	fmt.Fprintf(&b, "  <rating>%.1f</rating>\n  <runtime>%d</runtime>\n", d.Rating, d.RuntimeMin)
	b.WriteString(uniqueIDs(ids, "  "))
	b.WriteString(actorsXML(d.Actors))
	b.WriteString("</movie>\n")
	return []byte(b.String())
}

func showNFO(title string, year int, ids map[string]string, d *manifest.ShowNFO) []byte {
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>\n<tvshow>\n")
	fmt.Fprintf(&b, "  <title>%s</title>\n  <year>%d</year>\n  <plot>%s</plot>\n", esc(title), year, esc(d.Plot))
	for _, g := range d.Genres {
		fmt.Fprintf(&b, "  <genre>%s</genre>\n", esc(g))
	}
	fmt.Fprintf(&b, "  <studio>%s</studio>\n  <premiered>%s</premiered>\n  <status>%s</status>\n", esc(d.Studio), d.Premiered, esc(d.Status))
	b.WriteString(uniqueIDs(ids, "  "))
	b.WriteString("</tvshow>\n")
	return []byte(b.String())
}

// episodeNFO writes one episodedetails per number; Kodi concatenates them for
// multi-episode files (so the document has several roots).
func episodeNFO(season int, numbers []int, titles []string, aired string) []byte {
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\" standalone=\"yes\"?>\n")
	for i, n := range numbers {
		fmt.Fprintf(&b, "<episodedetails>\n  <title>%s</title>\n  <season>%d</season>\n  <episode>%d</episode>\n  <aired>%s</aired>\n  <plot>Plot of episode %d.</plot>\n</episodedetails>\n",
			esc(titles[i]), season, n, aired, n)
	}
	return []byte(b.String())
}

// ---- yt-dlp ----

func ytFormats() []map[string]any {
	var fs []map[string]any
	for i, h := range []int{144, 240, 360, 480, 720, 1080, 1440, 2160} {
		for j, codec := range []string{"avc1.64001F", "vp09.00.40.08", "av01.0.08M.08"} {
			fs = append(fs, map[string]any{
				"format_id": fmt.Sprintf("%d", 160+i*10+j), "format_note": fmt.Sprintf("%dp", h), "ext": "mp4",
				"protocol": "https", "acodec": "none", "vcodec": codec, "width": h * 16 / 9, "height": h, "fps": 30,
				"tbr": 100 + h/2, "filesize": 100000 * (i + 1), "dynamic_range": "SDR", "container": "mp4_dash",
				"url":          fmt.Sprintf("https://rr1---sn-example.googlevideo.com/videoplayback?expire=1700000000&id=o-%d%d&itag=%d&sig=%x", i, j, 160+i*10+j, hash32(codec)),
				"http_headers": map[string]string{"User-Agent": "Mozilla/5.0", "Accept": "*/*", "Accept-Language": "en-us,en;q=0.5"},
				"resolution":   fmt.Sprintf("%dx%d", h*16/9, h), "aspect_ratio": 1.78, "format": fmt.Sprintf("%d - %dp", 160+i*10+j, h),
				"video_ext": "mp4", "audio_ext": "none", "language": nil, "preference": nil, "quality": float64(i),
			})
		}
	}
	return fs
}

func ytVideoInfo(ch channelSpec, v ytVideoSpec) []byte {
	date := v.Date
	t, _ := time.Parse("20060102", date)
	title := v.Title
	chURL := "https://www.youtube.com/channel/" + ch.ID
	if ch.ID == "" {
		chURL = "https://www.youtube.com/@" + strings.ReplaceAll(strings.ToLower(ch.Name), " ", "")
	}
	m := map[string]any{
		"id": v.ID, "title": title, "fulltitle": title, "description": "Description of " + title + ".\n\nLine two with a link https://example.com/\n",
		"upload_date": date, "timestamp": t.Add(12 * time.Hour).Unix(), "release_timestamp": nil, "duration": int(v.Dur + 0.5),
		"duration_string": fmt.Sprintf("0:%02d", int(v.Dur+0.5)), "uploader": ch.Name, "uploader_id": "@" + strings.ReplaceAll(strings.ToLower(ch.Name), " ", ""),
		"uploader_url": "https://www.youtube.com/@" + strings.ReplaceAll(strings.ToLower(ch.Name), " ", ""),
		"channel":      ch.Name, "channel_id": ch.ID, "channel_url": chURL, "channel_follower_count": 12345,
		"webpage_url": "https://www.youtube.com/watch?v=" + v.ID, "original_url": "https://www.youtube.com/watch?v=" + v.ID,
		"webpage_url_basename": "watch", "webpage_url_domain": "youtube.com", "extractor": "youtube", "extractor_key": "Youtube",
		"categories": []string{"Science & Technology"}, "tags": []string{"fixture", "test", strings.ToLower(strings.Fields(title)[0])},
		"view_count": 4242, "like_count": 100, "comment_count": 7, "age_limit": 0, "availability": "public", "live_status": "not_live",
		"was_live": false, "is_live": false, "playable_in_embed": true, "ext": "mkv", "width": 320, "height": 180, "fps": 24,
		"resolution": "320x180", "format_id": "137+251", "format": "137 - 1920x1080 (1080p)+251 - audio only (medium)",
		"vcodec": "avc1.640028", "acodec": "opus", "language": "en", "epoch": 1700000000, "_type": "video", "_version": map[string]any{"version": "2023.11.16", "release_git_head": "abc"},
		"thumbnails": []map[string]any{
			{"url": "https://i.ytimg.com/vi/" + v.ID + "/hqdefault.jpg", "height": 360, "width": 480, "id": "0"},
			{"url": "https://i.ytimg.com/vi/" + v.ID + "/maxresdefault.jpg", "height": 720, "width": 1280, "id": "1"},
		},
		"thumbnail": "https://i.ytimg.com/vi/" + v.ID + "/maxresdefault.jpg",
		"formats":   ytFormats(),
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	return append(b, '\n')
}

func ytChannelInfo(ch channelSpec) []byte {
	m := map[string]any{
		"id": ch.ID, "title": ch.Name + " - Videos", "description": "The " + ch.Name + " channel.", "channel": ch.Name, "channel_id": ch.ID,
		"channel_url": "https://www.youtube.com/channel/" + ch.ID, "uploader": ch.Name, "uploader_id": "@" + strings.ReplaceAll(strings.ToLower(ch.Name), " ", ""),
		"channel_follower_count": 12345, "playlist_count": len(ch.Videos), "tags": []string{"fixture"}, "extractor": "youtube:tab",
		"extractor_key": "YoutubeTab", "webpage_url": "https://www.youtube.com/channel/" + ch.ID + "/videos", "_type": "playlist", "entries": []any{},
		"thumbnails": []map[string]any{{"url": "https://yt3.googleusercontent.com/avatar=s900", "id": "avatar_uncropped", "height": 900, "width": 900}},
	}
	b, _ := json.MarshalIndent(m, "", "  ")
	return append(b, '\n')
}
