package metadata

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// InfoKind says whether an info.json describes one video or a playlist or
// channel.
type InfoKind string

// Info kinds.
const (
	InfoVideo    InfoKind = "video"
	InfoPlaylist InfoKind = "playlist"
)

// InfoJSON is a parsed yt-dlp .info.json file. Exactly one of Video and
// Playlist is set, according to Kind.
type InfoJSON struct {
	Kind     InfoKind
	Video    *Video
	Playlist *Playlist
	Warnings []string
}

// Video is a video-level info.json.
type Video struct {
	ID           string
	Title        string
	Description  string
	UploadDate   string // YYYY-MM-DD, from upload_date, release_date or timestamp
	TimestampMS  int64  // 0 when absent
	DurationMS   int64
	Uploader     string
	UploaderID   string
	Channel      string
	ChannelID    string
	ChannelURL   string
	WebpageURL   string
	Extractor    string
	ExtractorKey string
	Categories   []string
	Tags         []string
	ViewCount    *int64
	LikeCount    *int64
	Playlist     string
	PlaylistID   string
	// PlaylistIndex is 1-based, nil when absent.
	PlaylistIndex *int
}

// Playlist is a playlist- or channel-level info.json.
type Playlist struct {
	ID          string
	Title       string
	Description string
	Channel     string
	ChannelID   string
	ChannelURL  string
	Uploader    string
	UploaderID  string
	WebpageURL  string
	Extractor   string
	// ExtractorKey is yt-dlp's extractor class name, e.g. "YoutubeTab".
	ExtractorKey string
}

// jsonNum is a number field; ok is false when it is absent, null or of
// another type.
type jsonNum struct {
	v  float64
	ok bool
}

// infoRaw lists only the fields MediaVault uses; everything else (formats,
// comments, thumbnails) is skipped without being decoded.
type infoRaw struct {
	Type, ID, Title, FullTitle, Description         string
	UploadDate, ReleaseDate                         string
	Timestamp, ReleaseTimestamp, Duration           jsonNum
	Uploader, UploaderID, Channel, ChannelID        string
	ChannelURL, WebpageURL, Extractor, ExtractorKey string
	Categories, Tags                                []string
	ViewCount, LikeCount                            jsonNum
	Playlist, PlaylistID                            string
	PlaylistIndex                                   jsonNum
}

// ParseInfoJSON reads at most MaxInfoJSONSize bytes from r and parses them
// as a yt-dlp info.json. It fails with ErrTooLarge past the cap, and with
// ErrNoMetadata when the document has neither an id nor a title.
//
// The top-level object is walked member by member, so keys match exactly
// (encoding/json would let "Title" override "title") and large unused
// values are skipped without being decoded. A leading UTF-8 byte order
// mark is ignored; data after the first JSON value is ignored.
func ParseInfoJSON(r io.Reader) (*InfoJSON, error) {
	b, err := readCapped(r, MaxInfoJSONSize)
	if err != nil {
		return nil, err
	}
	b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
	w := &warnings{}
	raw, err := decodeInfoRaw(b, w)
	if err != nil {
		return nil, err
	}
	res := &InfoJSON{}
	id := cleanID(raw.ID)
	if raw.ID != "" && id == "" {
		w.add("ignoring malformed id %q", cleanLine(raw.ID, 40))
	}
	title := cleanLine(raw.Title, maxTitle)
	switch raw.Type {
	case "playlist", "multi_video":
		res.Kind = InfoPlaylist
		res.Playlist = &Playlist{
			ID:           id,
			Title:        title,
			Description:  cleanText(raw.Description, maxOverview),
			Channel:      cleanLine(raw.Channel, maxName),
			ChannelID:    cleanID(raw.ChannelID),
			ChannelURL:   cleanURL(raw.ChannelURL, w),
			Uploader:     cleanLine(raw.Uploader, maxName),
			UploaderID:   cleanHandle(raw.UploaderID),
			WebpageURL:   cleanURL(raw.WebpageURL, w),
			Extractor:    cleanLine(raw.Extractor, maxShort),
			ExtractorKey: cleanLine(raw.ExtractorKey, maxShort),
		}
	case "", "video", "url", "url_transparent":
		res.Kind = InfoVideo
		res.Video = raw.video(id, title, w)
	default:
		return nil, fmt.Errorf("metadata: info.json: unknown _type %q: %w", cleanLine(raw.Type, 40), ErrNoMetadata)
	}
	if id == "" && title == "" {
		return nil, ErrNoMetadata
	}
	res.Warnings = w.list
	return res, nil
}

