// Package podfeed defines the bounded file exchange used by podcast workers.
package podfeed

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	MaxFeed    = 4 << 20
	MaxReport  = 8 << 20
	MaxAudio   = 512 << 20
	MaxEntries = 2000
	// MaxArtwork caps a show or episode image fetched by a public source.
	MaxArtwork = 2 << 20
	// MaxEpisodeArtwork caps the episode images one public collection
	// fetches; the rest follow on later changed feeds.
	MaxEpisodeArtwork = 4
)

var identifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,95}$`)
var digest = regexp.MustCompile(`^[0-9a-f]{64}$`)

func SafeID(x string) bool { return identifier.MatchString(x) }

type Episode struct {
	Key        string `json:"key"`
	Title      string `json:"title"`
	Notes      string `json:"notes,omitempty"`
	Published  string `json:"published,omitempty"`
	Status     string `json:"status"`
	InFeed     bool   `json:"in_feed,omitempty"`
	File       string `json:"file,omitempty"`
	Digest     string `json:"digest,omitempty"`
	Codec      string `json:"codec,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	Bytes      int64  `json:"bytes,omitempty"`
	// Artwork is an episode image (itunes:image) staged by a public source
	// when the feed names a new one that differs from the show cover; absent
	// means "unchanged". Never part of a checkpoint ledger.
	Artwork *Artwork `json:"artwork,omitempty"`
}
type Batch struct {
	Version            int       `json:"version"`
	Source             string    `json:"source"`
	Generation         int64     `json:"generation"`
	ID                 string    `json:"id"`
	Title              string    `json:"title"`
	Publisher          string    `json:"publisher,omitempty"`
	Reservation        string    `json:"reservation,omitempty"`
	ReservationExpires int64     `json:"reservation_expires,omitempty"`
	Episodes           []Episode `json:"episodes"`
	// Artwork is an optional show cover staged by a public-mode source. It is
	// omitted from every strict and offline batch.
	Artwork *Artwork `json:"artwork,omitempty"`
}

// Artwork names a staged cover image inside the batch directory.
type Artwork struct {
	File   string `json:"file"`
	Digest string `json:"digest"`
	Bytes  int64  `json:"bytes"`
	Type   string `json:"type"`
}

func (a *Artwork) validate(batch string) error {
	if a == nil {
		return nil
	}
	if !SafeRelative(a.File) || !strings.HasPrefix(a.File, batch+"/") || !digest.MatchString(a.Digest) || a.Bytes < 1 || a.Bytes > MaxArtwork || (a.Type != "image/jpeg" && a.Type != "image/png") {
		return errors.New("invalid_artwork")
	}
	return nil
}

type Reservation struct {
	Source      string   `json:"source"`
	ID          string   `json:"id"`
	Bytes       int64    `json:"bytes"`
	Expires     int64    `json:"expires"`
	EpisodeKeys []string `json:"episode_keys,omitempty"`
}
type Ack struct {
	Source string `json:"source"`
	ID     string `json:"id"`
}