// decodeInfoRaw validates the first JSON value in b and reads the known
// members of it, which must be an object (or null, which holds nothing).
func decodeInfoRaw(b []byte, w *warnings) (*infoRaw, error) {
	start := skipJSONSpace(b, 0)
	end, ok := skipJSONValue(b, start)
	if !ok {
		return nil, fmt.Errorf("metadata: info.json: %w", jsonSyntaxError(b[start:]))
	}
	doc := b[start:end]
	// json.Valid allocates nothing but its nesting stack, which it bounds.
	if !json.Valid(doc) {
		return nil, fmt.Errorf("metadata: info.json: %w", jsonSyntaxError(doc))
	}
	raw := &infoRaw{}
	if string(doc) == "null" {
		return raw, nil
	}
	if doc[0] != '{' {
		return nil, fmt.Errorf("metadata: info.json: top-level value is not an object")
	}
	// doc is valid JSON from here on, so the walk can be lenient.
	i := skipJSONSpace(doc, 1)
	for i < len(doc) && doc[i] == '"' {
		ke, _ := skipJSONValue(doc, i)
		key := doc[i+1 : ke-1]
		var k string
		if bytes.IndexByte(key, '\\') >= 0 {
			_ = json.Unmarshal(doc[i:ke], &k)
		} else {
			k = string(key)
		}
		vs := skipJSONSpace(doc, skipJSONSpace(doc, ke)+1) // past ':'
		ve, _ := skipJSONValue(doc, vs)
		raw.set(k, doc[vs:ve], w)
		i = skipJSONSpace(doc, ve)
		if i < len(doc) && doc[i] == ',' {
			i = skipJSONSpace(doc, i+1)
		}
	}
	return raw, nil
}

// jsonSyntaxError describes why b is not valid JSON.
func jsonSyntaxError(b []byte) error {
	if len(bytes.TrimSpace(b)) == 0 {
		return errors.New("no JSON value")
	}
	var v struct{}
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	return errors.New("invalid JSON")
}

func skipJSONSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