func readLimit(r io.Reader, size int64) ([]byte, error) {
	b, e := io.ReadAll(io.LimitReader(r, size+1))
	if e != nil {
		return nil, e
	}
	if int64(len(b)) > size {
		return nil, errors.New("input_too_large")
	}
	return b, nil
}
func strictJSON(r io.Reader, size int64, out any) error {
	b, e := readLimit(r, size)
	if e != nil {
		return e
	}
	if !utf8.Valid(b) {
		return errors.New("invalid_utf8")
	}
	if e = uniqueJSON(json.NewDecoder(bytes.NewReader(b)), 0, true); e != nil {
		return e
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if e = d.Decode(out); e != nil {
		return e
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("invalid_trailing_json")
	}
	return nil
}

// Deny duplicate object members before schema decoding. Otherwise enc/json
// could silently overwrite a file mapping, credential path or quota field.
func uniqueJSON(d *json.Decoder, depth int, fold bool) error {
	if depth > 32 {
		return errors.New("json_depth_limit")
	}
	tok, e := d.Token()
	if e != nil {
		return e
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for d.More() {
			k, e := d.Token()
			if e != nil {
				return e
			}
			s, ok := k.(string)
			key := s
			if fold {
				key = strings.ToLower(key)
			}
			if !ok || seen[key] {
				return errors.New("duplicate_json_member")
			}
			seen[key] = true
			if e = uniqueJSON(d, depth+1, !(fold && (key == "audio" || key == "ledger"))); e != nil {
				return e
			}
		}
	case '[':
		for d.More() {
			if e = uniqueJSON(d, depth+1, true); e != nil {
				return e
			}
		}
	default:
		return errors.New("invalid_json_delimiter")
	}
	_, e = d.Token()
	return e
}
func SafeRelative(s string) bool {
	return len(s) > 0 && len(s) <= 768 && !strings.ContainsAny(s, "\\:\x00") && path.Clean(s) == s && s != "." && s != ".." && !path.IsAbs(s) && !strings.HasPrefix(s, "../")
}
func ReadBatch(r io.Reader) (Batch, error) { return readBatch(r, false) }
func readBatch(r io.Reader, raw bool) (Batch, error) {
	var b Batch
	if e := strictJSON(r, MaxReport, &b); e != nil {
		return b, e
	}
	return b, b.validate(raw)
}
func (b Batch) validate(raw bool) error {
	if b.Version != 1 || !SafeID(b.Source) || !SafeID(b.ID) || b.Generation < 1 || b.Title == "" || len(b.Title) > 512 || len(b.Publisher) > 512 || len(b.Episodes) > MaxEntries {
		return errors.New("invalid_batch")
	}
	if (b.Reservation != "" || b.ReservationExpires != 0) && (!SafeID(b.Reservation) || b.ReservationExpires <= 0) {
		return errors.New("invalid_reservation")
	}
	if e := b.Artwork.validate(b.ID); e != nil {
		return e
	}
	seen := map[string]bool{}
	for _, v := range b.Episodes {
		if v.Key == "" || len(v.Key) > 512 || seen[v.Key] || v.Title == "" || len(v.Title) > 512 || len(v.Notes) > 2048 || v.DurationMS < 0 || v.DurationMS > 30*24*60*60*1000 {
			return errors.New("invalid_episode")
		}
		if e := v.Artwork.validate(b.ID); e != nil {
			return e
		}
		seen[v.Key] = true
		if v.Published != "" {
			if _, e := time.Parse(time.RFC3339, v.Published); e != nil {
				return errors.New("invalid_date")
			}
		}
		switch v.Status {
		case "available":
			if !SafeRelative(v.File) || !strings.HasPrefix(v.File, b.ID+"/") || !digest.MatchString(v.Digest) || v.Bytes < 1 || v.Bytes > MaxAudio || (!raw && (v.Codec != "mp3" && v.Codec != "aac" && v.Codec != "flac" || v.DurationMS <= 0)) {
				return errors.New("invalid_media")
			}
		case "pending", "blocked", "unsupported":
			if v.File != "" || v.Digest != "" || v.Bytes != 0 || v.Codec != "" {
				return errors.New("unexpected_media")
			}
		default:
			return errors.New("invalid_status")
		}
	}
	return nil
}

type Item struct {
	Episode
	Enclosure string
	BundleKey string
	// Image is the item's declared itunes:image URL ("" when none).
	Image string
}
type Feed struct {
	Title, Publisher string
	// Artwork is the channel's declared cover URL (itunes:image href, else
	// image/url). It is never fetched by offline or strict sources.
	Artwork string
	TTL     time.Duration
	Items   []Item
}
type parsed struct {
	key, title, notes, date, duration, image string
	enclosures                               []string
}
type enclosure struct{ url, mime string }

func compact(s string, n int) string {
	var w strings.Builder
	inTag := false
	for _, c := range s {
		if c == '<' {
			inTag = true
			w.WriteByte(' ')
			continue
		}
		if c == '>' && inTag {
			inTag = false
			continue
		}
		if !inTag && !unicode.IsControl(c) {
			w.WriteRune(c)
		} else if !inTag && unicode.IsSpace(c) {
			w.WriteByte(' ')
		}
	}
	result := strings.Join(strings.Fields(w.String()), " ")
	for len(result) > n {
		_, sz := utf8.DecodeLastRuneInString(result)
		result = result[:len(result)-sz]
	}
	return result
}
func parseDate(s string) string {
	for _, layout := range []string{time.RFC1123Z, time.RFC1123, time.RFC822Z, time.RFC822, time.RFC3339, "Mon, 2 Jan 2006 15:04:05 -0700", "2 Jan 2006 15:04:05 -0700"} {
		if t, e := time.Parse(layout, s); e == nil && t.Year() >= 1900 && t.Year() <= 2200 {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return ""
}
func duration(s string) int64 {
	var sum int64
	a := strings.Split(s, ":")
	if len(a) > 3 {
		return 0
	}
	for _, p := range a {
		v, e := strconv.ParseInt(p, 10, 32)
		if e != nil || v < 0 || v > 30*86400 {
			return 0
		}
		sum = sum*60 + v
	}
	if sum > 30*86400 {
		return 0
	}
	return 1000 * sum
}
func audioType(a enclosure) bool {
	if strings.ContainsAny(a.url, "\r\n") || len(a.url) > 4096 {
		return false
	}
	switch strings.ToLower(a.mime) {
	case "audio/mpeg", "audio/mp3", "audio/mp4", "audio/x-m4a", "audio/m4a", "audio/aac", "audio/flac", "audio/x-flac":
		return true
	}
	u, e := url.Parse(a.url)
	if e != nil {
		return false
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".mp3", ".m4a", ".aac", ".flac":
		return a.mime == "" || a.mime == "application/octet-stream"
	}
	return false
}
func ItemKey(guid string, enclosure string) string {
	if guid != "" && len(guid) <= 512 && strings.IndexFunc(guid, unicode.IsControl) == -1 {
		return "guid:" + hashText(guid)
	}
	if guid != "" {
		return ""
	}
	u, e := url.Parse(enclosure)
	if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery {
		return ""
	}
	t := sha256.Sum256([]byte(enclosure))
	return "enclosure:" + hex.EncodeToString(t[:])
}

func Parse(r io.Reader) (Feed, error) {
	var out Feed
	b, e := readLimit(r, MaxFeed)
	if e != nil {
		return out, e
	}
	if !utf8.Valid(b) {
		return out, errors.New("invalid_utf8")
	}
	d := xml.NewDecoder(bytes.NewReader(b))
	type element struct {
		name    xml.Name
		capture string
		text    strings.Builder
	}
	var stack []*element
	var p *parsed
	var seenChannel, seenRoot bool
	keys := map[string]bool{}
	items := 0
	var itunesImage, channelImage string
	for {
		t, e := d.Token()
		if e == io.EOF {
			break
		}
		if e != nil {
			return Feed{}, errors.New("malformed_rss")
		}
		switch v := t.(type) {
		case xml.Directive:
			return Feed{}, errors.New("xml_directive_forbidden")
		case xml.ProcInst:
			if v.Target != "xml" || seenRoot {
				return Feed{}, errors.New("xml_instruction_forbidden")
			}
		case xml.StartElement:
			dep := len(stack)
			if dep >= 32 || len(v.Attr) > 48 {
				return Feed{}, errors.New("xml_structure_limit")
			}
			x := &element{name: v.Name}
			if dep == 0 {
				if seenRoot || v.Name != (xml.Name{Local: "rss"}) {
					return Feed{}, errors.New("rss_2_required")
				}
				version := ""
				for _, a := range v.Attr {
					if a.Name == (xml.Name{Local: "version"}) {
						version = a.Value
					}
				}
				if version != "2.0" {
					return Feed{}, errors.New("rss_2_required")
				}
				seenRoot = true
			}
			if dep == 1 && v.Name == (xml.Name{Local: "channel"}) {
				if seenChannel {
					return Feed{}, errors.New("duplicate_channel")
				}
				seenChannel = true
			}
			channel := dep >= 2 && stack[1].name == (xml.Name{Local: "channel"})
			if channel && dep == 2 {
				if v.Name == (xml.Name{Local: "item"}) {
					items++
					if items > MaxEntries {
						return Feed{}, errors.New("too_many_items")
					}
					p = &parsed{}
				}
				if v.Name.Space == "" && (v.Name.Local == "title" || v.Name.Local == "managingEditor" || v.Name.Local == "ttl") {
					x.capture = "show:" + v.Name.Local
				}
				if v.Name.Space == "http://www.itunes.com/dtds/podcast-1.0.dtd" && v.Name.Local == "author" {
					x.capture = "show:publisher"
				}
				if v.Name.Space == "http://www.itunes.com/dtds/podcast-1.0.dtd" && v.Name.Local == "image" {
					for _, a := range v.Attr {
						if a.Name == (xml.Name{Local: "href"}) && len(a.Value) <= 4096 {
							itunesImage = strings.TrimSpace(a.Value)
						}
					}
				}
			}
			if channel && dep == 3 && p == nil && stack[2].name == (xml.Name{Local: "image"}) && v.Name == (xml.Name{Local: "url"}) {
				x.capture = "show:image"
			}
			if dep == 3 && p != nil {
				if v.Name.Space == "" {
					switch v.Name.Local {
					case "guid", "title", "description", "pubDate":
						x.capture = v.Name.Local
					case "enclosure":
						var en enclosure
						for _, a := range v.Attr {
							if a.Name.Space == "" {
								switch a.Name.Local {
								case "url":
									en.url = a.Value
								case "type":
									en.mime = a.Value
								}
							}
						}
						if en.url != "" && audioType(en) {
							p.enclosures = append(p.enclosures, en.url)
						}
					}
				}
				if v.Name.Space == "http://www.itunes.com/dtds/podcast-1.0.dtd" && v.Name.Local == "duration" {
					x.capture = "duration"
				}
				if v.Name.Space == "http://www.itunes.com/dtds/podcast-1.0.dtd" && v.Name.Local == "image" {
					for _, a := range v.Attr {
						if a.Name == (xml.Name{Local: "href"}) && len(a.Value) <= 4096 && !strings.ContainsAny(a.Value, "\r\n\x00") {
							p.image = strings.TrimSpace(a.Value)
						}
					}
				}
			}
			stack = append(stack, x)
		case xml.CharData:
			if len(stack) == 0 {
				if strings.TrimSpace(string(v)) != "" {
					return Feed{}, errors.New("malformed_rss")
				}
				continue
			}
			for _, x := range stack {
				if x.capture != "" {
					if x.text.Len()+len(v) > 8192 {
						// Long show notes are common in public feeds and are
						// compacted to 2048 characters anyway: truncate them.
						// Every other captured field stays a hard limit.
						if x.capture == "description" {
							x.text.Write(v[:max(0, 8192-x.text.Len())])
							continue
						}
						return Feed{}, errors.New("xml_field_limit")
					}
					x.text.Write(v)
				}
			}
		case xml.EndElement:
			dep := len(stack)
			if dep == 0 {
				return Feed{}, errors.New("malformed_rss")
			}
			x := stack[dep-1]
			stack = stack[:dep-1]
			value := strings.TrimSpace(x.text.String())
			switch x.capture {
			case "show:title":
				out.Title = compact(value, 512)
			case "show:managingEditor":
				if out.Publisher == "" {
					out.Publisher = compact(value, 512)
				}
			case "show:publisher":
				out.Publisher = compact(value, 512)
			case "show:image":
				if len(value) <= 4096 {
					channelImage = value
				}
			case "show:ttl":
				m, _ := strconv.Atoi(value)
				if m > 0 && m <= 10080 {
					out.TTL = time.Duration(m) * time.Minute
				} else if m > 10080 {
					out.TTL = 7 * 24 * time.Hour
				}
			case "guid":
				if p.key != "" && p.key != value {
					return Feed{}, errors.New("ambiguous_guid")
				}
				p.key = value
			case "title":
				p.title = compact(value, 512)
			case "description":
				p.notes = compact(value, 2048)
			case "pubDate":
				p.date = parseDate(value)
			case "duration":
				p.duration = value
			}
			if dep == 3 && p != nil && x.name == (xml.Name{Local: "item"}) {
				status, uri := "unsupported", ""
				if len(p.enclosures) == 1 {
					status, uri = "pending", p.enclosures[0]
				} else if len(p.enclosures) > 1 {
					status = "blocked"
				}
				if p.title == "" {
					p.title = "Untitled episode"
				}
				k := ItemKey(p.key, uri)
				if k == "" {
					return Feed{}, errors.New("ambiguous_episode_identity")
				}
				if keys[k] {
					return Feed{}, fmt.Errorf("duplicate_episode_identity")
				}
				keys[k] = true
				bundleKey := p.key
				if bundleKey == "" {
					bundleKey = k
				}
				out.Items = append(out.Items, Item{BundleKey: bundleKey, Episode: Episode{Key: k, Title: p.title, Notes: p.notes, Published: p.date, Status: status, InFeed: true, DurationMS: duration(p.duration)}, Enclosure: uri, Image: p.image})
				p = nil
			}
		}
	}
	if len(stack) != 0 || !seenChannel || out.Title == "" {
		return Feed{}, errors.New("malformed_rss")
	}
	out.Artwork = itunesImage
	if out.Artwork == "" {
		out.Artwork = channelImage
	}
	if strings.ContainsAny(out.Artwork, "\r\n\x00") {
		out.Artwork = ""
	}
	return out, nil
}