// skipJSONValue returns the end of the JSON value starting at b[i]. It
// only finds the extent (strings and bracket depth, without recursion);
// json.Valid checks the syntax.
func skipJSONValue(b []byte, i int) (int, bool) {
	if i >= len(b) {
		return i, false
	}
	switch b[i] {
	case '"':
		return skipJSONString(b, i)
	case '{', '[':
		depth := 0
		for i < len(b) {
			switch b[i] {
			case '"':
				e, ok := skipJSONString(b, i)
				if !ok {
					return e, false
				}
				i = e
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
			i++
		}
		return i, false
	}
	j := i
	for j < len(b) {
		switch b[j] {
		case ',', '}', ']', ' ', '\t', '\n', '\r', ':':
			return j, j > i
		}
		j++
	}
	return j, j > i
}

func skipJSONString(b []byte, i int) (int, bool) {
	for j := i + 1; j < len(b); j++ {
		switch b[j] {
		case '\\':
			j++
		case '"':
			return j + 1, true
		}
	}
	return len(b), false
}

// set stores one top-level member. Null means absent. A string field of
// another type is ignored with a warning; a number of another type is
// ignored silently (yt-dlp writes "like_count": null and the like).
func (raw *infoRaw) set(key string, v []byte, w *warnings) {
	str := func(dst *string) {
		*dst = ""
		switch v[0] {
		case '"':
			_ = json.Unmarshal(v, dst)
		case 'n':
		default:
			w.add("info.json: field %q has the wrong type", key)
		}
	}
	num := func(dst *jsonNum) {
		*dst = jsonNum{}
		if v[0] == '-' || v[0] >= '0' && v[0] <= '9' {
			if f, err := strconv.ParseFloat(string(v), 64); err == nil {
				*dst = jsonNum{f, true}
			}
		}
	}
	switch key {
	case "_type":
		str(&raw.Type)
	case "id":
		str(&raw.ID)
	case "title":
		str(&raw.Title)
	case "fulltitle":
		str(&raw.FullTitle)
	case "description":
		str(&raw.Description)
	case "upload_date":
		str(&raw.UploadDate)
	case "release_date":
		str(&raw.ReleaseDate)
	case "uploader":
		str(&raw.Uploader)
	case "uploader_id":
		str(&raw.UploaderID)
	case "channel":
		str(&raw.Channel)
	case "channel_id":
		str(&raw.ChannelID)
	case "channel_url":
		str(&raw.ChannelURL)
	case "webpage_url":
		str(&raw.WebpageURL)
	case "extractor":
		str(&raw.Extractor)
	case "extractor_key":
		str(&raw.ExtractorKey)
	case "playlist":
		str(&raw.Playlist)
	case "playlist_id":
		str(&raw.PlaylistID)
	case "timestamp":
		num(&raw.Timestamp)
	case "release_timestamp":
		num(&raw.ReleaseTimestamp)
	case "duration":
		num(&raw.Duration)
	case "view_count":
		num(&raw.ViewCount)
	case "like_count":
		num(&raw.LikeCount)
	case "playlist_index":
		num(&raw.PlaylistIndex)
	case "categories":
		raw.Categories = jsonStringArray(v)
	case "tags":
		raw.Tags = jsonStringArray(v)
	}
}

// jsonStringArray returns the string elements of a valid JSON array, at
// most maxRawList of them; other elements, or a value that is not an
// array, are ignored.
func jsonStringArray(v []byte) []string {
	if v[0] != '[' {
		return nil
	}
	var out []string
	i := skipJSONSpace(v, 1)
	for i < len(v) && v[i] != ']' && len(out) < maxRawList {
		e, _ := skipJSONValue(v, i)
		if v[i] == '"' {
			var s string
			if json.Unmarshal(v[i:e], &s) == nil {
				out = append(out, s)
			}
		}
		i = skipJSONSpace(v, e)
		if i < len(v) && v[i] == ',' {
			i = skipJSONSpace(v, i+1)
		}
	}
	return out
}

func (raw *infoRaw) video(id, title string, w *warnings) *Video {
	v := &Video{
		ID:           id,
		Title:        title,
		Description:  cleanText(raw.Description, maxOverview),
		Uploader:     cleanLine(raw.Uploader, maxName),
		UploaderID:   cleanHandle(raw.UploaderID),
		Channel:      cleanLine(raw.Channel, maxName),
		ChannelID:    cleanID(raw.ChannelID),
		ChannelURL:   cleanURL(raw.ChannelURL, w),
		WebpageURL:   cleanURL(raw.WebpageURL, w),
		Extractor:    cleanLine(raw.Extractor, maxShort),
		ExtractorKey: cleanLine(raw.ExtractorKey, maxShort),
		Categories:   splitList(raw.Categories, nil, maxShort, maxGenres),
		Tags:         splitList(raw.Tags, nil, maxShort, maxTags),
		Playlist:     cleanLine(raw.Playlist, maxTitle),
		PlaylistID:   cleanID(raw.PlaylistID),
	}
	if v.Title == "" {
		v.Title = cleanLine(raw.FullTitle, maxTitle)
	}
	// Seconds, bounded to before 2200 so the millisecond value cannot overflow.
	const maxUnix = 7258118400
	for _, ts := range []jsonNum{raw.Timestamp, raw.ReleaseTimestamp} {
		if ts.ok && ts.v > 0 && ts.v < maxUnix {
			v.TimestampMS = int64(ts.v * 1000)
			break
		}
	}
	for _, s := range []string{raw.UploadDate, raw.ReleaseDate} {
		if strings.TrimSpace(s) == "" {
			continue
		}
		if d, _, ok := parseDate(s); ok && d != "" {
			v.UploadDate = d
			break
		}
		w.add("ignoring date %q", cleanLine(s, 40))
	}
	if v.UploadDate == "" && v.TimestampMS > 0 {
		v.UploadDate = time.UnixMilli(v.TimestampMS).UTC().Format("2006-01-02")
	}
	if d := raw.Duration; d.ok {
		if d.v > 0 && d.v < 30*24*3600 {
			v.DurationMS = int64(math.Round(d.v * 1000))
		} else {
			w.add("ignoring duration %v", d.v)
		}
	}
	v.ViewCount = count(raw.ViewCount)
	v.LikeCount = count(raw.LikeCount)
	if p := raw.PlaylistIndex; p.ok && p.v >= 1 && p.v <= 1e6 {
		v.PlaylistIndex = intPtr(int(p.v))
	}
	return v
}

func count(f jsonNum) *int64 {
	if !f.ok || f.v < 0 || f.v > 1e15 {
		return nil
	}
	n := int64(f.v)
	return &n
}

// IsYouTube reports whether the video came from YouTube's extractor.
func (v *Video) IsYouTube() bool {
	return strings.EqualFold(v.ExtractorKey, "youtube") || strings.EqualFold(v.Extractor, "youtube")
}

// IsYouTube reports whether the playlist or channel came from one of
// YouTube's extractors ("youtube:tab", key "YoutubeTab"; "youtube:playlist"
// and so on), the playlist-level counterpart of Video.IsYouTube.
func (p *Playlist) IsYouTube() bool {
	e, k := strings.ToLower(p.Extractor), strings.ToLower(p.ExtractorKey)
	return e == "youtube" || strings.HasPrefix(e, "youtube:") || strings.HasPrefix(k, "youtube")
}

// Item maps the video onto the common model. Channel fields stay on Video
// for the YouTube classifier; only the video id goes into IDs.
func (v *Video) Item() Item {
	it := Item{
		Title:     v.Title,
		Overview:  v.Description,
		Premiered: v.UploadDate,
		RuntimeMS: v.DurationMS,
		Genres:    append([]string(nil), v.Categories...),
		Tags:      append([]string(nil), v.Tags...),
	}
	if _, y, ok := parseDate(v.UploadDate); ok {
		it.Year = y
	}
	if v.IsYouTube() {
		setID(&it, IDYouTube, v.ID)
	}
	return it
}

var (
	reSafeID = regexp.MustCompile(`^[A-Za-z0-9_.@:=+-]{1,128}$`)
	reID     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// cleanID keeps video, playlist and channel ids made only of the
// characters YouTube and most extractors use, so an id can go into a scan
// key or a path segment safely ("..", "a/b" never pass).
func cleanID(s string) string {
	s = strings.TrimSpace(s)
	if !reID.MatchString(s) {
		return ""
	}
	return s
}

// cleanHandle keeps uploader ids, which may be handles such as
// "@RickAstleyYT": a wider character set, but never only dots.
func cleanHandle(s string) string {
	s = strings.TrimSpace(s)
	if !reSafeID.MatchString(s) || strings.Trim(s, ".") == "" {
		return ""
	}
	return s
}

// cleanURL keeps absolute http(s) URLs with a host, without credentials
// and without whitespace or control characters.
func cleanURL(s string, w *warnings) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || len(s) > maxURL || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" ||
		u.User != nil || strings.IndexFunc(s, unicode.IsSpace) >= 0 || cleanLine(s, maxURL) != s {
		w.add("ignoring URL %q", cleanLine(s, 80))
		return ""
	}
	return s
}
